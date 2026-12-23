package taxapi

import (
	"encoding/json"
	"fmt"
	"math/big"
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
	// BoundOnly counts wallets whose walk agrees with the stored row on
	// status, reason and every figure, and differs only in the rounding
	// bounds (delegation_error, unbonding_error): a walk from a later anchor
	// can cross an undelegation that leaves shares to rounding, so it bounds
	// a figure the stored row, walked from an earlier anchor, had exact.
	BoundOnly int `json:"bound_only"`
	// WithinBound counts wallets whose figures differ from the stored row,
	// liquid balances aside, by no more than the rounding bound either row
	// states for that figure (a single base unit of rounding residue left on
	// a delegation the other walk has at zero).
	WithinBound int `json:"within_bound"`
	// ConsensusRefused counts validator consensus-key accounts: the walk
	// refuses every day as incomplete (feemarket tips reach them in events
	// the index does not keep), while the stored row predates that refusal.
	// Their earlier stored rows are not compared.
	ConsensusRefused int `json:"consensus_refused"`
	// TailHeavy and TailSlow count the wallets a main pass with a per-wallet
	// limit leaves to the tail queue (heavy, or walked past the limit);
	// they are not compared. TailSeconds is the tail mode's segmented walk
	// of the heavy wallets, all groups.
	TailHeavy   int     `json:"tail_heavy"`
	TailSlow    int     `json:"tail_slow"`
	TailSeconds float64 `json:"tail_seconds"`
	NoStored    int     `json:"no_stored"`
	Carried     int     `json:"carried"`
	Moved       int     `json:"moved"`
	// Prior* compare the rows already stored inside the walked days, as a
	// partial earlier build left them, with the walk: PriorDays is every
	// wallet day from its first stored row on, compared on the row in force
	// (status, reason and holdings); PriorRows is every stored row after a
	// wallet's first, compared field by field (day, height, status, reason,
	// holdings) with the walk's row on that day, and any walk row on a day
	// in that range without a stored row counts as a differing row too.
	PriorWallets    int `json:"prior_wallets"`
	PriorDays       int `json:"prior_days"`
	PriorDayDiffers int `json:"prior_day_differs"`
	PriorRows       int `json:"prior_rows"`
	PriorRowDiffers int `json:"prior_row_differs"`
	// Seconds is how long the wallets took to walk, after the day ends were
	// found; WalletSeconds adds up each wallet's own time, so WalletSeconds
	// over Wallets is the mean time a worker spends on one wallet.
	Seconds       float64 `json:"seconds"`
	WalletSeconds float64 `json:"wallet_seconds"`
}

// priorCompare compares stored, a wallet's rows inside days before the last,
// ascending, with rows, the walk's rows over days; see WalkBackDryRun. Holdings
// are equal when same says so; the dry run passes jsonbSame, so a walk row is
// equal only when the jsonb it would store is byte for byte the stored jsonb.
func priorCompare(days []time.Time, rows, stored []BalanceDay, same func(a, b string) (bool, error)) (nDays, dayDiffers, nRows, rowDiffers int, err error) {
	if len(stored) == 0 {
		return
	}
	eq := func(a, b string) bool {
		if err != nil {
			return false
		}
		ok, e := same(a, b)
		if e != nil {
			err = e
		}
		return ok
	}
	inForce := func(rs []BalanceDay, d time.Time) *BalanceDay {
		var at *BalanceDay
		for k := range rs {
			if !rs[k].Day.After(d) {
				at = &rs[k]
			}
		}
		return at
	}
	first, last := stored[0].Day, days[len(days)-2]
	for _, d := range days[:len(days)-1] {
		if d.Before(first) {
			continue
		}
		nDays++
		a, b := inForce(rows, d), inForce(stored, d)
		if a == nil || b == nil || a.Status != b.Status || a.Reason != b.Reason || !eq(a.Holdings, b.Holdings) {
			dayDiffers++
		}
	}
	walk := map[string]BalanceDay{}
	for _, r := range rows {
		if r.Day.After(first) && !r.Day.After(last) {
			walk[r.Day.Format(apiDateLayout)] = r
		}
	}
	for _, st := range stored[1:] {
		nRows++
		k := st.Day.Format(apiDateLayout)
		r, ok := walk[k]
		delete(walk, k)
		if !ok || r.Height != st.Height || r.Status != st.Status || r.Reason != st.Reason || !eq(r.Holdings, st.Holdings) {
			rowDiffers++
		}
	}
	rowDiffers += len(walk)
	return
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
//
// With opts.Limit the wallets are walked as a backward build's main pass
// walks them: a heavy wallet, and one walked past the limit, is counted for
// the tail queue and not compared. With opts.Tail they are walked as the
// tail queue walks them: the heavy wallets opts.Group at a time together, a
// segment at a time, and every other wallet to the end.
func (s *Server) DryRunWalkBack(chain string, node *ledgerNode, from, to time.Time, named []string, workers int, dir string, opts WalkBackOptions, logf func(string, ...any)) (WalkBackDryRun, error) {
	var res WalkBackDryRun
	from, to = from.UTC().Truncate(24*time.Hour), to.UTC().Truncate(24*time.Hour)
	if to.Before(from) {
		return res, fmt.Errorf("the span ends before it starts")
	}
	readers := s.segmentReaders
	s = s.dryRunReader()
	s.segmentReaders = readers
	if !opts.Tail {
		s.backWalletLimit = opts.Limit
	}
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
		Tail    string `json:"tail,omitempty"`
		Prior   []int  `json:"prior,omitempty"`
		Ms      int64  `json:"ms"`
		Failure string `json:"error,omitempty"`
	}
	started := time.Now()
	// The tail mode walks the heavy wallets first, together.
	type segWalk struct {
		rows []BalanceDay
		err  error
	}
	segWalked := map[int]segWalk{}
	if opts.Tail {
		var heavy []int
		for i, a := range named {
			n, err := s.heavyRows(chain, a)
			if err != nil {
				return res, err
			}
			if n > ledgerHeavyRows {
				heavy = append(heavy, i)
			}
		}
		group := max(opts.Group, 1)
		tailStart := time.Now()
		for lo := 0; lo < len(heavy); lo += group {
			idx := heavy[lo:min(lo+group, len(heavy))]
			var addrs []string
			for _, i := range idx {
				addrs = append(addrs, named[i])
			}
			began := time.Now()
			got, anchor, failed, err := s.segmentedHoldings(chain, ids, node, addrs, ends, ledgerSegmentBlocks, nil)
			if err == nil {
				err = reachedEnds(anchor, ends)
			}
			for _, i := range idx {
				w := segWalk{err: err}
				switch {
				case err != nil:
				case failed[named[i]] != nil:
					w.err = fmt.Errorf("%s", backTailRefused)
				default:
					w.rows, w.err = dayRows(s.db, chain, named[i], days, ends, sameAnchor(len(days), anchor), got[named[i]])
				}
				segWalked[i] = w
			}
			logf("walk-back tail heavy group of %d walked in %s", len(idx), time.Since(began).Round(time.Second))
		}
		res.TailSeconds = time.Since(tailStart).Seconds()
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
				began := time.Now()
				var rows []BalanceDay
				var deferRows int64
				var err error
				switch w, ok := segWalked[i]; {
				case ok:
					rows, err = w.rows, w.err
				case opts.Tail:
					rows, err = s.backwardLightChange(chain, ids, node, named[i], days, ends)
				default:
					var tail *BalanceBackTail
					rows, deferRows, tail, err = s.backwardMainWalk(chain, ids, node, named[i], days, ends)
					if tail != nil {
						l.Tail = tail.Kind
					}
				}
				switch {
				case err != nil:
					l.Failure = err.Error()
				case deferRows > 0:
					l.Defer = deferRows
				case l.Tail != "":
				default:
					l.Rows = len(rows)
					var at *BalanceDay
					for k := range rows {
						if !rows[k].Day.After(to) {
							at = &rows[k]
						}
					}
					l.Moved = len(rows) > 0 && rows[len(rows)-1].Day.Equal(to) && len(rows) > 1
					// A consensus account's walk refuses every day, so its earlier stored
					// rows, which predate the refusal, are not compared.
					if refused := at != nil && at.Status == balanceIncompleteS && at.Reason == consensusAccountReason; !refused {
						var prior []BalanceDay
						if err := s.db.Where("chain = ? AND address = ? AND day >= ? AND day < ?", chain, named[i], from.Format(apiDateLayout), to.Format(apiDateLayout)).Order("day").Find(&prior).Error; err != nil {
							l.Failure = err.Error()
						} else if len(prior) > 0 {
							nd, dd, nr, rd, err := priorCompare(days, rows, prior, s.jsonbSame)
							if err != nil {
								l.Failure = err.Error()
							} else {
								l.Prior = []int{nd, dd, nr, rd}
							}
						}
					}
					var stored BalanceDay
					r := s.db.Where("chain = ? AND address = ? AND day = ?", chain, named[i], to.Format(apiDateLayout)).Limit(1).Find(&stored)
					switch {
					case r.Error != nil:
						l.Failure = r.Error.Error()
					case r.RowsAffected == 0:
						l.Result = "no_stored"
					default:
						if l.Result, err = walkBackResult(at, stored, s.jsonbSame); err != nil {
							l.Failure = err.Error()
						}
					}
				}
				l.Ms = time.Since(began).Milliseconds()
				lines[i] = l
				backProgress.Add(1)
				mu.Lock()
				res.WalletSeconds += float64(l.Ms) / 1000
				if len(l.Prior) == 4 {
					res.PriorWallets++
					res.PriorDays += l.Prior[0]
					res.PriorDayDiffers += l.Prior[1]
					res.PriorRows += l.Prior[2]
					res.PriorRowDiffers += l.Prior[3]
				}
				res.Wallets++
				res.Rows += l.Rows
				switch {
				case l.Failure != "":
					res.Errors++
				case l.Defer > 0:
					res.Deferred++
				case l.Tail == backTailHeavy:
					res.TailHeavy++
				case l.Tail == backTailSlow:
					res.TailSlow++
				case l.Result == "identical":
					res.Identical++
				case l.Result == "differs":
					res.Differs++
				case l.Result == "bound_only":
					res.BoundOnly++
				case l.Result == "within_bound":
					res.WithinBound++
				case l.Result == "consensus_refused":
					res.ConsensusRefused++
				default:
					res.NoStored++
				}
				if l.Failure == "" && l.Defer == 0 && l.Tail == "" {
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
	res.Seconds = time.Since(started).Seconds()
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

// WalkBackOptions chooses how DryRunWalkBack walks its wallets.
type WalkBackOptions struct {
	Limit time.Duration
	Tail  bool
	Group int
}

// jsonbSame reports whether walk, a walk's holdings, would store as stored,
// holdings read from tax_balance_days: Postgres's text of walk as jsonb equals
// stored byte for byte.
func (s *Server) jsonbSame(walk, stored string) (bool, error) {
	var text string
	if err := s.db.Raw("SELECT CAST(? AS jsonb)::text", walk).Scan(&text).Error; err != nil {
		return false, err
	}
	return text == stored, nil
}

// boundOnly reports whether walk and stored, two holdings, have the same
// liquid, delegated and unbonding figures and differ only in their rounding
// bounds.
func boundOnly(walk, stored string) bool {
	var a, b storedHoldings
	if json.Unmarshal([]byte(walk), &a) != nil || json.Unmarshal([]byte(stored), &b) != nil {
		return false
	}
	same := func(x, y map[string]string) bool {
		if len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if w, ok := y[k]; !ok || w != v {
				return false
			}
		}
		return true
	}
	return same(a.Liquid, b.Liquid) && same(a.Delegations, b.Delegations) && same(a.Unbonding, b.Unbonding) &&
		!(same(a.DelegationError, b.DelegationError) && same(a.UnbondingError, b.UnbondingError))
}

// withinBound reports whether walk and stored, two holdings, have the same
// liquid balances and every delegated and unbonding figure of one is within
// the larger of the two rows' rounding bounds for it of the other's.
func withinBound(walk, stored string) bool {
	var a, b storedHoldings
	if json.Unmarshal([]byte(walk), &a) != nil || json.Unmarshal([]byte(stored), &b) != nil {
		return false
	}
	if len(a.Liquid) != len(b.Liquid) {
		return false
	}
	for k, v := range a.Liquid {
		if w, ok := b.Liquid[k]; !ok || w != v {
			return false
		}
	}
	num := func(m map[string]string, k string) (*big.Int, bool) {
		v, ok := m[k]
		if !ok {
			return new(big.Int), true
		}
		n, ok := new(big.Int).SetString(v, 10)
		return n, ok && n.Sign() >= 0
	}
	near := func(x, y, xe, ye map[string]string) bool {
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		for k := range keys {
			p, ok1 := num(x, k)
			q, ok2 := num(y, k)
			pe, ok3 := num(xe, k)
			qe, ok4 := num(ye, k)
			if !ok1 || !ok2 || !ok3 || !ok4 {
				return false
			}
			if pe.Cmp(qe) < 0 {
				pe = qe
			}
			if new(big.Int).Abs(new(big.Int).Sub(p, q)).Cmp(pe) > 0 {
				return false
			}
		}
		return true
	}
	return near(a.Delegations, b.Delegations, a.DelegationError, b.DelegationError) &&
		near(a.Unbonding, b.Unbonding, a.UnbondingError, b.UnbondingError)
}

// walkBackResult classes a wallet's walk on the last walked day, at (nil when
// the walk has no row by then), against the row stored on that day; see
// WalkBackDryRun. same compares holdings.
func walkBackResult(at *BalanceDay, stored BalanceDay, same func(a, b string) (bool, error)) (string, error) {
	switch {
	case at != nil && at.Status == balanceIncompleteS && at.Reason == consensusAccountReason && stored.Status == "":
		return "consensus_refused", nil
	case at == nil || at.Status != stored.Status || at.Reason != stored.Reason:
		return "differs", nil
	}
	ok, err := same(at.Holdings, stored.Holdings)
	switch {
	case err != nil:
		return "", err
	case ok:
		return "identical", nil
	case boundOnly(at.Holdings, stored.Holdings):
		return "bound_only", nil
	case withinBound(at.Holdings, stored.Holdings):
		return "within_bound", nil
	}
	return "differs", nil
}
