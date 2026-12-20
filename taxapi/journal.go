package taxapi

import (
	"bytes"
	"encoding/csv"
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
	acctSwapDifference  = "Swap Valuation Difference"
	acctSpam            = "Spam Receipts (memo only)"
)

// BuildJournal turns priced rows into balanced journal entries.
func BuildJournal(input []Row, jurisdiction JurisdictionFunc) []JournalLine {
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
		if r.Excluded || r.FeeOutcomeUnknown || (r.AssetIdentity != nil && r.AssetDecision == nil) {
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
			var debits, credits decimal.Decimal
			for _, leg := range legs {
				lr := leg
				legLine := JournalLine{Date: date, TxHash: lr.TxHash, EntryID: id, Account: acctDigitalAssets + ": " + lr.exportSymbol(), Asset: lr.exportSymbol(), Quantity: lr.Amount.String(), Category: apiSwap, Memo: memo}
				if lotFunded(lr) {
					legLine.Account = acctInProtocol + ": " + lr.exportSymbol()
				}
				if !lr.PriceMissing {
					if lr.Direction == "in" {
						legLine.Debit = lr.ValueUSD.StringFixed(2)
						legLine.debitExact = lr.ValueUSD
						debits = debits.Add(lr.ValueUSD)
					} else {
						legLine.Credit = lr.ValueUSD.StringFixed(2)
						legLine.creditExact = lr.ValueUSD
						credits = credits.Add(lr.ValueUSD)
					}
				}
				out = append(out, legLine)
			}
			if diff := debits.Sub(credits); !diff.IsZero() {
				plug := JournalLine{Date: date, TxHash: r.TxHash, EntryID: id, Account: acctSwapDifference, Category: apiSwap, Memo: memo + " (legs priced independently)"}
				if diff.IsPositive() {
					plug.Credit = diff.StringFixed(2)
					plug.creditExact = diff
				} else {
					plug.Debit = diff.Abs().StringFixed(2)
					plug.debitExact = diff.Abs()
				}
				out = append(out, plug)
			}
		case r.Category == apiNFTSale:
			nft := acctNFTAssets + ": " + r.Asset
			if in {
				out = append(out, line(nft, true), line(asset, false))
			} else {
				out = append(out, line(asset, true), line(nft, false))
			}
		case r.Category == apiNFTMint:
			out = append(out, line(acctNFTAssets+": "+r.Asset, true), line(asset, false))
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

// WriteJournalCSV writes journal lines with a trial-balance footer.
func WriteJournalCSV(out io.Writer, lines []JournalLine) error {
	return writeJournalCSV(out, lines, false, false)
}

func writeJournalCSV(out io.Writer, lines []JournalLine, withLabels, withAccounts bool) error {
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
		if d, err := decimal.NewFromString(l.Debit); err == nil {
			debits = debits.Add(d)
		}
		if c, err := decimal.NewFromString(l.Credit); err == nil {
			credits = credits.Add(c)
		}
	}
	write([]string{"", "", apiTotalLabel, "", debits.StringFixed(2), credits.StringFixed(2), "", "", "", "", "trial balance: debits equal credits", "", "", "", MethodologyVersion}, "")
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
	lines := applyJournalMappings(BuildJournal(rows, s.jurisdictionFunc(chain)), mapping, len(labels) > 0)
	if fx.enabled() {
		var buf bytes.Buffer
		if err := writeJournalCSV(&buf, lines, len(labels) > 0, len(mapping) > 0); err != nil {
			writeFXError(w, err)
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
		records = balanceFXJournal(records, fx.suffix())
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
	w.Header().Set(apiContentType, apiCSVContentType)
	w.Header().Set(apiContentDisposition, "attachment; filename=gl-journal.csv")
	_ = writeJournalCSV(w, lines, len(labels) > 0, len(mapping) > 0)
}

// lotFunded reports a swap leg or fee paid from coins the wallet had already
// moved into a protocol (a streamswap subscription, a resting limit order),
// so the journal takes it from the protocol account the deposit debited.
func lotFunded(r Row) bool {
	return r.Direction == apiOut && detailValue(r.Detail, "lot_basis") != ""
}
