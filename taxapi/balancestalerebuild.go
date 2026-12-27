package taxapi

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// StaleOptions bounds the rebuild of queued accounts within one append run.
type StaleOptions struct {
	// Budget is how long after the run began rebuilds go on: none starts
	// later, and a walk still going then is cut off. Zero rebuilds none, and
	// a negative one sets no limit.
	Budget time.Duration
	// Rows is the most event rows an account may name to be rebuilt here;
	// a negative one sets no limit.
	Rows int
	// Held also tries the accounts an earlier run held, but for those whose
	// walk is too long for it.
	Held bool
	// long rebuilds those alone.
	long bool
}

// DefaultStaleOptions keeps an hourly run inside its hour: an account's
// whole stored span is walked, which takes seconds for an ordinary account
// and hours for the busiest.
var DefaultStaleOptions = StaleOptions{Budget: 50 * time.Minute, Rows: 20000}

// SetStaleOptions replaces the bounds of the rebuild of queued accounts.
func (s *Server) SetStaleOptions(o StaleOptions) { s.stale = &o }

func (s *Server) staleOptions() StaleOptions {
	if s.stale != nil {
		return *s.stale
	}
	return DefaultStaleOptions
}

// RebuildStaleLong rebuilds the queued accounts the hourly run gave up on
// because their walk outlasts it, each with no time limit and stored as soon
// as it is walked. It appends nothing and reads no changes. A run that writes
// stored days meanwhile stops it, and the accounts left stay listed.
func (s *Server) RebuildStaleLong(chain string, node *ledgerNode, workers int, logf func(string, ...any)) (err error) {
	defer s.staleOutcome(chain, &err, logf)
	return s.rebuildStale(chain, node, workers, time.Now(), StaleOptions{Budget: -1, Rows: -1, long: true}, logf)
}

// staleOutcome ends a run's log: the error it failed with, then the counts of
// the queue, which stay the last line.
func (s *Server) staleOutcome(chain string, err *error, logf func(string, ...any)) {
	if *err != nil {
		logf("balance days: the run failed: %s", staleAccounts.ReplaceAllString((*err).Error(), "an account"))
	}
	s.logStale(chain, logf)
}

const (
	// staleStoreBatch is how many walked accounts one transaction stores:
	// each rewrites the supply rollup of the days it changes once.
	staleStoreBatch = 100
	// staleTries is how often an account's rebuild may fail before it is
	// held.
	staleTries = 3
	// staleTried is the column that counts those failures.
	staleTried = "tries"
	// staleCuts is how often a run's end may cut an account's walk off
	// before the account is left to a job of its own.
	staleCuts = 2

	staleHeldBusy     = "names too many rows for the hourly run"
	staleHeldDeferred = "waits for the deferred build"
	// staleHeldGap is the one cause that ends by itself: every run looks
	// again, and walks the account once the gap is gone.
	staleHeldGap     = "wait for a gap in the index to be repaired, then are tried again"
	staleHeldFenced  = "has days fenced against a rebuild"
	staleHeldWorse   = "an exact stored day would become incomplete"
	staleHeldRounded = "an exact stored value would become a rounded one"
	staleHeldFailed  = "its rebuild failed repeatedly"
	staleHeldLong    = "takes longer than the hourly run has, rebuild with -days-stale-long"
	staleHeldClass   = "is a validator's consensus account"
	staleHeldKept    = "is held permanently by an operator"
)

var (
	errStaleMoved = errors.New("stored days were rewritten during the walk-back")
	// errStaleCut is a walk the run's end, or its failure, cut off.
	errStaleCut      = errors.New("its walk was cut off")
	errStaleBackfill = errors.New("a supply backfill is running and this write would void it; write once it is done")
)

// staleAccountErr is a store that failed over what it wrote rather than over
// the state of the build, so another account may still be stored.
type staleAccountErr struct{ error }

func (e staleAccountErr) Unwrap() error { return e.error }

// staleWalk is one queued account and the rows its history now shows, or
// why it is held; ran is how long a walk the run's end cut off had run.
type staleWalk struct {
	mark BalanceStale
	rows []BalanceDay
	held string
	ran  time.Duration
}

// staleAccounts finds the account and operator addresses in an error, which
// the run's log does not carry.
var staleAccounts = regexp.MustCompile(`\b[a-z]+1[02-9ac-hj-np-z]{38,}\b`)

type staleStored struct {
	rebuilt, same, first, held, waiting int
	days                                int
}

// rebuildStale walks queued accounts back over the stored span and stores
// the days that differ, until the run's budget ends. What is left stays
// queued for the next run. A walk the end cuts off leaves nothing stored, and
// its account goes first in the next run, which can give it the whole budget.
func (s *Server) rebuildStale(chain string, node *ledgerNode, workers int, began time.Time, opts StaleOptions, logf func(string, ...any)) error {
	if ok, err := staleTables(s.db); err != nil || !ok {
		return err
	}
	var queue []BalanceStale
	q := s.db.Where("chain = ?", chain)
	switch {
	case opts.long:
		q = q.Where("held = ?", staleHeldLong)
	case opts.Held:
		q = q.Where("held NOT IN ?", []string{staleHeldKept, staleHeldLong})
	default:
		q = q.Where("held IN ('', ?)", staleHeldGap)
	}
	if err := q.Order("held <> '', cuts = 0, tries, marked_at, address").Find(&queue).Error; err != nil {
		return err
	}
	if len(queue) == 0 {
		return nil
	}
	over := func() bool { return opts.Budget >= 0 && time.Since(began) >= opts.Budget }
	if over() {
		logf("balance days: %d addresses with changed history wait for the next run, this one has no time left", len(queue))
		return nil
	}
	run, err := s.staleRun(chain, node, opts)
	if err != nil {
		return err
	}
	if run == nil {
		logf("balance days: %d addresses with changed history wait for the unfinished build", len(queue))
		return nil
	}

	if busy, err := supplyBackfillRuns(s.db, chain); err != nil {
		return err
	} else if busy {
		logf("balance days: %d addresses with changed history wait for the supply backfill", len(queue))
		return nil
	}

	if run.gap, err = run.reader.newestGap(run.ids, run.ends[0].Height, run.tip); err != nil {
		return err
	}
	if run.gap > 0 {
		logf("balance days: block %d is not indexed, so changed history of accounts with exact days before it waits", run.gap)
	}

	var mu sync.Mutex
	var got staleStored
	var firstErr error
	var batch []staleWalk
	var failed, walked, cutOff int
	stop := make(chan struct{})
	quit := make(chan struct{})
	defer close(quit)
	frozen := rebuildFreezes(quit)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cut := sync.OnceFunc(func() { cancel(); close(stop) })
	if opts.Budget >= 0 {
		end := time.AfterFunc(opts.Budget-time.Since(began), cut)
		defer end.Stop()
	}
	each := staleStoreBatch
	if opts.long {
		each = 1
	}
	fail := func(err error) {
		if firstErr == nil {
			firstErr = err
			cut()
		}
	}
	missed := func(m BalanceStale, err error) error {
		failed++
		logf("balance days: an address with changed history was not rebuilt (try %d): %s", m.Tries+1, staleAccounts.ReplaceAllString(err.Error(), "an account"))
		return run.failed(m, err)
	}
	// put stores what it can of accounts: a store that fails over one of
	// them is tried again in halves until that one is alone.
	var put func(accounts []staleWalk) error
	put = func(accounts []staleWalk) error {
		n, err := run.store(accounts)
		var own staleAccountErr
		switch {
		case err == nil:
			got.rebuilt += n.rebuilt
			got.same += n.same
			got.first += n.first
			got.held += n.held
			got.waiting += n.waiting
			got.days += n.days
			return nil
		case !errors.As(err, &own):
			return err
		case len(accounts) == 1:
			return missed(accounts[0].mark, err)
		}
		half := len(accounts) / 2
		if err := put(accounts[:half]); err != nil {
			return err
		}
		return put(accounts[half:])
	}
	// store runs under mu: the build row serializes stores anyway.
	store := func() {
		if len(batch) == 0 || firstErr != nil {
			return
		}
		if err := put(batch); err != nil {
			fail(err)
		}
		batch = batch[:0]
	}
	work := make(chan BalanceStale)
	var wg sync.WaitGroup
	for w := 0; w < max(workers, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for m := range work {
				select {
				case <-stop:
					continue
				default:
				}
				if over() {
					continue
				}
				r, err := run.walk(ctx, m, frozen, stop, logf)
				mu.Lock()
				switch {
				case errors.Is(err, errStaleCut) && firstErr != nil:
				case errors.Is(err, errStaleCut):
					cutOff++
					if err := run.cutOff(r, logf); err != nil {
						fail(err)
					}
				case err != nil:
					walked++
					if err := missed(m, err); err != nil {
						fail(err)
					}
				default:
					walked++
					if batch = append(batch, r); len(batch) >= each {
						store()
					}
				}
				mu.Unlock()
			}
		}()
	}
	for _, m := range queue {
		work <- m
	}
	close(work)
	wg.Wait()
	store()
	if errors.Is(firstErr, errStaleBackfill) {
		logf("balance days: a supply backfill started, so the rest of the changed history waits: %d rebuilt, %d days written", got.rebuilt, got.days)
		return nil
	}
	if firstErr != nil {
		return fmt.Errorf("rebuild of changed history: %w", firstErr)
	}
	logf("balance days: changed history: %d of %d queued addresses walked, %d rebuilt (%d stored for the first time), %d unchanged, %d days written, %d held, %d waiting for the index, %d failed, %d cut off by the end of the run, %d left for the next run",
		walked, len(queue), got.rebuilt, got.first, got.same, got.days, got.held, got.waiting, failed, cutOff, len(queue)-walked-cutOff)
	return nil
}

// staleRun is one run's fixed inputs to the rebuild of queued accounts.
type staleRun struct {
	s         *Server
	reader    *Server
	chain     string
	node      *ledgerNode
	opts      StaleOptions
	ids       []int64
	build     BalanceBuild
	days      []time.Time
	ends      []heightTime
	consensus map[string]bool
	// tip is the block walks start at, and gap the newest block of the
	// span below it that is not indexed, or zero.
	tip, gap int64
}

// staleRun reads the span the queued accounts are walked over; it is nil
// while a build or append is unfinished, which would move the span.
func (s *Server) staleRun(chain string, node *ledgerNode, opts StaleOptions) (*staleRun, error) {
	build, err := s.balanceBuild(chain)
	if err != nil {
		return nil, err
	}
	if build == nil || rebuildableBuild(*build) != nil {
		return nil, nil
	}
	if back, err := backwardBuild(s.db, chain); err != nil || back != nil {
		return nil, err
	}
	r := &staleRun{s: s, chain: chain, node: node, opts: opts, build: *build}
	if r.ids, err = s.chainRowIDs(chain); err != nil {
		return nil, err
	}
	if r.days, r.ends, err = s.spanBefore(r.ids, *build, build.ToDay.AddDate(0, 0, 1)); err != nil {
		return nil, err
	}
	if r.consensus, err = s.mainnetConsensus(chain); err != nil {
		return nil, err
	}
	r.reader = s.balanceReader()
	r.reader.rebuildStrict = &rebuildStrict{}
	r.reader.rebuildStrict.tipFloor.Store(r.ends[len(r.ends)-1].Height)
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return nil, err
	}
	tip, err := s.ledgerTip(r.ids, node, scan.FeeGrantsTo)
	r.tip = tip.Height
	return r, err
}

// newestGap is the highest block in (lo, hi] that is not indexed, or zero.
// Counting starts at hi, where a gap is most likely, and widens.
func (s *Server) newestGap(ids []int64, lo, hi int64) (int64, error) {
	if hi <= lo {
		return 0, nil
	}
	if n, err := s.windowIndexed(ids, lo, hi); err != nil || n == 0 {
		return 0, err
	}
	clean, from := hi, hi
	for step := int64(1000); ; step *= 4 {
		if from = max(lo, clean-step); from == clean {
			return 0, nil
		}
		n, err := s.windowIndexed(ids, from, clean)
		if err != nil {
			return 0, err
		}
		if n > 0 {
			break
		}
		clean = from
	}
	for clean-from > 1 {
		mid := from + (clean-from)/2
		n, err := s.windowIndexed(ids, mid, clean)
		if err != nil {
			return 0, err
		}
		if n > 0 {
			from = mid
		} else {
			clean = mid
		}
	}
	return clean, nil
}

// gapped reports whether a gap in the index lies above a stored exact day of
// an account, or anywhere in the span of one with no stored day, so that a
// walk could not settle it.
func (r *staleRun) gapped(reader *Server, addr string) (bool, error) {
	top := r.gap
	holes, err := reader.holeHeights(r.chain, addr, r.ends[0].Height, r.tip)
	if err != nil {
		return false, err
	}
	if len(holes) > 0 {
		top = max(top, holes[len(holes)-1])
	}
	if top == 0 {
		return false, nil
	}
	var at struct{ Exact, Stored bool }
	err = reader.db.Raw(`SELECT EXISTS (SELECT 1 FROM tax_balance_days WHERE chain = @chain AND address = @addr AND status = '' AND height < @top) AS exact,
 EXISTS (SELECT 1 FROM tax_balance_days WHERE chain = @chain AND address = @addr) AS stored`,
		map[string]any{apiChain: r.chain, qpAddr: addr, "top": top}).Scan(&at).Error
	return at.Exact || !at.Stored, err
}

// walk rebuilds one account's rows without storing them. A read the node
// failed to serve is tried again rather than taken for an unknown day.
//
// Once ctx ends the walk is errStaleCut, with how long it had run. It is a
// failed read instead when the node refused it one, or when refusals before
// it left it less than half the run: that says nothing of the walk's length.
func (r *staleRun) walk(ctx context.Context, m BalanceStale, frozen *atomic.Int64, stop <-chan struct{}, logf func(string, ...any)) (staleWalk, error) {
	out := staleWalk{mark: m}
	reader := r.reader.walletReader(r.reader.db.WithContext(ctx))
	began := time.Now()
	ended := func(err error) error {
		if ctx.Err() != nil {
			out.ran = time.Since(began)
			return errStaleCut
		}
		return err
	}
	if gapped, err := r.gapped(reader, m.Address); err != nil {
		return out, ended(err)
	} else if gapped {
		out.held = staleHeldGap
		return out, nil
	}
	if r.opts.Rows >= 0 && filteredModuleAccount(r.chain, m.Address) == "" && !r.consensus[m.Address] {
		n, err := reader.walletRows(m.Address, r.opts.Rows)
		if err != nil {
			return out, ended(err)
		}
		if n > int64(r.opts.Rows) {
			out.held = staleHeldBusy
			return out, nil
		}
	}
	attempts := int64(0)
	rows, err := rebuildWalk(func() ([]BalanceDay, error) {
		attempts, began = attempts+1, time.Now()
		wn := r.node.until(ctx)
		rows, deferRows, err := reader.walletDayChange(r.chain, r.ids, wn, m.Address, r.days, r.ends)
		if ctx.Err() != nil {
			// The walk may have gone on without the reads the end refused.
			cut := ended(nil)
			if n := wn.transient.Load(); n > 0 || (attempts > 1 && out.ran < r.opts.Budget/2) {
				return nil, walkInterrupted{max(n, attempts-1)}
			}
			return nil, cut
		}
		if err != nil {
			return nil, err
		}
		if deferRows > 0 {
			out.held = staleHeldDeferred
			return nil, nil
		}
		if wn.transient.Load() > 0 {
			return nil, walkInterrupted{wn.transient.Load()}
		}
		return rows, nil
	}, frozen, stop, func(format string, a ...any) { logf("balance days: an address with changed history "+format, a...) })
	out.rows = rows
	return out, err
}

// failed counts a failed rebuild, and holds the account after staleTries. A
// node that could not be read says nothing about the account, which only
// moves back in the queue.
func (r *staleRun) failed(m BalanceStale, err error) error {
	up := map[string]any{staleTried: m.Tries + 1}
	if m.Tries+1 >= staleTries && !rebuildTransient(err) && !r.opts.long {
		up["held"] = staleHeldFailed
	}
	return r.s.db.Model(&BalanceStale{}).Where("chain = ? AND address = ? AND marked_at = ?", r.chain, m.Address, m.MarkedAt).Updates(up).Error
}

// cutOff counts a walk the run's end cut off, and after staleCuts leaves the account to a job of its own. The last of them must have had half
// the budget or more: one that began late says little about the walk.
func (r *staleRun) cutOff(w staleWalk, logf func(string, ...any)) error {
	m := w.mark
	up := map[string]any{"cuts": m.Cuts + 1}
	if m.Cuts+1 >= staleCuts && w.ran >= r.opts.Budget/2 {
		up["held"] = staleHeldLong
	}
	logf("balance days: the end of the run cut an address's walk off after %s (cut %d), nothing of it is stored", w.ran.Round(time.Second), m.Cuts+1)
	return r.s.db.Model(&BalanceStale{}).Where("chain = ? AND address = ? AND marked_at = ?", r.chain, m.Address, m.MarkedAt).Updates(up).Error
}

// store writes a batch of walked accounts in one transaction under the
// build row's lock: for each, only the stored days that differ, the supply
// rollup of the days they change corrected in place, and the queue entry
// cleared. An account whose days must not be replaced is held instead.
func (r *staleRun) store(batch []staleWalk) (staleStored, error) {
	var n staleStored
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	own := false
	err := r.s.db.Transaction(func(tx *gorm.DB) error {
		n = staleStored{}
		if busy, err := supplyBackfillRuns(tx, r.chain); err != nil {
			return err
		} else if busy {
			return errStaleBackfill
		}
		var b BalanceBuild
		if err := buildFields(tx).Clauses(clause.Locking{Strength: spanFenceLock}).Where("chain = ?", r.chain).Take(&b).Error; err != nil {
			return err
		}
		if err := rebuildableBuild(b); err != nil {
			return err
		}
		// Another writer of stored days since the walks began owns them.
		if !b.FromDay.Equal(*r.build.FromDay) || !b.ToDay.Equal(*r.build.ToDay) || !b.UpdatedAt.Equal(r.build.UpdatedAt) {
			return errStaleMoved
		}
		if back, err := backwardBuild(tx, r.chain); err != nil {
			return err
		} else if back != nil {
			return errStaleMoved
		}
		if err := refusePendingReindex(tx, r.chain); err != nil {
			return err
		}
		addrs := make([]string, len(batch))
		for i, w := range batch {
			addrs[i] = w.mark.Address
		}
		from, to := r.days[0], r.days[len(r.days)-1]
		prior, window, err := walletsInForce(tx, r.chain, addrs, from, to)
		if err != nil {
			return err
		}
		var deferred []string
		if err := tx.Model(&BalanceDeferred{}).Where("chain = ? AND address IN ?", r.chain, addrs).Pluck("address", &deferred).Error; err != nil {
			return err
		}
		var holds []string
		if err := tx.Model(&BalanceHold{}).Where("chain = ? AND address IN ?", r.chain, addrs).Pluck("address", &holds).Error; err != nil {
			return err
		}
		waits, kept := map[string]bool{}, map[string]bool{}
		for _, a := range deferred {
			waits[a] = true
		}
		for _, a := range holds {
			kept[a] = true
		}
		own = true
		gone, put := map[string]*supplyTotals{}, map[string]*supplyTotals{}
		first := time.Time{}
		for _, w := range batch {
			a := w.mark.Address
			switch {
			case kept[a]:
				w.held = staleHeldKept
			case waits[a] && w.held == "":
				w.held = staleHeldDeferred
			}
			change, err := staleDiff(prior[a], window[a], w.rows, w.held)
			if err != nil {
				return err
			}
			if change.held == "" && change.size() > 0 && r.consensus[a] {
				change.held = staleHeldClass
			}
			mark := tx.Model(&BalanceStale{}).Where("chain = ? AND address = ? AND marked_at = ?", r.chain, a, w.mark.MarkedAt)
			if change.held != "" {
				if change.held == staleHeldGap {
					n.waiting++
					if r.opts.long {
						// The repair does not make the walk shorter.
						continue
					}
				} else {
					n.held++
				}
				if err := mark.Update("held", change.held).Error; err != nil {
					return err
				}
				continue
			}
			if err := mark.Delete(&BalanceStale{}).Error; err != nil {
				return err
			}
			if change.size() == 0 {
				n.same++
				continue
			}
			n.rebuilt++
			n.days += change.size()
			if prior[a] == nil && len(window[a]) == 0 {
				n.first++
			}
			if len(change.drop) > 0 {
				if err := tx.Where("chain = ? AND address = ? AND day IN ?", r.chain, a, change.drop).Delete(&BalanceDay{}).Error; err != nil {
					return err
				}
			}
			if len(change.put) > 0 {
				if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(change.put, 1000).Error; err != nil {
					return err
				}
			}
			if err := supplyDeltas(r.chain, r.consensus[a], prior[a], window[a], gone); err != nil {
				return err
			}
			if err := supplyDeltas(r.chain, r.consensus[a], prior[a], change.rows, put); err != nil {
				return err
			}
			if first.IsZero() || change.first.Before(first) {
				first = change.first
			}
		}
		if n.rebuilt == 0 {
			return nil
		}
		if err := correctSupplyRollup(tx, r.chain, first, to, gone, put); err != nil {
			return err
		}
		return tx.Model(&BalanceBuild{}).Where("chain = ?", r.chain).Update("updated_at", stamp).Error
	})
	if err != nil && own {
		err = staleAccountErr{err}
	}
	if err == nil && n.rebuilt > 0 {
		r.build.UpdatedAt = stamp
	}
	return n, err
}

// staleChange is what turns an account's stored rows into rows.
type staleChange struct {
	rows  []BalanceDay
	put   []BalanceDay
	drop  []string
	first time.Time
	held  string
}

func (c staleChange) size() int { return len(c.put) + len(c.drop) }

// staleDiff compares an account's stored rows of the span with the rows a
// walk over the whole span found, prior being the row in force before it. A
// row is one day's holdings, in force until the next, so equal days are left
// as they are. An account with no stored row that never held anything stays
// without one. A walk that would turn an exact stored day incomplete is not
// stored: a person decides that, unless a gap in the index is the cause, which
// waits for the repair. Nor does a walk's rounding reach a figure
// stored without it: see keepExact.
func staleDiff(prior *BalanceDay, old, rows []BalanceDay, held string) (staleChange, error) {
	c := staleChange{rows: rows, held: held}
	if held != "" {
		return c, nil
	}
	for _, r := range old {
		if spanFenced(r) || r.Status == balanceReindexPending {
			c.held = staleHeldFenced
			return c, nil
		}
	}
	if prior == nil && len(rows) > 0 {
		empty, err := emptyHoldings(rows[0])
		if err != nil {
			return c, err
		}
		if empty && len(old) == 0 && len(rows) == 1 {
			c.rows = nil
			return c, nil
		}
		// An account first stored part way through the span reads as
		// holding nothing before; the walk says so with a row on the
		// span's first day, which it does not need while that still holds.
		if empty && len(old) > 0 && rows[0].Day.Before(old[0].Day) && (len(rows) == 1 || !rows[1].Day.Before(old[0].Day)) {
			trimmed := append([]BalanceDay(nil), rows...)
			if len(rows) > 1 && rows[1].Day.Equal(old[0].Day) {
				trimmed = trimmed[1:]
			} else {
				trimmed[0].Day, trimmed[0].Height, trimmed[0].AnchorHeight = old[0].Day, old[0].Height, old[0].AnchorHeight
			}
			c.rows = trimmed
		}
	}
	if gapHides(prior, old, c.rows) {
		c.held = staleHeldGap
		return c, nil
	}
	rounded := false
	var err error
	if c.rows, rounded, err = keepExact(prior, old, c.rows); err != nil {
		return c, err
	}
	if rounded {
		c.held = staleHeldRounded
		return c, nil
	}
	same := func(a, b BalanceDay) bool {
		return a.Status == b.Status && a.Reason == b.Reason && sameJSON(a.Holdings, b.Holdings)
	}
	note := func(d time.Time) {
		if c.first.IsZero() || d.Before(c.first) {
			c.first = d
		}
	}
	was, is := prior, prior
	for i, j := 0, 0; i < len(old) || j < len(c.rows); {
		takeOld := i < len(old) && (j >= len(c.rows) || !c.rows[j].Day.Before(old[i].Day))
		takeNew := j < len(c.rows) && (i >= len(old) || !old[i].Day.Before(c.rows[j].Day))
		switch {
		case takeOld && takeNew:
			if !same(old[i], c.rows[j]) {
				c.put = append(c.put, c.rows[j])
				note(c.rows[j].Day)
			}
		case takeOld:
			c.drop = append(c.drop, old[i].Day.Format(apiDateLayout))
			note(old[i].Day)
		case takeNew:
			c.put = append(c.put, c.rows[j])
			note(c.rows[j].Day)
		}
		if takeOld {
			was = &old[i]
			i++
		}
		if takeNew {
			is = &c.rows[j]
			j++
		}
		if was != nil && is != nil && was.Status == "" && is.Status != "" {
			c.held = staleHeldWorse
			return c, nil
		}
	}
	return c, nil
}

// gapHides reports whether a day the walk refused for a gap in the index is
// stored as anything but such a day, or not at all: once the gap is repaired
// the walk may settle it.
func gapHides(prior *BalanceDay, old, rows []BalanceDay) bool {
	was, i := prior, 0
	for j, r := range rows {
		for ; i < len(old) && !old[i].Day.After(r.Day); i++ {
			was = &old[i]
		}
		if !indexGap(r) {
			continue
		}
		if was == nil || !indexGap(*was) {
			return true
		}
		for ; i < len(old) && (j+1 == len(rows) || old[i].Day.Before(rows[j+1].Day)); i++ {
			if was = &old[i]; !indexGap(*was) {
				return true
			}
		}
	}
	return false
}

// keepExact is rows with every staked and unbonding figure that old stores at
// least as exactly put back. A walk starts at the newest block, so an
// undelegation made after a day was stored, whose tokens the chain rounded
// down, gives that day's figure a rounding bound it was stored without. Where
// the two agree within the walk's bound the stored figure and its own bound
// stand. Where a figure stored without a bound is contradicted by one that has
// a bound, held is true: a rounded figure may not replace it.
func keepExact(prior *BalanceDay, old, rows []BalanceDay) (out []BalanceDay, held bool, err error) {
	var was, is, last *BalanceDay
	was, is, last = prior, prior, prior
	kept := false
	for i, j := 0, 0; i < len(old) || j < len(rows); {
		takeOld := i < len(old) && (j >= len(rows) || !rows[j].Day.Before(old[i].Day))
		takeNew := j < len(rows) && (i >= len(old) || !old[i].Day.Before(rows[j].Day))
		var at BalanceDay
		if takeOld {
			was, at = &old[i], old[i]
			i++
		}
		if takeNew {
			is, at = &rows[j], rows[j]
			j++
		}
		if is == nil {
			continue
		}
		day := *is
		day.Day, day.Height = at.Day, at.Height
		if was != nil && was.Status == "" && is.Status == "" {
			text, bad, err := mergeExact(*was, *is)
			if err != nil || bad {
				return rows, bad, err
			}
			if text != "" {
				day.Holdings, kept = text, true
			}
		}
		if last == nil || last.Status != day.Status || last.Reason != day.Reason || !sameJSON(last.Holdings, day.Holdings) {
			out = append(out, day)
			last = &day
		}
	}
	if !kept {
		return rows, false, nil
	}
	return out, false, nil
}

// mergeExact is walk's holdings with the figures stored holds at least as
// exactly put back, or "" when there is none to put back. bad is a figure
// stored without a rounding bound that the walk contradicts with one.
func mergeExact(stored, walk BalanceDay) (text string, bad bool, err error) {
	if sameJSON(stored.Holdings, walk.Holdings) {
		return "", false, nil
	}
	is, err := decodeHoldings(walk.Height, walk.Holdings)
	if err != nil {
		return "", false, fmt.Errorf("walked holdings: %w", err)
	}
	if len(is.DelegationError)+len(is.UnbondingError) == 0 {
		return "", false, nil
	}
	was, err := decodeHoldings(stored.Height, stored.Holdings)
	if err != nil {
		return "", false, fmt.Errorf("stored holdings: %w", err)
	}
	num := func(m map[string]*big.Int, k string) *big.Int {
		if v := m[k]; v != nil {
			return v
		}
		return new(big.Int)
	}
	put := func(to, from map[string]*big.Int, k string) {
		if v, ok := from[k]; ok {
			to[k] = v
		} else {
			delete(to, k)
		}
	}
	kept := false
	for _, f := range []struct{ was, wasBound, is, isBound map[string]*big.Int }{
		{was.Delegations, was.DelegationError, is.Delegations, is.DelegationError},
		{was.Unbonding, was.UnbondingError, is.Unbonding, is.UnbondingError},
	} {
		for k, bound := range f.isBound {
			before := num(f.wasBound, k)
			if bound.Sign() <= 0 || bound.Cmp(before) < 0 {
				continue
			}
			off := new(big.Int).Sub(num(f.is, k), num(f.was, k))
			switch {
			case off.CmpAbs(bound) <= 0:
				if off.Sign() != 0 || bound.Cmp(before) != 0 {
					put(f.is, f.was, k)
					put(f.isBound, f.wasBound, k)
					kept = true
				}
			case before.Sign() == 0:
				return "", true, nil
			}
		}
	}
	if !kept {
		return "", false, nil
	}
	text, err = encodeHoldings(is)
	return text, false, err
}

// correctSupplyRollup takes gone off and puts put on the stored supply
// rollup of each day from first to last, inside the transaction that changed
// those days, and moves the fence so a backfill that read them before stores
// nothing. A day with no rollup is left without one. A day keeps the
// consensus set it was summed with: the caller changes no consensus account,
// and any other account is classed alike under every set.
func correctSupplyRollup(tx *gorm.DB, chain string, first, last time.Time, gone, put map[string]*supplyTotals) error {
	exists, err := supplyRollupTables(tx)
	if err != nil || !exists {
		return err
	}
	var stored []BalanceSupplyDay
	if err := tx.Where("chain = ? AND day BETWEEN ? AND ?", chain, first.Format(apiDateLayout), last.Format(apiDateLayout)).Order("day").Find(&stored).Error; err != nil {
		return fmt.Errorf("supply rollup: %w", err)
	}
	byDay := make(map[string]BalanceSupplyDay, len(stored))
	for _, r := range stored {
		byDay[r.Day.UTC().Format(apiDateLayout)] = r
	}
	change := newSupplyTotals()
	var out []BalanceSupplyDay
	for d := first; !d.After(last); d = d.AddDate(0, 0, 1) {
		k := d.Format(apiDateLayout)
		if dt := gone[k]; dt != nil {
			change.plus(dt.negated())
		}
		if dt := put[k]; dt != nil {
			change.plus(dt)
		}
		cur, ok := byDay[k]
		if !ok || change.zero() {
			continue
		}
		total, err := totalsOf(cur)
		if err != nil {
			return fmt.Errorf("supply rollup %s: %w", k, err)
		}
		total.plus(change)
		r, err := total.row(chain, d, cur.ConsensusSHA)
		if err != nil {
			return err
		}
		out = append(out, r)
	}
	if err := storeSupplyRows(tx, out); err != nil {
		return fmt.Errorf("supply rollup: %w", err)
	}
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&BalanceSupplyFence{Chain: chain, ChangedAt: time.Now().UTC()}).Error
}

// zero reports whether t changes nothing.
func (t *supplyTotals) zero() bool {
	if t.wallets != 0 || t.delegated.Sign() != 0 || t.delErr.Sign() != 0 || t.unbonding.Sign() != 0 || t.unbErr.Sign() != 0 {
		return false
	}
	for _, v := range t.statuses {
		if v != 0 {
			return false
		}
	}
	for _, v := range t.liquid {
		if v.Sign() != 0 {
			return false
		}
	}
	return true
}
