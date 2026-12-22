package taxapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// WalkBackDryRun is what a read-only walk-back over days found.
type WalkBackDryRun struct {
	Wallets   int `json:"wallets"`
	Rows      int `json:"rows"`
	Deferred  int `json:"deferred"`
	Errors    int `json:"errors"`
	Identical int `json:"identical"`
	Differs   int `json:"differs"`
	NoStored  int `json:"no_stored"`
	Carried   int `json:"carried"`
	Moved     int `json:"moved"`
}

// DryRunWalkBack walks each wallet in named back over the days from through
// to, the way BuildBalanceDays would for a build ending the day before the
// built span, and writes nothing to the database. The last day, to, must be
// the first day of the built span. For each wallet it compares the rebuilt
// holdings in force on to with the row stored for to: identical, differs, or
// no_stored. It also records whether the holdings changed between the day
// before to and to (moved) or not (carried), which is how a wallet that did
// nothing on to must read. Only counts and a numbered line per wallet are
// written, to a new private directory, never an address.
func (s *Server) DryRunWalkBack(chain string, node *ledgerNode, from, to time.Time, named []string, workers int, dir string, logf func(string, ...any)) (WalkBackDryRun, error) {
	var res WalkBackDryRun
	from, to = from.UTC().Truncate(24*time.Hour), to.UTC().Truncate(24*time.Hour)
	if to.Before(from) {
		return res, fmt.Errorf("the span ends before it starts")
	}
	s = s.dryRunReader()
	if err := os.Mkdir(dir, 0o700); err != nil {
		return res, err
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return res, err
	}
	var days []time.Time
	var ends []heightTime
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		ht, err := s.dayEndBlock(ids, d)
		if err != nil {
			return res, fmt.Errorf("end of %s: %w", d.Format(apiDateLayout), err)
		}
		days, ends = append(days, d), append(ends, ht)
	}
	build, err := s.balanceBuild(chain)
	if err != nil {
		return res, err
	}
	if build == nil || !build.FromDay.Equal(to) {
		return res, fmt.Errorf("the last day of the walk must be the first day of the built span")
	}
	type line struct {
		N       int    `json:"n"`
		Rows    int    `json:"rows"`
		Result  string `json:"result"`
		Moved   bool   `json:"moved"`
		Defer   int64  `json:"deferred,omitempty"`
		Failure string `json:"error,omitempty"`
	}
	lines := make([]line, len(named))
	var mu sync.Mutex
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < max(workers, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				l := line{N: i + 1}
				rows, deferRows, err := s.walletDayChange(chain, ids, node, named[i], days, ends)
				switch {
				case err != nil:
					l.Failure = err.Error()
				case deferRows > 0:
					l.Defer = deferRows
				default:
					l.Rows = len(rows)
					var at *BalanceDay
					for k := range rows {
						if !rows[k].Day.After(to) {
							at = &rows[k]
						}
					}
					l.Moved = len(rows) > 0 && rows[len(rows)-1].Day.Equal(to) && len(rows) > 1
					var stored BalanceDay
					r := s.db.Where("chain = ? AND address = ? AND day = ?", chain, named[i], to.Format(apiDateLayout)).Limit(1).Find(&stored)
					switch {
					case r.Error != nil:
						l.Failure = r.Error.Error()
					case r.RowsAffected == 0:
						l.Result = "no_stored"
					case at != nil && at.Status == stored.Status && at.Reason == stored.Reason && sameJSON(at.Holdings, stored.Holdings):
						l.Result = "identical"
					default:
						l.Result = "differs"
					}
				}
				lines[i] = l
				mu.Lock()
				res.Wallets++
				res.Rows += l.Rows
				switch {
				case l.Failure != "":
					res.Errors++
				case l.Defer > 0:
					res.Deferred++
				case l.Result == "identical":
					res.Identical++
				case l.Result == "differs":
					res.Differs++
				default:
					res.NoStored++
				}
				if l.Failure == "" && l.Defer == 0 {
					if l.Moved {
						res.Moved++
					} else {
						res.Carried++
					}
				}
				mu.Unlock()
			}
		}()
	}
	for i := range named {
		work <- i
	}
	close(work)
	wg.Wait()
	sort.SliceStable(lines, func(a, b int) bool { return lines[a].N < lines[b].N })
	var out []byte
	for _, l := range lines {
		b, _ := json.Marshal(l)
		out = append(out, b...)
		out = append(out, '\n')
		logf("walk-back wallet %s", b)
	}
	if err := writePrivate(filepath.Join(dir, "results.jsonl"), string(out)); err != nil {
		return res, err
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	if err := writePrivate(filepath.Join(dir, "summary.json"), string(b)+"\n"); err != nil {
		return res, err
	}
	logf("balance days walk-back dry run %s to %s: %s", from.Format(apiDateLayout), to.Format(apiDateLayout), b)
	return res, nil
}
