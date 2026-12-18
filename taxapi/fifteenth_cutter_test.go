package taxapi

import (
	"bytes"
	"fmt"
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
	compared, unsafe, skipped, resumedCompared := 0, 0, 0, 0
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
					r0 := oracleStats.resumed.Load()
					dp, trip := o.replay(with, c.nodes, lines, pos, offLines, offPos)
					resumed := oracleStats.resumed.Load() > r0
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
	t.Logf("%d components compared (%d resumed from the memo, %d unsafe), %d past the listing bound or a replay bound", compared, resumedCompared, unsafe, skipped)
	if compared < 200 || resumedCompared < 20 || unsafe == 0 || unsafe == compared {
		t.Fatalf("too few cases: %d compared, %d resumed, %d unsafe", compared, resumedCompared, unsafe)
	}
}
