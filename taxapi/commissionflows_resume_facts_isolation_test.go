package taxapi

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Only ledger/decision inputs are synthetic. Fact caching, seeding and rollback
// use dbFlowLoader's actual methods, without a Server or a database connection.
type rollbackFactFlowLedger struct {
	flowLoader
	db      *dbFlowLoader
	target  string
	changed bool
	reads   int
}

var _ flowFactLoader = (*rollbackFactFlowLedger)(nil)

func (l *rollbackFactFlowLedger) factsOver(start, end time.Time) map[string]flowStopFacts {
	return l.db.factsOver(start, end)
}

func (l *rollbackFactFlowLedger) seedFacts(start, end time.Time, saved map[string]flowStopFacts) {
	l.db.seedFacts(start, end, saved)
}

func (l *rollbackFactFlowLedger) memo(start, end time.Time) (int, error) {
	return l.db.factMemo(l.target, start, end, func() (int, error) {
		l.reads++
		if l.changed {
			return 2, nil
		}
		return 1, nil
	})
}

func (l *rollbackFactFlowLedger) stop(addr string, start, end time.Time) (flowStop, error) {
	if addr != l.target {
		return l.flowLoader.stop(addr, start, end)
	}
	n, err := l.memo(start, end)
	if err != nil {
		return flowStop{}, err
	}
	if n == 2 {
		return flowStop{Class: flowWideDistributor, Detail: flowFanoutHeuristic}, nil
	}
	return flowStop{}, nil
}

func TestFlowRefusedResumeRestoresSeededFacts(t *testing.T) {
	day := func(d int) time.Time { return flowTestStart.AddDate(0, 0, d) }
	const target = "cosmos1rollbackfacts"
	ledger := newFakeFlowLedger()
	ledger.commission(flowAt(0, 1), flowTestReceiver, 100)
	ledger.send(flowAt(1, 1), flowTestReceiver, target, 100)
	group := []string{flowTestReceiver}
	prior, end := day(3), day(4)
	loader := func(changed bool) *rollbackFactFlowLedger {
		return &rollbackFactFlowLedger{flowLoader: ledger, target: target, changed: changed,
			db: &dbFlowLoader{mu: &sync.Mutex{}, facts: newFlowFactBook()}}
	}
	trace := func(l *rollbackFactFlowLedger, end time.Time) *flowTrace {
		return newFlowTrace(flowTestValidator, flowTestStart, end, l)
	}
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	st, err := newFlowStateStore(nil, apiMainnet, dir, "fixture", "rollback-facts", nil, time.Time{})
	require.NoError(t, err)
	st.history = func(flowHistoryMarks, time.Time, time.Time) (string, error) { return "", nil }
	old := trace(loader(false), prior)
	old.keepOpen, old.stateTag = true, st.tag
	require.NoError(t, old.run(group))
	tmp, _, err := st.stage(old)
	require.NoError(t, err)
	require.NoError(t, st.commit(old, tmp))
	everyAddressStore(st, prior, end, []string{flowTestReceiver, target})

	referenceLoad := loader(true)
	reference := trace(referenceLoad, end)
	require.NoError(t, reference.run(group))

	l := loader(true)
	// Keep unrelated pre-attempt state, including sender-dependency memoization.
	l.db.facts.note(newFlowFactKey("cosmos1existing", flowTestStart, prior), func(f *flowStopFacts) {
		f.Has, f.Rows = flowFactRows, 17
	})
	l.db.facts.senders["existing-active-set"] = true
	beforeFacts, beforeSenders := cloneMap(l.db.facts.facts), cloneMap(l.db.facts.senders)
	sharedBook := l.db.facts
	fresh := trace(l, end)
	// This is the production caller's actual snapshot/attempt/restore order.
	restore := l.db.evidenceSnapshot()
	var ev CommissionFlowResumeEvidence
	got, err := st.resumeTrace(fresh, group, &ev)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, "a stop decision changed over the longer window", ev.Refused)
	require.NotEmpty(t, ev.PriorSHA256)
	require.Equal(t, 1, l.db.factsOver(flowTestStart, prior)[target].Memo, "saved facts were actually seeded")
	require.Equal(t, 2, l.db.factsOver(flowTestStart, end)[target].Memo, "recheck actually cached a new-window fact")
	reads := l.reads
	stale, err := l.memo(flowTestStart, prior)
	require.NoError(t, err)
	require.Equal(t, 1, stale, "without rollback, seeded facts would answer instead of the live input")
	require.Equal(t, reads, l.reads)

	restore()
	require.Same(t, sharedBook, l.db.facts)
	require.Equal(t, beforeFacts, sharedBook.facts)
	require.Equal(t, beforeSenders, sharedBook.senders)
	live, err := l.memo(flowTestStart, prior)
	require.NoError(t, err)
	require.Equal(t, 2, live)
	require.Equal(t, reads+1, l.reads, "fallback cannot reuse the rejected seed")
	require.NoError(t, fresh.run(group))
	require.Equal(t, reads+2, l.reads, "full fallback also rereads the rejected recheck's new-window fact")
	assertRewindControlOutput(t, reference, fresh)
	require.Equal(t, reference.stopFacts(), fresh.stopFacts())
}
