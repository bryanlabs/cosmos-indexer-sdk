package taxapi

import (
	"fmt"
	"math/rand"
	"sort"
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

// Verdicts are judged over the whole history, so a later row can refuse
// an earlier carry, never keep one the earlier history refused: for every
// random history spread over several days and every UTC midnight inside
// it, every carry the whole history keeps whose legs all come before the
// cut is also kept by the history cut there. How many carries the cut
// keeps and the whole history refuses is counted.
func TestFourteenthPeriodsIgnoreLaterRows(t *testing.T) {
	var cuts, keptCut, refusedLater atomic.Int64
	runNetBlocks(t, thirteenthSeeds(300), func(seed int64, _ *netStats) string {
		for name, h := range fourteenthSpread(seed) {
			for i := range h.rows {
				h.rows[i].oracleID = i
			}
			rows := append([]Row(nil), h.rows...)
			markOrderUnconfirmed(rows)
			full := MarkOwnTransfers(append([]Row(nil), rows...), h.wallets)
			days := map[int64]bool{}
			for _, r := range h.rows {
				days[r.Time.UTC().Truncate(24*time.Hour).Unix()] = true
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
				cuts.Add(1)
				late := map[int]bool{}
				for _, r := range full {
					if p := r.carryPair(); p != 0 && !r.Time.Before(end) {
						late[p] = true
					}
				}
				for n, i := range idx {
					f, c := full[i], cut[n]
					fullKept := f.carryPair() != 0 && !late[f.carryPair()]
					if fullKept && c.carryPair() == 0 {
						return fmt.Sprintf("%s through %s: %s %s %s kept with later rows, refused %q without", name, end.Format(apiDateLayout), f.wallet, f.TxHash, f.Direction, c.OwnTransferUnpaired)
					}
					if c.carryPair() != 0 && c.Direction == apiOut {
						keptCut.Add(1)
						if f.carryPair() == 0 {
							refusedLater.Add(1)
						}
					}
				}
			}
		}
		return ""
	})
	t.Logf("%d cuts, %d sending legs kept in a cut, %d of them refused once later rows are read", cuts.Load(), keptCut.Load(), refusedLater.Load())
	if keptCut.Load() == 0 {
		t.Fatal("no cut keeps a carry")
	}
}
