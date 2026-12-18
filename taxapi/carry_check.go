package taxapi

import (
	"strconv"
	"time"

	"github.com/shopspring/decimal"
)

// A lot carried between two wallets of a report, by an own transfer or a
// withdraw-address move, gives each wallet the figures the chain gave it
// only where the lots it carries, and where they land in the receiving
// wallet's queue, are the same under every order of execution the stored
// facts allow. MarkOwnTransfers pairs a carry only where that can be shown,
// and leaves every other one unpaired and marked: a wrongly unpaired,
// marked transfer comes out as with own transfers off, a wrongly paired one
// would move basis the chain never moved.
//
// The check replays the rows through both lot engines, with every lot
// keeping the facts of the row that acquired it (lotOrigin), and finds the
// places where the replay chose something the facts do not give:
//
//   - a take (a spend, a fee, a move or the sending leg of a carry) that
//     takes some lots of one acquisition date and leaves others of that
//     date, two of which the facts do not order (givenOrder). Which of them
//     goes is then the replay's choice. The lots it leaves are tainted, and
//     a carry whose own take this is, or that has already carried a lot
//     into the queue, is not paired;
//   - a take inside a stretch of rows whose order the facts do not give
//     (orderScopes: a block whose transactions have no stored order, a
//     transaction whose rows name no message or whose messages have no
//     stored index, a message whose moves name no reward row or do not
//     identify the rewards they move, rows of no transaction at one
//     instant) that the lots acquired before the stretch do not cover. The
//     take might have run before the stretch's acquisitions, so what the
//     queue holds after it is not given: its lots from the stretch on are
//     tainted, and the queue holds a doubt until a take empties it;
//   - a carry that takes a tainted lot, takes from or adds to a queue in
//     doubt, moves a reward the sending wallet holds no lot for (the
//     reward was tagged, excluded or held, or booked under another asset),
//     or whose other leg the engines pass by.
//
// MarkOwnTransfers unpairs each such carry, with order_unconfirmed or, for a
// move without its reward lot, move_not_carried, and checks again until
// nothing is left to unpair. Unpairing only removes carries, so it ends.
type carryCheck struct {
	scopes orderScopes
	// acq is, for each stretch and lot queue, the earliest acquisition date
	// of the lots the stretch adds to the queue and their quantity.
	acq map[string]scopeAcquisitions
	// late is the stretches and queues whose acquisitions are tainted when
	// they arrive.
	late  map[string]bool
	doubt map[string]decimal.Decimal
	// touched is, for each queue, the carries whose lots it holds or held.
	touched  map[string]map[int]bool
	culprits map[int]string
}

type scopeAcquisitions struct {
	first time.Time
	qty   decimal.Decimal
}

// lotOrigin is the facts of the row that acquired a lot.
type lotOrigin struct {
	chain      string
	at         time.Time
	phase      int
	hash       string
	positioned bool
	msgID      uint
	hasIndex   bool
	// txUnclear says the facts do not order the rows of the lot's
	// transaction, msgUnclear those of its message.
	txUnclear, msgUnclear bool
	manual                bool
}

func newCarryCheck(scopes orderScopes) *carryCheck {
	return &carryCheck{scopes: scopes, culprits: map[int]string{}}
}

// begin readies the check for one engine run over the rows in replay
// order, keyOf giving the queue a row's lots go to.
func (c *carryCheck) begin(rows []Row, keyOf func(Row) string) {
	if c == nil {
		return
	}
	c.acq, c.late, c.doubt, c.touched = map[string]scopeAcquisitions{}, map[string]bool{}, map[string]decimal.Decimal{}, map[string]map[int]bool{}
	for _, r := range rows {
		at, ok := checkAcquisition(r)
		if !ok {
			continue
		}
		for _, s := range c.scopes.of(r) {
			k := s + walletKeySep + keyOf(r)
			a, seen := c.acq[k]
			if !seen || at.Before(a.first) {
				a.first = at
			}
			a.qty = a.qty.Add(r.Amount)
			c.acq[k] = a
		}
	}
}

// checkAcquisition is the acquisition date of the lot a row adds to its
// queue in the lot engines, other than by a carry.
func checkAcquisition(r Row) (time.Time, bool) {
	switch {
	case engineSkips(r) || r.ownPair != 0 || r.movePair != 0:
	case r.isRewardMove():
		if r.Direction != apiOut && r.MessageID != 0 {
			return moveLot(r).date, true
		}
	case !r.isTaxable() || r.UserTag == TagInternalTransfer || r.UserTag == TagProtocolDeposit || r.UserTag == TagSpam:
	case r.Category == apiNFTSale || r.Category == apiNFTMint || r.Category == apiNFTTransfer:
	case r.Direction == "in" && r.Category != apiFee:
		if r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil {
			return *r.ManualAcquiredDate, true
		}
		return r.Time, true
	}
	return time.Time{}, false
}

// origin is the facts a lot r acquires keeps.
func (c *carryCheck) origin(r Row) *lotOrigin {
	if c == nil {
		return nil
	}
	return &lotOrigin{
		chain: r.ChainID, at: r.Time, phase: rowPhase(r), hash: r.TxHash, positioned: r.hasTxSeq,
		msgID: r.MessageID, hasIndex: r.hasMessageIndex,
		txUnclear:  r.TxHash != "" && c.scopes.txs[txRef{r.ChainID, r.TxHash}],
		msgUnclear: r.MessageID != 0 && c.scopes.msgs[msgRef{r.ChainID, r.TxHash, r.MessageID}],
		manual:     r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil,
	}
}

// stamp gives every lot of q that has no origin yet, the lots r just added
// to queue k, the facts of r, tainted where r's stretch is.
func (c *carryCheck) stamp(q []lot, r Row, k string) {
	if c == nil {
		return
	}
	var o *lotOrigin
	late := false
	for i := range q {
		if q[i].org != nil {
			continue
		}
		if o == nil {
			o = c.origin(r)
			for _, s := range c.scopes.of(r) {
				late = late || c.late[s+walletKeySep+k]
			}
		}
		q[i].org, q[i].taint = o, q[i].taint || late
	}
}

// givenOrder says whether the facts order two lots of one acquisition date
// as the replay does: lots of one row, of two phases of a block, of two
// transactions with stored positions, or of one transaction whose rows the
// facts order, by message index or inside one message.
func givenOrder(a, b *lotOrigin) bool {
	switch {
	case a == nil || b == nil:
		return false
	case a == b:
		return true
	case a.manual || b.manual || a.chain != b.chain || !a.at.Equal(b.at):
		return false
	case a.phase != b.phase:
		return true
	case a.hash == "" || b.hash == "":
		return false
	case a.hash != b.hash:
		return a.positioned && b.positioned
	case a.txUnclear:
		return false
	case a.msgID != b.msgID:
		return a.msgID != 0 && b.msgID != 0 && a.hasIndex && b.hasIndex
	}
	return !a.msgUnclear
}

// takeFront checks r taking amount from the front of queue k, whose lots
// are q. pair is the carry the take is the sending leg of, or 0.
func (c *carryCheck) takeFront(r Row, k string, q []lot, amount decimal.Decimal, pair int) {
	if c == nil {
		return
	}
	places := make([]int, len(q))
	for i := range q {
		places[i] = i
	}
	c.take(r, k, q, places, true, amount, pair)
}

// take checks r taking amount from queue k, whose lots q it takes from in
// the order of places; whole says places is all of q, front first.
func (c *carryCheck) take(r Row, k string, q []lot, places []int, whole bool, amount decimal.Decimal, pair int) {
	if c == nil || !amount.IsPositive() {
		return
	}
	remaining, last, partial := amount, -1, false
	for n, i := range places {
		if !remaining.IsPositive() {
			break
		}
		t := decimal.Min(remaining, q[i].qty)
		remaining, last, partial = remaining.Sub(t), n, t.LessThan(q[i].qty)
	}
	if last >= 0 {
		at := q[places[last]].date
		var took, left []int
		for n, i := range places {
			if !q[i].date.Equal(at) {
				continue
			}
			if n <= last {
				took = append(took, i)
			}
			if n > last || (n == last && partial) {
				left = append(left, i)
			}
		}
		split := false
		for _, x := range took {
			for _, y := range left {
				split = split || (x != y && !givenOrder(q[x].org, q[y].org))
			}
		}
		if split {
			c.blame(pair, ownUnpairedOrderUnconfirmed)
			for p := range c.touched[k] {
				c.blame(p, ownUnpairedOrderUnconfirmed)
			}
			for _, i := range left {
				q[i].taint = true
			}
		}
	}
	if pair != 0 {
		bad := c.doubt[k].IsPositive()
		for n := 0; n <= last; n++ {
			bad = bad || q[places[n]].taint
		}
		if bad {
			c.blame(pair, ownUnpairedOrderUnconfirmed)
		}
		if r.isRewardMove() && remaining.IsPositive() {
			c.blame(pair, ownUnpairedMoveNotCarried)
		}
	}
	if whole && remaining.IsPositive() && remaining.GreaterThanOrEqual(c.doubt[k]) {
		delete(c.doubt, k)
	}
	for _, s := range c.scopes.of(r) {
		a, ok := c.acq[s+walletKeySep+k]
		if !ok {
			continue
		}
		covered := !remaining.IsPositive()
		for n := 0; n <= last && covered; n++ {
			covered = q[places[n]].date.Before(a.first)
		}
		if covered {
			continue
		}
		c.doubt[k] = c.doubt[k].Add(a.qty)
		c.late[s+walletKeySep+k] = true
		for i := range q {
			if !q[i].date.Before(a.first) {
				q[i].taint = true
			}
		}
		c.blame(pair, ownUnpairedOrderUnconfirmed)
	}
}

// received checks the receiving leg in of carry pair adding lots to queue
// k from queue from.
func (c *carryCheck) received(in Row, k, from string, pair int) {
	if c == nil {
		return
	}
	if c.doubt[k].IsPositive() {
		c.blame(pair, ownUnpairedOrderUnconfirmed)
	}
	t := c.touched[k]
	if t == nil {
		t = map[int]bool{}
		c.touched[k] = t
	}
	for p := range c.touched[from] {
		t[p] = true
	}
	t[pair] = true
	if in.isRewardMove() && from != "" {
		if c.touched[from] == nil {
			c.touched[from] = map[int]bool{}
		}
		c.touched[from][pair] = true
	}
}

// unmatched marks a carry one of whose legs the engines passed by.
func (c *carryCheck) unmatched(r Row) {
	if c == nil {
		return
	}
	if r.isRewardMove() {
		c.blame(r.carryPair(), ownUnpairedMoveNotCarried)
		return
	}
	c.blame(r.carryPair(), ownUnpairedOrderUnconfirmed)
}

func (c *carryCheck) blame(pair int, reason string) {
	if pair == 0 {
		return
	}
	if _, ok := c.culprits[pair]; !ok {
		c.culprits[pair] = reason
	}
}

// orderScopes is the stretches of rows whose order the stored facts do not
// give, within which a take may have run before or after an acquisition.
type orderScopes struct {
	blocks map[blockRef]bool
	txs    map[txRef]bool
	msgs   map[msgRef]bool
	loose  map[looseRef]int
}

type blockRef struct {
	chain string
	at    int64
}

type txRef struct{ chain, hash string }

type msgRef struct {
	chain, hash string
	msg         uint
}

type looseRef struct {
	wallet, chain string
	at            int64
	phase         int
}

// scopesOf finds the stretches of rows: blocks whose transaction order is
// unconfirmed (unconfirmedBlocks) or with rows of no transaction among the
// transactions, transactions with rows that name no message besides their
// fee, beside another such row or beside rows that do, or with two or more
// messages one of whose rows has no stored index, messages whose order is
// not given in the joint calculation (orderGroups), and a wallet's rows of
// no transaction at one instant and phase.
func scopesOf(rows []Row) orderScopes {
	s := orderScopes{blocks: map[blockRef]bool{}, txs: map[txRef]bool{}, msgs: map[msgRef]bool{}, loose: map[looseRef]int{}}
	for b := range unconfirmedBlocks(rows) {
		s.blocks[blockRef{b.chain, b.at}] = true
	}
	for i, g := range orderGroups(rows, true) {
		if r := rows[i]; (g == orderMessageOpen || g == orderMessageMarked) && r.MessageID != 0 {
			s.msgs[msgRef{r.ChainID, r.TxHash, r.MessageID}] = true
		}
	}
	zero, msgs, missing := map[txRef]int{}, map[txRef]map[uint]bool{}, map[txRef]bool{}
	withTx, looseTx := map[blockRef]bool{}, map[blockRef]bool{}
	for _, r := range rows {
		if engineSkips(r) {
			continue
		}
		b := blockRef{r.ChainID, r.Time.UnixNano()}
		if r.TxHash == "" {
			s.loose[looseRef{rowWalletKey(r), r.ChainID, b.at, rowPhase(r)}]++
			if rowPhase(r) == execTransactions {
				looseTx[b] = true
			}
			continue
		}
		withTx[b] = true
		t := txRef{r.ChainID, r.TxHash}
		switch {
		case r.MessageID == 0 && r.Category != apiFee:
			zero[t]++
		case r.MessageID != 0:
			if msgs[t] == nil {
				msgs[t] = map[uint]bool{}
			}
			msgs[t][r.MessageID] = true
			missing[t] = missing[t] || !r.hasMessageIndex
		}
	}
	for b := range looseTx {
		if withTx[b] {
			s.blocks[b] = true
		}
	}
	for t, n := range zero {
		if n > 1 || len(msgs[t]) > 0 {
			s.txs[t] = true
		}
	}
	for t, m := range msgs {
		if len(m) > 1 && missing[t] {
			s.txs[t] = true
		}
	}
	return s
}

// of is the stretches r is in, by name.
func (s orderScopes) of(r Row) []string {
	var out []string
	at := r.Time.UnixNano()
	if s.blocks[blockRef{r.ChainID, at}] && (r.TxHash != "" || rowPhase(r) == execTransactions) {
		out = append(out, "b "+r.ChainID+" "+strconv.FormatInt(at, 10))
	}
	if r.TxHash == "" {
		if l := (looseRef{rowWalletKey(r), r.ChainID, at, rowPhase(r)}); s.loose[l] > 1 {
			out = append(out, "l "+l.wallet+" "+r.ChainID+" "+strconv.FormatInt(at, 10)+" "+strconv.Itoa(l.phase))
		}
		return out
	}
	if s.txs[txRef{r.ChainID, r.TxHash}] {
		out = append(out, "t "+r.ChainID+" "+r.TxHash)
	}
	if r.MessageID != 0 && s.msgs[msgRef{r.ChainID, r.TxHash, r.MessageID}] {
		out = append(out, "m "+r.ChainID+" "+r.TxHash+" "+strconv.FormatUint(uint64(r.MessageID), 10))
	}
	return out
}
