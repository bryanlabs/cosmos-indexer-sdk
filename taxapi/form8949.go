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
	// LotMethod is the method that identified the line's lot (fifo or hifo),
	// set only on a report run with a lot method other than FIFO, so the
	// identification is recorded with every line (lotselection.go).
	LotMethod string
	// SlashLoss marks units a validator slash burned. They leave the lots
	// like a disposal, but are on Form 8949 only when the filer asks
	// (slashreport.go).
	SlashLoss bool
	// Gift is set for units the filer gave away. They leave the lots like a
	// disposal, but a gift is no sale: the line has no proceeds and no gain,
	// is never on Form 8949 and is listed on its own (giftreport.go).
	Gift *GiftLine
}

// Holding periods are calendar days, not a fixed number of hours. The
// anniversary itself is short-term, including across a leap year.
func holdingPeriodLongTerm(sold, acquired time.Time) bool {
	// Exclude acquisition day (Rev. Rul. 66-7). When February ends on
	// the 28th, counting starts March 1 even if next year is a leap year.
	start := acquired.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	return !sold.Before(start.AddDate(1, 0, 0))
}

func lotLongTerm(sold time.Time, l lot) bool {
	// For an undecided genesis lot, launch is an upper bound on acquisition,
	// not the date shown on the form. Beyond its anniversary, every possible
	// acquisition date is long-term, even though the exact date stays unknown.
	if l.genesis {
		return holdingPeriodLongTerm(sold, l.date)
	}
	if l.dateUnknown {
		return false
	}
	return holdingPeriodLongTerm(sold, l.date)
}

const basisUnknownNote = " (basis unknown, complete in your aggregator)"

const proceedsUnknownNote = " (no USD price on the sale date, proceeds unknown)"

// slashLossNote marks a line for staked coins the chain slashed.
const slashLossNote = " (slashed by the chain, no proceeds)"

// noProceeds reports whether a disposal of the category is for no
// proceeds: coins the chain burned or slashed.
func noProceeds(category string) bool {
	return category == string(tax.CategoryGovDepositBurn) || category == apiSlashLoss
}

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
	qty    decimal.Decimal // display units
	cost   decimal.Decimal // USD per unit
	date   time.Time
	manual bool
	// An undecided genesis date only orders replay, it is not a tax date.
	dateUnknown bool
	// Genesis holding-period semantics stay with a carried lot.
	genesis      bool
	basisUnknown bool // true when this lot's cost is a receipt-time price guess, not a known acquisition cost (see INF-205)
	userPriced   bool // true when this lot's cost is a receipt-time price the user entered
	msgID        uint // the message a reward lot was booked in, 0 for any other lot
	// rewardWallet is the wallet a reward lot was booked for and rewardSub
	// the sub index of its reward row. They stay with the lot when an own
	// transfer carries it on, so an anchored move takes only its own
	// wallet's reward lots of its own withdrawal.
	rewardWallet string
	rewardSub    int
	denom        string // the on-chain denom, which a withdraw-address move matches
	// tie is the tie of the row that acquired the lot (lotOrder), which
	// orders lots of one date.
	tie lotTie
	// note says on an NFT's line how its basis came about (nftLot).
	note string
}

// sortLots puts a lot queue in FIFO order: by acquisition date, and lots of
// one date in the order they were acquired, which they keep across own
// transfers and reward moves.
func sortLots(q []lot) {
	sort.SliceStable(q, func(i, j int) bool { return lotBefore(q[i], q[j]) })
}

// lotBefore is the FIFO order of two lots: acquisition date, then tie.
func lotBefore(a, b lot) bool {
	if !a.date.Equal(b.date) {
		return a.date.Before(b.date)
	}
	return a.tie.before(b.tie)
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
	l := lot{qty: r.Amount, cost: r.PriceUSD, date: r.Time, basisUnknown: r.PriceMissing, userPriced: r.PriceUserSupplied, denom: r.Denom, tie: r.tie}
	if r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil && r.Amount.IsPositive() {
		l.cost, l.date, l.basisUnknown, l.manual = r.ManualBasisUSD.DivRound(r.Amount, 64), *r.ManualAcquiredDate, false, true
	}
	return l
}

// moveRewardLots applies a withdraw-address move to the asset's lots: the
// delegator side drops the reward lot of its message (takeRewardLots, joint
// in the joint calculation of a wallet set), and the receiving side holds it
// at the reward's basis and receipt time. A move with no message (MessageID
// 0, as on rows of an earlier Hub chain) cannot name its reward lot, so it
// changes neither side: the delegator keeps the one lot and the receiver
// books none. semanticReviewReason holds such a row for review, so no
// download uses the result.
func moveRewardLots(q []lot, r Row, joint bool) []lot {
	if r.MessageID == 0 {
		return q
	}
	if r.Direction == apiOut {
		kept, _ := takeRewardLots(q, r, joint)
		return kept
	}
	q = append(q, moveLot(r))
	sortLots(q)
	return q
}

// basisUnknownFor reports whether an "in" event establishes a lot whose cost
// basis we can actually stand behind. Rewards/commission are dominion-and-
// control income at receipt (the FMV then IS the basis); swaps and NFT mints/
// buys are on-chain trades we priced ourselves. A plain transfer-in or IBC-in
// could be an exchange withdrawal or a wallet we don't track — the FMV at
// receipt is not necessarily what the user actually paid for it.
func basisUnknownFor(category string) bool {
	return category == apiTransfer || category == "ibc_in" || category == genesisAllocation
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
// An NFT bought or minted (nft_sale in, nft_mint) is two events: the coins paid
// are disposed of at their value, from the lots the report's method picks, and
// the NFT opens a lot with that value as its basis. An NFT sold (nft_sale out)
// is a disposal for the value of the coins the wallet received, after the fees
// and royalties the chain paid others out of the price, and those coins open a
// lot at that value and date. nftCoinRows settles which coins moved.
func Build8949(rows []Row) []Form8949Row {
	return build8949(rows, false)
}

// build8949 is Build8949. With perWallet it keeps each wallet's lots apart,
// keyed by the wallet the row was read for, stamps every line with that
// wallet, and carries the lots of an own transfer from the sending wallet to
// the receiving one (owntransfers.go). One wallet's rows give the lines
// Build8949 gives them.
func build8949(rows []Row, perWallet bool) []Form8949Row {
	return build8949With(rows, perWallet, lotSelection{})
}

// build8949With is build8949 with the report's lot selection.
func build8949With(rows []Row, perWallet bool, sel lotSelection) []Form8949Row {
	e := newEngine8949(perWallet)
	e.sel = sel
	for _, r := range lotOrder(rows, perWallet) {
		e.step(r)
	}
	return e.close()
}

// engine8949 is the Form 8949 lot engine, run one row at a time in replay
// order (step) and ended by close.
type engine8949 struct {
	perWallet bool
	// sel picks the lot each fungible disposal takes (lotselection.go).
	sel lotSelection
	// lots holds each fungible asset's FIFO lots and nftLots each
	// "<collection>/<token>"'s, of quantity 1 and cost in total USD.
	lots, nftLots map[string][]lot
	carry         *ownTransferCarry
	out           []Form8949Row
	// Each disposal line carries the chain, wallet and lot method of the row
	// that sold; stamped counts the lines done.
	stamped             int
	rowChain, rowWallet string
	rowSold             time.Time
}

func newEngine8949(perWallet bool) *engine8949 {
	return &engine8949{perWallet: perWallet, lots: map[string][]lot{}, nftLots: map[string][]lot{}, carry: newOwnTransferCarry()}
}

func (e *engine8949) key(r Row, asset string) string {
	if e.perWallet {
		return r.wallet + walletKeySep + asset
	}
	return asset
}

func (e *engine8949) receiverKey(in Row) string { return e.key(in, lotAsset(in)) }

func (e *engine8949) stamp() {
	for ; e.stamped < len(e.out); e.stamped++ {
		e.out[e.stamped].ChainID = e.rowChain
		e.out[e.stamped].LotMethod = e.sel.methodAt(e.rowSold)
		if e.perWallet {
			e.out[e.stamped].Address = e.rowWallet
		}
	}
}

// close ends the run and returns every line.
func (e *engine8949) close() []Form8949Row {
	e.carry.close(e.lots, e.receiverKey)
	e.stamp()
	return e.out
}

// step replays one row.
func (e *engine8949) step(r Row) {
	lots, nftLots, perWallet, key, receiverKey := e.lots, e.nftLots, e.perWallet, e.key, e.receiverKey
	e.stamp()
	e.rowChain, e.rowWallet, e.rowSold = r.ChainID, r.wallet, r.Time
	e.carry.before(lots, r, receiverKey)
	if engineSkips(r) {
		return
	}
	// A reward paid to the withdraw address is no disposal: the delegator
	// side drops exactly the reward lot of that message, with no 8949
	// line, and the receiving side holds it at the reward's basis and
	// receipt time (INF-213). Between two wallets of the rows the
	// receiving wallet holds the very lots the delegator side dropped.
	if r.isRewardMove() {
		k := key(r, lotAsset(r))
		if perWallet && r.movePair != 0 {
			e.carry.apply(lots, r, k, receiverKey)
			return
		}
		lots[k] = moveRewardLots(lots[k], r, perWallet)
		return
	}
	// An own transfer is no disposal either: the sending wallet's lots
	// move to the receiving wallet with their dates and basis.
	if perWallet && r.ownPair != 0 {
		e.carry.apply(lots, r, key(r, lotAsset(r)), receiverKey)
		return
	}
	// An NFT given away takes its lot with it.
	if giftSent(r) && r.Category == apiNFTTransfer {
		e.giveNFT(r)
		return
	}
	// A Stargaze migration mint is record-only, but the NFT keeps the
	// holder's Stargaze lot, so a later sale says where its basis is.
	if r.Category == apiNFTTransfer && r.RewardTrigger == tax.TriggerStargazeMigration && r.Direction == "in" && r.UserTag == "" {
		k := key(r, r.Asset)
		nftLots[k] = append(nftLots[k], lot{qty: decimal.NewFromInt(1), date: r.Time, basisUnknown: true, note: stargazeBasisNote})
		return
	}
	// Record-only rows describe where the user's own assets went; they
	// are neither acquisitions nor disposals. The same holds for rows the
	// user tagged as an internal transfer, a protocol deposit or spam.
	if (!r.isTaxable() && r.Category != genesisAllocation) || r.UserTag == TagInternalTransfer || r.UserTag == TagProtocolDeposit || r.UserTag == TagSpam {
		return
	}
	// An NFT trade: the NFT side here, then its coins below as any others.
	coinNote := ""
	if isNFTTrade(r.Category) {
		nk := key(r, r.Asset)
		desc := "NFT " + r.Asset
		status := nftCoinStatus(r)
		switch {
		case status == nftCoinSelf: // the NFT stays, with its lot
			coinNote = nftSelfSaleNote
		case nftBought(r):
			coinNote = nftPaidNote
			nftLots[nk] = append(nftLots[nk], nftLot(r))
		default:
			proceeds, proceedsUnknown := r.ValueUSD, r.PriceMissing
			switch {
			case status == nftCoinUnknown:
				proceeds, proceedsUnknown = decimal.Zero, true
				desc += nftCreditUnknownNote
			case r.PriceMissing:
				desc += proceedsUnknownNote
			case r.PriceUserSupplied:
				desc += userSalePriceNote
			}
			q := nftLots[nk]
			if len(q) == 0 {
				// No recorded mint/buy: this NFT's acquisition is outside our
				// view (bought elsewhere, or minted before the indexed window).
				e.out = append(e.out, Form8949Row{
					Description:     desc + basisUnknownNote,
					DateAcquired:    apiVariousDates,
					DateSold:        r.Time.UTC().Format(apiUSDateLayout),
					Proceeds:        proceeds,
					CostBasis:       decimal.Zero,
					GainLoss:        proceeds,
					LongTerm:        false,
					BasisUnknown:    true,
					ProceedsUnknown: proceedsUnknown,
				})
			} else if l := q[0]; l.basisUnknown {
				e.out = append(e.out, Form8949Row{
					Description:     desc + l.note,
					DateAcquired:    apiVariousDates,
					DateSold:        r.Time.UTC().Format(apiUSDateLayout),
					Proceeds:        proceeds,
					CostBasis:       decimal.Zero,
					GainLoss:        proceeds,
					LongTerm:        false,
					BasisUnknown:    true,
					ProceedsUnknown: proceedsUnknown,
				})
				nftLots[nk] = q[1:]
			} else {
				if l.userPriced {
					desc += userReceiptPriceNote
				}
				e.out = append(e.out, Form8949Row{
					Description:     desc + l.note,
					DateAcquired:    l.date.UTC().Format(apiUSDateLayout),
					DateSold:        r.Time.UTC().Format(apiUSDateLayout),
					Proceeds:        proceeds,
					CostBasis:       l.cost,
					GainLoss:        proceeds.Sub(l.cost),
					LongTerm:        lotLongTerm(r.Time, l),
					ProceedsUnknown: proceedsUnknown,
				})
				nftLots[nk] = q[1:]
			}
		}
		coin, ok := nftCoinLeg(r)
		if !ok {
			return
		}
		r = coin
	}

	asset := lotAsset(r)
	k := key(r, asset)
	gift := giftSent(r)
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
			dateUnknown: r.Category == genesisAllocation && r.ManualAcquiredDate == nil,
			genesis:     r.Category == genesisAllocation,
			userPriced:  r.PriceUserSupplied && r.ManualBasisUSD == nil, tie: r.tie,
		}
		if r.Category == apiReward {
			l.msgID, l.rewardWallet, l.rewardSub = r.MessageID, rowWalletKey(r), r.SubIndex
		}
		lots[k] = append(lots[k], l)
		sortLots(lots[k])

	case r.Direction == apiOut:
		if r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil {
			remaining := r.Amount
			for remaining.IsPositive() && len(lots[k]) > 0 {
				q := lots[k]
				i := e.sel.pick(q, r.Time)
				take := decimal.Min(remaining, q[i].qty)
				remaining = remaining.Sub(take)
				if take.Equal(q[i].qty) {
					lots[k] = takeLot(q, i)
				} else {
					q[i].qty = q[i].qty.Sub(take)
				}
			}
			if gift {
				e.out = append(e.out, giftLine(r, r.Amount, asset, r.Amount.String()+" "+asset+" (user-supplied basis)", r.ManualAcquiredDate.UTC().Format(apiUSDateLayout), *r.ManualBasisUSD, holdingPeriodLongTerm(r.Time, *r.ManualAcquiredDate), false))
				break
			}
			desc := r.Amount.String() + " " + asset + " (user-supplied basis/value)"
			if r.PriceMissing {
				desc += proceedsUnknownNote
			}
			desc += coinNote
			e.out = append(e.out, Form8949Row{Description: desc, DateAcquired: r.ManualAcquiredDate.UTC().Format(apiUSDateLayout), DateSold: r.Time.UTC().Format(apiUSDateLayout), Proceeds: r.ValueUSD, CostBasis: *r.ManualBasisUSD, GainLoss: r.ValueUSD.Sub(*r.ManualBasisUSD), LongTerm: holdingPeriodLongTerm(r.Time, *r.ManualAcquiredDate), ProceedsUnknown: r.PriceMissing})
			break
		}
		// disposal (incl. fee spends): consume the lots the report's method
		// picks, FIFO by default
		remaining := r.Amount
		disposalPrice := r.PriceUSD
		proceedsUnknown := r.PriceMissing
		if noProceeds(r.Category) {
			// Burned or slashed by the chain: the coins are gone for nothing.
			disposalPrice = decimal.Zero
			proceedsUnknown = false
		}
		priceNote := ""
		if proceedsUnknown {
			priceNote = proceedsUnknownNote
		} else if r.PriceUserSupplied && !noProceeds(r.Category) {
			priceNote = userSalePriceNote
		}
		if r.Category == apiSlashLoss {
			priceNote += slashLossNote
		}
		priceNote += coinNote
		for remaining.IsPositive() {
			q := lots[k]
			if len(q) == 0 {
				// no known lot at all: basis unknown
				if gift {
					e.out = append(e.out, giftLine(r, remaining, asset, remaining.String()+" "+asset+basisUnknownNote, apiVariousDates, decimal.Zero, false, true))
					break
				}
				proceeds := remaining.Mul(disposalPrice)
				e.out = append(e.out, Form8949Row{
					Description:     remaining.String() + " " + asset + basisUnknownNote + priceNote,
					DateAcquired:    apiVariousDates,
					DateSold:        r.Time.UTC().Format(apiUSDateLayout),
					Proceeds:        proceeds,
					CostBasis:       decimal.Zero,
					GainLoss:        proceeds,
					LongTerm:        false,
					BasisUnknown:    true,
					ProceedsUnknown: proceedsUnknown,
					SlashLoss:       r.Category == apiSlashLoss,
				})
				break
			}
			i := e.sel.pick(q, r.Time)
			l := q[i]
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
				// origin, so its receipt-time FMV is not a defensible basis:
				// mark it rather than silently treat it as known (INF-205).
				cost = decimal.Zero
				gain = proceeds
				desc += basisUnknownNote
			} else {
				cost = take.Mul(l.cost)
				gain = proceeds.Sub(cost)
			}
			dateAcquired := l.date.UTC().Format(apiUSDateLayout)
			if l.dateUnknown {
				dateAcquired = apiVariousDates
			}
			if gift {
				e.out = append(e.out, giftLine(r, take, asset, desc, dateAcquired, cost, lotLongTerm(r.Time, l), l.basisUnknown))
			} else {
				e.out = append(e.out, Form8949Row{
					Description:     desc + priceNote,
					DateAcquired:    dateAcquired,
					DateSold:        r.Time.UTC().Format(apiUSDateLayout),
					Proceeds:        proceeds,
					CostBasis:       cost,
					GainLoss:        gain,
					LongTerm:        lotLongTerm(r.Time, l),
					BasisUnknown:    l.basisUnknown,
					ProceedsUnknown: proceedsUnknown,
					SlashLoss:       r.Category == apiSlashLoss,
				})
			}
			remaining = remaining.Sub(take)
			if l.qty.Equal(take) {
				lots[k] = takeLot(q, i)
			} else {
				q[i].qty = l.qty.Sub(take)
			}
		}
	}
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
	// LotMethod and LotMethodSince name the report's lot method when it is
	// not FIFO, so a FIFO answer keeps its shape (lotselection.go).
	LotMethod      string `json:"lot_method,omitempty"`
	LotMethodSince string `json:"lot_method_since,omitempty"`
	// SlashLosses is the basis slashes took, absent for a wallet with none.
	// It is outside the totals above unless on_form_8949 is true.
	SlashLosses *SlashLossSummary `json:"slash_losses,omitempty"`
	// GiftsGiven is the basis of coins given away, absent for a wallet that
	// gave none. It is never in the totals above.
	GiftsGiven *GiftsGivenSummary `json:"gifts_given,omitempty"`
}

// BuildScheduleD rolls up 8949 lines into the Schedule D short/long-term totals.
// Each total adds the line cells as Write8949CSV prints them, so the printed
// 8949 lines add up to Schedule D.
func BuildScheduleD(rows []Form8949Row) ScheduleD {
	var d ScheduleD
	for _, r := range rows {
		proceeds, basis, gain := r.printed()
		if r.LongTerm {
			d.LongTermProceeds = d.LongTermProceeds.Add(proceeds)
			d.LongTermCostBasis = d.LongTermCostBasis.Add(basis)
			d.LongTermGainLoss = d.LongTermGainLoss.Add(gain)
		} else {
			d.ShortTermProceeds = d.ShortTermProceeds.Add(proceeds)
			d.ShortTermCostBasis = d.ShortTermCostBasis.Add(basis)
			d.ShortTermGainLoss = d.ShortTermGainLoss.Add(gain)
		}
	}
	d.NetGainLoss = d.ShortTermGainLoss.Add(d.LongTermGainLoss)
	return d
}

// printed is a line's proceeds, cost basis and gain in cents as the form
// prints them. The gain is printed proceeds less printed basis, column (h)
// = (d) - (e), so every printed line subtracts exactly.
func (r Form8949Row) printed() (proceeds, basis, gain decimal.Decimal) {
	proceeds, basis = r.Proceeds.Round(2), r.CostBasis.Round(2)
	return proceeds, basis, proceeds.Sub(basis)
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
	// reports, when every line names its chain, and the lot method column
	// only on a report run with a lot method other than FIFO, when every
	// line names the method that identified its lot.
	withChain, withMethod := false, false
	for _, r := range rows {
		withChain = withChain || r.ChainID != ""
		withMethod = withMethod || r.LotMethod != ""
	}
	header := []string{"Address", "Part", "Description of property", "Date acquired", "Date sold", "Proceeds (USD)", "Cost basis (USD)", "Gain or loss (USD)", "Basis unknown", "Proceeds unknown"}
	if withChain {
		header = append(header, "Chain ID")
	}
	if withMethod {
		header = append(header, "Lot method")
	}
	_ = w.Write(header)
	write := func(part string, longTerm bool) {
		for _, r := range rows {
			if r.LongTerm != longTerm {
				continue
			}
			proceeds, basis, gain := r.printed()
			rec := []string{r.Address, part, r.Description, r.DateAcquired, r.DateSold, proceeds.StringFixed(2), basis.StringFixed(2), gain.StringFixed(2), boolStr(r.BasisUnknown), boolStr(r.ProceedsUnknown)}
			if withChain {
				rec = append(rec, r.ChainID)
			}
			if withMethod {
				rec = append(rec, r.LotMethod)
			}
			_ = w.Write(rec)
		}
	}
	write("I (short-term)", false)
	write("II (long-term)", true)
	return w.Error()
}
