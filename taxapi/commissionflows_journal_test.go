package taxapi

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPgSnapshotVisible(t *testing.T) {
	p, err := parsePgSnapshot("100:110:103,107")
	require.NoError(t, err)
	for x, want := range map[uint64]bool{99: true, 100: true, 103: false, 105: true, 107: false, 110: false, 200: false} {
		require.Equal(t, want, p.visible(x), x)
	}
	p, err = parsePgSnapshot("100:100:")
	require.NoError(t, err)
	require.True(t, p.visible(99))
	require.False(t, p.visible(100))
	for _, bad := range []string{"", "1:2", "2:1:", "a:2:", "1:2:x"} {
		_, err := parsePgSnapshot(bad)
		require.Error(t, err, bad)
	}
}

func TestFlowJournalCheck(t *testing.T) {
	prior := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	saved := func(snap string) flowHistoryMarks {
		return flowHistoryMarks{Journal: snap, AsOfHeight: 100, JournalMeta: "M"}
	}
	j := &flowJournal{install: 10, below: 100, trusted: true, meta: "M",
		blocks: []flowJournalBlock{{xid: 150, known: true, height: 90, time: prior.Add(-time.Hour)}, {xid: 210, known: true, height: 120, time: prior.Add(time.Hour)}},
		links:  []flowJournalLink{{xid: 150, addr: "cosmos1old"}, {xid: 210, addr: "cosmos1new"}},
	}
	// The saved run saw the rewrite of an old block (150) and not the new
	// block (210): nothing before the as-of changed, and the new block's
	// address is active.
	c := j.check(saved("200:205:"), prior)
	require.Empty(t, c.reason)
	require.Equal(t, map[string]bool{"cosmos1new": true}, c.active)

	// It did not see the rewrite of the old block: the index changed
	// history the saved trace decided from.
	c = j.check(saved("140:155:150"), prior)
	require.Equal(t, "the index changed rows before the saved as-of", c.reason)

	// A block below the saved as-of height refuses even when its time was
	// since moved past the as-of, and one past the height whose time was
	// moved before it refuses too.
	moved := &flowJournal{install: 10, below: 100, trusted: true, meta: "M", blocks: []flowJournalBlock{{xid: 210, known: true, height: 99, time: prior.Add(48 * time.Hour)}}}
	require.Equal(t, "the index changed rows before the saved as-of", moved.check(saved("200:205:"), prior).reason)
	moved.blocks[0] = flowJournalBlock{xid: 210, known: true, height: 130, time: prior.Add(-time.Minute)}
	require.Equal(t, "the index changed rows before the saved as-of", moved.check(saved("200:205:"), prior).reason)

	// An entry with no block cannot be placed, so it refuses too.
	nb := &flowJournal{install: 10, below: 100, trusted: true, meta: "M", blocks: []flowJournalBlock{{xid: 210}}}
	require.Equal(t, "the index changed rows before the saved as-of", nb.check(saved("200:205:"), prior).reason)

	// A change the journal could not tie to an address refuses.
	nl := &flowJournal{install: 10, below: 100, trusted: true, meta: "M", links: []flowJournalLink{{xid: 210}}}
	require.Equal(t, "the index moved rows the change journal cannot name", nl.check(saved("200:205:"), prior).reason)

	// The journal no longer reaches the saved run, or was reinstalled since.
	require.Equal(t, "the change journal does not reach back to the saved trace", j.check(saved("90:95:"), prior).reason)
	require.Equal(t, "the change journal does not reach back to the saved trace", (&flowJournal{install: 300, below: 100, trusted: true, meta: "M"}).check(saved("200:205:"), prior).reason)

	// A trace saved without its snapshot or its as-of height is traced in
	// full, whatever the journal holds.
	require.Equal(t, "saved trace has no journal snapshot", j.check(flowHistoryMarks{AsOfHeight: 100}, prior).reason)
	require.Equal(t, "saved trace has no as-of height", j.check(flowHistoryMarks{Journal: "200:205:"}, prior).reason)
	require.Equal(t, "saved trace journal snapshot unreadable", j.check(saved("x"), prior).reason)

	// The journal's triggers or tables differ from what the saved run found
	// trusted (a trigger disabled and enabled again between runs), or the
	// saved trace never recorded them.
	require.Equal(t, "the change journal's tables or triggers changed since the saved trace", (&flowJournal{install: 10, below: 100, trusted: true, meta: "N"}).check(saved("200:205:"), prior).reason)
	require.Equal(t, "saved trace has no journal metadata", j.check(flowHistoryMarks{Journal: "200:205:", AsOfHeight: 100}, prior).reason)

	require.Equal(t, "the change journal is not trusted", (&flowJournal{below: 1}).check(saved("200:205:"), prior).reason)
	require.NotEmpty(t, (*flowJournal)(nil).check(saved("200:205:"), prior).reason)
}

// Every resume that asks gets a check that began after it asked; callers
// that ask while one runs share the next one.
func TestFlowSinceStartBeginsAfterTheAsk(t *testing.T) {
	var c flowSinceStart
	var runs atomic.Int64
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	check := func() (string, error) {
		n := runs.Add(1)
		started <- struct{}{}
		if n == 1 {
			<-release
			return "first", nil
		}
		return "later", nil
	}
	first := make(chan string, 1)
	go func() { r, _ := c.after(check); first <- r }()
	<-started
	// Asked while the first check runs: it must not take that result.
	var wg sync.WaitGroup
	got := make([]string, 3)
	for i := range got {
		wg.Add(1)
		go func(i int) { defer wg.Done(); got[i], _ = c.after(check) }(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	require.Equal(t, "first", <-first)
	require.Equal(t, []string{"later", "later", "later"}, got)
	require.Equal(t, int64(2), runs.Load(), "the waiters share one later check")
	r, err := c.after(func() (string, error) { return "", errors.New("down") })
	require.Error(t, err)
	require.Empty(t, r)
}

// A saved index_gap stop records what tracing the wallet found after its
// rules made no stop. When the rules now stop there (a memo rule reaching
// its threshold in the new days), a full trace stops by the rule and never
// reads the history; resume must not keep the gap.
func TestFlowResumeRechecksIndexGapStops(t *testing.T) {
	const gapWallet = "cosmos1gap"
	day := func(d int) time.Time { return flowTestStart.AddDate(0, 0, d) }
	refused := &CommissionReadFailure{Phase: "readiness", Cause: "other", wrappedErr: reportReadinessRequired{ReportReadiness{DecodeErrors: 2}}}
	base := newFakeFlowLedger()
	base.fail = map[string]error{gapWallet: refused}
	base.commission(flowAt(0, 5), flowTestReceiver, 500)
	base.send(flowAt(2, 10), flowTestReceiver, gapWallet, 100)
	stopAt := func(addr string, end time.Time) (flowStop, bool) {
		if addr == gapWallet && end.After(day(10)) {
			return flowStop{Class: flowExchangeLike, Detail: flowMemoHeuristic}, true
		}
		return flowStop{}, false
	}
	group := []string{flowTestReceiver}
	active := func(addr string) bool { return addr == gapWallet }
	l := &windowFlowLedger{fakeFlowLedger: base, decide: stopAt}
	full := newFlowTrace(flowTestValidator, flowTestStart, day(20), l)
	require.NoError(t, full.run(group))
	require.Equal(t, flowExchangeLike, full.stops[gapWallet].Class, "a full trace stops by the rule")

	_, _, err := resumeFrom(t, l, l, group, day(10), day(20), active)
	require.ErrorIs(t, err, errFlowResumeRefused)
	require.Contains(t, err.Error(), "a stop decision changed over the longer window")

	// When the rules still make no stop, the gap is kept and the resumed
	// trace equals a full trace.
	same := &windowFlowLedger{fakeFlowLedger: base}
	full = newFlowTrace(flowTestValidator, flowTestStart, day(20), same)
	require.NoError(t, full.run(group))
	got, stats, err := resumeFrom(t, same, same, group, day(10), day(20), active)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Rechecked)
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(got))
}
