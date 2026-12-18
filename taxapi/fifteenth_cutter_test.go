package taxapi

import (
	"bytes"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// fifteenthRun is n of twelfthHistories in a row, a week apart, and their
// wallets: a long history over many days.
func fifteenthRun(n int) ([]Row, []string) {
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
	return rows, wallets
}

// fifteenthReport is all a report shows of rows once MarkOwnTransfers has
// marked them: every row's marks, and each wallet's Form 8949 lines, open
// positions and preview CSV with own transfers on.
func fifteenthReport(rows []Row, wallets []string) string {
	var b strings.Builder
	b.WriteString(markText(rows))
	p := newEnginePositions(true)
	for _, r := range lotOrder(append([]Row(nil), rows...), true) {
		p.step(r)
	}
	p.close()
	sorted := append([]string(nil), wallets...)
	sort.Strings(sorted)
	for _, w := range sorted {
		fmt.Fprintf(&b, "\nwallet %s", w)
		for _, l := range form8949ForWallet(append([]Row(nil), rows...), w, true) {
			fmt.Fprintf(&b, "\nline %+v", l)
		}
		for _, x := range p.positions(strings.ToLower(w), brutePrice) {
			fmt.Fprintf(&b, "\nposition %+v", x)
		}
		var preview bytes.Buffer
		if err := WritePreviewCSV(&preview, apiSumm, rowsOfWallet(rows, w)); err != nil {
			fmt.Fprintf(&b, "\npreview error %v", err)
		}
		fmt.Fprintf(&b, "\npreview\n%s", preview.String())
	}
	return b.String()
}

// fifteenthMarked is rows marked by MarkOwnTransfers with the cutters on or
// off, all a report shows of them (fifteenthReport), how many replays a
// bound stopped, how many started from the memo, and the time it took.
func fifteenthMarked(h fourteenthHist, cutters bool) (report string, trips, resumed int64, took time.Duration) {
	old := oracleCutters
	oracleCutters = cutters
	defer func() { oracleCutters = old }()
	rows := append([]Row(nil), h.rows...)
	markOrderUnconfirmed(rows)
	t0, r0 := oracleStats.trips.Load(), oracleStats.resumed.Load()
	start := time.Now()
	MarkOwnTransfers(rows, h.wallets)
	took = time.Since(start)
	return fifteenthReport(rows, h.wallets), oracleStats.trips.Load() - t0, oracleStats.resumed.Load() - r0, took
}

// The cutters change no verdict: every random history of every generator,
// each spread over several days too, and histories of 1, 8 and 64 of them
// in a row, marked with the cutters and without, give the same marks,
// Form 8949 lines, positions and preview bytes wherever no bound stopped a
// replay without them; and they never stop more replays. The trips each
// way are logged by generator, with the time. It runs alone (no
// t.Parallel), so the bound and memo counts are this test's own.
func TestFifteenthCuttersChangeNoVerdict(t *testing.T) {
	type tally struct {
		histories, tripsOff, tripsOn, trippedOff, trippedOn, answered, resumed int64
		off, on                                                                time.Duration
	}
	by := map[string]*tally{}
	check := func(name string, h fourteenthHist) {
		tl := by[name]
		if tl == nil {
			tl = &tally{}
			by[name] = tl
		}
		off, tripsOff, _, tookOff := fifteenthMarked(h, false)
		on, tripsOn, resumed, tookOn := fifteenthMarked(h, true)
		tl.histories++
		tl.tripsOff += tripsOff
		tl.tripsOn += tripsOn
		tl.resumed += resumed
		tl.off += tookOff
		tl.on += tookOn
		if tripsOff > 0 {
			tl.trippedOff++
		}
		if tripsOn > 0 {
			tl.trippedOn++
		}
		if tripsOn > tripsOff {
			t.Fatalf("%s: %d replays stopped by a bound with the cutters, %d without", name, tripsOn, tripsOff)
		}
		if tripsOff == 0 && on != off {
			t.Fatalf("%s: the cutters changed the report of a history no bound stopped:\nwithout:\n%s\nwith:\n%s", name, off, on)
		}
		if tripsOff > 0 && tripsOn == 0 {
			tl.answered++
		}
	}
	for seed := int64(0); seed < thirteenthSeeds(300); seed++ {
		for name, h := range fifteenthHists(seed) {
			check(name, h)
		}
	}
	for _, n := range []int{1, 8, 64} {
		rows, wallets := fifteenthRun(n)
		check(fmt.Sprintf("%d in a row", n), fourteenthHist{rows, wallets})
	}
	names := make([]string, 0, len(by))
	for n := range by {
		names = append(names, n)
	}
	sort.Strings(names)
	var resumed int64
	for _, n := range names {
		tl := by[n]
		resumed += tl.resumed
		t.Logf("%-18s %d histories: stopped by a bound without the cutters %d (%d replays) in %s, with them %d (%d replays) in %s, %d answered in full, %d replays resumed", n, tl.histories, tl.trippedOff, tl.tripsOff, tl.off.Round(time.Millisecond), tl.trippedOn, tl.tripsOn, tl.on.Round(time.Millisecond), tl.answered, tl.resumed)
	}
	if resumed == 0 {
		t.Fatal("no replay started from the memo")
	}
}

// The memo is exact against an independent comparator: day by day, as
// decideCarries judges them, every component of every random history of
// every generator, each spread over several days too, replayed with the
// memo of the days before gives the verdict that replaying from scratch
// each order the model allows gives (bruteReplay), on every component whose
// orders can be listed. The carries are those the early refusals leave.
func TestFifteenthCuttersMatchEveryOrder(t *testing.T) {
	compared, unsafe, skipped, resumedCompared, endsCompared := 0, 0, 0, 0, 0
	for seed := int64(0); seed < thirteenthSeeds(150); seed++ {
		hists := fifteenthHists(seed)
		names := make([]string, 0, len(hists))
		for n := range hists {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			hist := hists[name]
			rows := append([]Row(nil), hist.rows...)
			markOrderUnconfirmed(rows)
			withoutCheck(func() { MarkOwnTransfers(rows, hist.wallets) })
			dayOf := map[int]int64{}
			for _, r := range rows {
				if p := r.carryPair(); p != 0 {
					if d, seen := dayOf[p]; !seen || reportDay(r.Time) > d {
						dayOf[p] = reportDay(r.Time)
					}
				}
			}
			days := map[int64]bool{}
			for _, d := range dayOf {
				days[d] = true
			}
			order := make([]int64, 0, len(days))
			for d := range days {
				order = append(order, d)
			}
			sort.Slice(order, func(a, b int) bool { return order[a] < order[b] })
			memo := map[string][]*oracleMemo{}
			for _, day := range order {
				end := time.Unix(day, 0).UTC().AddDate(0, 0, 1)
				var idx []int
				for i := range rows {
					if rows[i].Time.Before(end) {
						idx = append(idx, i)
					}
				}
				sub := make([]Row, len(idx))
				for n, i := range idx {
					sub[n] = rows[i]
				}
				o := newOwnOracle(sub, assetClasses(sub))
				if len(o.pairs) == 0 {
					continue
				}
				for n, i := range idx {
					o.base[n].oracleID, o.off[n].oracleID = i, i
				}
				o.memo = memo
				all := map[int]bool{}
				for _, p := range o.pairs {
					all[p] = true
				}
				with := o.withCarries(all)
				lines, pos, _ := oracleActual(with)
				offLines, offPos, _ := oracleActual(o.offRows(with))
				for _, c := range o.components(all) {
					key := nodeSetKey(c.nodes)
					fresh := map[string][]*oracleMemo{}
					o.memo = fresh
					freshOK, freshTrip := o.replay(with, c.nodes, lines, pos, offLines, offPos)
					o.memo = memo
					var last *oracleMemo
					if ms := memo[key]; len(ms) > 0 {
						last = ms[len(ms)-1]
					}
					r0 := oracleStats.resumed.Load()
					dp, trip := o.replay(with, c.nodes, lines, pos, offLines, offPos)
					resumed := oracleStats.resumed.Load() > r0
					if dp != freshOK || trip != freshTrip {
						t.Fatalf("seed %d %s day %d: carries %v: resumed replay says %v (trip %v), from the first block %v (trip %v)", seed, name, day, c.pairs, dp, trip, freshOK, freshTrip)
					}
					if ms, fs := memo[key], fresh[key]; len(ms) > 0 && ms[len(ms)-1] != last {
						if resumed && len(fs) > 0 {
							if diff := fifteenthSameMemo(ms[len(ms)-1], fs[len(fs)-1]); diff != "" {
								t.Fatalf("seed %d %s day %d: carries %v: the resumed replay ended elsewhere than the one from the first block: %s", seed, name, day, c.pairs, diff)
							}
							endsCompared++
						}
						if diff := fifteenthResumeNeedsSame(o, with, c.nodes, key, ms[len(ms)-1]); diff != "" {
							t.Fatalf("seed %d %s day %d: carries %v: %s", seed, name, day, c.pairs, diff)
						}
					}
					brute, listed, orders := bruteReplay(o, with, c.nodes, bruteLimit)
					if trip || !listed {
						skipped++
						continue
					}
					compared++
					if resumed {
						resumedCompared++
					}
					if !dp {
						unsafe++
					}
					if dp != brute {
						t.Fatalf("seed %d %s day %d: carries %v: replay says %v (resumed %v), every order %v (%d orders)", seed, name, day, c.pairs, dp, resumed, brute, orders)
					}
				}
			}
		}
	}
	t.Logf("%d components compared (%d resumed from the memo, %d unsafe), %d past the listing bound or a replay bound; %d resumed replays ended where the replay from the first block did", compared, resumedCompared, unsafe, skipped, endsCompared)
	if compared < 200 || resumedCompared < 20 || endsCompared < 40 || unsafe == 0 || unsafe == compared {
		t.Fatalf("too few cases: %d compared, %d resumed, %d ends compared, %d unsafe", compared, resumedCompared, endsCompared, unsafe)
	}
}

// fifteenthSameMemo says how two memo entries differ: their blocks, rows,
// steps, figures seen or states; "" when they are the same.
func fifteenthSameMemo(a, b *oracleMemo) string {
	text := (&oracleRun{}).text
	keys := func(m *oracleMemo) []string {
		var out []string
		for _, s := range m.states {
			out = append(out, s.key(text))
		}
		sort.Strings(out)
		return out
	}
	switch {
	case !reflect.DeepEqual(a.blocks, b.blocks):
		return fmt.Sprintf("blocks %d against %d", len(a.blocks), len(b.blocks))
	case !reflect.DeepEqual(a.on, b.on) || !reflect.DeepEqual(a.off, b.off):
		return "rows"
	case a.steps != b.steps:
		return fmt.Sprintf("steps %d against %d", a.steps, b.steps)
	case !reflect.DeepEqual(a.seen, b.seen):
		return fmt.Sprintf("figures of %d rows against %d", len(a.seen), len(b.seen))
	case !reflect.DeepEqual(keys(a), keys(b)):
		return fmt.Sprintf("%d states against %d", len(a.states), len(b.states))
	}
	return ""
}

// fifteenthResumeNeedsSame checks that the memo of key resumes the replay
// of nodes at entry m or later, and at none once a block of m reads
// otherwise or one of its rows differs; it says what failed, or "".
func fifteenthResumeNeedsSame(o *ownOracle, rows []Row, nodes map[string]bool, key string, m *oracleMemo) string {
	r := &oracleRun{seen: map[int]*oracleSeen{}}
	for i := range rows {
		if nodes[o.node[i]] {
			r.on, r.off = append(r.on, rows[i]), append(r.off, o.off[i])
		}
	}
	live := func(i int) bool { return !lotInert(r.on[i]) || !lotInert(r.off[i]) }
	var blocks []*orderNode
	for _, b := range chainOrders(r.on) {
		if b = pruneNode(b, live); b != nil {
			blocks = append(blocks, b)
		}
	}
	texts := make([]string, len(blocks))
	for j, b := range blocks {
		texts[j] = nodeText(b, r.on)
	}
	if got := o.resume(key, texts, blocks, r); got == nil || len(got.blocks) < len(m.blocks) {
		return "the memo does not resume the replay it just ended"
	}
	if len(m.blocks) == 0 {
		return ""
	}
	other := append([]string(nil), texts...)
	other[0] += "x"
	if got := o.resume(key, other, blocks, r); got != nil {
		return fmt.Sprintf("the memo resumed after %d blocks once the first block read otherwise", len(got.blocks))
	}
	first := -1
	nodeRows(blocks[0], func(i int) {
		if first < 0 {
			first = i
		}
	})
	changed := &oracleRun{seen: r.seen, on: append([]Row(nil), r.on...), off: r.off}
	changed.on[first].TxHash += "x"
	if got := o.resume(key, texts, blocks, changed); got != nil {
		return fmt.Sprintf("the memo resumed after %d blocks once a row of the first block differed", len(got.blocks))
	}
	return ""
}

// A memo entry shares nothing with the replay it was taken from: on
// components of random histories, an entry taken after the first block keeps
// its states and figures seen while the replay runs on through the later
// blocks and closes its engines.
func TestFifteenthMemoSharesNothing(t *testing.T) {
	text := (&oracleRun{}).text
	keys := func(states []*oracleState) string {
		var out []string
		for _, s := range states {
			out = append(out, s.key(text))
		}
		sort.Strings(out)
		return strings.Join(out, "\n")
	}
	seenText := func(seen map[int]*oracleSeen) string {
		var out []string
		for id, v := range seen {
			out = append(out, fmt.Sprintf("%d %+v", id, *v))
		}
		sort.Strings(out)
		return strings.Join(out, "\n")
	}
	checked := 0
	for seed := int64(0); seed < 40 && checked < 50; seed++ {
		hists := fifteenthHists(seed)
		names := make([]string, 0, len(hists))
		for n := range hists {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			rows := append([]Row(nil), hists[name].rows...)
			markOrderUnconfirmed(rows)
			withoutCheck(func() { MarkOwnTransfers(rows, hists[name].wallets) })
			o := newOwnOracle(rows, assetClasses(rows))
			all := map[int]bool{}
			for _, p := range o.pairs {
				all[p] = true
			}
			with := o.withCarries(all)
			for _, c := range o.components(all) {
				r := &oracleRun{seen: map[int]*oracleSeen{}}
				for i := range with {
					if c.nodes[o.node[i]] {
						r.on, r.off = append(r.on, with[i]), append(r.off, o.off[i])
					}
				}
				r.limit = len(r.on) + oracleMaxSteps
				live := func(i int) bool { return !lotInert(r.on[i]) || !lotInert(r.off[i]) }
				var blocks []*orderNode
				for _, b := range chainOrders(r.on) {
					if b = pruneNode(b, live); b != nil {
						blocks = append(blocks, b)
					}
				}
				if len(blocks) < 2 {
					continue
				}
				texts := make([]string, len(blocks))
				for j, b := range blocks {
					texts[j] = nodeText(b, r.on)
				}
				states := []*oracleState{{on: newEngine8949(true), off: newEngine8949(true), onPos: newEnginePositions(true), offPos: newEnginePositions(true)}}
				if states = r.run(blocks[0], states, true); r.failed {
					continue
				}
				m := snapshot(texts[:1], blocks[:1], r, states, r.steps)
				wantKeys, wantSeen := keys(m.states), seenText(m.seen)
				for _, b := range blocks[1:] {
					if states = r.run(b, states, true); r.failed {
						break
					}
				}
				if r.failed {
					continue
				}
				for _, s := range states {
					s.on.close()
					s.off.close()
					s.onPos.close()
					s.offPos.close()
				}
				if keys(states) == wantKeys {
					continue
				}
				checked++
				if keys(m.states) != wantKeys || seenText(m.seen) != wantSeen {
					t.Fatalf("seed %d %s: the memo entry changed as the replay ran on", seed, name)
				}
			}
		}
	}
	if checked < 50 {
		t.Fatalf("%d components checked", checked)
	}
}
