package taxapi

import (
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// Finding 1: A sends B a reward at 5. The next day one message of B holds
// a receipt of manual basis 2 acquired two years before and a sale at 9,
// in either order (no stored index): the kept transfer gave B a long-term
// gain of 7 or a short-term gain of 4 by an order the chain does not give.
// B's queue the next day sits in the transfer's component, so the rule
// unpairs the transfer, marks it order_unconfirmed, and B's lines are those
// of its own report with own transfers off. Without the rule the early
// refusals alone pair it.
func TestSixteenthLaterUnorderedMessageUnpairsACarry(t *testing.T) {
	rows := func() []Row {
		r := thirteenthSales(false, -1)
		v := ownDay1.Add(24 * time.Hour)
		r[3].Time, r[4].Time, r[3].MessageID, r[4].SubIndex = v, v, 9, 1
		markOrderUnconfirmed(r)
		return r
	}
	got := MarkOwnTransfers(rows(), ownTwoWallets())
	for _, r := range got[1:3] {
		if r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
			t.Fatalf("%s leg paired %v, marked %q, want order_unconfirmed", r.Direction, r.OwnTransfer, r.OwnTransferUnpaired)
		}
	}
	if a, b := walletText(got, ownWalletB, true), walletText(rowsOfWallet(rows(), ownWalletB), ownWalletB, false); a != b {
		t.Fatalf("B with own transfers on:\n%s\non its own:\n%s", a, b)
	}
	withoutCheck(func() {
		if r := MarkOwnTransfers(rows(), ownTwoWallets()); !r[1].OwnTransfer {
			t.Fatal("the early refusals alone should pair the transfer")
		}
	})
}

// sixteenthQueueRows is finding 2's history: positioned transactions give
// A a reward at 5, B a reward at 5 and A a receipt at 5, in that order, in
// a block opened by A's OSMO reward in a transaction with no stored
// position. A sends both coins to B, which sells two the next day for 9.
func sixteenthQueueRows() []Row {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u, v := h.Add(time.Hour), h.Add(24*time.Hour)
	x, q, y, z := ownReward(a, h, 1, 5, 1), ownReward(b, h, 1, 5, 4), ownLeg(a, ownOutside, a, "Y", h, 1, 5), ownReward(a, h, 1, 2, 3)
	y.MessageID = 2
	z.TxHash, z.Symbol, z.Denom = "Z", "OSMO", "uosmo"
	rows := positioned([]Row{x, q, y, z, ownLeg(a, a, b, "T", u, 2, 5), ownLeg(b, a, b, "T", u, 2, 5), ownSale(b, v, 2, 9)}, x.TxHash, q.TxHash, "Y", "T")
	markOrderUnconfirmed(rows)
	return rows
}

// Finding 2: the chain runs A's reward, B's reward, then A's receipt, so
// B's queue after the transfer is its own reward, A's reward, A's receipt,
// and B's sale of two takes basis 5 and 5. The report's joint order put
// A's two coins before B's reward and booked 5 and 0. Wherever the
// transfer is kept, B's lines must give basis 10; else it is unpaired and
// B's lines are those of its own report with own transfers off.
func TestSixteenthKeptCarryQueueIsTheChainQueue(t *testing.T) {
	b := ownWalletB
	rows := MarkOwnTransfers(sixteenthQueueRows(), ownTwoWallets())
	lines := form8949ForWallet(rows, b, true)
	if rows[4].OwnTransfer {
		basis := decimal.Zero
		for _, l := range lines {
			basis = basis.Add(l.CostBasis)
		}
		if !basis.Equal(d(10)) {
			t.Fatalf("kept, B's basis %s, want 10: %s", basis, lineText(lines))
		}
		return
	}
	if rows[4].OwnTransferUnpaired == "" {
		t.Fatal("the transfer is neither paired nor marked")
	}
	if a, c := walletText(rows, b, true), walletText(rowsOfWallet(sixteenthQueueRows(), b), b, false); a != c {
		t.Fatalf("unpaired: B with own transfers on:\n%s\non its own:\n%s", a, c)
	}
}

// Finding 3: A holds a reward at 5 and two coins bought at 5 each. An
// unconfirmed block holds an unpaired transfer of one coin, its fee and an
// OSMO reward. The next day A pays B one coin in a block whose order is
// given. Pairing that later transfer must leave the earlier transfer and its
// fee with the figures the report gives them with own transfers off: two
// lines, the fee of basis zero, not three lines with the fee at 0.05.
func TestSixteenthLaterCarryKeepsEarlierUnpairedFigures(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u, v := h.Add(time.Hour), h.Add(24*time.Hour)
	x, y, z := ownReward(a, h, 1, 5, 1), ownLeg(a, ownOutside, a, "Y", h.Add(time.Minute), 2, 5), ownReward(a, u, 1, 2, 3)
	y.MessageID = 2
	z.TxHash, z.Symbol, z.Denom = "Z", "OSMO", "uosmo"
	rows := []Row{x, y, ownLeg(a, a, b, "T", u, 1, 5), ownLeg(b, a, b, "T", u, 1, 5), ownFee(a, "T", u), z, ownLeg(a, a, b, "P", v, 1, 6), ownLeg(b, a, b, "P", v, 1, 6)}
	rows[6].MessageID, rows[7].MessageID = 8, 8
	off := form8949ForWallet(rowsOfWallet(rows[:6], a), a, false)
	markOrderUnconfirmed(rows)
	MarkOwnTransfers(rows, ownTwoWallets())
	if rows[2].OwnTransfer || rows[2].OwnTransferUnpaired == "" {
		t.Fatalf("earlier transfer paired %t reason %q, want unpaired", rows[2].OwnTransfer, rows[2].OwnTransferUnpaired)
	}
	var before []Form8949Row
	for _, l := range form8949ForWallet(rows, a, true) {
		if l.DateSold != v.Format("01/02/2006") {
			before = append(before, l)
		}
	}
	if lineText(before) != lineText(off) {
		t.Fatalf("paired %t: earlier lines\n%s\nwant as with own transfers off\n%s", rows[6].OwnTransfer, lineText(before), lineText(off))
	}
}

// sixteenthOffMismatch is the first row of rows, after MarkOwnTransfers,
// whose lines in the report differ from the lines the single-wallet report
// with own transfers off gives it, among the rows of each wallet before the
// first block where a carry kept sends from or lands in that wallet, and
// the legs of every own transfer or reward move not paired, wherever they
// lie; -1 when none does.
func sixteenthOffMismatch(rows []Row, wallets []string) int {
	marked := append([]Row(nil), rows...)
	for i := range marked {
		marked[i].oracleID = i
	}
	report := rowLines(lotOrder(marked, true), true, lotSelection{})
	firstCarry := map[string]time.Time{}
	for _, r := range marked {
		if r.carryPair() == 0 {
			continue
		}
		for _, w := range []string{r.From, r.To, r.wallet} {
			w = strings.ToLower(w)
			if t, ok := firstCarry[w]; !ok || r.Time.Before(t) {
				firstCarry[w] = r.Time
			}
		}
	}
	for _, w := range wallets {
		var own []Row
		for _, r := range marked {
			if strings.EqualFold(r.wallet, w) {
				if r.carryPair() != 0 {
					unpairCarry(&r, "")
				}
				own = append(own, r)
			}
		}
		off := rowLines(lotOrder(own, false), false, lotSelection{})
		cut, carried := firstCarry[strings.ToLower(w)]
		for _, r := range own {
			k := marked[r.oracleID]
			refused := k.OwnTransferUnpaired != "" || k.ownSeen && k.carryPair() == 0
			if carried && !r.Time.Before(cut) && !refused {
				continue
			}
			if report[r.oracleID] != off[r.oracleID] {
				return r.oracleID
			}
		}
	}
	return -1
}

// Every row of a wallet before the first carry that touches it has, in the
// report, the lines the genuine single-wallet report with own transfers off
// gives it: its own engine over its own rows in their read order, not a
// replay that copies which rows the carries put by their facts. The
// histories are the generators of the earlier reviews and the sixteenth's
// year-long ones with unconfirmed blocks and free messages.
func TestSixteenthEarlierRowsMatchGenuineOff(t *testing.T) {
	checked := 0
	try := func(name string, seed int64, rows []Row, wallets []string) {
		rows = append([]Row(nil), rows...)
		markOrderUnconfirmed(rows)
		MarkOwnTransfers(rows, wallets)
		if hasOwnTransfer(rows) {
			checked++
		}
		if i := sixteenthOffMismatch(rows, wallets); i >= 0 {
			t.Errorf("%s seed %d: row %d differs from the single-wallet off report", name, seed, i)
		}
	}
	for seed := int64(0); seed < thirteenthSeeds(60); seed++ {
		for name, h := range thirteenthGenerated(seed) {
			try(name, seed, h.rows, h.wallets)
		}
		for name, h := range fourteenthSpread(seed) {
			try("spread "+name, seed, h.rows, h.wallets)
		}
	}
	for seed := int64(0); seed < thirteenthSeeds(4); seed++ {
		rows, ws := sixteenthYear(seed, 120, 0.01, 0.03)
		try("year", seed, rows, ws)
	}
	if checked == 0 {
		t.Fatal("no history kept a carry")
	}
}

// sixteenthYear is days of two wallets' history at the density of an
// ordinary staker: most days a claim per wallet of one to three validators,
// each its own message, or with chance freeShare one message paying two
// rewards whose order the logs do not give; now and then an own transfer, a
// sale or a buy, each with its fee. With chance unpositioned a transaction
// shares the block of an earlier one that day with no stored position.
func sixteenthYear(seed int64, days int, unpositioned, freeShare float64) ([]Row, []string) {
	rng := rand.New(rand.NewSource(seed))
	a, b := ownWalletA, ownWalletB
	var rows []Row
	n, msg := 0, uint(1000)
	next := func() string { n++; return "R" + strconv.Itoa(n) }
	for day := 0; day < days; day++ {
		base := ownDay1.AddDate(0, 0, day)
		price := int64(4 + (day/30)%6)
		var times []time.Time
		at := func() time.Time {
			t := base.Add(time.Duration(rng.Intn(86000)) * time.Second)
			if len(times) > 0 && rng.Float64() < unpositioned {
				t = times[rng.Intn(len(times))]
			}
			times = append(times, t)
			return t
		}
		for _, w := range []string{a, b} {
			other := b
			if w == b {
				other = a
			}
			if rng.Float64() < 0.6 {
				h, t := next(), at()
				if rng.Float64() < freeShare {
					for k := 0; k < 2; k++ {
						r := ownReward(w, t, 1+int64(rng.Intn(3)), price, msg)
						r.TxHash, r.SubIndex, r.RewardTrigger = h, k, ""
						rows = append(rows, r)
					}
					msg++
				} else {
					vals := 1 + rng.Intn(3)
					for k := 0; k < vals; k++ {
						r := ownReward(w, t, 1+int64(rng.Intn(3)), price, msg)
						r.TxHash, r.RewardTrigger, r.MessageIndex, r.hasMessageIndex = h, "claim", k, vals > 1
						rows = append(rows, r)
						msg++
					}
				}
				rows = append(rows, ownFee(w, h, t))
			}
			if rng.Float64() < 0.04 {
				h, t, amt := next(), at(), 1+int64(rng.Intn(3))
				out, in := ownLeg(w, w, other, h, t, amt, price), ownLeg(other, w, other, h, t, amt, price)
				out.MessageID, in.MessageID = msg, msg
				msg++
				rows = append(rows, out, in, ownFee(w, h, t))
			}
			if rng.Float64() < 0.02 {
				h, t := next(), at()
				s := ownSale(w, t, 1+int64(rng.Intn(2)), price+1)
				s.TxHash, s.MessageID = h, msg
				msg++
				rows = append(rows, s, ownFee(w, h, t))
			}
			if rng.Float64() < 0.02 {
				h, t := next(), at()
				r := ownLeg(w, ownOutside, w, h, t, 1+int64(rng.Intn(3)), price)
				r.MessageID = msg
				msg++
				rows = append(rows, r)
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Time.Before(rows[j].Time) })
	return rows, ownTwoWallets()
}

// sixteenthDensities is the realistic history classes: how many days, the
// chance a transaction shares an earlier one's block with no stored
// position, and the chance a claim pays two rewards whose order the logs
// do not give.
var sixteenthDensities = []struct {
	name                    string
	days                    int
	unpositioned, freeShare float64
}{
	{"year, fully ordered", 365, 0, 0},
	{"year, very rare unordered", 365, 0.0005, 0.002},
	{"year, rare unordered", 365, 0.002, 0.01},
	{"year, some unordered", 365, 0.01, 0.03},
	{"year, frequent unordered", 365, 0.05, 0.10},
	{"quarter, some unordered", 90, 0.01, 0.03},
}

// sixteenthHists is every history the rule's property runs on for seed:
// each generator of the earlier reviews, each spread over several days, the
// seventeenth review's kinds, and for the first seeds, the realistic
// classes and runs of twelfthHistories.
func sixteenthHists(seed int64) map[string]fourteenthHist {
	out := map[string]fourteenthHist{}
	for name, h := range thirteenthGenerated(seed) {
		out[name] = fourteenthHist{h.rows, h.wallets}
	}
	for name, h := range fourteenthSpread(seed) {
		out["spread "+name] = h
	}
	if seed <= thirteenthSeeds(20) {
		for _, c := range sixteenthDensities {
			rows, ws := sixteenthYear(seed, c.days, c.unpositioned, c.freeShare)
			out[c.name] = fourteenthHist{rows, ws}
		}
	}
	for _, kind := range seventeenthKinds {
		rows, ws := seventeenthHistory(seed, kind, 8)
		out[kind] = fourteenthHist{rows, ws}
	}
	for _, kind := range eighteenthKinds {
		rows, ws := eighteenthHistory(seed, kind, 8)
		out[kind] = fourteenthHist{rows, ws}
	}
	if seed <= 2 {
		rows, ws := fifteenthRun(8 << (3 * (seed - 1)))
		out[fmt.Sprintf("twelfth %d in a row", 8<<(3*(seed-1)))] = fourteenthHist{rows, ws}
	}
	return out
}

// sixteenthTally is what the rule's property counts for one generator.
type sixteenthTally struct {
	histories, detected, kept, components, orders, unlisted int
	took                                                    time.Duration
}

// The carry rule's safety, checked by brute force: across every generator
// of the earlier reviews and the realistic classes, over many seeds, every
// component of the carries MarkOwnTransfers keeps is listed by every order
// chainOrders allows, and in each one every row and position gives the
// report's own figures, every order ends in one state, and the report's
// own ending queues are that state's, lot by lot across the wallets. A
// component the listing cannot reach fails the test rather than passing
// unchecked. The guard against own transfers off never changes a mark:
// the rule without it keeps the same carries, and every row of a wallet
// before its first kept carry has the lines of its own report with own
// transfers off. No kept carry shares a component with a transfer or move
// between the wallets left unpaired (eighteenthUnpairedBeside). It logs
// each generator's pairing rate (kept sending legs
// of the own transfers detected) and the time the marking took.
func TestSixteenthRuleKeepsOnlyOrderFreeCarries(t *testing.T) {
	var mu sync.Mutex
	by := map[string]*sixteenthTally{}
	runNetBlocks(t, thirteenthSeeds(200), func(seed int64, _ *netStats) string {
		hists := sixteenthHists(seed)
		names := make([]string, 0, len(hists))
		for n := range hists {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			h := hists[name]
			raw := append([]Row(nil), h.rows...)
			markOrderUnconfirmed(raw)
			start := time.Now()
			kept := MarkOwnTransfers(append([]Row(nil), raw...), h.wallets)
			took := time.Since(start)
			plain := markOwnTransfers(append([]Row(nil), raw...), h.wallets, func(r []Row) { keepCarries(r, false) })
			for i := range kept {
				if kept[i].carryPair() != plain[i].carryPair() || kept[i].OwnTransferUnpaired != plain[i].OwnTransferUnpaired {
					return fmt.Sprintf("%s: the guard changed row %d: carried %d marked %q, without it %d %q", name, i, kept[i].carryPair(), kept[i].OwnTransferUnpaired, plain[i].carryPair(), plain[i].OwnTransferUnpaired)
				}
			}
			if i := sixteenthOffMismatch(plain, h.wallets); i >= 0 {
				return fmt.Sprintf("%s: row %d differs from its own report with own transfers off", name, i)
			}
			if i := eighteenthUnpairedBeside(kept, h.wallets); i >= 0 {
				return fmt.Sprintf("%s: carry at row %d kept beside a row between the wallets left unpaired", name, i)
			}
			tl := sixteenthTally{histories: 1, took: took}
			for _, r := range kept {
				if r.Direction == apiOut && (r.carryPair() != 0 || r.OwnTransferUnpaired != "") {
					tl.detected++
					if r.carryPair() != 0 {
						tl.kept++
					}
				}
			}
			o := newBruteOracle(kept, assetClasses(kept))
			all := o.all()
			with := o.withCarries(all)
			for _, c := range o.components(all) {
				tl.components++
				res := bruteCompare(o, with, c.nodes, bruteLimit)
				if !res.listed {
					tl.unlisted++
					continue
				}
				tl.orders += res.orders
				if !res.safe {
					return fmt.Sprintf("%s: carries %v kept, not one set of figures in every order (%d orders)", name, c.pairs, res.orders)
				}
				if len(res.ends) != 1 || !res.ends[res.report] {
					return fmt.Sprintf("%s: carries %v kept, %d ending queues, the report's among them %v", name, c.pairs, len(res.ends), res.ends[res.report])
				}
			}
			mu.Lock()
			sum := by[name]
			if sum == nil {
				sum = &sixteenthTally{}
				by[name] = sum
			}
			sum.histories += tl.histories
			sum.detected += tl.detected
			sum.kept += tl.kept
			sum.components += tl.components
			sum.orders += tl.orders
			sum.unlisted += tl.unlisted
			sum.took += tl.took
			mu.Unlock()
		}
		return ""
	})
	names := make([]string, 0, len(by))
	for n := range by {
		names = append(names, n)
	}
	sort.Strings(names)
	var total sixteenthTally
	for _, n := range names {
		tl := by[n]
		pct := 0.0
		if tl.detected > 0 {
			pct = 100 * float64(tl.kept) / float64(tl.detected)
		}
		t.Logf("%-28s %4d histories, %5d own transfers detected, %5d kept (%5.1f%%), %4d components checked, %d orders listed, %d not listable, marked in %s", n, tl.histories, tl.detected, tl.kept, pct, tl.components, tl.orders, tl.unlisted, tl.took.Round(time.Millisecond))
		total.histories += tl.histories
		total.detected += tl.detected
		total.kept += tl.kept
		total.components += tl.components
		total.unlisted += tl.unlisted
		total.took += tl.took
	}
	t.Logf("all: %d histories, %d of %d own transfers kept, %d components checked, %d not listable, marked in %s", total.histories, total.kept, total.detected, total.components, total.unlisted, total.took.Round(time.Millisecond))
	if total.unlisted > 0 {
		t.Errorf("%d kept components could not be listed, so their safety is unchecked", total.unlisted)
	}
	if total.components == 0 {
		t.Fatal("no history kept a carry")
	}
}
