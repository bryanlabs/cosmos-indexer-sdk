package taxapi

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fourteenthHist is a random history and its wallet set.
type fourteenthHist struct {
	rows    []Row
	wallets []string
}

// fourteenthSpread is every random history of thirteenthGenerated over
// several days: the generator's history for seed, then, on the same day as
// its last row or up to three days later, its history for another seed
// with its hashes and message ids renamed, so later blocks spend the lots
// earlier carries moved, in blocks whose order may not be given. Rows of an
// earlier Hub chain move, keeping their spacing, to before every row of a
// later chain, as on the chain itself, where a report's dates and the
// replay order agree.
func fourteenthSpread(seed int64) map[string]fourteenthHist {
	rng := rand.New(rand.NewSource(seed))
	first, second := thirteenthGenerated(seed), thirteenthGenerated(seed+1000003)
	out := map[string]fourteenthHist{}
	names := make([]string, 0, len(first))
	for name := range first {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		h, later := first[name], second[name]
		rows := append([]Row(nil), h.rows...)
		var last, start time.Time
		for i, r := range rows {
			if i == 0 || r.Time.After(last) {
				last = r.Time
			}
		}
		for i, r := range later.rows {
			if i == 0 || r.Time.Before(start) {
				start = r.Time
			}
		}
		shift := utcDay(last).AddDate(0, 0, rng.Intn(4)).Sub(utcDay(start))
		for _, r := range later.rows {
			r.Time = r.Time.Add(shift)
			if r.TxHash != "" {
				r.TxHash = "L" + r.TxHash
			}
			if r.MessageID != 0 {
				r.MessageID += 500000
			}
			rows = append(rows, r)
		}
		seen := map[string]bool{}
		var wallets []string
		for _, w := range append(append([]string(nil), h.wallets...), later.wallets...) {
			if !seen[w] {
				seen[w] = true
				wallets = append(wallets, w)
			}
		}
		out[name] = fourteenthHist{eraTimed(rows), wallets}
	}
	return out
}

// eraTimed moves the rows of each earlier chain era, keeping their spacing,
// to end at least a day before the first row of every later era.
func eraTimed(rows []Row) []Row {
	eras := map[int][]int{}
	var ranks []int
	for i, r := range rows {
		e := eraRank(r.ChainID)
		if eras[e] == nil {
			ranks = append(ranks, e)
		}
		eras[e] = append(eras[e], i)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(ranks)))
	var floor time.Time
	for n, e := range ranks {
		var first, last time.Time
		for k, i := range eras[e] {
			if k == 0 || rows[i].Time.Before(first) {
				first = rows[i].Time
			}
			if k == 0 || rows[i].Time.After(last) {
				last = rows[i].Time
			}
		}
		if n > 0 && !last.Before(floor.AddDate(0, 0, -1)) {
			shift := utcDay(floor).AddDate(0, 0, -2).Sub(utcDay(last))
			for _, i := range eras[e] {
				rows[i].Time = rows[i].Time.Add(shift)
			}
			first = first.Add(shift)
		}
		if n == 0 || first.Before(floor) {
			floor = first
		}
	}
	return rows
}

// periodMarks is what a report shows of a row's pairing and order.
func periodMarks(r Row) string {
	return fmt.Sprint(r.OwnTransfer, r.ownPair != 0, r.movePair != 0, r.OwnTransferUnpaired, r.OrderUnconfirmed, r.UserTag)
}

// periodLines is wallet w's Form 8949 lines, every field, of sales before
// end.
func periodLines(rows []Row, w string, end time.Time) string {
	var out []string
	for _, l := range form8949ForWallet(rows, w, true) {
		sold, err := time.Parse(apiUSDateLayout, l.DateSold)
		if err != nil || sold.Before(end) {
			out = append(out, fmt.Sprintf("%+v", l))
		}
	}
	return strings.Join(out, "\n")
}

// Finding 2 as a property: for every random history spread over several
// days and every UTC midnight inside it (the end of any period a report or
// a period close can name), every Form 8949 line of a sale before it and
// every row's marks are the same from the whole history as from the
// history cut there, read and marked as a report through that day reads and
// marks it.
func TestFourteenthPeriodsIgnoreLaterRows(t *testing.T) {
	var c periodCounts
	runNetBlocks(t, thirteenthSeeds(300), func(seed int64, _ *netStats) string { return periodCuts(seed, &c) })
	t.Logf("%d cuts, %d with a carry before the cut, %d of them with a later block whose order is not given", c.checked.Load(), c.carried.Load(), c.later.Load())
	if c.later.Load() == 0 {
		t.Fatal("no cut has a carry before it and a later block whose order is not given")
	}
}

// The two histories past the 300 above that found rows of no transaction
// sharing one block: an earlier day's move of no transaction was marked as
// an unordered block only when a later day held a row of no transaction
// whose order is not given.
func TestFourteenthPeriodLooseRowsKeepTheirDay(t *testing.T) {
	var c periodCounts
	for _, seed := range []int64{2728, 2819} {
		if err := periodCuts(seed, &c); err != "" {
			t.Errorf("seed %d: %s", seed, err)
		}
	}
}

// periodCounts is what TestFourteenthPeriodsIgnoreLaterRows counts.
type periodCounts struct{ checked, carried, later atomic.Int64 }

// periodCuts checks every cut of the spread histories of seed (see
// TestFourteenthPeriodsIgnoreLaterRows).
func periodCuts(seed int64, c *periodCounts) string {
	checked, carried, later := &c.checked, &c.carried, &c.later
	for name, h := range fourteenthSpread(seed) {
		rows := append([]Row(nil), h.rows...)
		markOrderUnconfirmed(rows)
		full := MarkOwnTransfers(append([]Row(nil), rows...), h.wallets)
		days := map[int64]bool{}
		for _, r := range h.rows {
			days[reportDay(r.Time)] = true
		}
		for day := range days {
			end := time.Unix(day, 0).UTC().AddDate(0, 0, 1)
			var idx []int
			for i, r := range h.rows {
				if r.Time.Before(end) {
					idx = append(idx, i)
				}
			}
			if len(idx) == len(h.rows) {
				continue
			}
			cut := make([]Row, len(idx))
			for n, i := range idx {
				cut[n] = h.rows[i]
			}
			markOrderUnconfirmed(cut)
			cut = MarkOwnTransfers(cut, h.wallets)
			for n, i := range idx {
				if a, b := periodMarks(full[i]), periodMarks(cut[n]); a != b {
					return fmt.Sprintf("%s through %s: %s %s %s marks %s with later rows, %s without", name, end.Format(apiDateLayout), full[i].wallet, full[i].TxHash, full[i].Direction, a, b)
				}
			}
			for _, w := range h.wallets {
				if a, b := periodLines(full, w, end), periodLines(cut, w, end); a != b {
					return fmt.Sprintf("%s through %s: %s lines with later rows\n%s\nwithout\n%s", name, end.Format(apiDateLayout), w, a, b)
				}
			}
			checked.Add(1)
			if hasOwnTransfer(cut) || hasCarriedMove(cut) {
				carried.Add(1)
				for _, r := range full {
					if !r.Time.Before(end) && r.OrderUnconfirmed {
						later.Add(1)
						break
					}
				}
			}
		}
	}
	return ""
}

// hasCarriedMove reports whether a withdraw-address move of rows is
// carried.
func hasCarriedMove(rows []Row) bool {
	for _, r := range rows {
		if r.movePair != 0 {
			return true
		}
	}
	return false
}

// Each day's carries hold on that day: for every random history spread over
// several days and every day a carry ends on, the carries left paired
// through that day, read on the rows through that day, give the same
// figures in every order the chain could have run them, judged by the
// replay alone. Carries of earlier days stay paired while a later day's are
// judged, so a later carry that changes an earlier one's lots in some order
// is refused.
func TestFourteenthPeriodCarriesHoldOnTheirDay(t *testing.T) {
	var judged, withEarlier atomic.Int64
	runNetBlocks(t, thirteenthSeeds(300), func(seed int64, _ *netStats) string {
		for name, h := range fourteenthSpread(seed) {
			rows := append([]Row(nil), h.rows...)
			markOrderUnconfirmed(rows)
			rows = MarkOwnTransfers(rows, h.wallets)
			dayOf := map[int]int64{}
			for _, r := range rows {
				if p := r.carryPair(); p != 0 && reportDay(r.Time) > dayOf[p] {
					dayOf[p] = reportDay(r.Time)
				}
			}
			days := map[int64]bool{}
			for _, d := range dayOf {
				days[d] = true
			}
			for day := range days {
				end := time.Unix(day, 0).UTC().AddDate(0, 0, 1)
				var sub []Row
				for _, r := range rows {
					if r.Time.Before(end) {
						sub = append(sub, r)
					}
				}
				o := newOwnOracle(sub, assetClasses(sub))
				all := map[int]bool{}
				for _, p := range o.pairs {
					all[p] = true
				}
				with := o.withCarries(all)
				lines, pos, failed := oracleActual(with)
				offLines, offPos, _ := oracleActual(o.offRows(with))
				for _, c := range o.components(all) {
					today, earlier := false, false
					for _, p := range c.pairs {
						today = today || dayOf[p] == day
						earlier = earlier || dayOf[p] < day
						if failed[p] != "" {
							return fmt.Sprintf("%s through %s: carry %d kept, engine refuses it: %s", name, end.Format(apiDateLayout), p, failed[p])
						}
					}
					if !today {
						continue
					}
					if ok, _ := o.replay(with, c.nodes, lines, pos, offLines, offPos); !ok {
						return fmt.Sprintf("%s through %s: carries %v kept, not the same in every order", name, end.Format(apiDateLayout), c.pairs)
					}
					judged.Add(1)
					if earlier {
						withEarlier.Add(1)
					}
				}
			}
		}
		return ""
	})
	t.Logf("%d components with a carry of their day, %d of them with an earlier day's carry", judged.Load(), withEarlier.Load())
	if withEarlier.Load() == 0 {
		t.Fatal("no component holds carries of two days")
	}
}
