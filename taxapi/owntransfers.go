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
// is not paired. Rows are changed in place and returned.
func MarkOwnTransfers(rows []Row, wallets []string) []Row {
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
			pair++
			for _, leg := range []*Row{sent, got} {
				leg.UserTag, leg.OwnTransfer, leg.ownPair = TagInternalTransfer, true, pair
			}
		}
	}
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
// total order of execBefore, with each row's place in it stamped as replay.
// With perWallet each wallet's rows are ordered on their own, exactly as in
// its single-wallet report, and the wallets merge by the same order. Where
// it cannot compare two wallets' rows (two transactions the index gives no
// position, or none of an earlier chain), the wallets take turns in address
// order, rows of unconfirmed groups by orderRank, and a receiving leg of an
// own transfer first runs the sending wallet up to and including the sending
// leg, so the coins arrive before a later row of the receiving wallet spends
// them.
func lotOrder(rows []Row, perWallet bool) []Row {
	sorted := make([]Row, len(rows))
	copy(sorted, rows)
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
			if r.ownPair != 0 && r.Direction == apiOut {
				m.sender[r.ownPair] = w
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

// walletRowBefore compares the next rows of two wallets by the total order,
// leaving out what only orders one wallet's own rows: the read place of a
// transaction the index gives no position, unless both rows belong to that
// one transaction, and the read place of a row of an unconfirmed group,
// where only orderRank compares.
func walletRowBefore(a Row, ka execKey, b Row, kb execKey) bool {
	if ka.unplaced != 0 && kb.unplaced != 0 && ka.era == kb.era && ka.time.Equal(kb.time) && ka.phase == kb.phase {
		if ka.unplaced == 2 && kb.unplaced == 2 {
			return ka.rank < kb.rank
		}
		if ka.unplaced != kb.unplaced || a.TxHash == "" || a.TxHash != b.TxHash || a.ChainID != b.ChainID {
			return false
		}
		ka.firstAt, kb.firstAt = 0, 0
	}
	if ka.same(kb) {
		return false
	}
	return ka.placeBefore(kb)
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
// goes as it is and ownTransferCarry holds it until its lots arrive.
func (m *jointMerge) step(w string) {
	r := m.seqs[w][m.next[w]]
	if r.ownPair != 0 && r.Direction != apiOut && !m.sent[r.ownPair] {
		if from, ok := m.sender[r.ownPair]; ok && !m.busy[from] {
			m.busy[w] = true
			for !m.sent[r.ownPair] && m.next[from] < len(m.seqs[from]) {
				m.step(from)
			}
			m.busy[w] = false
		}
	}
	m.out = append(m.out, r)
	m.next[w]++
	if r.ownPair != 0 && r.Direction == apiOut {
		m.sent[r.ownPair] = true
	}
}

// ownTransferCarry moves lots across own transfers inside one engine run.
// The two legs of a transfer share a time, so either can come first: the
// sending leg takes the lots and holds them for the receiving leg, or the
// receiving leg waits for the sending leg.
//
// Transfers that cross in one block can wait on each other: A sends to B
// and B sends back, and B's sending leg runs while B's own receiving leg
// still waits for A's. A sending leg that finds too few lots while a
// receiving leg of its own wallet and asset waits does not make up the
// rest: it owes it, and the coins that wallet receives across its own
// transfers pay what it owes, oldest debt first, before anything is made
// up. Only what is still owed when the block ends (or no receiving leg of
// that wallet waits any more) arrives as a receipt from outside the
// wallet's view. So a round trip ends where it began, and the units every
// wallet holds are the units the chain left, whichever leg the replay ran
// first.
type ownTransferCarry struct {
	sent    map[int]ownTransferSent
	waiting map[int]Row
	owed    []ownTransferDebt
	// block is the chain and time of the rows waiting or owed, which all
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

// ownTransferDebt is a sending leg that is still short: key is its own lot
// key, taken the lots it has taken so far and short what it still owes.
type ownTransferDebt struct {
	pair  int
	key   string
	taken []lot
	short decimal.Decimal
}

func newOwnTransferCarry() *ownTransferCarry {
	return &ownTransferCarry{sent: map[int]ownTransferSent{}, waiting: map[int]Row{}}
}

// apply runs one own-transfer leg against lots. k is the leg's own lot key
// and receiverKey gives the receiving leg's.
func (c *ownTransferCarry) apply(lots map[string][]lot, r Row, k string, receiverKey func(Row) string) {
	c.before(lots, r, receiverKey)
	c.block.chain, c.block.at = r.ChainID, r.Time
	if r.Direction == apiOut {
		kept, taken, short := takeLotsFIFO(lots[k], r.Amount)
		lots[k] = kept
		if short.IsPositive() && c.awaits(k, receiverKey) {
			c.owed = append(c.owed, ownTransferDebt{pair: r.ownPair, key: k, taken: taken, short: short})
			return
		}
		c.settle(lots, r.ownPair, ownTransferSent{lots: taken, short: short}, receiverKey)
		return
	}
	if sent, ok := c.sent[r.ownPair]; ok {
		delete(c.sent, r.ownPair)
		lots[k] = receiveOwnLots(lots[k], sent, r)
		c.repay(lots, k, receiverKey)
		return
	}
	c.waiting[r.ownPair] = r
}

// before closes the block of the legs waiting or owed when r is a row of a
// later block. The engines call it ahead of every row, so what a block
// still owes is settled before any row of the next block runs.
func (c *ownTransferCarry) before(lots map[string][]lot, r Row, receiverKey func(Row) string) {
	if len(c.owed) == 0 && len(c.waiting) == 0 {
		return
	}
	if r.ChainID != c.block.chain || !r.Time.Equal(c.block.at) {
		c.finish(lots, receiverKey)
	}
}

// awaits reports whether a receiving leg into lot key k waits for its
// sending leg.
func (c *ownTransferCarry) awaits(k string, receiverKey func(Row) string) bool {
	for _, in := range c.waiting {
		if receiverKey(in) == k {
			return true
		}
	}
	return false
}

// settle hands a sending leg's lots to its receiving leg, or holds them for
// it, and lets the receiving wallet pay what it owes from them.
func (c *ownTransferCarry) settle(lots map[string][]lot, pair int, sent ownTransferSent, receiverKey func(Row) string) {
	in, ok := c.waiting[pair]
	if !ok {
		c.sent[pair] = sent
		return
	}
	delete(c.waiting, pair)
	rk := receiverKey(in)
	lots[rk] = receiveOwnLots(lots[rk], sent, in)
	c.repay(lots, rk, receiverKey)
}

// repay pays the debts of lot key k, oldest first, from the lots k holds. A
// debt still short stays while a receiving leg into k waits; otherwise it
// is settled with what it could not take.
func (c *ownTransferCarry) repay(lots map[string][]lot, k string, receiverKey func(Row) string) {
	for {
		i := -1
		for j, d := range c.owed {
			if d.key == k {
				i = j
				break
			}
		}
		if i < 0 {
			return
		}
		d := c.owed[i]
		kept, taken, short := takeLotsFIFO(lots[k], d.short)
		lots[k] = kept
		d.taken, d.short = append(d.taken, taken...), short
		if short.IsPositive() && c.awaits(k, receiverKey) {
			c.owed[i] = d
			return
		}
		c.owed = append(c.owed[:i], c.owed[i+1:]...)
		c.settle(lots, d.pair, ownTransferSent{lots: d.taken, short: d.short}, receiverKey)
	}
}

// finish closes the block. A receiving leg whose sending leg never ran is
// booked as a receipt from outside the wallet's view, as it would be
// without own transfers, and pays its wallet's debts. Then every debt left
// is settled, oldest first, with what its wallet holds by then, and only
// the rest is made up.
func (c *ownTransferCarry) finish(lots map[string][]lot, receiverKey func(Row) string) {
	c.bookUnsent(lots, receiverKey)
	for len(c.owed) > 0 {
		d := c.owed[0]
		c.owed = c.owed[1:]
		kept, taken, short := takeLotsFIFO(lots[d.key], d.short)
		lots[d.key] = kept
		c.settle(lots, d.pair, ownTransferSent{lots: append(d.taken, taken...), short: short}, receiverKey)
	}
	c.bookUnsent(lots, receiverKey)
}

// bookUnsent books each waiting receiving leg whose sending leg has not run,
// in pair order, as a receipt from outside the wallet's view.
func (c *ownTransferCarry) bookUnsent(lots map[string][]lot, receiverKey func(Row) string) {
	owedPair := map[int]bool{}
	for _, d := range c.owed {
		owedPair[d.pair] = true
	}
	pairs := make([]int, 0, len(c.waiting))
	for p := range c.waiting {
		if !owedPair[p] {
			pairs = append(pairs, p)
		}
	}
	sort.Ints(pairs)
	for _, p := range pairs {
		in, ok := c.waiting[p]
		if !ok {
			continue
		}
		delete(c.waiting, p)
		rk := receiverKey(in)
		lots[rk] = receiveOwnLots(lots[rk], ownTransferSent{short: in.Amount}, in)
		c.repay(lots, rk, receiverKey)
	}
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
// unknown basis.
func receiveOwnLots(q []lot, sent ownTransferSent, in Row) []lot {
	q = append(q, sent.lots...)
	if sent.short.IsPositive() {
		q = append(q, lot{qty: sent.short, cost: in.PriceUSD, date: in.Time, basisUnknown: true, userPriced: in.PriceUserSupplied, denom: in.Denom, seq: in.replay})
	}
	sortLots(q)
	return q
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
