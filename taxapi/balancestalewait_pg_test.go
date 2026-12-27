package taxapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/stretchr/testify/require"
)

func (sc *staleScenario) index(h int64, on bool) {
	sc.t.Helper()
	require.NoError(sc.t, sc.db.Exec("UPDATE blocks SET block_events_indexed = ? WHERE height = ?", on, h).Error)
}

// saidAt is the first line of the last run's log that has part, or -1.
func (sc *staleScenario) saidAt(part string) int {
	return slices.IndexFunc(sc.log, func(l string) bool { return strings.Contains(l, part) })
}

// failingNode answers its height and refuses every state read, as a node
// that restarts behind its proxy does.
func failingNode(t *testing.T) *ledgerNode {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/blocks/latest") {
			fmt.Fprint(w, `{"block":{"header":{"height":"250"}}}`)
			return
		}
		http.Error(w, "starting", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	rest, err := servicehttp.New(http.DefaultClient, srv.URL)
	require.NoError(t, err)
	return &ledgerNode{rest: rest}
}

// A block missing from the index, or a hole whose accounts are not known,
// only keeps an account waiting: the first run after the repair rebuilds it,
// with no new change and no operator. An account held for a cause that needs
// a person stays held through the same runs.
func TestStaleGapIsTemporaryPostgres(t *testing.T) {
	for name, gap := range map[string]struct {
		open, repair func(sc *staleScenario)
	}{
		"block not indexed": {
			open:   func(sc *staleScenario) { sc.index(200, false) },
			repair: func(sc *staleScenario) { sc.index(200, true) },
		},
		"hole of unknown accounts": {
			open: func(sc *staleScenario) {
				require.NoError(sc.t, sc.db.Exec("INSERT INTO tax_index_holes VALUES (?, 200, 1, false)", segChain).Error)
			},
			repair: func(sc *staleScenario) {
				require.NoError(sc.t, sc.db.Exec("INSERT INTO tax_index_hole_clearances VALUES (?, 200, 1, 1, 1, now())", segChain).Error)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			sc, a, b := movedScenario(t)
			first := testAddress(t, 91)
			sc.f.move(first, "uatom", 5)
			before, person := sc.versions(), sc.wallets[0]
			require.NoError(t, sc.db.Create(&BalanceStale{Chain: segChain, Address: person, MarkedAt: time.Now().UTC(), Held: staleHeldWorse}).Error)
			gap.open(sc)
			sc.lateTransfer(186, a, b, 40)
			sc.lateTransfer(187, sc.wallets[1], first, 5)
			sc.f.move(sc.wallets[1], "uatom", -5)
			for i := 0; i < staleTries+1; i++ {
				require.NoError(t, sc.run())
				for _, w := range []string{a, b, first, sc.wallets[1]} {
					require.Equal(t, staleHeldGap, sc.held(w))
				}
				require.True(t, sc.said("0 failed"))
				require.True(t, sc.said("5 held: 1 (an exact stored day would become incomplete); 4 (wait for a gap"))
				require.Equal(t, before, sc.versions())
			}

			gap.repair(sc)
			require.NoError(t, sc.run())
			require.True(t, sc.said("4 of 4 queued addresses walked, 4 rebuilt (1 stored for the first time)"))
			require.Equal(t, staleHeldWorse, sc.held(person), "a person's decision is not taken by a repair")
			require.Len(t, sc.queued(), 1)
			require.NoError(t, sc.db.Exec("DELETE FROM tax_balance_stale").Error)
			sc.settled(a, b, first, sc.wallets[1])
		})
	}
}

// A gap that opens between the run's look at the index and an account's walk
// is found from the walk itself.
func TestStaleGapFoundByWalkPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	run, err := sc.s.staleRun(segChain, sc.node, everything)
	require.NoError(t, err)
	before := sc.versions()
	sc.index(200, false)
	for _, m := range sc.queued() {
		w, err := run.walk(t.Context(), m, rebuildFreezes(t.Context().Done()), nil, t.Logf)
		require.NoError(t, err)
		require.Empty(t, w.held)
		n, err := run.store([]staleWalk{w})
		require.NoError(t, err)
		require.Equal(t, 1, n.waiting)
		require.Equal(t, staleHeldGap, sc.held(m.Address))
	}
	require.Equal(t, before, sc.versions())
	sc.index(200, true)
	require.NoError(t, sc.run())
	sc.settled(a, b)
}

func TestGapHides(t *testing.T) {
	day := func(n int, status, reason string) BalanceDay {
		return BalanceDay{Day: correctionDay(n), Status: status, Reason: reason}
	}
	gap, exact := day(2, balanceIncompleteS, "3 blocks"+gapNotIndexed), day(2, "", "")
	other := day(2, balanceIncompleteS, "a slash could not be matched")
	at := func(d BalanceDay, n int) BalanceDay { d.Day = correctionDay(n); return d }
	for name, c := range map[string]struct {
		prior     *BalanceDay
		old, rows []BalanceDay
		want      bool
	}{
		"no gap":                        {old: []BalanceDay{exact}, rows: []BalanceDay{other, at(exact, 4)}},
		"over an exact day":             {old: []BalanceDay{exact}, rows: []BalanceDay{gap, at(exact, 4)}, want: true},
		"over a day without a row":      {rows: []BalanceDay{gap}, want: true},
		"over a day before its first":   {old: []BalanceDay{at(gap, 3)}, rows: []BalanceDay{gap}, want: true},
		"over another reason":           {old: []BalanceDay{other}, rows: []BalanceDay{gap}, want: true},
		"stored with the gap":           {old: []BalanceDay{gap, at(exact, 4)}, rows: []BalanceDay{gap, at(exact, 4)}},
		"in force from before the span": {prior: &gap, rows: []BalanceDay{at(gap, 3)}},
		"exact later in the gap":        {old: []BalanceDay{gap, at(exact, 3)}, rows: []BalanceDay{gap, at(exact, 4)}, want: true},
		"not reached":                   {old: []BalanceDay{exact}, rows: []BalanceDay{at(day(2, balanceNotReached, ""), 2)}, want: true},
	} {
		require.Equal(t, c.want, gapHides(c.prior, c.old, c.rows), name)
	}
}

func TestNewestGapPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	find := func(lo, hi int64) int64 {
		n, err := sc.s.balanceReader().newestGap(sc.ids, lo, hi)
		require.NoError(t, err)
		return n
	}
	require.Zero(t, find(147, 250))
	require.Zero(t, find(250, 250))
	for _, h := range []int64{148, 199, 200, 250} {
		sc.index(h, false)
		require.Equal(t, h, find(147, 250))
	}
	require.EqualValues(t, 200, find(147, 249))
	require.EqualValues(t, 148, find(147, 198))
	require.Zero(t, find(200, 249))

	// Far from the tip, past the first steps of the search.
	require.NoError(t, sc.db.Exec("INSERT INTO blocks SELECT h, 1, h, timestamptz '2025-03-08 00:00:00+00' + h * interval '1 second', true, true FROM generate_series(251, 30000) h").Error)
	require.EqualValues(t, 250, find(147, 30000))
	sc.index(1777, false)
	require.EqualValues(t, 1777, find(147, 30000))
}

// A node that cannot be read never holds an account, however many runs it
// lasts; a failure of the account's own still does.
func TestStaleOutageHoldsNobodyPostgres(t *testing.T) {
	delays := rebuildRetryDelays
	t.Cleanup(func() { rebuildRetryDelays = delays })
	rebuildRetryDelays = nil
	sc, a, b := movedScenario(t)
	sc.lateTransfer(186, a, b, 40)
	up := sc.node
	sc.node = failingNode(t)
	for i := 1; i <= staleTries+1; i++ {
		require.NoError(t, sc.run())
		require.True(t, sc.said("2 failed"))
		for _, q := range sc.queued() {
			require.Empty(t, q.Held)
			require.Equal(t, i, q.Tries)
		}
	}
	require.True(t, sc.said("2 addresses wait their turn (2 after 3 or more failed tries), 0 held"))
	sc.node = up
	require.NoError(t, sc.run())
	sc.settled(a, b)
}

// The wait before a walk is tried again ends with the budget. A walk that
// still fails then is a try, so the other accounts go first next time, and
// however often it happens the account is not taken for a long one.
func TestStaleRetriesEndWithBudgetPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	sc.lateTransfer(186, a, b, 40)
	sc.node = failingNode(t)
	sc.s.SetStaleOptions(StaleOptions{Budget: 3 * time.Second, Rows: -1})
	start := time.Now()
	require.NoError(t, sc.run())
	require.Less(t, time.Since(start), rebuildRetryDelays[0], "the first retry alone waits 10 s")
	require.True(t, sc.said("(try 1): "))
	require.True(t, sc.said("1 failed, 0 cut off by the end of the run, 1 left for the next run"))
	tries := func() (n []int) {
		for _, q := range sc.queued() {
			require.Empty(t, q.Held)
			require.Zero(t, q.Cuts)
			n = append(n, q.Tries)
		}
		slices.Sort(n)
		return n
	}
	require.Equal(t, []int{0, 1}, tries())
	require.NoError(t, sc.run())
	require.Equal(t, []int{1, 1}, tries(), "the account that failed made room for the other")
	for range 3 {
		require.NoError(t, sc.run())
	}
	require.Equal(t, []int{2, 3}, tries())
}

// lastLine requires the run's log to end with the counts of the queue.
func (sc *staleScenario) lastLine(want string) {
	sc.t.Helper()
	require.Equal(sc.t, len(sc.log)-1, sc.saidAt("wait their turn"), "the run's last line")
	require.Contains(sc.t, sc.log[len(sc.log)-1], want)
}

func (sc *staleScenario) mark(addr string) BalanceStale {
	sc.t.Helper()
	var q BalanceStale
	require.NoError(sc.t, sc.db.Where("chain = ? AND address = ?", segChain, addr).Take(&q).Error)
	return q
}

// slow keeps the node from answering a read of addr's state for hold, or for
// as long as the walk waits. It counts those reads.
func (sc *staleScenario) slow(addr string, hold time.Duration) *atomic.Int64 {
	var reads atomic.Int64
	sc.f.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, addr) {
			return false
		}
		reads.Add(1)
		select {
		case <-r.Context().Done():
			return true
		case <-time.After(hold):
			return false
		}
	}
	return &reads
}

// The end of the run cuts off a walk still going, with nothing of it stored.
// After the second cut the account is on a list every later run skips and
// counts, whatever changes for it, until the operator's own run rebuilds it.
// The accounts beside it are rebuilt throughout.
func TestStaleLongWalkIsListedPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	sc.workers = 2
	sc.lateTransfer(186, a, b, 40)
	before := sc.versionsOf(a)
	reads := sc.slow(a, time.Hour)
	const budget = 3 * time.Second
	sc.s.SetStaleOptions(StaleOptions{Budget: budget, Rows: -1})

	start := time.Now()
	require.NoError(t, sc.run())
	require.Less(t, time.Since(start), budget+2*time.Second)
	require.True(t, sc.said("1 of 2 queued addresses walked, 1 rebuilt"))
	require.True(t, sc.said("0 failed, 1 cut off by the end of the run, 0 left for the next run"))
	q := sc.mark(a)
	require.Equal(t, 1, q.Cuts)
	require.Zero(t, q.Tries)
	require.Empty(t, q.Held)
	require.True(t, sameDays(sc.walkedQuick(b), sc.stored(b)), "the other account is stored after the cut")

	require.NoError(t, sc.run())
	q = sc.mark(a)
	require.Equal(t, staleCuts, q.Cuts)
	require.Equal(t, staleHeldLong, q.Held)
	listed := "0 addresses wait their turn (0 after 3 or more failed tries), 1 held: 1 (takes longer than the hourly run has, rebuild with -days-stale-long)"
	sc.lastLine(listed)
	require.Equal(t, before, sc.versionsOf(a))

	// Neither a new change nor a run that tries held accounts walks it.
	was := reads.Load()
	for i, opts := range []StaleOptions{{Budget: 2 * budget, Rows: -1}, {Budget: 2 * budget, Rows: -1, Held: true}} {
		sc.lateTransfer(int64(187+i), a, b, 0)
		plan, err := sc.s.StaleDryRun(segChain, "cosmos", opts)
		require.NoError(t, err)
		require.Equal(t, 1, plan.Held[staleHeldLong], "%v", plan.Held)
		sc.s.SetStaleOptions(opts)
		require.NoError(t, sc.run())
		require.True(t, sc.said("1 of 1 queued addresses walked"))
		sc.lastLine(listed)
		require.Equal(t, staleHeldLong, sc.mark(a).Held)
		require.Equal(t, staleCuts, sc.mark(a).Cuts)
	}
	require.Equal(t, was, reads.Load())
	require.Equal(t, before, sc.versionsOf(a))

	// Its own run has no deadline, leaves the rest of the queue alone, and
	// keeps the account listed while it cannot be walked.
	sc.lateTransfer(189, sc.wallets[0], sc.wallets[1], 0)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	delays := rebuildRetryDelays
	t.Cleanup(func() { rebuildRetryDelays = delays })
	rebuildRetryDelays = nil
	up := sc.node
	sc.node = failingNode(t)
	for range staleTries {
		sc.log = nil
		require.NoError(t, sc.s.RebuildStaleLong(segChain, sc.node, 1, sc.logf))
	}
	sc.lastLine("2 addresses wait their turn")
	require.Equal(t, staleHeldLong, sc.mark(a).Held)
	sc.index(200, false)
	sc.log, sc.node = nil, up
	require.NoError(t, sc.s.RebuildStaleLong(segChain, sc.node, 1, sc.logf))
	require.True(t, sc.said("1 waiting for the index"))
	require.Equal(t, staleHeldLong, sc.mark(a).Held)
	sc.index(200, true)
	require.Equal(t, before, sc.versionsOf(a))

	sc.s.SetStaleOptions(StaleOptions{Budget: time.Second, Rows: 0})
	sc.slow(a, 2*time.Second)
	sc.log = nil
	require.NoError(t, sc.s.RebuildStaleLong(segChain, sc.node, 2, sc.logf))
	require.True(t, sc.said("1 of 1 queued addresses walked, 1 rebuilt"))
	sc.lastLine("2 addresses wait their turn (0 after 3 or more failed tries), 0 held")
	sc.f.before = nil
	sc.s.SetStaleOptions(DefaultStaleOptions)
	require.NoError(t, sc.run())
	sc.settled(a, b)
}

// walkedQuick is walked without what slows the node.
func (sc *staleScenario) walkedQuick(addr string) []BalanceDay {
	before := sc.f.before
	sc.f.before = nil
	defer func() { sc.f.before = before }()
	return sc.walked(addr)
}

// A walk cut off once goes first in the next run. One cut off again before
// it had half the budget is not listed yet: it began too late to tell.
func TestStaleCutWalkGoesFirstPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	require.NoError(t, sc.db.Model(&BalanceStale{}).Where("address = ?", b).Updates(map[string]any{"cuts": 1, "tries": 2, "marked_at": time.Now().UTC().Add(time.Minute)}).Error)
	reads := sc.slow(b, time.Hour)
	const budget = 8 * time.Second
	sc.s.SetStaleOptions(StaleOptions{Budget: budget, Rows: -1})
	require.NoError(t, sc.db.Model(&BalanceStaleCursor{}).Where("chain = ?", segChain).Update("budget_from", time.Now().UTC().Add(-budget+2*time.Second)).Error)
	require.NoError(t, sc.run())
	require.EqualValues(t, 1, reads.Load())
	require.True(t, sc.said("0 of 2 queued addresses walked"))
	require.True(t, sc.said("1 cut off by the end of the run, 1 left for the next run"))
	require.Equal(t, 2, sc.mark(b).Cuts)
	require.Empty(t, sc.mark(b).Held)

	sc.s.SetStaleOptions(StaleOptions{Budget: 3 * time.Second, Rows: -1})
	require.NoError(t, sc.run())
	require.EqualValues(t, 2, reads.Load())
	require.Equal(t, 3, sc.mark(b).Cuts)
	require.Equal(t, staleHeldLong, sc.mark(b).Held)
	require.Zero(t, sc.mark(a).Cuts)
}

// A walk the node failed and that was cut off on its second try is a failed
// one: the time the outage took is not the walk's.
func TestStaleCutAfterOutageIsATryPostgres(t *testing.T) {
	sc, a, _ := movedScenario(t)
	delays, settle := rebuildRetryDelays, rebuildFreezeSettle
	t.Cleanup(func() { rebuildRetryDelays, rebuildFreezeSettle = delays, settle })
	rebuildRetryDelays, rebuildFreezeSettle = []time.Duration{3 * time.Second}, 0
	var down atomic.Bool
	down.Store(true)
	sc.f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, a) {
			return false
		}
		if down.Load() {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			// The node is back, but slow, once the first walk is over.
			time.AfterFunc(time.Second, func() { down.Store(false) })
			return true
		}
		<-r.Context().Done()
		return true
	}
	sc.lateTransfer(186, a, a, 0)
	sc.s.SetStaleOptions(StaleOptions{Budget: 5 * time.Second, Rows: -1})
	require.NoError(t, sc.run())
	require.True(t, sc.said("walking it again in 3s"))
	require.True(t, sc.said("1 failed, 0 cut off"))
	require.Equal(t, 1, sc.mark(a).Tries)
	require.Zero(t, sc.mark(a).Cuts)
}

// The database reads of a walk end with the run too.
func TestStaleCutEndsDatabaseReadsPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	run, err := sc.s.staleRun(segChain, sc.node, DefaultStaleOptions)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = run.walk(ctx, sc.mark(a), new(atomic.Int64), nil, t.Logf)
	require.ErrorIs(t, err, errStaleCut)
}

// A node that refuses the run after the new day was appended fails it, and
// the day is stored all the same.
func TestStaleFailedRunKeepsNewDayPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	for _, v := range sc.f.validators {
		for _, h := range []int{219, 243} {
			require.NoError(t, sc.db.Exec("INSERT INTO tax_validator_rates VALUES (?, ?, ?, ?, ?)", segChain, v.op, h, v.tokens, v.shares).Error)
		}
	}
	sc.lateTransfer(186, a, b, 40)
	sc.f.transfer(225, sc.wallets[0], sc.wallets[1], 3, "uatom")
	newDay := func() (n int64) {
		require.NoError(t, sc.db.Model(&BalanceDay{}).Where("chain = ? AND day = ?", segChain, correctionDay(6)).Count(&n).Error)
		return n
	}
	require.Zero(t, newDay())
	before := sc.versions()
	sc.f.before = func(w http.ResponseWriter, _ *http.Request) bool {
		sc.mu.Lock()
		defer sc.mu.Unlock()
		if sc.saidAt("appended 2025-03-06") < 0 {
			return false
		}
		http.Error(w, "starting", http.StatusServiceUnavailable)
		return true
	}
	require.Error(t, sc.runThrough(correctionDay(6)))
	require.GreaterOrEqual(t, sc.saidAt("appended 2025-03-06"), 0)
	require.Contains(t, sc.log[len(sc.log)-2], "the run failed: ")
	sc.lastLine("2 addresses wait their turn")
	build, err := sc.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.True(t, build.ToDay.Equal(correctionDay(6)))
	require.NotZero(t, newDay())
	after := sc.versions()
	for k, v := range before {
		require.Equal(t, v, after[k], "a stored day is as it was")
	}

	sc.f.before = nil
	require.NoError(t, sc.runThrough(correctionDay(6)))
	sc.to = correctionDay(6)
	sc.settled(a, b, sc.wallets[0], sc.wallets[1])
}

// New days are stored before the changes are read or an account is rebuilt,
// and whether or not either works.
func TestAppendGoesBeforeChangedHistoryPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	for _, v := range sc.f.validators {
		for _, h := range []int{219, 243} {
			require.NoError(t, sc.db.Exec("INSERT INTO tax_validator_rates VALUES (?, ?, ?, ?, ?)", segChain, v.op, h, v.tokens, v.shares).Error)
		}
	}
	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.db.Exec("UPDATE report_evidence_pruned SET below = '4000000000'").Error)
	require.ErrorContains(t, sc.runThrough(correctionDay(6)), "trimmed")
	require.GreaterOrEqual(t, sc.saidAt("appended 2025-03-06"), 0, "a read of the changes that fails does not stop the new day")

	require.NoError(t, sc.db.Exec("UPDATE report_evidence_pruned SET below = '0'").Error)
	require.NoError(t, sc.db.Exec("UPDATE tax_balance_stale_cursors SET budget_from = NULL").Error)
	require.NoError(t, sc.db.Exec("UPDATE tax_balance_builds SET to_day = '2025-03-05'").Error)
	require.NoError(t, sc.runThrough(correctionDay(6)))
	sc.to = correctionDay(6)
	added, read, rebuilt := sc.saidAt("appended 2025-03-06"), sc.saidAt("changed since the last run"), sc.saidAt("queued addresses walked")
	require.True(t, 0 <= added && added < read && read < rebuilt, "%d %d %d", added, read, rebuilt)
	sc.settled(a, b)
}

// Retries of a failed run share its budget: once it is spent they only
// append. A run that succeeds gives the next one its whole budget, and so
// does the hour.
func TestStaleRetriesShareBudgetPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	from := func() *time.Time {
		var c BalanceStaleCursor
		require.NoError(t, sc.db.Where("chain = ?", segChain).Take(&c).Error)
		return c.BudgetFrom
	}
	require.Nil(t, from(), "a run that succeeded leaves nothing to share")

	require.NoError(t, sc.db.Exec("UPDATE report_evidence_pruned SET below = '4000000000'").Error)
	require.Error(t, sc.run())
	began := from()
	require.NotNil(t, began)
	require.Error(t, sc.run())
	require.True(t, began.Equal(*from()), "the retry counts from the first start")
	require.NoError(t, sc.db.Exec("UPDATE report_evidence_pruned SET below = '0'").Error)

	sc.lateTransfer(186, a, b, 40)
	before := sc.versions()
	at := func(ago time.Duration) {
		require.NoError(t, sc.db.Model(&BalanceStaleCursor{}).Where("chain = ?", segChain).Update("budget_from", time.Now().UTC().Add(-ago)).Error)
	}
	at(51 * time.Minute)
	require.NoError(t, sc.run())
	require.True(t, sc.said("2 addresses with changed history wait for the next run"))
	require.Equal(t, before, sc.versions())
	require.Nil(t, from())

	at(staleRetryWindow + time.Second)
	require.NoError(t, sc.run())
	sc.settled(a, b)
}

// A run killed after it appended a day and before it read the changes leaves
// the read to the next one, which finds the change and does not take the
// blocks of the new day for late ones.
func TestStaleReadSurvivesKilledRunPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	other := testAddress(t, 40)
	for _, v := range sc.f.validators {
		for _, h := range []int{219, 243} {
			require.NoError(t, sc.db.Exec("INSERT INTO tax_validator_rates VALUES (?, ?, ?, ?, ?)", segChain, v.op, h, v.tokens, v.shares).Error)
		}
	}
	sc.lateTransfer(186, a, b, 40)
	sc.lateTransfer(230, other, sc.wallets[0], 0)
	follow, err := sc.s.lookStale(segChain, t.Logf)
	require.NoError(t, err)
	require.True(t, follow)
	require.NoError(t, sc.s.appendNewDays(segChain, "cosmos", sc.node, correctionDay(6), 1, t.Logf))
	sc.to = correctionDay(6)

	// Indexed between the append and the retry: one of a day stored before
	// it, and one of the new day, which only the run after the retry reads.
	sc.lateTransfer(188, a, b, 0)
	sc.lateTransfer(229, sc.wallets[1], sc.wallets[3], 0)
	require.NoError(t, sc.run())
	require.True(t, sc.said("naming 2 addresses"))
	sc.settled(a, b)

	require.NoError(t, sc.run())
	require.True(t, sc.said("naming 4 addresses"), "read on from before the append")
	require.NoError(t, sc.run())
	require.True(t, sc.said("naming 0 addresses"))
}

// Every run says how many accounts are held and why, also one that leaves
// the queue alone.
func TestStaleCountsHeldEveryRunPostgres(t *testing.T) {
	sc, a, _ := movedScenario(t)
	_, err := sc.s.HoldBalanceDays(segChain, "cosmos", []string{sc.wallets[0], sc.wallets[1]}, holdReason, holdSetBy)
	require.NoError(t, err)
	none := "0 addresses wait their turn (0 after 3 or more failed tries), 0 held; 2 on the permanent hold list"
	require.NoError(t, sc.run())
	require.True(t, sc.said(none))

	require.NoError(t, sc.db.Create(&[]BalanceStale{
		{Chain: segChain, Address: sc.wallets[3], MarkedAt: time.Now().UTC(), Held: staleHeldFailed},
		{Chain: segChain, Address: sc.wallets[4], MarkedAt: time.Now().UTC(), Held: staleHeldFailed},
		{Chain: segChain, Address: sc.wallets[5], MarkedAt: time.Now().UTC(), Held: staleHeldFenced},
	}).Error)
	sc.lateTransfer(186, a, sc.wallets[0], 40)
	check := func(want string) {
		t.Helper()
		require.Equal(t, len(sc.log)-1, sc.saidAt("wait their turn"), "the run's last line")
		require.Contains(t, sc.log[len(sc.log)-1], want)
	}
	four := "4 held: 1 (has days fenced against a rebuild); 1 (is held permanently by an operator); 2 (its rebuild failed repeatedly); 2 on the permanent hold list"

	sc.s.SetStaleOptions(StaleOptions{})
	require.NoError(t, sc.run())
	check("1 addresses wait their turn (0 after 3 or more failed tries), " + four)
	sc.s.SetStaleOptions(DefaultStaleOptions)

	require.NoError(t, sc.db.Exec("UPDATE report_evidence_pruned SET below = '4000000000'").Error)
	sc.s.SetStaleOptions(StaleOptions{})
	require.Error(t, sc.run())
	check("1 addresses wait their turn (0 after 3 or more failed tries), " + four)
	require.Contains(t, sc.log[len(sc.log)-2], "balance days: the run failed: ", "the error goes before the counts")
	sc.s.SetStaleOptions(DefaultStaleOptions)
	require.NoError(t, sc.db.Exec("UPDATE report_evidence_pruned SET below = '0'").Error)

	require.NoError(t, sc.run())
	check("0 addresses wait their turn (0 after 3 or more failed tries), " + four)
}
