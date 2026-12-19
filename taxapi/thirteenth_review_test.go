package taxapi

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// The thirteenth review found three more orders the carry check's rules
// missed. The check now decides by replaying every order the chain allows
// (order_oracle.go); the rules left in MarkOwnTransfers only refuse early.
// Each finding below is shown twice: with the check, the carry is unpaired
// or comes out the same in every order, and with the check swapped out
// (only the early refusals left) the same rows pair the carry, so the
// result comes from the replay and from no rule.

// withoutCheck runs f with the carry check swapped out.
func withoutCheck(f func()) {
	saved := checkCarries
	checkCarries = func([]Row) {}
	defer func() { checkCarries = saved }()
	f()
}

// Finding 1: A's reward at 5 in positioned transaction P and a receipt of
// unknown basis in positioned transaction A, P before A, share a block with
// transaction Z, which has no stored position. A then sends one ATOM to B,
// which sells it for 9. The chain spends P's reward first, so wherever the
// transfer is paired B's basis is 5; read A first, the report's replay runs
// A's receipt first, which is no order the chain allows, and the transfer is
// unpaired.
func TestThirteenthReviewPositionedOrderBesideAnUnpositionedTransaction(t *testing.T) {
	a, h := ownWalletA, ownDay1
	p, q, z := ownReward(a, h, 1, 5, 1), ownLeg(a, ownOutside, a, "A", h, 1, 5), ownReward(a, h, 1, 5, 3)
	p.TxHash, q.MessageID = "P", 2
	z.TxHash, z.Symbol, z.Denom = "Z", "Z", "uz"
	paired := 0
	for _, read := range [][]Row{{p, q, z}, {q, p, z}, {z, q, p}, {q, z, p}, {p, z, q}, {z, p, q}} {
		label := read[0].TxHash + read[1].TxHash + read[2].TxHash
		rows, f := twelfthSale(t, label, read...)
		if hasOwnTransfer(rows) {
			paired++
			if !f.CostBasis.Equal(d(5)) || !f.GainLoss.Equal(d(4)) {
				t.Fatalf("%s: paired with B's sale %+v, want basis 5", label, f)
			}
			continue
		}
		for _, r := range rows {
			if r.TxHash == "T" && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
				t.Fatalf("%s: %s marked %q", label, r.Direction, r.OwnTransferUnpaired)
			}
		}
	}
	if paired == 0 {
		t.Fatal("no read order pairs the transfer")
	}
	withoutCheck(func() {
		if rows, f := twelfthSale(t, "without the check", q, p, z); !hasOwnTransfer(rows) || f.CostBasis.Equal(d(5)) {
			t.Fatalf("the early refusals alone should pair the transfer with the wrong basis: paired %v, %+v", hasOwnTransfer(rows), f)
		}
	})
}

// thirteenthSales is finding 2's and 3's history: A's reward at 5 (two
// years old in finding 3) goes to B in transaction T, and in transaction S
// B gets a backdated receipt at 2 and sells one for 9 (finding 2), or with
// a recent reward at 2 sells one for 4 and one for 9 (finding 3), in two
// messages with stored indexes in the order given by idx, or none when idx
// is negative.
func thirteenthSales(two bool, idx int) []Row {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u, v := h.Add(time.Minute), h.Add(time.Hour)
	p, q := ownReward(a, h, 1, 5, 1), ownReward(b, h, 1, 2, 2)
	x, y := ownLeg(a, a, b, "T", u, 1, 4), ownLeg(b, a, b, "T", u, 1, 4)
	c, old := d(2), h.AddDate(-2, 0, 0)
	m := ownLeg(b, ownOutside, b, "S", v, 1, 4)
	m.ManualBasisUSD, m.ManualAcquiredDate = &c, &old
	sale := ownSale(b, v, 1, 9)
	sale.TxHash = "S"
	if two {
		p.Time = old
		m = ownSale(b, v, 1, 4)
		m.TxHash, m.MessageID = "S", 8
	}
	m.hasMessageIndex, sale.hasMessageIndex = idx >= 0, idx >= 0
	m.MessageIndex, sale.MessageIndex = idx, 1-idx
	rows := []Row{p, x, y, m, sale}
	if two {
		rows = append(rows, q)
	}
	return rows
}

// Findings 2 and 3: with the two messages of S in either stored order the
// transfer is paired and B's gains follow that order; with no stored
// order, B's gains differ between the two (7 or 4 with the backdated
// receipt; long term -1 and short term 7, or 4 and 2, with the two sales),
// so the transfer is unpaired and marked, and B's lines are those of a
// report with own transfers off.
func TestThirteenthReviewLaterUnorderedRowsUnpairAnEarlierCarry(t *testing.T) {
	for _, two := range []bool{false, true} {
		gains := map[string]bool{}
		for _, idx := range []int{0, 1} {
			rows := MarkOwnTransfers(thirteenthSales(two, idx), ownTwoWallets())
			if !rows[1].OwnTransfer || !rows[2].OwnTransfer {
				t.Fatalf("two sales %v, order %d: the transfer should be paired", two, idx)
			}
			gains[fmt.Sprint(form8949ForWallet(rows, ownWalletB, true))] = true
		}
		if len(gains) != 2 {
			t.Fatalf("two sales %v: the two orders give B the same lines", two)
		}
		rows := MarkOwnTransfers(thirteenthSales(two, -1), ownTwoWallets())
		for _, r := range rows[1:3] {
			if r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
				t.Fatalf("two sales %v, no order: %s paired %v, marked %q", two, r.Direction, r.OwnTransfer, r.OwnTransferUnpaired)
			}
			if s := scopesOf(rows); len(s.of(r)) > 0 {
				t.Fatalf("two sales %v: the leg itself sits in an unordered stretch %v", two, s.of(r))
			}
		}
		off := thirteenthSales(two, -1)
		if a, b := walletText(rows, ownWalletB, true), walletText(rowsOfWallet(off, ownWalletB), ownWalletB, false); a != b {
			t.Fatalf("two sales %v: B with own transfers on:\n%s\non its own:\n%s", two, a, b)
		}
		withoutCheck(func() {
			if rows := MarkOwnTransfers(thirteenthSales(two, -1), ownTwoWallets()); !rows[1].OwnTransfer {
				t.Fatalf("two sales %v: the early refusals alone should pair the transfer", two)
			}
		})
	}
}

// Finding 4: A and B get rewards at 5 and 2 in one block of transactions
// with no stored position, A sends its coin to B, and B sells one three
// days later. A position the day after the transfer is the same whether or
// not the later sale is read. Which of B's two coins of that block is first
// in B's queue rests on an order the chain does not give, so a later sale
// of one would take either basis: the carry is not kept on its day
// (fifteenth review, finding 1), with or without the sale.
func TestThirteenthReviewPositionIgnoresLaterSale(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u := h.Add(time.Minute)
	rows := []Row{ownReward(a, h, 1, 5, 1), ownReward(b, h, 1, 2, 2), ownLeg(a, a, b, "T", u, 1, 4), ownLeg(b, a, b, "T", u, 1, 4), ownSale(b, h.AddDate(0, 0, 3), 1, 9)}
	var want Position
	for _, n := range []int{4, 5} {
		marked := MarkOwnTransfers(append([]Row(nil), rows[:n]...), ownTwoWallets())
		if hasOwnTransfer(marked) || marked[2].OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
			t.Fatalf("with %d rows: the carry should be unpaired as order_unconfirmed, got paired=%v mark=%q", n, hasOwnTransfer(marked), marked[2].OwnTransferUnpaired)
		}
		got := ownPositionOf(marked, h.AddDate(0, 0, 1), b)
		if n == 4 {
			want = got
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("with %d rows B's position %+v, with 4 %+v", n, got, want)
		}
	}
}

// thirteenthGenerated is every random history the earlier rounds' read
// order and conservation properties use, by name.
func thirteenthGenerated(seed int64) map[string]struct {
	rows    []Row
	wallets []string
} {
	type hist = struct {
		rows    []Row
		wallets []string
	}
	rng := rand.New(rand.NewSource(seed))
	c, j := randomMoveChain(rng), randomJointChain(rng)
	b, h := randomNetBlock(rng, rng.Intn(2) == 0), randomNetBlock(rng, true)
	tw, tww := twelfthHistories(seed)
	cr, cw := compat762History(seed)
	return map[string]hist{
		"moveChain":   {append([]Row(nil), c.rows...), c.wallets},
		"jointChain":  {append([]Row(nil), j.rows...), j.wallets},
		"netBlock":    {append(append([]Row(nil), b.start...), b.block...), b.wallets},
		"storedBlock": {append(append([]Row(nil), h.start...), h.block...), h.wallets},
		"twelfth":     {tw, tww},
		"compat762":   {cr, cw},
	}
}

// Finding 4 as a property: positions as of a date never change when rows
// after it are added, for every wallet of every random history and every
// block time in it.
func TestThirteenthReviewPositionsIgnoreLaterRows(t *testing.T) {
	price := func(string) (decimal.Decimal, bool) { return d(10), true }
	var checked atomic.Int64
	runNetBlocks(t, thirteenthSeeds(300), func(seed int64, _ *netStats) string {
		for name, hist := range thirteenthGenerated(seed) {
			rows := append([]Row(nil), hist.rows...)
			markOrderUnconfirmed(rows)
			marked := MarkOwnTransfers(append([]Row(nil), rows...), hist.wallets)
			times := map[time.Time]bool{}
			for _, r := range rows {
				times[r.Time] = true
			}
			for at := range times {
				var before []Row
				for _, r := range rows {
					if !r.Time.After(at) {
						before = append(before, r)
					}
				}
				markedBefore := MarkOwnTransfers(append([]Row(nil), before...), hist.wallets)
				all, cut, unmarked := positionsAsOf(marked, at, true), positionsAsOf(markedBefore, at, true), positionsAsOf(rows, at, true)
				for _, w := range hist.wallets {
					a, c, u := all.positions(w, price), cut.positions(w, price), unmarked.positions(w, price)
					if fmt.Sprint(a) != fmt.Sprint(c) || fmt.Sprint(u) != fmt.Sprint(c) {
						return fmt.Sprintf("%s: %s as of %s\nwith later rows %+v\nunmarked %+v\nwithout %+v", name, w, at, a, u, c)
					}
					checked.Add(1)
				}
			}
		}
		return ""
	})
	t.Logf("%d positions checked", checked.Load())
}

// enumerateOrders lists every order of n's rows, up to limit; ok is false
// past it.
func enumerateOrders(n *orderNode, limit int) (out [][]int, ok bool) {
	switch {
	case n.tooMany:
		return nil, false
	case len(n.alts) > 0:
		for _, a := range n.alts {
			o, fine := enumerateOrders(a, limit-len(out))
			if !fine {
				return nil, false
			}
			out = append(out, o...)
		}
		return out, len(out) <= limit
	case len(n.kids) == 0:
		return [][]int{append([]int(nil), n.rows...)}, true
	}
	kids := make([][][]int, len(n.kids))
	for j, k := range n.kids {
		o, fine := enumerateOrders(k, limit)
		if !fine {
			return nil, false
		}
		kids[j] = o
	}
	done := make([]bool, len(n.kids))
	var walk func(prefix []int, left int) bool
	walk = func(prefix []int, left int) bool {
		if left == 0 {
			if len(out) == limit {
				return false
			}
			out = append(out, append([]int(nil), prefix...))
			return true
		}
		for j := range n.kids {
			if done[j] {
				continue
			}
			ready := true
			for _, p := range n.after[j] {
				ready = ready && done[p]
			}
			if !ready {
				continue
			}
			done[j] = true
			for _, o := range kids[j] {
				if !walk(append(prefix, o...), left-1) {
					return false
				}
			}
			done[j] = false
		}
		return true
	}
	return out, walk(nil, len(n.kids))
}

// brutePrice prices some denoms and not others, so a position's pricing
// denom shows in its market fields as well as its Denom.
func brutePrice(denom string) (decimal.Decimal, bool) {
	if len(denom)%3 == 0 {
		return decimal.Zero, false
	}
	return decimal.NewFromInt(int64(len(denom))).Add(decimal.New(37, -2)), true
}

// bruteRun runs fresh lot engines over rows in the order given and writes
// the report's outputs with none of the carry check's helpers: each row's
// Form 8949 lines as the engine stamps them, printed whole, each queue of
// keys as its wallet's position JSON under brutePrice, how many carries
// the engines could not carry whole, and the engines' state after the last
// row (bruteState).
func bruteRun(rows []Row, keys map[string]bool, ties bool) (lines map[int]string, pos map[string]string, marks int, state string) {
	e, p := newEngine8949(true), newEnginePositions(true)
	lines = map[int]string{}
	for seq, r := range rows {
		if ties {
			r.tie = lotTie{seq: seq}
		}
		n := len(e.out)
		e.step(r)
		e.stamp()
		if len(e.out) > n {
			lines[r.oracleID] = fmt.Sprintf("%+v", e.out[n:])
		}
		p.step(r)
	}
	state = bruteState(e, p)
	e.close()
	p.close()
	pos = map[string]string{}
	for k := range keys {
		wallet, asset, _ := strings.Cut(k, walletKeySep)
		for _, x := range p.positions(wallet, brutePrice) {
			if x.Asset == asset {
				b, _ := json.Marshal(x)
				pos[k] = string(b)
			}
		}
	}
	return lines, pos, len(e.carry.failed) + len(p.carry.failed), state
}

// bruteState writes every lot, waiting leg and mark the two engines hold,
// field by field, each lot's tie by its rank among the ties they hold.
func bruteState(e *engine8949, p *enginePositions) string {
	var seqs []int
	addLots := func(q []lot) {
		for _, l := range q {
			seqs = append(seqs, l.tie.seq)
		}
	}
	for _, c := range []*ownTransferCarry{e.carry, p.carry} {
		for _, s := range c.sent {
			addLots(s.lots)
		}
		for _, w := range c.waiting {
			seqs = append(seqs, w.tie.seq)
		}
	}
	for _, m := range []map[string][]lot{e.lots, e.nftLots, p.lots} {
		for _, q := range m {
			addLots(q)
		}
	}
	sort.Ints(seqs)
	rank := map[int]int{}
	for _, s := range seqs {
		if _, ok := rank[s]; !ok {
			rank[s] = len(rank)
		}
	}
	lotText := func(q []lot) string {
		var b strings.Builder
		for _, l := range q {
			fmt.Fprintf(&b, "[%s %s %d %t %t %t %d %q %d %q %d %d %t]", l.qty, l.cost, l.date.UnixNano(), l.manual, l.basisUnknown, l.userPriced, l.msgID, l.rewardWallet, l.rewardSub, l.denom, l.tie.unit, rank[l.tie.seq], l.carried)
		}
		return b.String()
	}
	var out []string
	for name, m := range map[string]map[string][]lot{"lots": e.lots, "nft": e.nftLots, "positions": p.lots} {
		for k, q := range m {
			if len(q) > 0 {
				out = append(out, name+" "+k+" "+lotText(q))
			}
		}
	}
	for k, d := range p.denoms {
		out = append(out, "denom "+k+" "+d)
	}
	for name, c := range map[string]*ownTransferCarry{"8949": e.carry, "positions": p.carry} {
		for pair, reason := range c.failed {
			out = append(out, fmt.Sprintf("%s failed %d %s", name, pair, reason))
		}
		for pair, s := range c.sent {
			out = append(out, fmt.Sprintf("%s sent %d %s %s %s", name, pair, lotText(s.lots), s.short, s.from))
		}
		for pair, w := range c.waiting {
			out = append(out, fmt.Sprintf("%s waiting %d %d %d %d", name, pair, w.oracleID, w.tie.unit, rank[w.tie.seq]))
		}
		out = append(out, fmt.Sprintf("%s block %s %d", name, c.block.chain, c.block.at.UnixNano()))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// bruteLimit is how many orders bruteReplay lists, past the 20,160 of the
// fourteenth review's split-receipt history.
const bruteLimit = 25000

// bruteReplay is ownOracle.replay by listing every order chainOrders allows
// and replaying each one from scratch, judged on the report's whole outputs
// from the ordinary engines (bruteRun), not on the check's own texts: safe
// when every row and queue gives the same figures in every order, or in
// every order the same with the carries paired as with none, every order
// ends in one state (bruteState), and the report's own figures are those
// figures, or the same with the carries as with none where every order
// gives them so.
// ok is false past limit orders.
func bruteReplay(o *ownOracle, rows []Row, nodes map[string]bool, limit int) (safe, ok bool, orders int) {
	var on, off []Row
	keys := map[string]bool{}
	for i := range rows {
		if nodes[o.node[i]] {
			on, off = append(on, rows[i]), append(off, o.off[i])
			keys[strings.ToLower(rows[i].wallet)+walletKeySep+positionAsset(rows[i])] = true
		}
	}
	lines, pos, _, _ := bruteRun(lotOrder(rows, true), keys, false)
	offLines, offPos, _, _ := bruteRun(lotOrder(o.offRows(rows), true), keys, false)
	live := func(i int) bool { return !lotInert(on[i]) || !lotInert(off[i]) }
	var blocks [][][]int
	total := 1
	for _, b := range chainOrders(on) {
		if b = pruneNode(b, live); b == nil {
			continue
		}
		listed, fine := enumerateOrders(b, limit)
		if !fine || total*len(listed) > limit {
			return false, false, 0
		}
		total *= len(listed)
		blocks = append(blocks, listed)
	}
	type seen struct {
		first, report, reportOff string
		varies, differs          bool
	}
	rowsSeen, posSeen := map[int]*seen{}, map[string]*seen{}
	note := func(v *seen, a, b string) {
		v.varies = v.varies || a != v.first
		v.differs = v.differs || a != b
	}
	states := map[string]bool{}
	pick := make([]int, len(blocks))
	for {
		var x, y []Row
		for b, listed := range blocks {
			for _, i := range listed[pick[b]] {
				x, y = append(x, on[i]), append(y, off[i])
			}
		}
		a, ap, marks, state := bruteRun(x, keys, true)
		b, bp, _, _ := bruteRun(y, keys, true)
		if marks > 0 {
			return false, true, total
		}
		states[state] = true
		for _, r := range x {
			id := r.oracleID
			if rowsSeen[id] == nil {
				rowsSeen[id] = &seen{first: a[id], report: lines[id], reportOff: offLines[id]}
			}
			note(rowsSeen[id], a[id], b[id])
		}
		for k := range keys {
			if posSeen[k] == nil {
				posSeen[k] = &seen{first: ap[k], report: pos[k], reportOff: offPos[k]}
			}
			note(posSeen[k], ap[k], bp[k])
		}
		k := len(pick) - 1
		for ; k >= 0; k-- {
			if pick[k]++; pick[k] < len(blocks[k]) {
				break
			}
			pick[k] = 0
		}
		if k < 0 {
			break
		}
	}
	if len(states) > 1 {
		return false, true, total
	}
	judged := func(v *seen) bool {
		if v.varies && v.differs {
			return false
		}
		return !v.varies && v.report == v.first || !v.differs && v.report == v.reportOff
	}
	for _, v := range rowsSeen {
		if !judged(v) {
			return false, true, total
		}
	}
	for _, v := range posSeen {
		if !judged(v) {
			return false, true, total
		}
	}
	return true, true, total
}

// The replay's merging of states is exact: on every component of every
// random history whose orders can be listed, it gives the verdict that
// replaying each order the model allows from scratch gives. The carries are
// those the early refusals leave, before the check unpairs any.
func TestThirteenthReviewReplayMatchesEveryOrder(t *testing.T) {
	compared, unsafe, skipped, multi := 0, 0, 0, 0
	for seed := int64(0); seed < thirteenthSeeds(400); seed++ {
		for name, hist := range thirteenthGenerated(seed) {
			rows := append([]Row(nil), hist.rows...)
			markOrderUnconfirmed(rows)
			withoutCheck(func() { MarkOwnTransfers(rows, hist.wallets) })
			o := newOwnOracle(rows, assetClasses(rows))
			if len(o.pairs) == 0 {
				continue
			}
			all := map[int]bool{}
			for _, p := range o.pairs {
				all[p] = true
			}
			with := o.withCarries(all)
			lines, pos, _ := oracleActual(with)
			offLines, offPos, _ := oracleActual(o.offRows(with))
			for _, c := range o.components(all) {
				dp, trip := o.replay(with, c.nodes, lines, pos, offLines, offPos)
				brute, listed, orders := bruteReplay(o, with, c.nodes, bruteLimit)
				if trip || !listed {
					skipped++
					continue
				}
				compared++
				if orders > 1 {
					multi++
				}
				if !dp {
					unsafe++
				}
				if dp != brute {
					t.Fatalf("seed %d %s: carries %v: replay says %v, every order %v (%d orders)", seed, name, c.pairs, dp, brute, orders)
				}
			}
		}
	}
	t.Logf("%d components compared (%d with more than one order, %d unsafe), %d past the listing bound", compared, multi, unsafe, skipped)
	if compared < 200 || unsafe == 0 || unsafe == compared || multi < compared/4 {
		t.Fatalf("too few cases: %d compared, %d with more than one order, %d unsafe", compared, multi, unsafe)
	}
}

// chainOrders as a definition, on a block small enough to list by hand:
// positioned transactions P and A keep their order, transaction Z and a
// row of no transaction run anywhere among them, and each transaction runs
// whole with its fee first. Of the 4!/2 orders of four pieces with P before
// A, every one is listed once.
func TestThirteenthReviewChainOrdersListsTheAllowedOrders(t *testing.T) {
	a, h := ownWalletA, ownDay1
	p, q, z, loose := ownReward(a, h, 1, 5, 1), ownLeg(a, ownOutside, a, "A", h, 1, 5), ownReward(a, h, 1, 5, 3), ownReward(a, h, 1, 1, 0)
	p.TxHash, q.MessageID, z.TxHash, loose.TxHash = "P", 2, "Z", ""
	fee := ownFee(a, "P", h)
	rows := positioned([]Row{z, loose, q, p, fee}, "P", "A")
	nodes := chainOrders(rows)
	if len(nodes) != 1 {
		t.Fatalf("%d blocks", len(nodes))
	}
	orders, ok := enumerateOrders(nodes[0], 1000)
	if !ok {
		t.Fatal("too many orders")
	}
	seen := map[string]bool{}
	for _, o := range orders {
		var names []string
		for _, i := range o {
			names = append(names, rows[i].TxHash+"/"+rows[i].Category)
		}
		s := strings.Join(names, " ")
		if seen[s] {
			t.Fatalf("listed twice: %s", s)
		}
		seen[s] = true
		if strings.Index(s, "P/fee") > strings.Index(s, "P/reward") || strings.Index(s, "P/reward") > strings.Index(s, "A/transfer") || strings.Index(s, "P/reward") != strings.Index(s, "P/fee")+len("P/fee ") {
			t.Fatalf("an order the chain does not allow: %s", s)
		}
	}
	if len(orders) != 12 {
		keys := make([]string, 0, len(seen))
		for k := range seen {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("%d orders, want 12:\n%s", len(orders), strings.Join(keys, "\n"))
	}
}

// The check's cost: every random history of the earlier rounds, each also
// spread over several days (fourteenthSpread), and histories made of up to
// 64 of them in a row, marked with the check and timed, with how often a
// bound stopped a replay.
func TestThirteenthReviewCarryCheckCost(t *testing.T) {
	type tally struct {
		histories, carried, tripped int
		rows                        int
		slowest                     time.Duration
	}
	by := map[string]*tally{}
	replays0, trips0 := oracleStats.replays.Load(), oracleStats.trips.Load()
	for seed := int64(0); seed < thirteenthSeeds(1000); seed++ {
		hists := map[string]fourteenthHist{}
		for name, h := range thirteenthGenerated(seed) {
			hists[name] = fourteenthHist{h.rows, h.wallets}
		}
		for name, h := range fourteenthSpread(seed) {
			hists["spread "+name] = h
		}
		for name, hist := range hists {
			tl := by[name]
			if tl == nil {
				tl = &tally{}
				by[name] = tl
			}
			rows := append([]Row(nil), hist.rows...)
			markOrderUnconfirmed(rows)
			before := oracleStats.trips.Load()
			start := time.Now()
			MarkOwnTransfers(rows, hist.wallets)
			if d := time.Since(start); d > tl.slowest {
				tl.slowest = d
			}
			tl.histories++
			if hasOwnTransfer(rows) {
				tl.carried++
			}
			if oracleStats.trips.Load() > before {
				tl.tripped++
			}
			if len(rows) > tl.rows {
				tl.rows = len(rows)
			}
		}
	}
	names := make([]string, 0, len(by))
	for n := range by {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		tl := by[n]
		t.Logf("%-12s %d histories, %d with a carry kept, %d with a bound tripped, largest %d rows, slowest %s", n, tl.histories, tl.carried, tl.tripped, tl.rows, tl.slowest)
	}
	t.Logf("%d replays, %d stopped by a bound (since the test binary started: states %d, downsets %d, choices %d, steps %d)", oracleStats.replays.Load()-replays0, oracleStats.trips.Load()-trips0, oracleStats.by[tripStates].Load(), oracleStats.by[tripDownsets].Load(), oracleStats.by[tripChoices].Load(), oracleStats.by[tripSteps].Load())
	for _, n := range []int{1, 8, 64} {
		var rows []Row
		set := map[string]bool{}
		var wallets []string
		for k := 0; k < n; k++ {
			tw, tww := twelfthHistories(int64(k))
			for _, r := range tw {
				r.Time = r.Time.AddDate(0, 0, 7*k)
				if r.ManualAcquiredDate != nil {
					at := r.ManualAcquiredDate.AddDate(0, 0, 7*k)
					r.ManualAcquiredDate = &at
				}
				rows = append(rows, r)
			}
			for _, w := range tww {
				if !set[w] {
					set[w] = true
					wallets = append(wallets, w)
				}
			}
		}
		markOrderUnconfirmed(rows)
		replays, trips := oracleStats.replays.Load(), oracleStats.trips.Load()
		start := time.Now()
		MarkOwnTransfers(rows, wallets)
		t.Logf("%d histories in a row: %d rows, %d wallets, marked in %s, %d replays, %d stopped by a bound, carries kept %v", n, len(rows), len(wallets), time.Since(start), oracleStats.replays.Load()-replays, oracleStats.trips.Load()-trips, hasOwnTransfer(rows))
	}
}

// thirteenthSeeds is n, or the THIRTEENTH_SEEDS override for profiling.
func thirteenthSeeds(n int64) int64 {
	if v, err := strconv.ParseInt(os.Getenv("THIRTEENTH_SEEDS"), 10, 64); err == nil {
		return v
	}
	return n
}

// A bound never samples: in each of seven blocks A gets two coins at
// different prices in two transactions with no stored position, sends all
// fourteen out of the set in a positioned transaction, gets one more coin
// and sends it to B in a positioned transaction. Every order of the blocks
// ends in one state, the fourteen lots gone whatever their order, so
// listing every order says the transfer is safe, but the order of each
// block's two lots gives 128 states before they leave, past
// oracleMaxStates, so the check stops and the transfer is unpaired and
// marked rather than judged on the states it kept.
func TestThirteenthReviewBoundRefusesWithoutSampling(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	var rows []Row
	for k := 0; k < 7; k++ {
		at := ownDay1.Add(time.Duration(k) * time.Hour)
		for j := int64(0); j < 2; j++ {
			r := ownLeg(a, ownOutside, a, fmt.Sprintf("R%d%d", k, j), at, 1, int64(k+1)+10*j)
			rows = append(rows, r)
		}
	}
	rows = append(rows, ownLeg(a, a, ownOutside, "O", ownDay1.Add(8*time.Hour), 14, 4), ownLeg(a, ownOutside, a, "R8", ownDay1.Add(9*time.Hour), 1, 50))
	u := ownDay1.Add(10 * time.Hour)
	rows = append(rows, ownLeg(a, a, b, "T", u, 1, 4), ownLeg(b, a, b, "T", u, 1, 4))
	positioned(rows, "O", "T")
	markOrderUnconfirmed(rows)
	if 1<<7 <= oracleMaxStates {
		t.Fatalf("the history should need more than %d states", oracleMaxStates)
	}
	paired := append([]Row(nil), rows...)
	withoutCheck(func() { paired = MarkOwnTransfers(paired, ownTwoWallets()) })
	if !hasOwnTransfer(paired) {
		t.Fatal("the early refusals alone should pair the transfer")
	}
	o := newOwnOracle(paired, assetClasses(paired))
	all := map[int]bool{}
	for _, p := range o.pairs {
		all[p] = true
	}
	with := o.withCarries(all)
	lines, pos, _ := oracleActual(with)
	offLines, offPos, _ := oracleActual(o.offRows(with))
	comps := o.components(all)
	if len(comps) != 1 {
		t.Fatalf("%d components, want 1", len(comps))
	}
	safe, listed, orders := bruteReplay(o, with, comps[0].nodes, bruteLimit)
	if !listed || !safe || orders != 1<<7 {
		t.Fatalf("listing every order: listed %v, safe %v, %d orders", listed, safe, orders)
	}
	before := oracleStats.by[tripStates].Load()
	if ok, trip := o.replay(with, comps[0].nodes, lines, pos, offLines, offPos); ok || !trip {
		t.Fatalf("replay ok %v, stopped by a bound %v", ok, trip)
	}
	if oracleStats.by[tripStates].Load() == before {
		t.Fatal("the states bound did not stop the replay")
	}
	for _, r := range MarkOwnTransfers(append([]Row(nil), rows...), ownTwoWallets()) {
		if r.TxHash == "T" && (r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed) {
			t.Fatalf("%s leg paired %v, marked %q", r.Direction, r.OwnTransfer, r.OwnTransferUnpaired)
		}
	}
}
