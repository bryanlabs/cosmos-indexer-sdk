package taxapi

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// The coins of an NFT trade.
//
// An nft_sale or nft_mint row names the NFT and the trade's price, but not the
// coins the wallet itself paid or received: a marketplace pays the seller the
// price less its fee and the royalty, a buyer can get part of a royalty back,
// a reserve auction is paid from a bid escrowed days earlier, one message
// can mint several NFTs for one payment, and someone else can pay.
//
// nftCoinRows sets each row's amount at read time to the coins the chain
// moved for it, from the message's coin_spent and coin_received events,
// without changing stored rows. When that is not simply the wallet paying the
// price, the row's detail says what it is under nftCoinKey, and the price
// stays readable under nftPriceKey. nftCoinLeg then gives the lot engines the
// coin side of the row as a row of its own.

const (
	nftCoinKey  = "nft_coin"
	nftPriceKey = "nft_price"
	nftPayerKey = "nft_paid_by"
	// nftReturnedKey is the part of an escrowed bid the sale paid back to the
	// wallet, in base units.
	nftReturnedKey = "nft_returned"
)

const (
	// nftCoinEscrow: the wallet's own bid, escrowed in an earlier message,
	// paid. The deposit is record-only, so the coins are spent here.
	nftCoinEscrow = "escrow"
	// nftCoinEarlier: a plain transfer to the marketplace, already a
	// disposal when it was sent, paid.
	nftCoinEarlier = "earlier_transfer"
	// nftCoinOtherRow: another row of the wallet in the same message is the
	// payment.
	nftCoinOtherRow = "other_row"
	// nftCoinOtherAddress: another address paid.
	nftCoinOtherAddress = "other_address"
	// nftCoinSelf: the wallet sold to itself. The NFT does not change hands
	// and the row's amount is the fees the sale cost.
	nftCoinSelf = "self"
	// nftCoinUnknown: the chain's record does not settle what the wallet
	// paid or received.
	nftCoinUnknown = "not_established"
)

const (
	nftPaidNote          = " (paid for an NFT)"
	nftSelfSaleNote      = " (fees on an NFT sold to the same wallet)"
	nftPaidByOtherNote   = " (paid for by another address)"
	nftNoPriceNote       = " (no USD price on the purchase date, basis unknown)"
	nftPaidUnknownNote   = " (what the wallet paid is not established on chain, basis unknown)"
	nftCreditUnknownNote = " (what the wallet received is not established on chain, proceeds unknown)"
)

func isNFTTrade(category string) bool { return category == apiNFTSale || category == apiNFTMint }

// nftCoinStatus is what nftCoinRows recorded for the row, empty when the
// wallet itself paid or received the row's amount in the trade.
func nftCoinStatus(r Row) string {
	if !isNFTTrade(r.Category) || !strings.Contains(r.Detail, nftCoinKey) {
		return ""
	}
	return detailValue(r.Detail, nftCoinKey)
}

// nftBought reports whether an NFT trade row brings the NFT to the wallet.
func nftBought(r Row) bool { return r.Category == apiNFTMint || r.Direction != apiOut }

// nftCoinDirection is the direction the row's coins move: against the NFT on
// an NFT trade, and empty when no coins of the wallet moved for it. It is
// the row's own direction on every other row.
func nftCoinDirection(r Row) string {
	if !isNFTTrade(r.Category) {
		return r.Direction
	}
	switch nftCoinStatus(r) {
	case "", nftCoinEscrow, nftCoinSelf:
	default:
		return ""
	}
	switch {
	case !r.Amount.IsPositive():
		return ""
	case nftBought(r):
		return apiOut
	}
	return "in"
}

// nftCoinLeg is the coin side of an NFT trade as a row the fungible lot
// engines read: the coins a buyer paid leave the wallet's lots at their value,
// and the coins a seller received open a lot at theirs. It is false when no
// coins of the wallet moved for the row.
func nftCoinLeg(r Row) (Row, bool) {
	dir := nftCoinDirection(r)
	if dir == "" || !isNFTTrade(r.Category) {
		return Row{}, false
	}
	leg := r
	leg.Direction, leg.UserTag = dir, ""
	if dir == "in" {
		// A review decision on a sale states the basis of what was sold,
		// not of the coins received for it.
		leg.ManualBasisUSD, leg.ManualAcquiredDate = nil, nil
	}
	return leg, true
}

// nftImportRow is the row a tax-software import gets for r: the coin side of
// an NFT trade, which those imports record, and every other row as it is. It
// is false for a trade that moved no coins of the wallet, whose payment is
// either another row of the import or not the wallet's. A free mint keeps its
// row.
func nftImportRow(r Row) (Row, bool) {
	if !isNFTTrade(r.Category) || (nftCoinStatus(r) == "" && !r.Amount.IsPositive()) {
		return r, true
	}
	dir := nftCoinDirection(r)
	if dir == "" {
		return r, false
	}
	if dir != r.Direction {
		r.Direction, r.From, r.To = dir, r.To, r.From
	}
	if r.UserTag != TagInternalTransfer {
		// Form 8949 gives no other tag on an NFT trade a meaning, and one on
		// its coins would.
		r.UserTag = ""
	}
	return r, true
}

// nftLot is the lot a purchase or mint opens: the value paid is its basis.
func nftLot(r Row) lot {
	l := lot{qty: decimal.NewFromInt(1), cost: r.ValueUSD, date: r.Time, userPriced: r.PriceUserSupplied}
	switch status := nftCoinStatus(r); {
	case status == nftCoinUnknown:
		l.basisUnknown, l.note = true, nftPaidUnknownNote
	case r.PriceMissing && r.Amount.IsPositive():
		l.basisUnknown, l.note = true, nftNoPriceNote
	case status == nftCoinOtherAddress:
		l.note = nftPaidByOtherNote
	}
	if l.basisUnknown {
		l.cost = decimal.Zero
	}
	return l
}

// bankMove is one coin of one coin_spent (Received false) or coin_received
// event, as "<amount><denom>".
type bankMove struct {
	MessageID uint
	Address   string
	Coin      string
	Received  bool
}

// bankMoves reads the coin_spent and, with received, the coin_received events
// of the messages ids. Attributes are read per event and in index order. Each
// amount pairs with the address next to it: the bank module writes the
// address first, events a contract's message re-emits carry their attributes
// sorted with the amount first, and a legacy event can merge several pairs.
func (s *Server) bankMoves(ids []uint, received bool) ([]bankMove, error) {
	type attribute struct {
		MessageID uint
		EventID   uint
		Type      string
		Key       string
		Value     string
	}
	types, keys := []string{"coin_spent"}, []string{"spender", apiAmount}
	if received {
		types, keys = append(types, ledgerCoinReceived), append(keys, "receiver")
	}
	var out []bankMove
	for start := 0; start < len(ids); start += receiptEvidenceBatch {
		end := min(start+receiptEvidenceBatch, len(ids))
		var attrs []attribute
		if err := s.db.Raw(`
SELECT me.message_id, me.id AS event_id, et.type, k.key, a.value
FROM message_events me
JOIN message_event_types et ON et.id = me.message_event_type_id AND et.type IN ?
JOIN LATERAL (SELECT message_event_attribute_key_id, value, index FROM message_event_attributes WHERE message_event_id = me.id OFFSET 0) a ON true
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id AND k.key IN ?
WHERE me.message_id IN ?
ORDER BY me.message_id, me.id, a.index`, types, keys, ids[start:end]).Scan(&attrs).Error; err != nil {
			return nil, fmt.Errorf("coin movement evidence batch %d/%d: %w", start/receiptEvidenceBatch+1, (len(ids)+receiptEvidenceBatch-1)/receiptEvidenceBatch, err)
		}
		var lastEvent uint
		var address, amount string
		for _, a := range attrs {
			if a.EventID != lastEvent {
				lastEvent, address, amount = a.EventID, "", ""
			}
			if a.Key == apiAmount {
				amount = a.Value
			} else {
				address = a.Value
			}
			if address == "" || amount == "" {
				continue
			}
			for _, coin := range strings.Split(amount, ",") {
				if coin = strings.TrimSpace(coin); coin != "" {
					out = append(out, bankMove{a.MessageID, address, coin, a.Type == ledgerCoinReceived})
				}
			}
			address, amount = "", ""
		}
	}
	return out, nil
}

// splitCoin splits "<amount><denom>".
func splitCoin(coin string) (decimal.Decimal, string, bool) {
	n := strings.IndexFunc(coin, func(c rune) bool { return c < '0' || c > '9' })
	if n <= 0 {
		return decimal.Decimal{}, "", false
	}
	v, err := decimal.NewFromString(coin[:n])
	return v, coin[n:], err == nil
}

// nftMessage is what the chain and the stored rows say of one message with an
// NFT trade.
type nftMessage struct {
	// net is each address's coins received less spent, by denom.
	net map[string]map[string]decimal.Decimal
	// mints counts the stored nft_mint rows, whoever owns them.
	mints int
}

func nftMessages(moves []bankMove) map[uint]*nftMessage {
	out := map[uint]*nftMessage{}
	for _, m := range moves {
		amount, denom, ok := splitCoin(m.Coin)
		if !ok {
			continue
		}
		if !m.Received {
			amount = amount.Neg()
		}
		msg := out[m.MessageID]
		if msg == nil {
			msg = &nftMessage{net: map[string]map[string]decimal.Decimal{}}
			out[m.MessageID] = msg
		}
		if msg.net[m.Address] == nil {
			msg.net[m.Address] = map[string]decimal.Decimal{}
		}
		msg.net[m.Address][denom] = msg.net[m.Address][denom].Add(amount)
	}
	return out
}

// otherPayer is the one ordinary account other than addr that paid coins of
// denom (of any denom when it is empty) in the message, and what it paid. It
// is false when there is none, more than one, or it paid in several denoms.
func (m *nftMessage) otherPayer(addr, denom string) (payer, paidDenom string, paid decimal.Decimal, ok bool) {
	for a, coins := range m.net {
		if a == addr || contractAddress(a) {
			continue
		}
		for d, v := range coins {
			if !v.IsNegative() || (denom != "" && d != denom) {
				continue
			}
			if ok {
				return "", "", decimal.Decimal{}, false
			}
			payer, paidDenom, paid, ok = a, d, v.Neg(), true
		}
	}
	return payer, paidDenom, paid, ok
}

// movesNoCoins are the categories whose rows name coins the wallet neither
// spent nor received in the row's message: stake moved between validators or
// into a queue, share records and NFTs.
var movesNoCoins = map[string]bool{
	"undelegate": true, "redelegate": true, "cancel_unbonding": true, "tokenize_shares": true, "redeem_shares": true,
	"share_record": true, "unbonding_complete": true, apiNFTTransfer: true, "nft_burn": true, apiSlashLoss: true,
}

// nftBid is a payment of the wallet to a marketplace before a trade.
type nftBid struct {
	ID                              uint
	MessageID                       uint
	Category, ToAddr, Amount, Denom string
	Detail                          string
	Timestamp                       time.Time
}

// nftCoinRow reports whether nftCoinRows settles e for addr.
func nftCoinRow(e tax.TaxableEvent, addr string) bool {
	return isNFTTrade(e.Category) && e.MessageID != 0 && (e.ToAddr == addr || (e.FromAddr == addr && e.Category == apiNFTSale))
}

// applyNFTCoins sets the amount of every NFT trade row of addr to the coins
// the chain moved for it. messages holds each message's evidence and bids the
// earlier marketplace payments of addr, newest first.
//
// The coins of a trade are what the wallet's balance changed by in the
// message, less what its other rows of the message already account for.
// Several trades of one kind in a message share them by their prices, the
// last taking the rounding.
func applyNFTCoins(addr string, events []tax.TaxableEvent, messages map[uint]*nftMessage, bids []nftBid) []tax.TaxableEvent {
	type side struct {
		msg   uint
		denom string
	}
	other := map[side]decimal.Decimal{}
	ownOut := map[side]decimal.Decimal{}
	trades := map[side][]int{}
	var order []side
	for i, e := range events {
		if nftCoinRow(e, addr) {
			k := side{e.MessageID, e.Denom}
			if len(trades[k]) == 0 {
				order = append(order, k)
			}
			trades[k] = append(trades[k], i)
			continue
		}
		if e.MessageID == 0 || movesNoCoins[e.Category] || e.FromAddr == e.ToAddr {
			continue
		}
		v, err := decimal.NewFromString(e.Amount)
		if err != nil {
			continue
		}
		k := side{e.MessageID, e.Denom}
		if eventDirection(e, addr) == apiOut {
			v = v.Neg()
			if tax.Category(e.Category).Taxable() {
				ownOut[k] = ownOut[k].Sub(v)
			}
		}
		other[k] = other[k].Add(v)
	}
	if len(order) == 0 {
		return events
	}
	out := append([]tax.TaxableEvent(nil), events...)
	usedBid := map[uint]bool{}
	for _, k := range order {
		idx := trades[k]
		m := messages[k.msg]
		if m == nil {
			m = &nftMessage{}
		}
		if k.denom == "" {
			settleFreeMints(addr, out, idx, m)
			continue
		}
		moved := m.net[addr][k.denom].Sub(other[k])
		sold, bought, self := 0, 0, 0
		price := decimal.Zero
		for _, i := range idx {
			e := events[i]
			switch {
			case e.Category == apiNFTSale && e.FromAddr == e.ToAddr:
				self++
			case e.Category == apiNFTSale && e.FromAddr == addr:
				sold++
			default:
				bought++
			}
			v, err := decimal.NewFromString(e.Amount)
			if err != nil {
				v = decimal.Zero
			}
			price = price.Add(v)
		}
		unsettled := func() {
			for _, i := range idx {
				out[i] = withNFTCoin(out[i], nftCoinUnknown, "", "")
			}
		}
		switch {
		case price.IsZero() && moved.IsZero():
			// Given away for nothing.
		case !price.IsPositive(), len(m.net) == 0, sold > 0 && (bought > 0 || self > 0), self > 0 && len(idx) > 1:
			unsettled()
		case self > 0:
			// Selling to itself costs the wallet the fees alone.
			if moved.IsPositive() {
				unsettled()
				continue
			}
			out[idx[0]] = withNFTCoin(out[idx[0]], nftCoinSelf, moved.Neg().String(), "")
		case sold > 0:
			if !moved.IsPositive() || moved.GreaterThan(price) {
				unsettled()
				continue
			}
			shareNFTCoins(out, idx, moved, price, "")
		case moved.IsNegative():
			paid := moved.Neg()
			if e := events[idx[0]]; paid.LessThan(price) && nftSaleKind(e) == "auction" {
				// Part of the price from an earlier bid and part paid now
				// cannot be told from a royalty returned.
				unsettled()
				continue
			}
			shareNFTCoins(out, idx, paid, price, "")
		case ownOut[k].GreaterThanOrEqual(price) && moved.IsZero():
			for _, i := range idx {
				out[i] = withNFTCoin(out[i], nftCoinOtherRow, "", "")
			}
		case len(idx) == 1:
			settleEarlierPayment(addr, out, idx[0], m, moved, price, bids, usedBid)
		default:
			unsettled()
		}
	}
	return out
}

// settleFreeMints settles mints of addr that cost it nothing. When the
// message made this one NFT and one other account paid for it, the row takes
// that payment as its price. Several mints another account paid for together,
// or a payer that cannot be told, leave the price not established.
func settleFreeMints(addr string, out []tax.TaxableEvent, idx []int, m *nftMessage) {
	paidByOther := false
	for a, coins := range m.net {
		if a == addr || contractAddress(a) {
			continue
		}
		for _, v := range coins {
			paidByOther = paidByOther || v.IsNegative()
		}
	}
	if !paidByOther {
		return
	}
	payer, denom, paid, ok := m.otherPayer(addr, "")
	for _, i := range idx {
		if out[i].Category != apiNFTMint {
			continue
		}
		if ok && len(idx) == 1 && m.mints == 1 {
			out[i] = withNFTCoin(out[i], nftCoinOtherAddress, paid.String(), payer)
			out[i].Denom = denom
			continue
		}
		out[i] = withNFTCoin(out[i], nftCoinUnknown, "", "")
	}
}

// settleEarlierPayment settles a purchase its own message did not charge to
// the wallet. moved is zero, or a royalty the sale returned to the wallet.
// The wallet's own bid for the same amount pays it, else the one other
// account the message charged.
func settleEarlierPayment(addr string, out []tax.TaxableEvent, i int, m *nftMessage, moved, price decimal.Decimal, bids []nftBid, used map[uint]bool) {
	e := out[i]
	if b, ok := matchNFTBid(e, bids, used); ok && moved.LessThan(price) {
		used[b.ID] = true
		if b.Category == string(tax.CategoryProtocolDeposit) {
			out[i] = withNFTCoin(e, nftCoinEscrow, price.Sub(moved).String(), "")
			if moved.IsPositive() {
				out[i].Detail = setDetail(out[i].Detail, nftReturnedKey, moved.String())
			}
			return
		}
		if moved.IsZero() {
			out[i] = withNFTCoin(e, nftCoinEarlier, "", "")
			return
		}
	}
	if payer, _, paid, ok := m.otherPayer(addr, e.Denom); ok && moved.IsZero() && paid.LessThanOrEqual(price) {
		out[i] = withNFTCoin(e, nftCoinOtherAddress, "", payer)
		return
	}
	out[i] = withNFTCoin(e, nftCoinUnknown, "", "")
}

// matchNFTBid is the bid that paid for the purchase e: the same amount and
// denom, before it, to the same contract, and for the same token when the
// bid names one. An escrowed bid comes before a plain transfer.
func matchNFTBid(e tax.TaxableEvent, bids []nftBid, used map[uint]bool) (nftBid, bool) {
	contract := detailValue(e.Detail, "contract")
	collection, token, _ := strings.Cut(e.Asset, "/")
	match := func(b nftBid) bool {
		if used[b.ID] || b.Amount != e.Amount || b.Denom != e.Denom || b.Timestamp.After(e.Timestamp) || b.MessageID == e.MessageID {
			return false
		}
		to := detailValue(b.Detail, "contract")
		if b.Category == apiTransfer {
			return contract != "" && (to == contract || b.ToAddr == contract)
		}
		if id := detailValue(b.Detail, "token_id"); id != "" {
			return id == token && detailValue(b.Detail, "collection") == collection
		}
		return contract != "" && to == contract
	}
	for _, category := range []string{string(tax.CategoryProtocolDeposit), apiTransfer} {
		for _, b := range bids {
			if b.Category == category && match(b) {
				return b, true
			}
		}
	}
	return nftBid{}, false
}

func nftSaleKind(e tax.TaxableEvent) string { return detailValue(e.Detail, "sale") }

// shareNFTCoins splits moved base units over the trades idx by their prices.
func shareNFTCoins(out []tax.TaxableEvent, idx []int, moved, price decimal.Decimal, status string) {
	left := moved
	for n, i := range idx {
		share := left
		if n < len(idx)-1 {
			v, _ := decimal.NewFromString(out[i].Amount)
			share = moved.Mul(v).Div(price).Floor()
		}
		left = left.Sub(share)
		if status == "" && share.String() == out[i].Amount {
			continue
		}
		out[i] = withNFTCoin(out[i], status, share.String(), "")
	}
}

// withNFTCoin is e with the coins the wallet moved for it (its own amount
// when amount is empty), the trade's price when that differs, and status.
func withNFTCoin(e tax.TaxableEvent, status, amount, payer string) tax.TaxableEvent {
	if status != "" {
		e.Detail = setDetail(e.Detail, nftCoinKey, status)
	}
	if payer != "" {
		e.Detail = setDetail(e.Detail, nftPayerKey, payer)
	}
	if amount != "" && amount != e.Amount {
		if e.Amount != "" {
			e.Detail = setDetail(e.Detail, nftPriceKey, e.Amount+e.Denom)
		}
		e.Amount = amount
	}
	return e
}

// setDetail is the detail JSON with key set to value.
func setDetail(detail, key, value string) string {
	m := map[string]any{}
	if detail != "" && (json.Unmarshal([]byte(detail), &m) != nil || m == nil) {
		m = map[string]any{"detail": detail}
	}
	m[key] = value
	data, _ := json.Marshal(m)
	return string(data)
}

// nftReturned is the part of an escrowed bid the sale paid back, in the row's
// display units, or zero.
func nftReturned(r Row) decimal.Decimal {
	back, err := decimal.NewFromString(detailValue(r.Detail, nftReturnedKey))
	price, _, ok := splitCoin(detailValue(r.Detail, nftPriceKey))
	if err != nil || !ok || !price.GreaterThan(back) {
		return decimal.Zero
	}
	return r.Amount.Mul(back).DivRound(price.Sub(back), 18)
}

// nftCoinRows is the read-time correction loadWalletRows applies.
func (s *Server) nftCoinRows(chain, addr string, events []tax.TaxableEvent) ([]tax.TaxableEvent, error) {
	if s.nftCoinsOff {
		return events, nil
	}
	var ids, free []uint
	contracts := []string{""}
	seen := map[uint]bool{}
	for _, e := range events {
		if !nftCoinRow(e, addr) || seen[e.MessageID] {
			continue
		}
		seen[e.MessageID] = true
		ids = append(ids, e.MessageID)
		if c := detailValue(e.Detail, "contract"); c != "" && !slices.Contains(contracts, c) {
			contracts = append(contracts, c)
		}
		if e.Denom == "" {
			free = append(free, e.MessageID)
		}
	}
	if len(ids) == 0 {
		return events, nil
	}
	moves, err := s.bankMoves(ids, true)
	if err != nil {
		return nil, err
	}
	messages := nftMessages(moves)
	if err := s.countNFTMints(free, addr, messages); err != nil {
		return nil, err
	}
	// Bids are read only for the few purchases their own message leaves
	// unpaid.
	var bids []nftBid
	seenDenom := map[string]bool{}
	for _, e := range applyNFTCoins(addr, events, messages, nil) {
		if !nftCoinRow(e, addr) || e.Category != apiNFTSale || e.ToAddr != addr || seenDenom[e.Denom] {
			continue
		}
		if status := detailValue(e.Detail, nftCoinKey); status != nftCoinUnknown && status != nftCoinOtherAddress {
			continue
		}
		seenDenom[e.Denom] = true
		part, err := s.nftBids(chain, addr, e.Denom, contracts)
		if err != nil {
			return nil, err
		}
		bids = append(bids, part...)
	}
	return applyNFTCoins(addr, events, messages, bids), nil
}

// countNFTMints counts the stored mints of the messages ids that charged an
// ordinary account other than addr.
func (s *Server) countNFTMints(ids []uint, addr string, messages map[uint]*nftMessage) error {
	var ask []uint
	for _, id := range ids {
		if m := messages[id]; m != nil {
			if _, _, _, ok := m.otherPayer(addr, ""); ok {
				ask = append(ask, id)
			}
		}
	}
	return inChunks(ask, func(chunk []uint) error {
		var rows []struct {
			MessageID uint
			N         int
		}
		if err := s.db.Raw(`
SELECT message_id, count(*) AS n
FROM (SELECT message_id, category FROM taxable_events WHERE message_id IN ? OFFSET 0) e
WHERE category = ? GROUP BY message_id`, chunk, apiNFTMint).Scan(&rows).Error; err != nil {
			return fmt.Errorf("nft mint count: %w", err)
		}
		for _, r := range rows {
			messages[r.MessageID].mints = r.N
		}
		return nil
	})
}

// nftBids reads the payments of denom addr made to marketplaces: its escrowed
// bids and its transfers to contracts, newest first. They can be older than
// the period being read.
func (s *Server) nftBids(chain, addr, denom string, contracts []string) ([]nftBid, error) {
	var bids []nftBid
	if err := s.scopedTaxEvents(chain).
		Select("taxable_events.id, taxable_events.message_id, taxable_events.category, taxable_events.to_addr, taxable_events.amount, taxable_events.denom, taxable_events.detail, taxable_events.timestamp").
		Where("taxable_events.from_addr = ? AND taxable_events.denom = ?", addr, denom).
		Where("taxable_events.category = ? OR (taxable_events.category = ? AND taxable_events.to_addr IN ?)", string(tax.CategoryProtocolDeposit), apiTransfer, contracts).
		Order("taxable_events.timestamp DESC, taxable_events.id DESC").
		Scan(&bids).Error; err != nil {
		return nil, fmt.Errorf("nft bids: %w", err)
	}
	return bids, nil
}
