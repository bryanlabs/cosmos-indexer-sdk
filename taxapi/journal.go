package taxapi

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// JournalLine is one side of a double-entry journal entry in USD. Each row of
// the tax export becomes one balanced entry (two or more lines) so a controller
// can post wallet activity to a general ledger without re-deriving it from the
// tax CSV. Amounts are fair market value on the day; realized gains and losses
// on disposals are computed on Form 8949, not here, so the asset credit on a
// disposal is at fair market value and the clearing account absorbs it.
type JournalLine struct {
	CounterpartyLabel            string `json:"counterparty_label,omitempty"`
	CounterpartyType             string `json:"counterparty_type,omitempty"`
	AccountCode                  string `json:"account_code,omitempty"`
	AccountName                  string `json:"account_name,omitempty"`
	reportLabels, reportAccounts bool

	Date     string `json:"date_utc"`
	TxHash   string `json:"tx_hash"`
	EntryID  string `json:"entry_id"`
	Account  string `json:"account"`
	Debit    string `json:"debit_usd"`
	Credit   string `json:"credit_usd"`
	Asset    string `json:"asset"`
	Quantity string `json:"quantity"`
	Category string `json:"category"`
	Memo     string `json:"memo"`
	// PriceUSD is the per-unit reference price applied to this line (empty
	// when no price was available), so a controller can re-derive the amount
	// or convert it to a reporting currency at their own rate.
	PriceUSD string `json:"price_usd"`
	// Counterparty is the other wallet or contract on a transfer (empty for
	// rewards, fees and other self-directed events).
	Counterparty string `json:"counterparty"`
	// Validator and ValidatorCountry are set on reward and commission lines:
	// the operator moniker and the ISO country code the operator attested on
	// chain ("undisclosed" when there is no attestation).
	Validator        string `json:"validator"`
	ValidatorCountry string `json:"validator_country"`
	// Methodology is the methodology version the line was produced under.
	Methodology string `json:"methodology_version"`
	// ChainID is the Hub chain of the entry, set only while an earlier Hub
	// chain is in reports.
	ChainID     string `json:"chain_id,omitempty"`
	debitExact  decimal.Decimal
	creditExact decimal.Decimal
}

// Chart of accounts used by the journal. Names are stable so a controller can
// map them once in their accounting system.
const (
	acctDigitalAssets   = "Digital Assets"
	acctStakedAssets    = "Digital Assets Staked"
	acctUnbondingAssets = "Digital Assets Unbonding"
	acctLiquidShares    = "Liquid Staking Tokens"
	acctInProtocol      = "Digital Assets in Protocol"
	acctGovDeposits     = "Governance Deposits Receivable"
	acctNFTAssets       = "Digital Collectibles"
	acctTransfersIn     = "Transfers In Clearing"
	acctTransfersOut    = "Transfers Out Clearing"
	acctInternal        = "Internal Transfers Clearing"
	acctStakingIncome   = "Income: Staking Rewards"
	acctCommission      = "Income: Validator Commission"
	acctProtocolIncome  = "Income: Protocol"
	acctOtherIncome     = "Income: Other"
	acctFees            = "Expense: Transaction Fees"
	acctProtocolFees    = "Expense: Protocol Fees"
	acctOtherExpense    = "Expense: Other"
	acctGifts           = "Gifts"
	acctLosses          = "Losses: Lost or Stolen"
	acctGovDepositBurns = "Losses: Burned Governance Deposits"
	acctSlashLosses     = "Losses: Slashed Staked Assets"
	acctSwapDifference  = "Swap Valuation Difference"
	acctSpam            = "Spam Receipts (memo only)"
)

// BuildJournal turns priced rows into journal entries that balance in whole
// cents. It returns an error, and no lines, if any entry does not, so no
// journal output can carry an unbalanced entry.
func BuildJournal(input []Row, jurisdiction JurisdictionFunc) ([]JournalLine, error) {
	lines := buildJournal(input, jurisdiction)
	if err := checkJournalBalance(lines); err != nil {
		return nil, err
	}
	return lines, nil
}

// errJournalUnbalanced marks a journal entry whose debit and credit cells do
// not sum to the same cents. Every entry balances by construction, so this
// is a fault in the builder, answered as a 500, never a file.
var errJournalUnbalanced = errors.New("journal entry does not balance")

// journalCents reads a journal amount cell. An empty cell is no amount; any
// other cell must be a decimal in whole cents.
func journalCents(cell string) (decimal.Decimal, error) {
	if cell == "" {
		return decimal.Zero, nil
	}
	d, err := decimal.NewFromString(cell)
	if err != nil || !d.Equal(d.Round(2)) {
		return decimal.Zero, fmt.Errorf("%w: amount %q is not whole cents", errJournalUnbalanced, cell)
	}
	return d, nil
}

// checkJournalBalance checks that each entry's debit cells sum to its credit
// cells, entry by entry in the order they appear.
func checkJournalBalance(lines []JournalLine) error {
	var order []string
	sums := map[string]*[2]decimal.Decimal{}
	for _, l := range lines {
		d, err := journalCents(l.Debit)
		if err != nil {
			return fmt.Errorf("entry %s: %w", l.EntryID, err)
		}
		c, err := journalCents(l.Credit)
		if err != nil {
			return fmt.Errorf("entry %s: %w", l.EntryID, err)
		}
		s := sums[l.EntryID]
		if s == nil {
			s = &[2]decimal.Decimal{}
			sums[l.EntryID] = s
			order = append(order, l.EntryID)
		}
		s[0], s[1] = s[0].Add(d), s[1].Add(c)
	}
	for _, id := range order {
		if s := sums[id]; !s[0].Equal(s[1]) {
			return fmt.Errorf("%w: entry %s is out by %s USD", errJournalUnbalanced, id, s[0].Sub(s[1]).Abs().StringFixed(2))
		}
	}
	return nil
}

func buildJournal(input []Row, jurisdiction JurisdictionFunc) []JournalLine {
	// The ledger lists rows in the order the chain ran them in.
	rows := append([]Row(nil), input...)
	sortExecution(rows)
	var out []JournalLine
	// Each row's lines carry its chain; stamped counts the lines done.
	stamped, rowChain := 0, ""
	stamp := func() {
		for ; stamped < len(out); stamped++ {
			out[stamped].ChainID = rowChain
		}
	}
	swapsByTx := map[string][]Row{}
	for _, r := range rows {
		if r.Category == apiSwap {
			swapsByTx[swapKey(r)] = append(swapsByTx[swapKey(r)], r)
		}
	}
	swapDone := map[string]bool{}
	for i, r := range rows {
		stamp()
		rowChain = r.ChainID
		if r.Excluded || r.amountUnknown() || (r.AssetIdentity != nil && r.AssetDecision == nil) {
			continue
		}
		id := fmt.Sprintf("%s-%d", shortHash(r.TxHash), i)
		date := r.Time.UTC().Format(apiDateLayout)
		memo := r.Category
		if r.RewardTrigger != "" {
			memo += " " + r.RewardTrigger
		}
		if r.ValidatorMoniker != "" {
			memo += " via " + r.ValidatorMoniker
		}
		if p := protocolName(r.Detail); p != "" {
			memo += " (" + p + ")"
		}
		if r.UserTag != "" {
			memo += " tagged " + r.UserTag
		}
		if r.SemanticDecision != nil {
			memo += " [classified " + r.SemanticDecision.Classification + " by the user, parser booked " + r.ClassifiedFrom + "]"
		}
		if r.PriceMissing {
			memo += " [no USD price: quantity only]"
		}
		if r.PriceImplied {
			memo += " [price implied from the other swap leg]"
		}
		if r.PriceUserSupplied {
			memo += " [user-supplied USD price]"
		}
		if priceSource(r) == priceSourceStrideRedemption {
			memo += " [" + strideRedemptionNote + "]"
		}
		if r.PriceMarketRejected {
			memo += " [market price set aside: outside the Stride redemption band]"
		}
		if r.PriceMarketFlagged {
			memo += " [market price outside the Stride redemption band, kept]"
		}
		if r.PriceRedemptionUnproven {
			memo += " [no market price; Stride redemption unproven after the rate freeze]"
		}
		asset := acctDigitalAssets + ": " + r.exportSymbol()
		val := r.ValueUSD
		counterparty := ""
		switch {
		case r.Category == apiReward, r.Category == apiCommission, r.Category == apiFee:
		case r.Direction == "in" && r.From != "":
			counterparty = r.From
		case r.Direction == apiOut && r.To != "":
			counterparty = r.To
		}
		validator, validatorCountry := "", ""
		if r.ValidatorAddress != "" || r.ValidatorMoniker != "" {
			validator = r.ValidatorMoniker
			if validator == "" {
				validator = r.ValidatorAddress
			}
			validatorCountry = jurisdiction(r.ValidatorAddress)
		}
		price := ""
		if !r.PriceMissing && !r.Excluded {
			price = r.PriceUSD.String()
		}
		labelName, labelType := "", ""
		if label := rowCounterpartyLabel(r); label != nil {
			labelName, labelType = label.Name, label.Type
		}
		line := func(account string, debit bool) JournalLine {
			l := JournalLine{
				Date: date, TxHash: r.TxHash, EntryID: id, Account: account, Asset: r.exportSymbol(), Quantity: r.Amount.String(), Category: r.Category, Memo: memo,
				PriceUSD: price, Counterparty: counterparty, CounterpartyLabel: labelName, CounterpartyType: labelType, reportLabels: r.reportLabels, Validator: validator, ValidatorCountry: validatorCountry, Methodology: MethodologyVersion,
			}
			if !r.PriceMissing {
				if debit {
					l.Debit = val.StringFixed(2)
					l.debitExact = val
				} else {
					l.Credit = val.StringFixed(2)
					l.creditExact = val
				}
			}
			return l
		}
		in := r.Direction == "in"
		switch {
		case r.Category == genesisAllocation:
			memo += " [opening lot, not income]"
			if r.AssetDecision != nil {
				memo += " [applied_from=" + r.AssetDecision.AppliedFrom + ", acquired_date=" + r.AssetDecision.AcquiredDate + "]"
			}
			if r.ManualBasisUSD == nil {
				out = append(out, JournalLine{Date: date, EntryID: id, Account: asset, Asset: r.exportSymbol(), Quantity: r.Amount.String(), Category: r.Category, Memo: memo + " [basis unknown]", Methodology: MethodologyVersion})
			} else {
				val = *r.ManualBasisUSD
				price = val.DivRound(r.Amount, 64).String()
				out = append(out, line(asset, true), line("Opening Equity: Genesis Allocation", false))
			}
		case r.UserTag == TagSpam:
			out = append(out, JournalLine{Date: date, TxHash: r.TxHash, EntryID: id, Account: acctSpam, Asset: r.exportSymbol(), Quantity: r.Amount.String(), Category: r.Category, Memo: memo, Counterparty: counterparty, CounterpartyLabel: labelName, CounterpartyType: labelType, reportLabels: r.reportLabels, Methodology: MethodologyVersion})
			continue
		case r.selfTransfer():
			out = append(out, JournalLine{Date: date, TxHash: r.TxHash, EntryID: id, Account: asset, Asset: r.exportSymbol(), Quantity: r.Amount.String(), Category: r.Category, Memo: memo + " (sent to the same wallet, memo entry, no USD movement)"})
		case r.Category == apiFee:
			out = append(out, line(acctFees, true), line(asset, false))
		case r.Category == apiReward:
			out = append(out, line(asset, true), line(acctStakingIncome, false))
		case r.Category == apiCommission:
			out = append(out, line(asset, true), line(acctCommission, false))
		case r.Category == TagIncome:
			out = append(out, line(asset, true), line(acctProtocolIncome+": "+titleTrigger(r.RewardTrigger), false))
		case r.Category == TagExpense:
			paid := asset
			if lotFunded(r) {
				paid = acctInProtocol + ": " + r.exportSymbol()
			}
			out = append(out, line(acctProtocolFees+": "+titleTrigger(r.RewardTrigger), true), line(paid, false))
		case r.Category == apiSwap:
			key := swapKey(r)
			if swapDone[key] {
				continue
			}
			swapDone[key] = true
			legs := swapsByTx[key]
			// debits and credits sum the legs as their cells show them, in
			// cents; exactDiff is the same difference before rounding.
			var debits, credits, exactDiff decimal.Decimal
			for _, leg := range legs {
				lr := leg
				legLine := JournalLine{Date: date, TxHash: lr.TxHash, EntryID: id, Account: acctDigitalAssets + ": " + lr.exportSymbol(), Asset: lr.exportSymbol(), Quantity: lr.Amount.String(), Category: apiSwap, Memo: memo}
				if lotFunded(lr) {
					legLine.Account = acctInProtocol + ": " + lr.exportSymbol()
				}
				if !lr.PriceMissing {
					// StringFixed rounds exactly as Round(2) does.
					if lr.Direction == "in" {
						legLine.Debit = lr.ValueUSD.StringFixed(2)
						legLine.debitExact = lr.ValueUSD
						debits = debits.Add(lr.ValueUSD.Round(2))
						exactDiff = exactDiff.Add(lr.ValueUSD)
					} else {
						legLine.Credit = lr.ValueUSD.StringFixed(2)
						legLine.creditExact = lr.ValueUSD
						credits = credits.Add(lr.ValueUSD.Round(2))
						exactDiff = exactDiff.Sub(lr.ValueUSD)
					}
				}
				out = append(out, legLine)
			}
			// The difference line closes the entry's rounded leg cells, so the
			// entry balances in whole cents. Taking it from the unrounded legs
			// instead left a cent over whenever the legs' rounding did not
			// cancel. Its exact value, which only reporting-currency conversion
			// reads, stays the unrounded difference moved by the cents the
			// rounded legs add, so it is unchanged wherever the two agree.
			if diff := debits.Sub(credits); !diff.IsZero() {
				exact := exactDiff.Add(diff.Sub(exactDiff.Round(2)))
				plug := JournalLine{Date: date, TxHash: r.TxHash, EntryID: id, Account: acctSwapDifference, Category: apiSwap, Memo: memo + " (legs priced independently)"}
				if diff.IsPositive() {
					plug.Credit = diff.StringFixed(2)
					plug.creditExact = exact
				} else {
					plug.Debit = diff.Abs().StringFixed(2)
					plug.debitExact = exact.Abs()
				}
				out = append(out, plug)
			}
		case isNFTTrade(r.Category):
			nft, status := acctNFTAssets+": "+r.Asset, nftCoinStatus(r)
			paid := asset
			switch status {
			case nftCoinEscrow:
				paid = acctInProtocol + ": " + r.exportSymbol()
			case nftCoinOtherAddress:
				paid = acctTransfersIn
			case nftCoinOtherRow, nftCoinEarlier:
				// The transfer that paid debited this account.
				paid = acctTransfersOut
			}
			switch {
			case status == nftCoinUnknown, status == nftCoinSelf && !r.Amount.IsPositive():
				why := " (coins paid or received not established)"
				if status == nftCoinSelf {
					why = " (sold to the same wallet)"
				}
				out = append(out, JournalLine{Date: date, TxHash: r.TxHash, EntryID: id, Account: acctNFTAssets, Asset: r.Asset, Quantity: "1", Category: r.Category, Memo: memo + why + " (memo entry, no USD movement)"})
			case status == nftCoinSelf:
				out = append(out, line(acctProtocolFees+": NFT Sale", true), line(asset, false))
			case nftBought(r):
				out = append(out, line(nft, true), line(paid, false))
				if back := nftReturned(r); status == nftCoinEscrow && back.IsPositive() {
					// The rest of the escrowed bid came back to the wallet.
					for _, l := range []JournalLine{line(asset, true), line(paid, false)} {
						l.Quantity = back.String()
						if v := back.Mul(r.PriceUSD); l.Debit != "" {
							l.Debit, l.debitExact = v.StringFixed(2), v
						} else if l.Credit != "" {
							l.Credit, l.creditExact = v.StringFixed(2), v
						}
						out = append(out, l)
					}
				}
			default:
				out = append(out, line(asset, true), line(nft, false))
			}
		case r.Category == "nft_transfer", r.Category == "nft_burn", r.Category == "share_record", r.Category == apiRedelegate:
			out = append(out, JournalLine{Date: date, TxHash: r.TxHash, EntryID: id, Account: acctNFTAssets, Asset: r.Asset, Quantity: r.Amount.String(), Category: r.Category, Memo: memo + " (memo entry, no USD movement)"})
		case r.Category == apiDelegate, r.Category == "cancel_unbonding":
			out = append(out, line(acctStakedAssets+": "+r.exportSymbol(), true), line(asset, false))
		case r.Category == "undelegate":
			out = append(out, line(acctUnbondingAssets+": "+r.exportSymbol(), true), line(acctStakedAssets+": "+r.exportSymbol(), false))
		case r.Category == "tokenize_shares":
			out = append(out, line(acctLiquidShares+": "+r.exportSymbol(), true), line(acctStakedAssets+": "+r.exportSymbol(), false))
		case r.Category == "redeem_shares":
			out = append(out, line(acctStakedAssets+": "+r.exportSymbol(), true), line(acctLiquidShares+": "+r.exportSymbol(), false))
		case r.Category == "gov_deposit":
			out = append(out, line(acctGovDeposits, true), line(asset, false))
		case r.Category == "gov_deposit_refund":
			out = append(out, line(asset, true), line(acctGovDeposits, false))
		case r.Category == "gov_deposit_burn":
			out = append(out, line(acctGovDepositBurns, true), line(acctGovDeposits, false))
		case r.Category == apiSlashLoss:
			from := acctStakedAssets
			if detailValue(r.Detail, "component") == slashComponentUnbonding {
				from = acctUnbondingAssets
			}
			out = append(out, line(acctSlashLosses, true), line(from+": "+r.exportSymbol(), false))
		case r.Category == "unbonding_complete":
			out = append(out, line(asset, true), line(acctUnbondingAssets+": "+r.exportSymbol(), false))
		case r.Category == TagProtocolDeposit || r.UserTag == TagProtocolDeposit:
			if in {
				out = append(out, line(asset, true), line(acctInProtocol+": "+r.exportSymbol(), false))
			} else {
				out = append(out, line(acctInProtocol+": "+r.exportSymbol(), true), line(asset, false))
			}
		case r.Category == "protocol_withdrawal":
			out = append(out, line(asset, true), line(acctInProtocol+": "+r.exportSymbol(), false))
		default: // transfer, ibc_in, ibc_out and tagged variants
			contra := acctTransfersOut
			if in {
				contra = acctTransfersIn
			}
			tag := r.UserTag
			if r.isRewardMove() {
				// The reward moves at its own value; it is not a disposal.
				tag = TagInternalTransfer
			}
			switch tag {
			case TagInternalTransfer:
				contra = acctInternal
			case TagIncome, TagAirdrop:
				contra = acctOtherIncome + ": " + titleTrigger(tag)
			case TagPayment:
				if in {
					contra = acctOtherIncome + ": Payments Received"
				} else {
					contra = acctOtherExpense + ": Payments"
				}
			case TagExpense:
				contra = acctOtherExpense
			case TagGift:
				contra = acctGifts
			case TagLost:
				contra = acctLosses
			}
			if in {
				out = append(out, line(asset, true), line(contra, false))
			} else {
				out = append(out, line(contra, true), line(asset, false))
			}
		}
	}
	stamp()
	return out
}

func titleTrigger(t string) string {
	if t == "" {
		return "Unspecified"
	}
	words := strings.Split(t, "_")
	for i, w := range words {
		if w != "" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

func shortHash(h string) string {
	if len(h) > 10 {
		return h[:10]
	}
	return h
}

// WriteJournalCSV writes journal lines with a trial-balance footer. It
// writes nothing and returns an error if any entry does not balance.
func WriteJournalCSV(out io.Writer, lines []JournalLine) error {
	return writeJournalCSV(out, lines, false, false)
}

// journalTrialBalance is the footer memo: it says the debits equal the
// credits only when the summed cents do.
func journalTrialBalance(balanced bool) string {
	if balanced {
		return "trial balance: debits equal credits"
	}
	return "trial balance: debits do not equal credits"
}

func writeJournalCSV(out io.Writer, lines []JournalLine, withLabels, withAccounts bool) error {
	if err := checkJournalBalance(lines); err != nil {
		return err
	}
	w := csv.NewWriter(out)
	// The chain column is added only while an earlier Hub chain is in
	// reports, when every line names its chain.
	withChain := false
	for _, l := range lines {
		withChain = withChain || l.ChainID != ""
		withLabels = withLabels || l.reportLabels || l.CounterpartyLabel != ""
		withAccounts = withAccounts || l.reportAccounts || l.AccountCode != ""
	}
	rowIndex := -1
	write := func(rec []string, chainID string) {
		if withChain {
			rec = append(rec, chainID)
		}
		if rowIndex == -1 {
			if withLabels {
				rec = append(rec, "counterparty_label", "counterparty_type")
			}
			if withAccounts {
				rec = append(rec, "account_code", "account_name")
			}
		} else {
			var l JournalLine
			if rowIndex < len(lines) {
				l = lines[rowIndex]
			}
			if withLabels {
				rec = append(rec, spreadsheetLabel(l.CounterpartyLabel), l.CounterpartyType)
			}
			if withAccounts {
				rec = append(rec, spreadsheetLabel(l.AccountCode), spreadsheetLabel(l.AccountName))
			}
		}
		rowIndex++
		_ = w.Write(rec)
	}
	write([]string{apiDateUTC, apiTxHash, "entry_id", "account", "debit_usd", "credit_usd", apiAsset, "quantity", "price_usd", apiCategory, apiMemo, "counterparty", apiValidator, "validator_country", apiMethodologyVersion}, "chain_id")
	var debits, credits decimal.Decimal
	for _, l := range lines {
		write([]string{l.Date, l.TxHash, l.EntryID, l.Account, l.Debit, l.Credit, spreadsheetLabel(l.Asset), l.Quantity, l.PriceUSD, l.Category, l.Memo, l.Counterparty, l.Validator, l.ValidatorCountry, l.Methodology}, l.ChainID)
		// checkJournalBalance has read every cell as whole cents.
		d, _ := journalCents(l.Debit)
		c, _ := journalCents(l.Credit)
		debits, credits = debits.Add(d), credits.Add(c)
	}
	write([]string{"", "", apiTotalLabel, "", debits.StringFixed(2), credits.StringFixed(2), "", "", "", "", journalTrialBalance(debits.Equal(credits)), "", "", "", MethodologyVersion}, "")
	w.Flush()
	return w.Error()
}

// GET /journal?address=&chain=&start=&end=&format=csv|json
func (s *Server) handleJournal(w http.ResponseWriter, r *http.Request) {
	fx, ok := s.reportingFX(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	addr := strings.TrimSpace(q.Get(apiAddress))
	if addr == "" {
		http.Error(w, apiAddressRequired, http.StatusBadRequest)
		return
	}
	mapping, err := accountMappingFromQuery(q)
	if err != nil {
		writeTaxError(w, err)
		return
	}
	labels, err := counterpartyLabelsFromQuery(q)
	if err != nil {
		writeTaxError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	chain := chainParam(q.Get(apiChain))
	rows, joint, err := s.walletRowsForRequest(r, chain, addr, dateParam(q.Get(apiStart), time.Time{}), dateParam(q.Get(apiEnd), nowUTC().AddDate(0, 0, 1)))
	if err != nil {
		writeTaxError(w, err)
		return
	}
	if joint {
		rows = rowsOfWallet(rows, addr)
	}
	built, err := BuildJournal(rows, s.jurisdictionFunc(chain))
	if err != nil {
		writeTaxError(w, err)
		return
	}
	lines := applyJournalMappings(built, mapping, len(labels) > 0)
	if fx.enabled() {
		var buf bytes.Buffer
		if err := writeJournalCSV(&buf, lines, len(labels) > 0, len(mapping) > 0); err != nil {
			writeTaxError(w, err)
			return
		}
		records, err := fxReadCSV(buf.String())
		if err != nil {
			writeFXError(w, err)
			return
		}
		specs := make([]fxCSVRow, len(lines)+1)
		indices := []int{}
		for i, l := range lines {
			specs[i] = fxCSVRow{day: l.Date, exact: map[string]decimal.Decimal{"debit_usd": l.debitExact, "credit_usd": l.creditExact}}
			indices = append(indices, i)
		}
		specs[len(lines)].sum = indices
		records, err = fx.csv(records, specs)
		if err != nil {
			writeFXError(w, err)
			return
		}
		if err := fx.allocateJournal(records, lines); err != nil {
			writeFXError(w, err)
			return
		}
		records, err = balanceFXJournal(records, fx.suffix())
		if err != nil {
			writeTaxError(w, err)
			return
		}
		if q.Get(apiFormat) == "json" {
			w.Header().Set(apiContentType, apiJSONContentType)
			body := map[string]any{apiAddress: addr, apiChain: publicChain(chain), apiMethodologyVersion: MethodologyVersion}
			out := make([]map[string]any, 0, len(records)-2)
			for _, rec := range records[1 : len(records)-1] {
				m := map[string]any{}
				for j, k := range records[0] {
					m[k] = rec[j]
				}
				if v, ok := m["fx_fallback"].(string); ok {
					m["fx_fallback"] = v == "true"
				}
				out = append(out, m)
			}
			body["lines"] = out
			footer := map[string]any{}
			last := records[len(records)-1]
			for j, k := range records[0] {
				if strings.HasPrefix(k, "debit_") || strings.HasPrefix(k, "credit_") {
					footer[k] = last[j]
				}
			}
			body["trial_balance"] = footer
			fx.metadata(body)
			writeJSON(w, body)
			return
		}
		w.Header().Set(apiContentType, apiCSVContentType)
		w.Header().Set(apiContentDisposition, "attachment; filename=gl-journal.csv")
		_ = writeCSVRecords(w, records)
		return
	}
	if q.Get(apiFormat) == "json" {
		w.Header().Set(apiContentType, apiJSONContentType)
		writeJSON(w, map[string]any{apiAddress: addr, apiChain: publicChain(chain), apiMethodologyVersion: MethodologyVersion, "lines": lines})
		return
	}
	var buf bytes.Buffer
	if err := writeJournalCSV(&buf, lines, len(labels) > 0, len(mapping) > 0); err != nil {
		writeTaxError(w, err)
		return
	}
	w.Header().Set(apiContentType, apiCSVContentType)
	w.Header().Set(apiContentDisposition, "attachment; filename=gl-journal.csv")
	_, _ = w.Write(buf.Bytes())
}

// lotFunded reports a swap leg or fee paid from coins the wallet had already
// moved into a protocol (a streamswap subscription, a resting limit order),
// so the journal takes it from the protocol account the deposit debited.
func lotFunded(r Row) bool {
	return r.Direction == apiOut && detailValue(r.Detail, "lot_basis") != ""
}
