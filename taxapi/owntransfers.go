package taxapi

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Own transfers (OPS-827). A transfer between two wallets of the same report
// is the owner moving coins between their own accounts, not a disposal and
// not a receipt of new coins. With own_transfers=auto both legs are tagged
// internal_transfer and the FIFO lots move from the sending wallet to the
// receiving one with their acquisition dates and basis, so cost basis stays
// wallet by wallet (Rev. Proc. 2024-28) and follows the coins. The network
// fee of the transaction is its own row and stays a fee disposal.

const (
	apiOwnTransfers  = "own_transfers"
	apiWallets       = "wallets"
	ownTransfersAuto = "auto"
	ownTransfersOff  = "off"
	// walletKeySep joins a wallet and an asset into one lot key.
	walletKeySep = "\x00"
	// ownUnpairedOrderUnconfirmed is why the legs of an own transfer were not
	// paired: its block's transaction order is not stored yet.
	ownUnpairedOrderUnconfirmed = "order_unconfirmed"
	// ownUnpairedRewardMove is why the legs of an own transfer were not
	// paired: a wallet of the set moves a reward to a withdraw address in
	// its block.
	ownUnpairedRewardMove = "reward_move_in_block"
)

// ownTransfersFromQuery reads own_transfers: auto or off, and off when absent.
func ownTransfersFromQuery(q url.Values) (bool, error) {
	if len(q[apiOwnTransfers]) > 1 {
		return false, assetReviewInputError{fmt.Errorf("own_transfers must be supplied once")}
	}
	switch q.Get(apiOwnTransfers) {
	case "", ownTransfersOff:
		return false, nil
	case ownTransfersAuto:
		return true, nil
	}
	return false, assetReviewInputError{fmt.Errorf("own_transfers must be auto or off")}
}

// ownTransferWallets is the wallet set a single-wallet endpoint pairs own
// transfers across: the wallets parameter, which must name the address. It
// is nil when own transfers are off or the set holds only the address, so
// the endpoint reads and computes exactly as it does without the parameter.
func ownTransferWallets(q url.Values, addr string) ([]string, error) {
	on, err := ownTransfersFromQuery(q)
	if err != nil || !on {
		return nil, err
	}
	wallets := normalizedWalletScope(splitNonEmpty(q.Get(apiWallets), ","))
	if len(wallets) == 0 {
		return nil, assetReviewInputError{fmt.Errorf("own_transfers=auto needs wallets, the report's wallet set")}
	}
	named := false
	for _, w := range wallets {
		named = named || strings.EqualFold(w, strings.TrimSpace(addr))
	}
	if !named {
		return nil, assetReviewInputError{fmt.Errorf("wallets must include address")}
	}
	if len(wallets) < 2 {
		return nil, nil
	}
	return wallets, nil
}

// walletRowsForRequest is rowsForRequest for one wallet of a report. With
// own_transfers=auto and a wallets set it reads every wallet in the set and
// marks the own transfers between them, and joint is true: rows then holds
// the whole set, which the lot engines need to carry lots across, and
// rowsOfWallet picks the address's own rows.
func (s *Server) walletRowsForRequest(r *http.Request, chain, addr string, start, end time.Time) (rows []Row, joint bool, err error) {
	wallets, err := ownTransferWallets(r.URL.Query(), addr)
	if err != nil {
		return nil, false, err
	}
	if wallets == nil {
		rows, err = s.rowsForRequest(r, chain, []string{addr}, start, end)
		return rows, false, err
	}
	rows, err = s.rowsForRequest(r, chain, wallets, start, end)
	if err != nil {
		return nil, false, err
	}
	return MarkOwnTransfers(rows, wallets), true, nil
}

// rowsOfWallet is the rows read for addr.
func rowsOfWallet(rows []Row, addr string) []Row {
	addr = strings.TrimSpace(addr)
	out := make([]Row, 0, len(rows))
	for _, r := range rows {
		if strings.EqualFold(r.wallet, addr) {
			out = append(out, r)
		}
	}
	return out
}

// form8949ForWallet is addr's Form 8949. Joint rows run one engine over the
// whole wallet set, so own transfers carry their lots, and keep addr's lines.
func form8949ForWallet(rows []Row, addr string, joint bool) []Form8949Row {
	if !joint {
		form := Build8949(rows)
		for i := range form {
			form[i].Address = addr
		}
		return form
	}
	var form []Form8949Row
	for _, line := range build8949(rows, true) {
		if strings.EqualFold(line.Address, strings.TrimSpace(addr)) {
			line.Address = addr
			form = append(form, line)
		}
	}
	return form
}

// MarkOwnTransfers tags as internal_transfer both legs of every plain
// transfer from one wallet of the set to another and pairs them, so the lot
// engines move the sender's lots to the receiver. A leg pairs only with the
// other wallet's view of the same transfer: the same transaction, message,
// position, denomination, amount, sender and receiver, each wallet's row read
// for its own side. Reward moves to a withdraw address, IBC transfers, fees,
// rows the asset review flagged or the person gave a basis, excluded rows
// and rows with an unknown fee outcome are left as they are. A row the person
// tagged with anything but internal_transfer keeps its tag, and its transfer
// is not paired.
//
// A transfer pairs only where the order of its block is given at every
// level: the block's rows name one transaction, or every transaction of it
// has a stored position, and no row of the block is order unconfirmed for
// any other reason, such as a message with a move that names no reward row
// (orderGroupsOf, or a mark the row already carries). In such a block the
// lots the transfer carries depend on an order nobody stored, so both legs
// stay exactly as they are with own transfers off and carry
// OwnTransferUnpaired, ownUnpairedOrderUnconfirmed, to say why.
//
// A transfer in a block where a wallet of the set moves a reward to a
// withdraw address is not paired either, however its order is given: which
// reward lots a move takes and which lots a transfer beside it carries
// meet in one queue, so the block comes out exactly as with own transfers
// off, and both legs carry ownUnpairedRewardMove.
//
// Last it pairs the withdraw-address moves from one wallet of the set to
// another (pairRewardMoves), whose reward lots the lot engines then carry to
// the receiving wallet. A move in a block whose order is not given carries
// nothing and both its rows are marked ownUnpairedOrderUnconfirmed; a move
// in a block where an own transfer was left unpaired for a reward move
// carries nothing either and both rows are marked ownUnpairedRewardMove, so
// such a block comes out exactly as with own transfers off.
//
// Marking again gives what marking once gives: every pairing and mark an
// earlier call made is cleared first and the tag a paired leg had before is
// restored, so a leg is never both paired and marked unpaired. Rows are
// changed in place and returned.
func MarkOwnTransfers(rows []Row, wallets []string) []Row {
	for i := range rows {
		r := &rows[i]
		if r.OwnTransfer {
			r.UserTag = r.ownTag
		}
		r.OwnTransfer, r.ownPair, r.movePair, r.ownTag, r.OwnTransferUnpaired = false, 0, 0, "", ""
	}
	set := map[string]bool{}
	for _, w := range wallets {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
			set[w] = true
		}
	}
	if len(set) < 2 {
		return rows
	}
	type legKey struct {
		hash          string
		msg           uint
		sub           int
		denom, amount string
		from, to      string
	}
	outs, ins := map[legKey][]int{}, map[legKey][]int{}
	var order []legKey
	for i, r := range rows {
		from, to, wallet := strings.ToLower(r.From), strings.ToLower(r.To), strings.ToLower(r.wallet)
		if !ownTransferCandidate(r) || from == to || !set[from] || !set[to] {
			continue
		}
		k := legKey{strings.ToUpper(r.TxHash), r.MessageID, r.SubIndex, r.Denom, r.Amount.String(), from, to}
		switch {
		case r.Direction == apiOut && wallet == from:
			if len(outs[k]) == 0 && len(ins[k]) == 0 {
				order = append(order, k)
			}
			outs[k] = append(outs[k], i)
		case r.Direction == "in" && wallet == to:
			if len(outs[k]) == 0 && len(ins[k]) == 0 {
				order = append(order, k)
			}
			ins[k] = append(ins[k], i)
		}
	}
	open, moves := map[execBlock]bool{}, map[execBlock]bool{}
	for i, g := range orderGroupsOf(rows) {
		if orderMarked(g) || rows[i].OrderUnconfirmed {
			open[blockOf(rows[i])] = true
		}
		if rows[i].isRewardMove() && set[strings.ToLower(strings.TrimSpace(rows[i].wallet))] {
			moves[blockOf(rows[i])] = true
		}
	}
	walled := map[execBlock]bool{}
	pair := 0
	for _, k := range order {
		o, in := outs[k], ins[k]
		if len(o) == 0 || len(o) != len(in) {
			continue
		}
		for j := range o {
			sent, got := &rows[o[j]], &rows[in[j]]
			if lotAsset(*sent) != lotAsset(*got) || sent.exportSymbol() != got.exportSymbol() {
				continue
			}
			if !autoTaggable(*sent) || !autoTaggable(*got) {
				continue
			}
			if open[blockOf(*sent)] || open[blockOf(*got)] {
				sent.OwnTransferUnpaired, got.OwnTransferUnpaired = ownUnpairedOrderUnconfirmed, ownUnpairedOrderUnconfirmed
				continue
			}
			if moves[blockOf(*sent)] || moves[blockOf(*got)] {
				sent.OwnTransferUnpaired, got.OwnTransferUnpaired = ownUnpairedRewardMove, ownUnpairedRewardMove
				walled[blockOf(*sent)], walled[blockOf(*got)] = true, true
				continue
			}
			pair++
			for _, leg := range []*Row{sent, got} {
				leg.ownTag, leg.UserTag, leg.OwnTransfer, leg.ownPair = leg.UserTag, TagInternalTransfer, true, pair
			}
		}
	}
	pairRewardMoves(rows, set, func(sent, got *Row) bool {
		switch {
		case open[blockOf(*sent)] || open[blockOf(*got)]:
			sent.OwnTransferUnpaired, got.OwnTransferUnpaired = ownUnpairedOrderUnconfirmed, ownUnpairedOrderUnconfirmed
		case walled[blockOf(*sent)] || walled[blockOf(*got)]:
			sent.OwnTransferUnpaired, got.OwnTransferUnpaired = ownUnpairedRewardMove, ownUnpairedRewardMove
		default:
			return true
		}
		return false
	})
	return rows
}

// ownTransferCandidate reports whether a row can be one leg of an own
// transfer. A row waiting on a classification review is left alone until
// the person classifies it, as a row the asset review holds is.
func ownTransferCandidate(r Row) bool {
	return r.Category == apiTransfer && !r.isRewardMove() && r.wallet != "" && r.TxHash != "" &&
		r.Amount.IsPositive() && !r.Excluded && !r.FeeOutcomeUnknown && r.AssetIdentity == nil &&
		r.ManualBasisUSD == nil && r.ManualAcquiredDate == nil && semanticReviewReason(r) == ""
}

// autoTaggable reports whether the person's own tag leaves the row to the
// automatic one: no tag, or internal_transfer itself.
func autoTaggable(r Row) bool {
	return r.UserTag == "" || r.UserTag == TagInternalTransfer
}

// lotOrder is the order the lot engines replay rows in, a sorted copy: the
// total order of execBefore, with each row's place in it stamped as replay
// and each move's rewards as rewardSpan.
// With perWallet each wallet's rows are ordered on their own, exactly as in
// its single-wallet report, and the wallets merge by the same order. Where
// it cannot compare two wallets' rows (two transactions the index gives no
// position, or none of an earlier chain), rows of unconfirmed groups go by
// orderRank and otherwise by their own facts (rowFactsBefore), never by
// wallet address, and a receiving leg of an
// own transfer or of a reward move between two wallets of the rows
// (MarkOwnTransfers) first runs the sending wallet up to and including the
// sending leg, so the coins arrive before a later row of the receiving
// wallet spends them.
func lotOrder(rows []Row, perWallet bool) []Row {
	sorted := make([]Row, len(rows))
	copy(sorted, rows)
	for i, s := range rewardSpans(sorted) {
		sorted[i].rewardSpan = s
	}
	if !perWallet {
		sortExecution(sorted)
		for i := range sorted {
			sorted[i].replay = i
		}
		return sorted
	}
	seqs := map[string][]Row{}
	for _, r := range sorted {
		w := strings.ToLower(strings.TrimSpace(r.wallet))
		seqs[w] = append(seqs[w], r)
	}
	wallets := make([]string, 0, len(seqs))
	keys := map[string][]execKey{}
	for w := range seqs {
		wallets = append(wallets, w)
		sortExecution(seqs[w])
		keys[w] = execKeys(seqs[w])
	}
	sort.Strings(wallets)
	m := jointMerge{seqs: seqs, next: map[string]int{}, sender: map[int]string{}, sent: map[int]bool{}, busy: map[string]bool{}, out: sorted[:0]}
	for _, w := range wallets {
		for _, r := range seqs[w] {
			if r.carryPair() != 0 && r.Direction == apiOut {
				m.sender[r.carryPair()] = w
			}
		}
	}
	for {
		pick := ""
		for _, w := range wallets {
			if m.next[w] >= len(seqs[w]) {
				continue
			}
			if pick == "" || walletRowBefore(seqs[w][m.next[w]], keys[w][m.next[w]], seqs[pick][m.next[pick]], keys[pick][m.next[pick]]) {
				pick = w
			}
		}
		if pick == "" {
			for i := range m.out {
				m.out[i].replay = i
			}
			return m.out
		}
		m.step(pick)
	}
}

// pairRewardMoves pairs the two rows of each withdraw-address move from one
// wallet of the rows to another, each wallet's row read for its own side:
// the same transaction, message, position, denomination, amount, sender
// and receiver. The lot engines then carry the reward lots the sending side
// takes (takeRewardLots) to the receiving wallet with their basis, dates
// and reward identity, as an own transfer carries lots, instead of
// booking the receiver a new lot at the move's own price. Both wallets are of
// set, and carry says whether a matched move is paired. A move with no
// message changes no lot (moveRewardLots) and is not paired.
func pairRewardMoves(rows []Row, set map[string]bool, carry func(sent, got *Row) bool) {
	type moveKey struct {
		chain, hash   string
		msg           uint
		sub           int
		denom, amount string
		from, to      string
	}
	outs, ins := map[moveKey][]int{}, map[moveKey][]int{}
	var order []moveKey
	for i, r := range rows {
		from, to, wallet := strings.ToLower(r.From), strings.ToLower(r.To), strings.ToLower(strings.TrimSpace(r.wallet))
		if !r.isRewardMove() || r.MessageID == 0 || from == to || !set[from] || !set[to] || engineSkips(r) || !r.Amount.IsPositive() {
			continue
		}
		k := moveKey{r.ChainID, strings.ToUpper(r.TxHash), r.MessageID, r.SubIndex, r.Denom, r.Amount.String(), from, to}
		if len(outs[k]) == 0 && len(ins[k]) == 0 {
			order = append(order, k)
		}
		switch {
		case r.Direction == apiOut && wallet == from:
			outs[k] = append(outs[k], i)
		case r.Direction == "in" && wallet == to:
			ins[k] = append(ins[k], i)
		}
	}
	pair := 0
	for _, k := range order {
		o, in := outs[k], ins[k]
		if len(o) == 0 || len(o) != len(in) {
			continue
		}
		for j := range o {
			sent, got := &rows[o[j]], &rows[in[j]]
			if lotAsset(*sent) != lotAsset(*got) || sent.exportSymbol() != got.exportSymbol() || !carry(sent, got) {
				continue
			}
			pair++
			sent.movePair, got.movePair = pair, pair
		}
	}
}

// carryPair numbers the carry a row is one leg of: its own transfer, or,
// below zero, its reward move between two wallets of the rows.
func (r Row) carryPair() int {
	if r.ownPair != 0 {
		return r.ownPair
	}
	return -r.movePair
}

// engineSkips reports whether the lot engines pass a row by: excluded, a
// fee of unknown outcome, or an asset the review still holds.
func engineSkips(r Row) bool {
	return r.Excluded || r.FeeOutcomeUnknown || (r.AssetIdentity != nil && r.AssetDecision == nil)
}

// walletRowBefore compares the next rows of two wallets by the total order,
// leaving out what only orders one wallet's own rows: the read place of a
// transaction the index gives no position, unless both rows belong to that
// one transaction, and the read place of a row of an unconfirmed group,
// where only orderRank compares. Two rows these leave unordered go by their
// own facts (rowFactsBefore), so a lot acquired there keeps one place against
// another wallet's whichever wallet's address sorts first.
func walletRowBefore(a Row, ka execKey, b Row, kb execKey) bool {
	if ka.unplaced != 0 && kb.unplaced != 0 && ka.era == kb.era && ka.time.Equal(kb.time) && ka.phase == kb.phase {
		if ka.unplaced == 2 && kb.unplaced == 2 {
			if ka.rank != kb.rank {
				return ka.rank < kb.rank
			}
			return rowFactsBefore(a, b)
		}
		if ka.unplaced != kb.unplaced || a.TxHash == "" || a.TxHash != b.TxHash || a.ChainID != b.ChainID {
			return rowFactsBefore(a, b)
		}
		ka.firstAt, kb.firstAt = 0, 0
	}
	if ka.same(kb) {
		return false
	}
	return ka.placeBefore(kb)
}

// rowFactsBefore orders two wallets' rows that the stored order leaves
// unordered by the rows' own facts, never by wallet or read order: chain,
// transaction hash, message, position, then a sending row before a
// receiving one.
func rowFactsBefore(a, b Row) bool {
	switch ha, hb := strings.ToUpper(a.TxHash), strings.ToUpper(b.TxHash); {
	case a.ChainID != b.ChainID:
		return a.ChainID < b.ChainID
	case ha != hb:
		return ha < hb
	case a.MessageID != b.MessageID:
		return a.MessageID < b.MessageID
	case a.SubIndex != b.SubIndex:
		return a.SubIndex < b.SubIndex
	}
	return a.Direction == apiOut && b.Direction != apiOut
}

// jointMerge interleaves the wallets' row sequences for lotOrder.
type jointMerge struct {
	seqs   map[string][]Row
	next   map[string]int
	sender map[int]string
	sent   map[int]bool
	busy   map[string]bool
	out    []Row
}

// step emits wallet w's next row. A receiving leg whose sending leg has not
// run first runs the sending wallet up to that leg. When the sending wallet
// is itself waiting on w (two own transfers crossing in one block), the leg
// goes as it is and ownTransferCarry holds it until its lots arrive. Only a
// block whose order is unconfirmed lets transfers cross, and MarkOwnTransfers
// pairs none there.
func (m *jointMerge) step(w string) {
	r := m.seqs[w][m.next[w]]
	pair := r.carryPair()
	if pair != 0 && r.Direction != apiOut && !m.sent[pair] {
		if from, ok := m.sender[pair]; ok && !m.busy[from] {
			m.busy[w] = true
			for !m.sent[pair] && m.next[from] < len(m.seqs[from]) {
				m.step(from)
			}
			m.busy[w] = false
		}
	}
	m.out = append(m.out, r)
	m.next[w]++
	if pair != 0 && r.Direction == apiOut {
		m.sent[pair] = true
	}
}

// ownTransferCarry moves lots across own transfers inside one engine run.
// The two legs of a transfer share a time, so either can come first: the
// sending leg takes the lots and holds them for the receiving leg, or the
// receiving leg waits for the sending leg. Own transfers pair only in
// blocks whose order is given (MarkOwnTransfers), where lotOrder runs every
// sending leg before its receiving leg, so what a sending leg cannot take
// arrives as a receipt from outside the wallet's view. A receiving leg still
// waiting when its block ends is booked the same way, as it would be without
// own transfers.
//
// A reward move between two wallets of the rows (pairRewardMoves) is carried
// the same way: its sending leg takes the reward lots of its withdrawal
// (takeRewardLots) and the receiving wallet holds those lots, with their
// basis, acquisition dates and reward identity. What the sending side has no
// reward lot for, and a receiving leg whose sending leg never ran, is booked
// as a move to a wallet outside the rows is (moveLot).
type ownTransferCarry struct {
	sent    map[int]ownTransferSent
	waiting map[int]Row
	// block is the chain and time of the receiving legs waiting, which all
	// come from one block.
	block struct {
		chain string
		at    time.Time
	}
}

type ownTransferSent struct {
	lots  []lot
	short decimal.Decimal
}

func newOwnTransferCarry() *ownTransferCarry {
	return &ownTransferCarry{sent: map[int]ownTransferSent{}, waiting: map[int]Row{}}
}

// apply runs one leg of an own transfer or of a paired reward move against
// lots. k is the leg's own lot key and receiverKey gives the receiving
// leg's.
func (c *ownTransferCarry) apply(lots map[string][]lot, r Row, k string, receiverKey func(Row) string) {
	c.before(lots, r, receiverKey)
	c.block.chain, c.block.at = r.ChainID, r.Time
	pair := r.carryPair()
	if r.Direction == apiOut {
		var kept, taken []lot
		var short decimal.Decimal
		if r.isRewardMove() {
			kept, taken = takeRewardLots(lots[k], r, true)
			short = r.Amount
			for _, l := range taken {
				short = short.Sub(l.qty)
			}
		} else {
			kept, taken, short = takeLotsFIFO(lots[k], r.Amount)
		}
		lots[k] = kept
		sent := ownTransferSent{lots: taken, short: short}
		if in, ok := c.waiting[pair]; ok {
			delete(c.waiting, pair)
			rk := receiverKey(in)
			lots[rk] = receiveOwnLots(lots[rk], sent, in)
			return
		}
		c.sent[pair] = sent
		return
	}
	if sent, ok := c.sent[pair]; ok {
		delete(c.sent, pair)
		lots[k] = receiveOwnLots(lots[k], sent, r)
		return
	}
	c.waiting[pair] = r
}

// before closes the block of the receiving legs waiting when r is a row of
// a later block. The engines call it ahead of every row, so a waiting leg is
// booked before any row of the next block runs.
func (c *ownTransferCarry) before(lots map[string][]lot, r Row, receiverKey func(Row) string) {
	if len(c.waiting) == 0 {
		return
	}
	if r.ChainID != c.block.chain || !r.Time.Equal(c.block.at) {
		c.finish(lots, receiverKey)
	}
}

// finish books each receiving leg whose sending leg never ran, in pair
// order, as a receipt from outside the wallet's view, as it would be
// without own transfers.
func (c *ownTransferCarry) finish(lots map[string][]lot, receiverKey func(Row) string) {
	pairs := make([]int, 0, len(c.waiting))
	for p := range c.waiting {
		pairs = append(pairs, p)
	}
	sort.Ints(pairs)
	for _, p := range pairs {
		in := c.waiting[p]
		rk := receiverKey(in)
		lots[rk] = receiveOwnLots(lots[rk], ownTransferSent{short: in.Amount}, in)
	}
	c.waiting = map[int]Row{}
}

// takeLotsFIFO takes amount from the front of q, splitting the last lot it
// touches. It returns the lots left, the lots taken with their dates, basis
// and flags, and the part of amount no lot covered.
func takeLotsFIFO(q []lot, amount decimal.Decimal) (kept, taken []lot, short decimal.Decimal) {
	remaining := amount
	for remaining.IsPositive() && len(q) > 0 {
		l := q[0]
		take := decimal.Min(remaining, l.qty)
		t := l
		t.qty = take
		taken = append(taken, t)
		remaining = remaining.Sub(take)
		if take.Equal(l.qty) {
			q = q[1:]
		} else {
			q[0].qty = l.qty.Sub(take)
		}
	}
	return q, taken, remaining
}

// receiveOwnLots adds an own transfer's lots to the receiving wallet's queue
// in acquisition order (sortLots), each keeping the place it was acquired
// at. The part the sender had no lot for arrives as a
// receipt does without own transfers: at the transfer's time and price, with
// unknown basis. On a reward move it arrives as the move's own lot
// (moveLot), as without the carry.
func receiveOwnLots(q []lot, sent ownTransferSent, in Row) []lot {
	q = append(q, sent.lots...)
	switch {
	case !sent.short.IsPositive():
	case in.isRewardMove():
		l := moveLot(in)
		l.qty = sent.short
		q = append(q, l)
	default:
		q = append(q, lot{qty: sent.short, cost: in.PriceUSD, date: in.Time, basisUnknown: true, userPriced: in.PriceUserSupplied, denom: in.Denom, seq: in.replay})
	}
	sortLots(q)
	return q
}

// hasOwnTransferUnpaired reports whether any row is a leg of an own transfer
// left unpaired.
func hasOwnTransferUnpaired(rows []Row) bool {
	for _, r := range rows {
		if r.OwnTransferUnpaired != "" {
			return true
		}
	}
	return false
}

// hasOwnTransfer reports whether any row is a leg of an own transfer.
func hasOwnTransfer(rows []Row) bool {
	for _, r := range rows {
		if r.OwnTransfer {
			return true
		}
	}
	return false
}

// ownTransferText is a row's Own Transfer preview cell.
func ownTransferText(r Row) string {
	if r.OwnTransfer {
		return ownTransfersAuto
	}
	return ""
}
