package taxapi

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// Row is a normalized, priced taxable event from the queried address's point of
// view (Direction = in|out). Platform exporters map this to their columns.
type Row struct {
	ValidatorIncomeKind string             `json:"validator_income_kind,omitempty"`
	FromLabel           *CounterpartyLabel `json:"from_label,omitempty"`
	ToLabel             *CounterpartyLabel `json:"to_label,omitempty"`
	reportLabels        bool

	Time      time.Time
	Category  string // transfer | reward | commission | ibc_in | ibc_out | fee
	Direction string // in | out
	Symbol    string
	Denom     string
	Amount    decimal.Decimal // display units (for nft_sale: the sale price in Denom)
	PriceUSD  decimal.Decimal // per unit at the event date (0 if unknown)
	ValueUSD  decimal.Decimal // Amount * PriceUSD
	From      string
	To        string
	TxHash    string
	Asset     string // non-fungible asset id "<collection>/<token_id>" for nft_sale
	IsIBC     bool   // true when Denom is an IBC trace path (Symbol is the resolved base)
	// Validator attribution is populated for staking rewards and auto-withdrawals.
	// It is carried in descriptions for import formats that support a note field.
	ValidatorAddress   string
	ValidatorMoniker   string
	RewardTrigger      string
	AssetIdentity      *AssetIdentity
	AssetDecision      *AssetDecision
	Excluded           bool
	ManualBasisUSD     *decimal.Decimal
	ManualAcquiredDate *time.Time
	// DecimalsAssumed is true when neither the oracle nor the chain's bank module
	// could resolve this denom, so decimals fell back to a bare guess (6). Amount,
	// PriceUSD and ValueUSD for this row may be wrong and should not be trusted
	// silently (see INF-200/201).
	DecimalsAssumed bool
	// PriceMissing is true when the oracle had no USD price for this denom/date.
	// PriceUSD and ValueUSD are then 0, but that 0 is NOT a confirmed value, it
	// means "unknown" (INF-201); consumers must not sum it as a real zero without
	// surfacing the gap.
	PriceMissing bool
	// PriceImplied is true when PriceUSD was derived from the other leg of the
	// same swap (same transaction) because the oracle had no price for this
	// asset: the user gave up X USD of ATOM, so the shares received are worth X.
	PriceImplied bool
	// PriceOracleSource is the source the oracle stored for the row's
	// reference price (such as osmosis-dex-daily-open); empty for the $1 peg
	// and for every row not priced by the oracle. priceSource names it only
	// for the sources in namedPriceSources.
	PriceOracleSource string `json:",omitempty"`
	// PriceMarketRejected marks a Stride token row whose market price the
	// Stride check set aside as implausible against the token's redemption
	// value (striderate.go): the row then carries the redemption value, or no
	// price when that day's redemption rate is not evidenced.
	PriceMarketRejected bool `json:",omitempty"`
	// PriceMarketFlagged marks a Stride token row that keeps a market price
	// outside the Stride redemption band because it is not a feed error.
	PriceMarketFlagged bool `json:",omitempty"`
	// PriceRedemptionUnproven marks an unpriced Stride token row on a day
	// after the rate freeze, before the zone's redemption is proven, that has
	// no market price.
	PriceRedemptionUnproven bool `json:",omitempty"`
	// FeeOutcomeUnknown marks a fee row of a failed transaction whose charge
	// the index has not recorded: the chain charged either DeclaredFee or
	// nothing. Amount and ValueUSD are 0 and the row is left out of totals,
	// tax-software imports, Form 8949, positions and the journal; the
	// generic CSV, the preview and readiness show it (OPS-810).
	FeeOutcomeUnknown bool
	DeclaredFee       string
	// SlashIncomplete marks a slash_loss row whose amount the slash scan
	// could not settle (SlashReason says why). Like FeeOutcomeUnknown it is
	// counted as 0 and left out of totals, imports, Form 8949, positions and
	// the journal, and shown in the preview, the generic CSV and readiness.
	SlashIncomplete bool   `json:",omitempty"`
	SlashReason     string `json:",omitempty"`
	// PriceUserSupplied is true when PriceUSD is the user's own entry from a
	// price: decision (assetreview.go), not an oracle or pegged price.
	// UserPriceKey is the decision key that supplied it.
	PriceUserSupplied bool
	UserPriceKey      string
	// SemanticRecordID is the decision key that classifies a row waiting on
	// classification review, SemanticDecision the classification applied
	// and ClassifiedFrom the parser's category before it
	// (semantic_decision.go). All three are empty on every other row.
	SemanticRecordID string         `json:",omitempty"`
	SemanticDecision *AssetDecision `json:",omitempty"`
	ClassifiedFrom   string         `json:",omitempty"`
	// Detail is the parser's protocol context JSON (contract, protocol name,
	// proposal id, Skip destination, ...). Empty for plain rows.
	Detail string
	// UserTag is the user's own classification of this transaction (see
	// tags.go). It never changes the on-chain record; it changes the label an
	// exporter emits and whether Form 8949 sees a disposal.
	UserTag string
	// ChainID is the Cosmos Hub chain the row happened on. It is set on every
	// row only while an earlier Hub chain (cosmoshub-1 to 3) is in reports;
	// otherwise it is empty and every row is cosmoshub-4.
	ChainID string
	// MessageID is the stored message the row came from (0 for fees and
	// block events). A withdraw-address move takes the lots its reward in
	// that message booked.
	MessageID uint `json:"-"`
	// SubIndex is the row's index within its message and MessageIndex the
	// message's index within the transaction. With TxHash they key a row
	// tag. MessageIndex is loaded with the report's tags
	// (loadMessageIndexes) and for the replay order (loadExecPositions);
	// hasMessageIndex says it was.
	SubIndex        int `json:"-"`
	MessageIndex    int `json:"-"`
	hasMessageIndex bool
	// txSeq is the transaction's place in its block (loadExecPositions);
	// hasTxSeq says it was loaded.
	txSeq    uint64
	hasTxSeq bool
	// tie orders the lot the row acquires among lots of one date (lotOrder,
	// joint_order.go). A lot keeps the tie of the row that acquired it.
	tie lotTie
	// rewardSpan is, on an outgoing withdraw-address move that names a
	// reward row, the rewards of its withdrawal it takes (rewardSpans),
	// stamped by lotOrder.
	rewardSpan rewardSpan
	// OrderUnconfirmed marks a row whose place in the replay the stored
	// facts do not give (execution_order.go): it is replayed in the order it
	// was read, receipts first, and is shown for review.
	OrderUnconfirmed bool `json:",omitempty"`
	// OwnTransfer marks one leg of a transfer between two wallets of the same
	// report (own_transfers=auto, owntransfers.go). The row is tagged
	// internal_transfer and its lots move to the receiving wallet at their
	// own basis and acquisition date.
	OwnTransfer bool `json:",omitempty"`
	// OwnTransferUnpaired marks one leg of a transfer, or one row of a
	// withdraw-address move, between two wallets of the same report that was
	// not paired, with the reason: order_unconfirmed when a leg names no
	// message or the carry does not come out the same under every order the
	// chain allows (the transaction order is not stored yet, a row of the
	// block is order unconfirmed, a wallet's transaction there has two or
	// more rows besides its fee that name no message, or replaying the
	// orders the stored facts allow gives the lots it touches more than one
	// result, or more orders than the check replays),
	// reward_move_in_block when an own transfer of its block was left
	// unpaired because a wallet of the report moves a reward of the same
	// asset class to a withdraw address there, and move_not_carried for a
	// move between two wallets of the report that the lot engines pass by,
	// whose other side was not read, or whose reward the sending wallet
	// holds no lot for. The row stays as it is with own transfers off.
	OwnTransferUnpaired string `json:",omitempty"`
	// wallet is the report wallet whose history the row was read for, and
	// ownPair numbers the own transfer whose two legs share it. movePair
	// numbers the reward move between two wallets of the rows whose two
	// rows share it (pairRewardMoves). ownTag is the person's tag a paired
	// leg had before MarkOwnTransfers set internal_transfer.
	wallet   string
	ownPair  int
	movePair int
	ownTag   string
	// ownSeen marks a wallet's own row of a transfer or reward move between
	// two wallets of the set (ownBetween), whatever else it holds and
	// whether or not it ends up paired: the carry rule joins the two
	// wallets' lot nodes by it (carryComponents).
	ownSeen bool
	// oracleID is the row's place in the rows the carry rule's check
	// against own transfers off (offMismatchWallets) was given, set only on
	// its own copies.
	oracleID int
}

// isRewardMove reports whether the row moves a reward the chain paid to the
// delegator's withdraw address (INF-213). The move is not a disposal: the
// delegator's reward lot leaves at its own basis and arrives with that basis
// and acquisition time, whoever holds the withdraw address. The income stays
// on the delegator's reward row.
func (r Row) isRewardMove() bool {
	return r.RewardTrigger == tax.TriggerWithdrawAddress && r.Category == apiTransfer
}

// moveRewardSub is, on a withdraw-address move, the SubIndex of the last
// reward row of the withdrawal it moves, as the parser stored it
// (tax.MoveRewardSub).
func (r Row) moveRewardSub() (int, bool) {
	if !r.isRewardMove() || !strings.Contains(r.Detail, `"reward_sub"`) {
		return 0, false
	}
	return tax.MoveRewardSub(tax.TaxableEvent{RewardTrigger: r.RewardTrigger, Category: string(tax.CategoryTransfer), Detail: r.Detail})
}

// takeRewardLots removes a withdraw-address move from the lots its reward
// booked: the lots of the same message and denom, never by time. In the
// joint calculation of a wallet set (joint) it takes only the lots booked
// for the move's own wallet: a reward lot an own transfer carried in from
// another wallet of the message is not the one the move takes. A move
// carried to another wallet of the set (movePair) whose rows identify the
// rewards of its withdrawal (rewardSpan) takes only their lots, not an
// earlier reward lot of the wallet that left and came back. Any other move
// takes the lots exactly as a single-wallet report does. It reports the
// lots taken, which the receiving side would hold.
func takeRewardLots(q []lot, r Row, joint bool) (kept, taken []lot) {
	remaining := r.Amount
	for _, i := range rewardLotsOf(q, r, joint) {
		if !remaining.IsPositive() {
			break
		}
		take := decimal.Min(remaining, q[i].qty)
		t := q[i]
		t.qty = take
		taken = append(taken, t)
		q[i].qty = q[i].qty.Sub(take)
		remaining = remaining.Sub(take)
	}
	kept = q[:0]
	for _, l := range q {
		if l.qty.IsPositive() {
			kept = append(kept, l)
		}
	}
	return kept, taken
}

// rewardLotsOf is the places in q of the lots a withdraw-address move may
// take (takeRewardLots), in the order it takes them.
func rewardLotsOf(q []lot, r Row, joint bool) []int {
	if r.MessageID == 0 {
		return nil
	}
	wallet := rowWalletKey(r)
	span := r.rewardSpan
	var out []int
	for i := range q {
		if q[i].msgID != r.MessageID || q[i].denom != r.Denom || (joint && q[i].rewardWallet != wallet) {
			continue
		}
		if r.movePair != 0 && span.known && (q[i].rewardSub < span.from || q[i].rewardSub > span.to) {
			continue
		}
		out = append(out, i)
	}
	return out
}

// rowWalletKey is the wallet a row was read for, as lot keys compare it.
func rowWalletKey(r Row) string { return strings.ToLower(strings.TrimSpace(r.wallet)) }

// markFeeOutcomeUnknown counts the fee row as nothing and keeps its declared
// amount beside the flag.
func (r *Row) markFeeOutcomeUnknown() {
	r.FeeOutcomeUnknown = true
	r.DeclaredFee = r.Amount.String()
	r.Amount = decimal.Zero
	r.ValueUSD = decimal.Zero
}

// amountUnknown reports whether the row's amount is unknown and counted as 0:
// a fee whose outcome is unknown or a slash loss the scan could not settle.
func (r Row) amountUnknown() bool { return r.FeeOutcomeUnknown || r.SlashIncomplete }

// markSlashIncomplete counts a slash loss the scan could not settle as
// nothing, with the reason.
func (r *Row) markSlashIncomplete(reason string) {
	r.SlashIncomplete = true
	r.SlashReason = reason
	r.Amount = decimal.Zero
	r.ValueUSD = decimal.Zero
}

// isTaxable mirrors tax.Category.Taxable; fees count as taxable spends.
// Record-only rows stay in the preview, Generic CSV and journal and are kept
// out of tax-software imports and Form 8949.
func (r Row) isTaxable() bool {
	return r.Category == apiFee || (tax.Category(r.Category).Taxable() && !r.selfTransfer())
}

// selfTransfer reports a plain transfer whose sender is its receiver. The
// wallet holds what it held before, so the row is a record: it opens no lot
// and is no disposal, whatever tag it carries.
func (r Row) selfTransfer() bool {
	return r.Category == apiTransfer && r.From != "" && r.From == r.To && !r.isRewardMove()
}

// taxImportable reports whether a row belongs in a tax-software import.
// Record-only rows and rows the user tagged spam or protocol_deposit do not.
func (r Row) taxImportable() bool {
	if !r.isTaxable() || r.amountUnknown() {
		return false
	}
	switch r.UserTag {
	case TagSpam, TagProtocolDeposit:
		return false
	}
	return true
}

// description is the human/tax note; NFT rows name the asset, IBC rows carry the
// raw trace path so the UI can show an "IBC" badge with full detail on hover.
// Rows with an unresolved denom get an explicit warning suffix rather than
// silently reporting a possibly-wrong amount.
func (r Row) description() string {
	d := r.Category
	if r.Category == TagIncome && r.RewardTrigger == TagAirdrop {
		// The indexer books an airdrop as income; the label lets a user
		// find it without a new category.
		d = "Airdrop (income)"
	} else if (r.Category == apiNFTSale || r.Category == apiNFTMint || r.Category == apiNFTTransfer) && r.Asset != "" {
		d = r.Category + " " + r.Asset
	} else if r.IsIBC {
		d = "ibc " + r.Denom
	}
	if r.ValidatorAddress != "" {
		d += apiStakingMetadata + stakingMetadataJSON(r)
	}
	if r.RewardTrigger != "" && r.Category != apiReward && r.Category != apiCommission {
		d += " | source=" + r.RewardTrigger
	}
	if r.Detail != "" {
		d += " | detail=" + r.Detail
	}
	if r.UserTag != "" {
		d += " | user_tag=" + r.UserTag
	}
	if r.FromLabel != nil {
		label, _ := json.Marshal(r.FromLabel)
		d += " | from_label=" + string(label)
	}
	if r.ToLabel != nil {
		label, _ := json.Marshal(r.ToLabel)
		d += " | to_label=" + string(label)
	}
	if r.SemanticDecision != nil {
		d += " | user_classification=" + r.SemanticDecision.Classification + " parser_category=" + r.ClassifiedFrom
	}
	if r.PriceImplied {
		d += " (price implied from the other swap leg)"
	}
	if r.PriceUserSupplied {
		d += userPriceNote
	}
	if r.AssetIdentity != nil {
		metadata, _ := json.Marshal(r.reviewIdentity())
		d += " | asset_identity=" + string(metadata)
	}
	if r.DecimalsAssumed {
		d += " (decimals unknown, amount may be wrong)"
	}
	if r.FeeOutcomeUnknown {
		d += " (fee outcome unknown, declared " + r.DeclaredFee + " " + r.exportSymbol() + ", counted as 0)"
	}
	if priceSource(r) == priceSourceStrideRedemption {
		d += " (" + strideRedemptionNote + ")"
	}
	if r.PriceMarketFlagged {
		d += strideFlaggedNote
	}
	if r.PriceMarketRejected {
		d += strideRejectedNote
	}
	if r.PriceRedemptionUnproven {
		d += strideUnprovenNote
	}
	if r.SlashIncomplete {
		d += " (slash loss not settled: " + r.SlashReason + "; counted as 0)"
	}
	if r.PriceMissing {
		d += " (price missing)"
	}
	return d
}

// strideRejectedNote marks a Stride token row whose market price was set aside.
const strideRejectedNote = " (market price set aside: outside the Stride redemption band)"

// strideFlaggedNote marks a Stride token row that keeps its market price
// outside the band.
const strideFlaggedNote = " (market price outside the Stride redemption band, kept)"

// strideUnprovenNote says why a Stride token row with no market price after
// the rate freeze is unpriced.
const strideUnprovenNote = " (no market price; Stride redemption unproven after the 2026-10-12 rate freeze)"

// userPriceNote marks a row valued at a price the user entered.
const userPriceNote = " (user-supplied price, not an oracle price)"

// priceSourceOsmosisDEX is the oracle's source for a daily price read from
// Osmosis DEX trades: a day is stored only when it had at least 2,000 USD of
// volume.
const priceSourceOsmosisDEX = "osmosis-dex-daily-open"

// priceSourceReference is a market reference price: the oracle or the
// documented USDC peg.
const priceSourceReference = "reference"

// namedPriceSources are the oracle sources a row's price_source names instead
// of reference, because their rule differs from the market reference prices.
var namedPriceSources = map[string]bool{priceSourceOsmosisDEX: true, priceSourceStrideRedemption: true}

// priceSource names where a row's USD price came from: reference (the oracle
// or the documented USDC peg), an oracle source in namedPriceSources (such as
// osmosis-dex-daily-open or stride-redemption-rate), implied (the other leg of the swap), user (a price
// the user entered), asset_review (an identity decision's own value or
// exclusion, or a row the user classified exclude), or missing.
func priceSource(r Row) string {
	if r.Category == genesisAllocation {
		return "opening_lot"
	}
	switch {
	case r.AssetDecision != nil, r.SemanticDecision != nil && r.SemanticDecision.Classification == ClassExclude:
		return "asset_review"
	case r.PriceUserSupplied:
		return "user"
	case r.PriceMissing:
		return "missing"
	case r.PriceImplied:
		return "implied"
	case namedPriceSources[r.PriceOracleSource]:
		return r.PriceOracleSource
	default:
		return priceSourceReference
	}
}

// label maps our category to a human/tax label.
func (r Row) label() string {
	if r.isRewardMove() {
		// Koinly's own transfer: no label, no disposal.
		return ""
	}
	if l, ok := koinlyTagLabel(r); ok {
		return l
	}
	switch r.Category {
	case apiReward, apiCommission:
		return apiStaking
	case apiFee:
		return apiFee
	case apiNFTSale, apiNFTMint:
		return "nft"
	case apiSwap:
		return apiSwap
	case TagIncome:
		return TagIncome
	case TagExpense:
		return apiCost
	case apiSlashLoss:
		return TagLost
	default:
		if r.Direction == "in" {
			return "receive"
		}
		return apiSend
	}
}

// WriteCSV writes rows in the requested platform format.
func WriteCSV(out io.Writer, format string, rows []Row) error {
	if readiness := readinessForRows(rows); readiness.PendingSemanticReviews > 0 {
		return reportReadinessRequired{readiness}
	}
	if pending := PendingAssetReviews(rows); pending > 0 {
		return assetReviewRequired{pending}
	}
	return writeCSV(out, format, exportRows(format, rows))
}

// exportRows is the rows a download in format holds.
func exportRows(format string, rows []Row) []Row {
	kept := make([]Row, 0, len(rows))
	for _, row := range rows {
		// Generic is an audit-capable CSV with explicit treatment and manual
		// value/basis fields. Preserve excluded receipts and record-only rows
		// there. Other import formats can auto-value unsupported assets or read
		// a record as a disposal, so they receive only importable rows.
		if format == apiGeneric {
			kept = append(kept, row)
			continue
		}
		if row.Excluded || !row.taxImportable() {
			continue
		}
		// An import records coins, so an NFT trade goes in as the coins
		// paid or received for it.
		if row, ok := nftImportRow(row); ok {
			kept = append(kept, row)
		}
	}
	return kept
}

// Internal preview transport retains pending and user-excluded receipts. It is
// not a tax-software download; the tax export entrypoint always gates reviews.
func WritePreviewCSV(out io.Writer, format string, rows []Row) error {
	return writePreviewCSV(out, format, rows, hasOwnTransfer(rows), hasOrderUnconfirmed(rows), hasOwnTransferUnpaired(rows))
}

// writePreviewCSV is WritePreviewCSV with the Own Transfer, Order
// Unconfirmed and Own Transfer Unpaired columns set by the caller, so every
// wallet of a report carries the same header.
func writePreviewCSV(out io.Writer, format string, rows []Row, withOwn, withOrder, withUnpaired bool) error {
	if format != apiCryptotaxcalculator && format != apiSumm {
		return fmt.Errorf("preview format must be cryptotaxcalculator or summ")
	}
	var buf bytes.Buffer
	if err := writeCSV(&buf, format, rows); err != nil {
		return err
	}
	records, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		return err
	}
	// The chain column is added only while an earlier Hub chain is in
	// reports, when every row names its chain.
	withChain := false
	for _, row := range rows {
		withChain = withChain || row.ChainID != ""
	}
	records[0] = append(records[0], "Asset Identity Metadata", "Staking Metadata", "Category", apiTaxable, apiPreviewDetail, "Price Implied", "User Tag", "Source", "Fee Outcome Unknown", "Declared Fee", "Denom", "Row Key", "Price Source", "User Price Key")
	if withChain {
		records[0] = append(records[0], "Chain ID")
	}
	// The own transfer column is added only when a row is one, so a report
	// without own transfers keeps its columns. "auto" marks a leg the report
	// paired itself, so the site can tell it from a tag the person set.
	if withOwn {
		records[0] = append(records[0], "Own Transfer")
	}
	// Likewise the order column, only when a row's replay order is
	// unconfirmed (OrderUnconfirmed).
	if withOrder {
		records[0] = append(records[0], "Order Unconfirmed")
	}
	// Likewise the unpaired column, only when an own transfer was left
	// unpaired; it holds the reason (OwnTransferUnpaired).
	if withUnpaired {
		records[0] = append(records[0], "Own Transfer Unpaired")
	}
	withLabels := hasReportLabels(rows)
	if withLabels {
		records[0] = append(records[0], "From Label", "From Type", "To Label", "To Type")
	}
	for i, row := range rows {
		records[i+1] = append(records[i+1], assetIdentityJSON(row.reviewIdentity()), stakingMetadataJSON(row), row.Category, previewTaxableText(row), row.Detail, boolStr(row.PriceImplied), row.UserTag, row.RewardTrigger, boolStr(row.FeeOutcomeUnknown), row.DeclaredFee, row.Denom, row.rowKey(), priceSource(row), row.UserPriceKey)
		if withChain {
			records[i+1] = append(records[i+1], row.ChainID)
		}
		if withOwn {
			records[i+1] = append(records[i+1], ownTransferText(row))
		}
		if withOrder {
			records[i+1] = append(records[i+1], boolStr(row.OrderUnconfirmed))
		}
		if withUnpaired {
			records[i+1] = append(records[i+1], row.OwnTransferUnpaired)
		}
		if withLabels {
			records[i+1] = append(records[i+1], labelCells(row.FromLabel, row.ToLabel)...)
		}
	}
	return csv.NewWriter(out).WriteAll(records)
}

func writeCSV(out io.Writer, format string, rows []Row) error {
	w := csv.NewWriter(out)
	withLabels := hasReportLabels(rows)
	writeGeneric := func(rec []string, from, to *CounterpartyLabel, header bool) {
		if withLabels {
			if header {
				rec = append(rec, "from_label", "from_type", "to_label", "to_type")
			} else {
				rec = append(rec, labelCells(from, to)...)
			}
		}
		_ = w.Write(rec)
	}

	switch format {
	case apiKoinly:
		_ = w.Write([]string{apiHeaderDate, "Sent Amount", apiSentCurrency, "Received Amount", apiReceivedCurrency, apiFeeAmountHeader, apiFeeCurrencyHeader, "Net Worth Amount", "Net Worth Currency", "Label", apiDescription, apiHeaderTxHash})
		for _, r := range rows {
			sentAmt, sentCur, recvAmt, recvCur := splitDir(r)
			_ = w.Write([]string{
				r.Time.UTC().Format("2006-01-02 15:04:05 UTC"),
				sentAmt, sentCur, recvAmt, recvCur,
				"", "", rowValueText(r), "USD", r.label(), r.description(), r.TxHash,
			})
		}

	case apiCointracker:
		// CoinTracker accepts exactly these eight columns and has no description or
		// metadata field. Validator attribution is therefore unavailable in this
		// export; use generic or a description-supporting format instead.
		_ = w.Write([]string{apiHeaderDate, "Received Quantity", apiReceivedCurrency, "Sent Quantity", apiSentCurrency, apiFeeAmountHeader, apiFeeCurrencyHeader, "Tag"})
		for _, r := range rows {
			sentAmt, sentCur, recvAmt, recvCur := splitDir(r)
			tag := coinTrackerTag(r)
			_ = w.Write([]string{
				r.Time.UTC().Format("01/02/2006 15:04:05"),
				recvAmt, recvCur, sentAmt, sentCur, "", "", tag,
			})
		}

	case apiCoinledger:
		// Universal Manual Import Template: dates must read Month-Day-Year, and
		// "Type" comes from CoinLedger's fixed vocabulary (Deposit/Withdrawal/
		// Staking/...), not a free-text label.
		_ = w.Write([]string{"Date (UTC)", "Platform", "Asset Sent", "Amount Sent", "Asset Received", "Amount Received", apiFeeCurrencyHeader, apiFeeAmountHeader, apiTypeHeader, apiDescription, apiHeaderTxHash})
		for _, r := range rows {
			sentAmt, sentCur, recvAmt, recvCur := splitDir(r)
			typ := coinLedgerType(r)
			_ = w.Write([]string{
				r.Time.UTC().Format("01/02/2006 15:04:05"),
				"Cosmos", sentCur, sentAmt, recvCur, recvAmt, "", "", typ, r.description(), r.TxHash,
			})
		}

	case apiSumm, apiCryptotaxcalculator:
		// Richest format: carries our oracle reference price per unit.
		_ = w.Write([]string{apiTimestampUTC, apiTypeHeader, apiBaseCurrency, apiBaseAmount, apiQuoteCurrencyOptional, apiQuoteAmountOptional, apiFeeCurrencyOptional, apiFeeAmountOptional, apiFromOptional, apiToOptional, apiBlockchainOptional, apiIDOptional, apiDescriptionOptional, apiReferencePricePerUnitOptional, apiReferencePriceCurrencyOptional}) //nolint:lll
		for _, r := range rows {
			typ := ctcType(r)
			_ = w.Write([]string{
				r.Time.UTC().Format("2006-01-02 15:04:05"),
				typ, r.exportSymbol(), r.Amount.String(), "", "", "", "",
				r.From, r.To, "cosmos", r.TxHash, r.description(), rowPriceText(r), "USD",
			})
		}

	case apiCryptio:
		// Cryptio custom-CSV template (enterprise sub-ledger). Strict schema.
		_ = w.Write([]string{"transactionDate", "orderType", "txhash", "incomingAsset", "incomingVolume", "incomingUnitRate", "incomingTransactionValue", "outgoingAsset", "outgoingVolume", "outgoingUnitRate", "outgoingTransactionValue", "feeAsset", "feeVolume", "feeUnitRate", "feeTransactionValue", "otherParties", apiNote}) //nolint:lll
		for _, r := range rows {
			date := r.Time.UTC().Format("2006-01-02 15:04:05")
			amt, rate, val := r.Amount.String(), rowPriceText(r), rowValueText(r)
			if r.Direction == "in" && r.Category != apiFee {
				_ = w.Write([]string{date, "deposit", r.TxHash, r.exportSymbol(), amt, rate, val, "", "", "", "", "", "", "", "", party(r), r.description()})
			} else {
				ot := "withdraw"
				if r.Category == apiFee {
					ot = apiFee
				}
				_ = w.Write([]string{date, ot, r.TxHash, "", "", "", "", r.exportSymbol(), amt, rate, val, "", "", "", "", party(r), r.description()})
			}
		}

	case apiBitwave:
		// Bitwave enterprise accounting; core columns + a unique id per line.
		_ = w.Write([]string{"id", apiDate, apiType, apiAmount, "amountTicker", "txHash", "contactAddress", apiCategory})
		for i, r := range rows {
			typ := "Deposit"
			if r.Direction == apiOut {
				typ = "Withdrawal"
			}
			if r.Category == apiFee {
				typ = "Fee"
			}
			_ = w.Write([]string{
				fmt.Sprintf("%s-%d", r.TxHash, i), r.Time.UTC().Format(time.RFC3339),
				typ, r.Amount.String(), r.exportSymbol(), r.TxHash, party(r), r.description(),
			})
		}

	case apiGeneric:
		// Universal, fully-typed enterprise CSV: every field, USD basis. Any tool
		// or accountant can map it; also the recommended import for Trace Finance.
		writeGeneric([]string{apiDateUTC, apiTxHash, apiCategory, "direction", apiAsset, apiDenom, apiAmount, apiUnitPriceUSD, apiValueUSD, "from", "to", "nft_asset", apiChain, "decimals_assumed", apiPriceMissing, apiValidatorAddress, apiValidatorMoniker, apiRewardTrigger, "asset_identity", "user_treatment", "manual_value_usd", "manual_cost_basis_usd", "manual_acquired_date", "taxable", "price_implied", "user_tag", apiDetail, apiFeeOutcomeUnknown, "declared_fee", "price_source", "user_price_key", "row_key"}, nil, nil, true) //nolint:lll
		for _, r := range rows {
			writeGeneric([]string{
				r.Time.UTC().Format(time.RFC3339), r.TxHash, r.Category, r.Direction,
				genericAssetDisplay(r), r.Denom, r.Amount.String(), rowPriceText(r), rowValueText(r),
				r.From, r.To, r.Asset, rowCSVChain(r), boolStr(r.DecimalsAssumed), boolStr(r.PriceMissing),
				r.ValidatorAddress, spreadsheetLabel(r.ValidatorMoniker), r.RewardTrigger, assetIdentityJSON(r.reviewIdentity()), reviewMode(r), manualField(r, apiValue), manualField(r, apiBasis), manualField(r, apiDate),
				boolStr(r.isTaxable() && !giftSent(r)), boolStr(r.PriceImplied), r.UserTag, r.Detail,
				boolStr(r.FeeOutcomeUnknown), r.DeclaredFee, priceSource(r), r.UserPriceKey, r.rowKey(),
			}, r.FromLabel, r.ToLabel, false)
		}

	default: // fall through to koinly for unknown formats
		return writeCSV(out, apiKoinly, rows)
	}
	w.Flush()
	return w.Error()
}

// genericAssetDisplay clarifies only explicitly excluded, identity-mismatched
// receipts in the Generic audit CSV. It never changes the source Row or its
// identity metadata, and user overrides retain their chosen Symbol verbatim.
func genericAssetDisplay(r Row) string {
	if r.AssetIdentity == nil || r.AssetDecision == nil || r.AssetDecision.Mode != AssetDecisionExclude {
		return r.exportSymbol()
	}

	name := strings.TrimSpace(r.AssetIdentity.TokenName)
	if name != "" && (r.AssetIdentity.OfficialAtomMatch || (!strings.EqualFold(name, "atom") && !strings.EqualFold(name, apiUatom))) {
		return spreadsheetLabel(name)
	}

	denom := r.AssetIdentity.RawDenom
	if denom == "" {
		denom = r.Denom
	}
	return spreadsheetLabel(apiUnverifiedDenomPrefix + denom + ")")
}

func stakingMetadataJSON(r Row) string {
	if r.ValidatorAddress == "" {
		return ""
	}
	data, _ := json.Marshal(struct {
		ValidatorAddress string `json:"validator_address"`
		ValidatorMoniker string `json:"validator_moniker"`
		RewardTrigger    string `json:"reward_trigger"`
	}{r.ValidatorAddress, r.ValidatorMoniker, r.RewardTrigger})
	return string(data)
}

func (r Row) reviewIdentity() *AssetIdentity {
	if r.AssetIdentity == nil {
		return nil
	}
	identity := *r.AssetIdentity
	identity.Decision = r.AssetDecision
	identity.Excluded = r.Excluded
	identity.Treatment = apiUnreviewed
	if r.AssetDecision != nil {
		identity.Treatment = r.AssetDecision.Mode
		if r.AssetDecision.Mode == AssetDecisionExclude {
			identity.Note = "Explicitly excluded by the user with manual zero value and basis. The original quantity and source receipt remain in preview and generic audit records; exclusion keeps it out of tax calculations."
		} else {
			identity.Note = "Explicit user override of token, quantity, value, basis and acquisition date. These are user-supplied inputs, not verified on-chain identity or oracle prices."
		}
	}
	return &identity
}

// reviewMode is the user_treatment column: the identity decision's mode, and
// classified:<classification> for a row the user classified.
func reviewMode(r Row) string {
	mode := ""
	if r.AssetDecision != nil {
		mode = r.AssetDecision.Mode
	}
	if r.SemanticDecision != nil {
		if mode != "" {
			mode += ";"
		}
		mode += "classified:" + r.SemanticDecision.Classification
	}
	return mode
}

func manualField(r Row, field string) string {
	if r.AssetDecision == nil {
		return semanticManualField(r, field)
	}
	if r.AssetDecision.Mode == AssetDecisionExclude {
		if field == apiValue || field == apiBasis {
			return decimal.Zero.String()
		}
		return ""
	}
	if r.AssetDecision.Mode != AssetDecisionOverride {
		return ""
	}
	switch field {
	case apiValue:
		return r.AssetDecision.ValueUSD
	case apiBasis:
		return r.AssetDecision.CostBasisUSD
	case apiDate:
		return r.AssetDecision.AcquiredDate
	}
	return ""
}

// semanticManualField is manualField for a row only a classification
// decided: the value_usd it applied, its transfer-in basis and acquisition
// date, or zero value and basis for classification exclude.
func semanticManualField(r Row, field string) string {
	d := r.SemanticDecision
	if d == nil {
		return ""
	}
	if d.Classification == ClassExclude {
		if field == apiValue || field == apiBasis {
			return decimal.Zero.String()
		}
		return ""
	}
	switch field {
	case apiValue:
		return d.ValueUSD
	case apiBasis:
		return d.CostBasisUSD
	case apiDate:
		if d.CostBasisUSD != "" && r.ManualAcquiredDate != nil {
			return r.ManualAcquiredDate.UTC().Format(apiDateLayout)
		}
	}
	return ""
}

func assetIdentityJSON(identity *AssetIdentity) string {
	if identity == nil {
		return ""
	}
	data, _ := json.Marshal(identity)
	return string(data)
}

// party returns the counterparty address for a row (the non-fee side).
func party(r Row) string {
	if r.Direction == "in" {
		return r.From
	}
	return r.To
}

func splitDir(r Row) (sentAmt, sentCur, recvAmt, recvCur string) {
	if r.Direction == apiOut {
		return r.Amount.String(), r.exportSymbol(), "", ""
	}
	return "", "", r.Amount.String(), r.exportSymbol()
}

// CTC transfer types: a move between wallets, never a disposal.
const (
	ctcTransferIn  = "transfer-in"
	ctcTransferOut = "transfer-out"
)

func ctcType(r Row) string {
	if r.isRewardMove() {
		// Not a disposal: the coins keep the reward's basis and date.
		if r.Direction == "in" {
			return ctcTransferIn
		}
		return ctcTransferOut
	}
	if t, ok := ctcTagType(r); ok {
		return t
	}
	switch r.Category {
	case apiReward, apiCommission:
		return apiStaking
	case apiFee:
		return apiFee
	case TagIncome:
		return TagIncome
	case TagExpense:
		return TagExpense
	case TagProtocolDeposit, apiDelegate, "tokenize_shares", "gov_deposit":
		return "staking-deposit"
	case "protocol_withdrawal", "undelegate", "redeem_shares":
		return "staking-withdrawal"
	case string(tax.CategoryGovDepositBurn), string(tax.CategorySlashLoss):
		return TagLost
	case string(tax.CategoryGovDepositRefund), string(tax.CategoryUnbondingComplete):
		return ctcTransferIn
	case "nft_transfer", "nft_burn", apiRedelegate, "cancel_unbonding", "share_record":
		if r.Direction == "in" {
			return ctcTransferIn
		}
		return ctcTransferOut
	case apiNFTSale, apiSwap:
		// Disposal leg = sell, acquisition leg = buy.
		if r.Direction == apiOut {
			return "sell"
		}
		return "buy"
	case apiNFTMint:
		return "buy" // acquisition
	default:
		if r.Direction == "in" {
			return "receive"
		}
		return apiSend
	}
}

// userValued reports whether the row's value is the user's own: a user
// price, an identity decision, or a classification that left the row out.
func userValued(r Row) bool {
	return r.PriceUserSupplied || (r.AssetDecision != nil && (r.AssetDecision.Mode == AssetDecisionOverride || r.AssetDecision.Mode == AssetDecisionExclude)) ||
		(r.SemanticDecision != nil && r.SemanticDecision.Classification == ClassExclude)
}

func rowPriceText(r Row) string {
	if r.Category == genesisAllocation {
		return ""
	}
	if userValued(r) {
		return r.PriceUSD.String()
	}
	return refPrice(r.PriceUSD)
}

func rowValueText(r Row) string {
	if r.Category == genesisAllocation {
		return "0"
	}
	if userValued(r) {
		return r.ValueUSD.String()
	}
	return usd(r.ValueUSD)
}

func usd(d decimal.Decimal) string {
	if d.IsZero() {
		return ""
	}
	return d.StringFixed(2)
}

func refPrice(d decimal.Decimal) string {
	if d.IsZero() {
		return ""
	}
	return d.String()
}

// spreadsheetLabel prevents an untrusted standalone text cell from being
// interpreted as a spreadsheet formula. Description JSON is deliberately not
// passed through this helper because it starts with the event category and must
// retain its exact structured metadata.
func spreadsheetLabel(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r', '\n':
		return "'" + s
	default:
		return s
	}
}

func boolStr(b bool) string {
	if b {
		return apiTrue
	}
	return apiFalse
}

// rowCSVChain is the chain column of the Generic CSV.
func rowCSVChain(r Row) string {
	if r.ChainID != "" {
		return r.ChainID
	}
	return apiHubChainID
}
