package taxapi

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Position is the open FIFO lot inventory of one asset as of a date: what the
// wallet still holds from acquisitions we saw, its cost basis, and the
// unrealized gain or loss against that day's reference price.
type Position struct {
	Asset             string          `json:"asset"`
	Denom             string          `json:"denom"`
	Quantity          decimal.Decimal `json:"quantity"`
	CostBasisUSD      decimal.Decimal `json:"cost_basis_usd"`
	BasisUnknownQty   decimal.Decimal `json:"basis_unknown_quantity"`
	MarketPriceUSD    decimal.Decimal `json:"market_price_usd"`
	MarketValueUSD    decimal.Decimal `json:"market_value_usd"`
	UnrealizedGainUSD decimal.Decimal `json:"unrealized_gain_usd"`
	PriceMissing      bool            `json:"price_missing"`
	Lots              int             `json:"lots"`
	OldestLot         string          `json:"oldest_lot,omitempty"`
}

// positionAsset is the asset positions key a row's lots by: its export
// symbol, else its denom.
func positionAsset(r Row) string {
	if asset := r.exportSymbol(); asset != "" {
		return asset
	}
	return r.Denom
}

// BuildPositions replays the same FIFO Form 8949 uses and reports what is
// left. priceAt returns the reference price for a denom on the as-of date.
func BuildPositions(rows []Row, asOf time.Time, priceAt func(denom string) (decimal.Decimal, bool)) []Position {
	return buildPositions(rows, asOf, priceAt, false, "")
}

// buildPositions is BuildPositions. With perWallet it replays every wallet's
// lots apart, carries own transfers between them as Form 8949 does, and
// reports the open lots of wallet alone. Own transfers are paired on the
// rows up to asOf alone (MarkOwnTransfers), so a row after asOf never
// changes a position as of asOf.
func buildPositions(rows []Row, asOf time.Time, priceAt func(denom string) (decimal.Decimal, bool), perWallet bool, wallet string) []Position {
	return positionsAsOf(rows, asOf, perWallet).positions(wallet, priceAt)
}

// positionsAsOf is the positions engine buildPositions reads, with every
// row up to asOf replayed, so one engine gives each wallet's positions.
func positionsAsOf(rows []Row, asOf time.Time, perWallet bool) *enginePositions {
	cut := make([]Row, 0, len(rows))
	for _, r := range rows {
		if !r.Time.After(asOf) {
			cut = append(cut, r)
		}
	}
	if perWallet {
		seen := map[string]bool{}
		var wallets []string
		for _, r := range cut {
			if w := rowWalletKey(r); !seen[w] {
				seen[w] = true
				wallets = append(wallets, w)
			}
		}
		cut = MarkOwnTransfers(cut, wallets)
	}
	e := newEnginePositions(perWallet)
	for _, r := range lotOrder(cut, perWallet) {
		e.step(r)
	}
	e.close()
	return e
}

// enginePositions is the positions lot engine, run one row at a time in
// replay order (step) and ended by close, as engine8949 is.
type enginePositions struct {
	perWallet bool
	lots      map[string][]lot
	denoms    map[string]string
	carry     *ownTransferCarry
}

func newEnginePositions(perWallet bool) *enginePositions {
	return &enginePositions{perWallet: perWallet, lots: map[string][]lot{}, denoms: map[string]string{}, carry: newOwnTransferCarry()}
}

func (e *enginePositions) key(r Row) string {
	if e.perWallet {
		return strings.ToLower(r.wallet) + walletKeySep + positionAsset(r)
	}
	return positionAsset(r)
}

func (e *enginePositions) receiverKey(in Row) string { return e.key(in) }

func (e *enginePositions) close() { e.carry.close(e.lots, e.receiverKey) }

// step replays one row.
func (e *enginePositions) step(r Row) {
	lots, denoms, perWallet, receiverKey := e.lots, e.denoms, e.perWallet, e.receiverKey
	e.carry.before(lots, r, receiverKey)
	if engineSkips(r) {
		return
	}
	// A reward move takes exactly the reward lot to the withdraw address
	// at its basis and receipt time, as in Form 8949, and between two
	// wallets of the rows the receiving wallet holds the lots taken.
	if r.isRewardMove() {
		k := e.key(r)
		denoms[k] = r.Denom
		if perWallet && r.movePair != 0 {
			e.carry.apply(lots, r, k, receiverKey)
			return
		}
		lots[k] = moveRewardLots(lots[k], r, perWallet)
		return
	}
	if perWallet && r.ownPair != 0 {
		k := e.key(r)
		denoms[k] = r.Denom
		e.carry.apply(lots, r, k, receiverKey)
		return
	}
	if (!r.isTaxable() && r.Category != genesisAllocation) || r.UserTag == TagInternalTransfer || r.UserTag == TagProtocolDeposit || r.UserTag == TagSpam {
		return
	}
	if r.Category == apiNFTSale || r.Category == apiNFTMint {
		return
	}
	k := e.key(r)
	denoms[k] = r.Denom
	switch {
	case r.Direction == "in" && r.Category != apiFee:
		// An acquisition with no USD price has no receipt-time value to
		// stand on, so its basis is unknown, as in Form 8949.
		cost, acquired, unknown := r.PriceUSD, r.Time, basisUnknownForRow(r) || r.PriceMissing
		if r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil && r.Amount.IsPositive() {
			cost, acquired, unknown = r.ManualBasisUSD.DivRound(r.Amount, 64), *r.ManualAcquiredDate, false
		}
		l := lot{qty: r.Amount, cost: cost, date: acquired, basisUnknown: unknown, denom: r.Denom, tie: r.tie,
			dateUnknown: r.Category == genesisAllocation && r.ManualAcquiredDate == nil, genesis: r.Category == genesisAllocation}
		if r.Category == apiReward {
			l.msgID, l.rewardWallet, l.rewardSub = r.MessageID, rowWalletKey(r), r.SubIndex
		}
		// A backdated acquisition joins the queue at its acquisition
		// date, as in Form 8949, so FIFO takes the same lot in both.
		lots[k] = append(lots[k], l)
		sortLots(lots[k])
	case r.Direction == apiOut:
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
	}
}

// positions is the open lots of wallet (every lot without perWallet), one
// position per asset, priced by priceAt.
func (e *enginePositions) positions(wallet string, priceAt func(denom string) (decimal.Decimal, bool)) []Position {
	lots, denoms := e.lots, e.denoms
	prefix := ""
	if e.perWallet {
		prefix = strings.ToLower(strings.TrimSpace(wallet)) + walletKeySep
	}
	assets := make([]string, 0, len(lots))
	for k := range lots {
		if len(lots[k]) > 0 && strings.HasPrefix(k, prefix) {
			assets = append(assets, k)
		}
	}
	sort.Strings(assets)
	out := make([]Position, 0, len(assets))
	for _, k := range assets {
		out = append(out, positionOf(strings.TrimPrefix(k, prefix), denoms[k], lots[k], priceAt))
	}
	return out
}

// positionOf is the position of one queue of open lots of asset, priced in
// denom by priceAt. Every field follows from denom, the number of lots,
// their quantity, the quantity of unknown basis, the exact basis of the
// rest and the first lot's date (positionText).
func positionOf(asset, denom string, q []lot, priceAt func(denom string) (decimal.Decimal, bool)) Position {
	p := Position{Asset: asset, Denom: denom, Lots: len(q)}
	for i, l := range q {
		p.Quantity = p.Quantity.Add(l.qty)
		if l.basisUnknown {
			p.BasisUnknownQty = p.BasisUnknownQty.Add(l.qty)
		} else {
			p.CostBasisUSD = p.CostBasisUSD.Add(l.qty.Mul(l.cost))
		}
		if i == 0 {
			p.OldestLot = l.date.UTC().Format(apiDateLayout)
		}
		if l.dateUnknown {
			p.OldestLot = ""
		}
	}
	if price, ok := priceAt(denom); ok {
		p.MarketPriceUSD = price.Round(8)
		p.MarketValueUSD = p.Quantity.Mul(price).Round(2)
		p.UnrealizedGainUSD = p.Quantity.Sub(p.BasisUnknownQty).Mul(price).Sub(p.CostBasisUSD).Round(2)
	} else {
		p.PriceMissing = true
	}
	p.CostBasisUSD = p.CostBasisUSD.Round(2)
	return p
}

// GET /positions?address=&chain=&date=YYYY-MM-DD&format=csv|json
func (s *Server) handlePositions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	addr := strings.TrimSpace(q.Get(apiAddress))
	if addr == "" {
		http.Error(w, apiAddressRequired, http.StatusBadRequest)
		return
	}
	chain := chainParam(q.Get(apiChain))
	asOf := dateParam(q.Get(apiDate), nowUTC())
	// Load the wallet's whole history, not just up to the as-of date, so the
	// caller can pass the same asset_decisions a full report carries even when
	// some flagged receipts fall after the as-of date. BuildPositions applies
	// the date cut itself.
	// buildPositions pairs own transfers on the rows up to the as-of date
	// alone, so the rows are read unmarked.
	rows, wallets, err := s.reportWalletRows(r, chain, addr, time.Time{}, nowUTC().AddDate(0, 0, 1))
	if err != nil {
		writeTaxError(w, err)
		return
	}
	day := asOf.UTC().Format(apiDateLayout)
	positions := buildPositions(rows, asOf.AddDate(0, 0, 1), s.positionPrice(chain, day), wallets != nil, addr)
	if q.Get(apiFormat) == apiCSV {
		w.Header().Set(apiContentType, apiCSVContentType)
		w.Header().Set(apiContentDisposition, "attachment; filename=positions.csv")
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{apiAddress, "as_of", apiAsset, apiDenom, "quantity", "cost_basis_usd", "basis_unknown_quantity", "market_price_usd", "market_value_usd", "unrealized_gain_usd", apiPriceMissing, "lots", "oldest_lot"})
		for _, p := range positions {
			_ = cw.Write([]string{addr, day, spreadsheetLabel(p.Asset), p.Denom, p.Quantity.String(), p.CostBasisUSD.StringFixed(2), p.BasisUnknownQty.String(), p.MarketPriceUSD.String(), p.MarketValueUSD.StringFixed(2), p.UnrealizedGainUSD.StringFixed(2), boolStr(p.PriceMissing), itoa(p.Lots), p.OldestLot})
		}
		cw.Flush()
		return
	}
	note := "Open lots from acquisitions seen in the indexed history, FIFO, per wallet. Coins acquired in blocks not yet indexed (see index_coverage and GET /index-coverage) or before cosmoshub-4 genesis are not represented."
	if eras := s.legacyEras(chain); eras.active() {
		note = fmt.Sprintf("Open lots from acquisitions seen in the indexed history, FIFO, per wallet, across the Cosmos Hub restarts from %s (%s) on. Coins acquired in blocks not yet indexed (see index_coverage and GET /index-coverage) or before %s are not represented.", eras.earliest().ChainID, dayString(eras.earliest().Start), eras.earliest().ChainID)
		if eras.inReports(hub1ChainID) {
			note += " Hub 1 genesis holdings are opening lots, not income. Without a genesis decision their basis and acquisition date are unknown; oldest_lot is empty if any remaining lot has an unknown date."
		}
	}
	writeJSON(w, map[string]any{
		apiAddress: addr, apiChain: publicChain(chain), "as_of": day, apiMethodologyVersion: MethodologyVersion,
		apiNote:          note + " Quantity with basis_unknown arrived from outside our view (a plain transfer or IBC receipt) and is valued but has no cost basis here. Staked, unbonding and protocol-held coins stay in quantity because delegating is not a disposal; the liquid, staked and unbonding split is on /balances.",
		"positions":      positions,
		"index_coverage": s.periodCoverage(time.Time{}, asOf.AddDate(0, 0, 1)),
	})
}

func itoa(n int) string { return decimal.NewFromInt(int64(n)).String() }

// positionPrice is a position's market price: the reference price on day for
// the denom, through its trace base first, and none for a flagged denom.
func (s *Server) positionPrice(chain, day string) func(denom string) (decimal.Decimal, bool) {
	meta := s.oracle.Denoms(chain)
	return func(denom string) (decimal.Decimal, bool) {
		if s.labelDenom(chain, meta, denom).flagged() {
			return decimal.Zero, false
		}
		base, _ := s.resolveBaseDenom(denom)
		if p, ok := s.oracle.PriceAt(chain, base, day); ok {
			return decimal.NewFromFloat(p), true
		}
		if p, ok := s.oracle.PriceAt(chain, denom, day); ok {
			return decimal.NewFromFloat(p), true
		}
		return decimal.Zero, false
	}
}
