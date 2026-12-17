package taxapi

import (
	"encoding/csv"
	"io"
	"sort"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// Form8949Row is one disposal line for IRS Form 8949 (Sales and Other
// Dispositions of Capital Assets).
type Form8949Row struct {
	Address      string // the wallet this lot was computed for (see INF-204: never pooled across addresses)
	Description  string // e.g. "1.5 ATOM"
	DateAcquired string // MM/DD/YYYY or "Various"
	DateSold     string // MM/DD/YYYY
	Proceeds     decimal.Decimal
	CostBasis    decimal.Decimal
	GainLoss     decimal.Decimal
	LongTerm     bool
	// BasisUnknown is true when the asset disposed of arrived from outside our
	// indexed view (a plain transfer-in or IBC-in, or a disposal with no
	// matching acquisition at all) rather than a known on-chain acquisition
	// (reward, commission, swap, NFT mint/buy). CostBasis is then 0, not a
	// fabricated basis — the true cost is whatever the user actually paid
	// wherever they acquired it, which we cannot see (see INF-205).
	BasisUnknown bool
	// ProceedsUnknown is true when the price source had no USD price for the
	// asset on the sale date. Proceeds (and gain) are then 0, which is not a
	// confirmed value; the line says so rather than report a silent 0.00.
	ProceedsUnknown bool
	// ChainID is the Hub chain of the disposal, set only while an earlier Hub
	// chain is in reports.
	ChainID string
}

const basisUnknownNote = " (basis unknown, complete in your aggregator)"

const proceedsUnknownNote = " (no USD price on the sale date, proceeds unknown)"

// userSalePriceNote and userReceiptPriceNote mark a line whose proceeds or
// basis rest on a USD price the user entered for a day the reference prices
// did not cover.
const (
	userSalePriceNote    = " (user-supplied sale price)"
	userReceiptPriceNote = " (user-supplied receipt price)"
)

// stargazeBasisNote marks the sale of an NFT that arrived in Stargaze's
// March 2026 migration. Its basis and acquired date are the holder's Stargaze
// purchase, which Cosmos Hub does not show.
const stargazeBasisNote = " (migrated from Stargaze: enter the Stargaze purchase cost and date)"

type lot struct {
	qty          decimal.Decimal // display units
	cost         decimal.Decimal // USD per unit
	date         time.Time
	manual       bool
	basisUnknown bool   // true when this lot's cost is a receipt-time price guess, not a known acquisition cost (see INF-205)
	userPriced   bool   // true when this lot's cost is a receipt-time price the user entered
	msgID        uint   // the message a reward lot was booked in, 0 for any other lot
	denom        string // the on-chain denom, which a withdraw-address move matches
}

// lotAsset is the fungible lot key Form 8949 uses for a row.
func lotAsset(r Row) string {
	asset := r.Symbol
	if asset == "" {
		asset = r.Denom
	}
	if r.AssetIdentity != nil && !r.AssetIdentity.OfficialAtomMatch && (r.AssetDecision == nil || r.AssetDecision.Mode != AssetDecisionOverride) {
		asset = r.AssetIdentity.RawDenom
	}
	return asset
}

// moveLot is the lot a withdraw address receives from a reward move: the
// reward's receipt-time value is its basis and the receipt its acquisition.
func moveLot(r Row) lot {
	l := lot{qty: r.Amount, cost: r.PriceUSD, date: r.Time, basisUnknown: r.PriceMissing, userPriced: r.PriceUserSupplied, denom: r.Denom}
	if r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil && r.Amount.IsPositive() {
		l.cost, l.date, l.basisUnknown, l.manual = r.ManualBasisUSD.DivRound(r.Amount, 64), *r.ManualAcquiredDate, false, true
	}
	return l
}

// moveRewardLots applies a withdraw-address move to the asset's lots: the
// delegator side drops the reward lot of its message (takeRewardLots), and the
// receiving side holds it at the reward's basis and receipt time. A move with
// no message (MessageID 0, as on rows of an earlier Hub chain) cannot name its
// reward lot, so it changes neither side: the delegator keeps the one lot and
// the receiver books none. semanticReviewReason holds such a row for review,
// so no download uses the result.
func moveRewardLots(q []lot, r Row) []lot {
	if r.MessageID == 0 {
		return q
	}
	if r.Direction == apiOut {
		kept, _ := takeRewardLots(q, r)
		return kept
	}
	q = append(q, moveLot(r))
	sort.SliceStable(q, func(i, j int) bool { return q[i].date.Before(q[j].date) })
	return q
}

// sortLotRows orders rows for the lot engines: by chain era, then time
// (rowBefore), keeping the read order within an instant, which is the
// index's order with fees after the events. A withdraw-address move follows
// its originating reward: right after the last reward row of the same
// message and denom, so the reward lot exists and leaves before a later row
// of the same block can spend it. A move whose reward is not in the rows
// (the withdraw address's side, with the delegator outside the report) stays
// where it was read, so a later row of the same block can spend what it
// brought.
func sortLotRows(rows []Row) {
	sort.SliceStable(rows, func(i, j int) bool { return rowBefore(rows[i], rows[j]) })
	for start := 0; start < len(rows); {
		end := start + 1
		for end < len(rows) && !rowBefore(rows[start], rows[end]) {
			end++
		}
		placeRewardMoves(rows[start:end])
		start = end
	}
}

// rewardMoveKey ties a reward to the withdraw-address moves of its message.
type rewardMoveKey struct {
	message uint
	denom   string
}

// placeRewardMoves puts each withdraw-address move of one instant right
// after the last reward row it moves, in place.
func placeRewardMoves(group []Row) {
	last := map[rewardMoveKey]int{}
	for i, r := range group {
		if r.Category == apiReward && r.Direction == "in" && r.MessageID != 0 {
			last[rewardMoveKey{r.MessageID, r.Denom}] = i
		}
	}
	if len(last) == 0 {
		return
	}
	anchored := func(r Row) (int, bool) {
		if !r.isRewardMove() {
			return 0, false
		}
		at, ok := last[rewardMoveKey{r.MessageID, r.Denom}]
		return at, ok
	}
	after := map[int][]Row{}
	for _, r := range group {
		if at, ok := anchored(r); ok {
			after[at] = append(after[at], r)
		}
	}
	if len(after) == 0 {
		return
	}
	out := make([]Row, 0, len(group))
	for i, r := range group {
		if _, ok := anchored(r); !ok {
			out = append(out, r)
		}
		out = append(out, after[i]...)
	}
	copy(group, out)
}

// basisUnknownFor reports whether an "in" event establishes a lot whose cost
// basis we can actually stand behind. Rewards/commission are dominion-and-
// control income at receipt (the FMV then IS the basis); swaps and NFT mints/
// buys are on-chain trades we priced ourselves. A plain transfer-in or IBC-in
// could be an exchange withdrawal or a wallet we don't track — the FMV at
// receipt is not necessarily what the user actually paid for it.
func basisUnknownFor(category string) bool {
	return category == apiTransfer || category == "ibc_in"
}

// basisUnknownForRow extends basisUnknownFor with the user's tag: a receipt
// tagged income, airdrop or payment is income at its receipt-time value, so
// that value is its basis; a gift received keeps the giver's basis, which we
// cannot see.
func basisUnknownForRow(r Row) bool {
	switch r.UserTag {
	case TagIncome, TagAirdrop, TagPayment:
		return false
	case TagGift:
		return true
	}
	return basisUnknownFor(r.Category)
}

// Build8949 runs a per-asset FIFO over the priced rows and emits one 8949 line
// per disposal lot consumed. NOTE: this is a basic engine — cost basis for
// units acquired before the queried window is unknown (treated as 0 / "Various");
// accurate basis needs full acquisition history (archive-node indexing).
//
// NFT marketplace sales (Category "nft_sale") are treated as dispositions of the
// non-fungible asset itself, NOT of the ATOM that changed hands: a buy (in)
// establishes the NFT's USD cost basis, a sell (out) is a capital disposal with
// proceeds = the sale's USD value. (The ATOM leg of an NFT trade is a separate,
// second-order disposal not yet modeled; the headline NFT gain/loss is.)
func Build8949(rows []Row) []Form8949Row {
	return build8949(rows, false)
}

// build8949 is Build8949. With perWallet it keeps each wallet's lots apart,
// keyed by the wallet the row was read for, stamps every line with that
// wallet, and carries the lots of an own transfer from the sending wallet to
// the receiving one (owntransfers.go). One wallet's rows give the lines
// Build8949 gives them.
func build8949(rows []Row, perWallet bool) []Form8949Row {
	sorted := lotOrder(rows, perWallet)

	lots := map[string][]lot{}    // asset -> FIFO lots (fungible)
	nftLots := map[string][]lot{} // "<collection>/<token>" -> FIFO lots (qty always 1, cost in total USD)
	key := func(r Row, asset string) string {
		if perWallet {
			return r.wallet + walletKeySep + asset
		}
		return asset
	}
	carry := newOwnTransferCarry()
	var out []Form8949Row
	// Each disposal line carries the chain of the row that sold; stamped
	// counts the lines done.
	stamped, rowChain, rowWallet := 0, "", ""
	stamp := func() {
		for ; stamped < len(out); stamped++ {
			out[stamped].ChainID = rowChain
			if perWallet {
				out[stamped].Address = rowWallet
			}
		}
	}

	for _, r := range sorted {
		stamp()
		rowChain, rowWallet = r.ChainID, r.wallet
		if r.Excluded || r.FeeOutcomeUnknown || (r.AssetIdentity != nil && r.AssetDecision == nil) {
			continue
		}
		// A reward paid to the withdraw address is no disposal: the delegator
		// side drops exactly the reward lot of that message, with no 8949
		// line, and the receiving side holds it at the reward's basis and
		// receipt time (INF-213).
		if r.isRewardMove() {
			k := key(r, lotAsset(r))
			lots[k] = moveRewardLots(lots[k], r)
			continue
		}
		// An own transfer is no disposal either: the sending wallet's lots
		// move to the receiving wallet with their dates and basis.
		if perWallet && r.ownPair != 0 {
			carry.apply(lots, r, key(r, lotAsset(r)), func(in Row) string { return key(in, lotAsset(in)) })
			continue
		}
		// A Stargaze migration mint is record-only, but the NFT keeps the
		// holder's Stargaze lot, so a later sale says where its basis is.
		if r.Category == apiNFTTransfer && r.RewardTrigger == tax.TriggerStargazeMigration && r.Direction == "in" && r.UserTag == "" {
			k := key(r, r.Asset)
			nftLots[k] = append(nftLots[k], lot{qty: decimal.NewFromInt(1), date: r.Time, basisUnknown: true})
			continue
		}
		// Record-only rows describe where the user's own assets went; they
		// are neither acquisitions nor disposals. The same holds for rows the
		// user tagged as an internal transfer, a protocol deposit or spam.
		if !r.isTaxable() || r.UserTag == TagInternalTransfer || r.UserTag == TagProtocolDeposit || r.UserTag == TagSpam {
			continue
		}
		// NFT acquisition via mint: establishes the NFT's cost basis.
		if r.Category == apiNFTMint {
			k := key(r, r.Asset)
			nftLots[k] = append(nftLots[k], lot{qty: decimal.NewFromInt(1), cost: r.ValueUSD, date: r.Time, userPriced: r.PriceUserSupplied})
			continue
		}

		// NFT marketplace sale: dispose/acquire the NFT, valued in USD.
		if r.Category == apiNFTSale {
			nk := key(r, r.Asset)
			desc := "NFT " + r.Asset
			switch r.Direction {
			case "in": // buyer acquires the NFT; basis = USD paid
				nftLots[nk] = append(nftLots[nk], lot{qty: decimal.NewFromInt(1), cost: r.ValueUSD, date: r.Time, userPriced: r.PriceUserSupplied})
			case apiOut:
				proceeds := r.ValueUSD
				if r.PriceMissing {
					desc += proceedsUnknownNote
				} else if r.PriceUserSupplied {
					desc += userSalePriceNote
				}
				q := nftLots[nk]
				if len(q) == 0 {
					// No recorded mint/buy: this NFT's acquisition is outside our
					// view (bought elsewhere, or minted before the indexed window).
					out = append(out, Form8949Row{
						Description:     desc + basisUnknownNote,
						DateAcquired:    apiVariousDates,
						DateSold:        r.Time.UTC().Format(apiUSDateLayout),
						Proceeds:        proceeds,
						CostBasis:       decimal.Zero,
						GainLoss:        proceeds,
						LongTerm:        false,
						BasisUnknown:    true,
						ProceedsUnknown: r.PriceMissing,
					})
				} else if l := q[0]; l.basisUnknown {
					out = append(out, Form8949Row{
						Description:     desc + stargazeBasisNote,
						DateAcquired:    apiVariousDates,
						DateSold:        r.Time.UTC().Format(apiUSDateLayout),
						Proceeds:        proceeds,
						CostBasis:       decimal.Zero,
						GainLoss:        proceeds,
						LongTerm:        false,
						BasisUnknown:    true,
						ProceedsUnknown: r.PriceMissing,
					})
					nftLots[nk] = q[1:]
				} else {
					if l.userPriced {
						desc += userReceiptPriceNote
					}
					out = append(out, Form8949Row{
						Description:     desc,
						DateAcquired:    l.date.UTC().Format(apiUSDateLayout),
						DateSold:        r.Time.UTC().Format(apiUSDateLayout),
						Proceeds:        proceeds,
						CostBasis:       l.cost,
						GainLoss:        proceeds.Sub(l.cost),
						LongTerm:        r.Time.Sub(l.date) > 365*24*time.Hour,
						ProceedsUnknown: r.PriceMissing,
					})
					nftLots[nk] = q[1:]
				}
			}
			continue
		}

		asset := lotAsset(r)
		k := key(r, asset)
		switch {
		case r.Direction == "in" && r.Category != apiFee:
			// acquisition
			// An acquisition with no USD price has no receipt-time value to
			// stand on, so its basis is unknown whatever kind of receipt it was.
			cost, acquired, unknown := r.PriceUSD, r.Time, basisUnknownForRow(r) || r.PriceMissing
			if r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil {
				cost = r.ManualBasisUSD.DivRound(r.Amount, 64)
				acquired = *r.ManualAcquiredDate
				unknown = false
			}
			l := lot{
				qty: r.Amount, cost: cost, date: acquired,
				basisUnknown: unknown, manual: r.ManualBasisUSD != nil, denom: r.Denom,
				userPriced: r.PriceUserSupplied && r.ManualBasisUSD == nil,
			}
			if r.Category == apiReward {
				l.msgID = r.MessageID
			}
			lots[k] = append(lots[k], l)
			sort.SliceStable(lots[k], func(i, j int) bool { return lots[k][i].date.Before(lots[k][j].date) })

		case r.Direction == apiOut:
			if r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil {
				remaining := r.Amount
				for remaining.IsPositive() && len(lots[k]) > 0 {
					q := lots[k]
					take := decimal.Min(remaining, q[0].qty)
					remaining = remaining.Sub(take)
					if take.Equal(q[0].qty) {
						lots[k] = q[1:]
					} else {
						q[0].qty = q[0].qty.Sub(take)
					}
				}
				desc := r.Amount.String() + " " + asset + " (user-supplied basis/value)"
				if r.PriceMissing {
					desc += proceedsUnknownNote
				}
				out = append(out, Form8949Row{Description: desc, DateAcquired: r.ManualAcquiredDate.UTC().Format(apiUSDateLayout), DateSold: r.Time.UTC().Format(apiUSDateLayout), Proceeds: r.ValueUSD, CostBasis: *r.ManualBasisUSD, GainLoss: r.ValueUSD.Sub(*r.ManualBasisUSD), LongTerm: r.Time.Sub(*r.ManualAcquiredDate) > 365*24*time.Hour, ProceedsUnknown: r.PriceMissing})
				break
			}
			// disposal (incl. fee spends): consume FIFO
			remaining := r.Amount
			disposalPrice := r.PriceUSD
			proceedsUnknown := r.PriceMissing
			if r.Category == "gov_deposit_burn" {
				// Burned by the chain: the coins are gone for nothing.
				disposalPrice = decimal.Zero
				proceedsUnknown = false
			}
			priceNote := ""
			if proceedsUnknown {
				priceNote = proceedsUnknownNote
			} else if r.PriceUserSupplied && r.Category != "gov_deposit_burn" {
				priceNote = userSalePriceNote
			}
			for remaining.IsPositive() {
				q := lots[k]
				if len(q) == 0 {
					// no known lot at all: basis unknown
					proceeds := remaining.Mul(disposalPrice)
					out = append(out, Form8949Row{
						Description:     remaining.String() + " " + asset + basisUnknownNote + priceNote,
						DateAcquired:    apiVariousDates,
						DateSold:        r.Time.UTC().Format(apiUSDateLayout),
						Proceeds:        proceeds,
						CostBasis:       decimal.Zero,
						GainLoss:        proceeds,
						LongTerm:        false,
						BasisUnknown:    true,
						ProceedsUnknown: proceedsUnknown,
					})
					break
				}
				l := q[0]
				take := decimal.Min(remaining, l.qty)
				proceeds := take.Mul(disposalPrice)
				desc := take.String() + " " + asset
				if l.manual {
					desc += " (user-supplied basis)"
				}
				if l.userPriced && !l.basisUnknown {
					desc += userReceiptPriceNote
				}
				var cost, gain decimal.Decimal
				if l.basisUnknown {
					// We saw this lot arrive (transfer/IBC-in) but not its true
					// origin, so its receipt-time FMV is not a defensible basis —
					// mark it rather than silently treat it as known (INF-205).
					cost = decimal.Zero
					gain = proceeds
					desc += basisUnknownNote
				} else {
					cost = take.Mul(l.cost)
					gain = proceeds.Sub(cost)
				}
				out = append(out, Form8949Row{
					Description:     desc + priceNote,
					DateAcquired:    l.date.UTC().Format(apiUSDateLayout),
					DateSold:        r.Time.UTC().Format(apiUSDateLayout),
					Proceeds:        proceeds,
					CostBasis:       cost,
					GainLoss:        gain,
					LongTerm:        r.Time.Sub(l.date) > 365*24*time.Hour,
					BasisUnknown:    l.basisUnknown,
					ProceedsUnknown: proceedsUnknown,
				})
				remaining = remaining.Sub(take)
				if l.qty.Equal(take) {
					lots[k] = q[1:]
				} else {
					q[0].qty = l.qty.Sub(take)
				}
			}
		}
	}
	stamp()
	return out
}

// CountUnknownBasis returns how many 8949 lines have an unresolved cost basis.
// Zero means no missing basis remains in these rows; a basis may be supplied
// explicitly by the user rather than verified on chain. Such lots are labelled
// in the description. Nonzero means the wallet received assets from
// outside our view (an exchange withdrawal, IBC-in, or an untracked sender) —
// steer those users to a full-history aggregator instead.
func CountUnknownBasis(rows []Form8949Row) int {
	n := 0
	for _, r := range rows {
		if r.BasisUnknown {
			n++
		}
	}
	return n
}

// CountUnknownProceeds returns how many 8949 lines have no USD price on the
// sale date. Nonzero means those lines' proceeds and gains are not reported
// here and must be completed from another price source.
func CountUnknownProceeds(rows []Form8949Row) int {
	n := 0
	for _, r := range rows {
		if r.ProceedsUnknown {
			n++
		}
	}
	return n
}

// ScheduleD is the capital-gains summary that the 8949 totals flow into on IRS
// Schedule D (Form 1040). Short-term and long-term are taxed differently, so they
// stay separate; Net is line 16 (overall capital gain or loss).
type ScheduleD struct {
	// Address and WalletByWallet are set by the handler, not BuildScheduleD:
	// every call is scoped to one wallet, lots are never pooled across
	// addresses (Rev. Proc. 2024-28, see INF-204). Callers combining several
	// wallets' responses should keep them as per-wallet subtotals, not sum them
	// into one number, to stay labeled wallet-by-wallet.
	Address        string `json:"address,omitempty"`
	WalletByWallet bool   `json:"wallet_by_wallet"`
	// UnknownBasisLines > 0 means this wallet is not "pure on-chain" (INF-205):
	// some disposed lots arrived from outside our view, so these totals are a
	// floor, not the full picture — steer to a full-history aggregator.
	UnknownBasisLines int `json:"unknown_basis_lines"`
	// UnknownProceedsLines > 0 means some disposals had no USD price on the
	// sale date, so their proceeds are missing from these totals.
	UnknownProceedsLines int             `json:"unknown_proceeds_lines"`
	ShortTermProceeds    decimal.Decimal `json:"short_term_proceeds"`
	ShortTermCostBasis   decimal.Decimal `json:"short_term_cost_basis"`
	ShortTermGainLoss    decimal.Decimal `json:"short_term_gain_loss"` // Schedule D line 7
	LongTermProceeds     decimal.Decimal `json:"long_term_proceeds"`
	LongTermCostBasis    decimal.Decimal `json:"long_term_cost_basis"`
	LongTermGainLoss     decimal.Decimal `json:"long_term_gain_loss"` // Schedule D line 15
	NetGainLoss          decimal.Decimal `json:"net_gain_loss"`       // Schedule D line 16
}

// BuildScheduleD rolls up 8949 lines into the Schedule D short/long-term totals.
func BuildScheduleD(rows []Form8949Row) ScheduleD {
	var d ScheduleD
	for _, r := range rows {
		if r.LongTerm {
			d.LongTermProceeds = d.LongTermProceeds.Add(r.Proceeds)
			d.LongTermCostBasis = d.LongTermCostBasis.Add(r.CostBasis)
			d.LongTermGainLoss = d.LongTermGainLoss.Add(r.GainLoss)
		} else {
			d.ShortTermProceeds = d.ShortTermProceeds.Add(r.Proceeds)
			d.ShortTermCostBasis = d.ShortTermCostBasis.Add(r.CostBasis)
			d.ShortTermGainLoss = d.ShortTermGainLoss.Add(r.GainLoss)
		}
	}
	d.NetGainLoss = d.ShortTermGainLoss.Add(d.LongTermGainLoss)
	return d
}

// Write8949CSV writes the 8949 rows, short-term first then long-term, matching
// the Part I / Part II split. The Address column identifies which wallet each
// lot belongs to — lots are computed per-address and never pooled across
// wallets (Rev. Proc. 2024-28, see INF-204), so a multi-address report is
// several single-wallet responses concatenated, not a combined basis pool.
func Write8949CSV(out io.Writer, rows []Form8949Row) error {
	w := csv.NewWriter(out)
	defer w.Flush()
	// The chain column is added only while an earlier Hub chain is in
	// reports, when every line names its chain.
	withChain := false
	for _, r := range rows {
		withChain = withChain || r.ChainID != ""
	}
	header := []string{"Address", "Part", "Description of property", "Date acquired", "Date sold", "Proceeds (USD)", "Cost basis (USD)", "Gain or loss (USD)", "Basis unknown", "Proceeds unknown"}
	if withChain {
		header = append(header, "Chain ID")
	}
	_ = w.Write(header)
	write := func(part string, longTerm bool) {
		for _, r := range rows {
			if r.LongTerm != longTerm {
				continue
			}
			rec := []string{r.Address, part, r.Description, r.DateAcquired, r.DateSold, r.Proceeds.StringFixed(2), r.CostBasis.StringFixed(2), r.GainLoss.StringFixed(2), boolStr(r.BasisUnknown), boolStr(r.ProceedsUnknown)}
			if withChain {
				rec = append(rec, r.ChainID)
			}
			_ = w.Write(rec)
		}
	}
	write("I (short-term)", false)
	write("II (long-term)", true)
	return w.Error()
}
