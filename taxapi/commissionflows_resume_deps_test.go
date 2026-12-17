package taxapi

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// windowFlowLedger is a fake ledger whose stop decisions may depend on the
// trace window, with optional dependency answers and concurrent rechecks.
type windowFlowLedger struct {
	*fakeFlowLedger
	mu     sync.Mutex
	decide func(addr string, end time.Time) (flowStop, bool)
	deps   func(addr string, active func(string) bool) bool
	slots  int
}

func (l *windowFlowLedger) stop(addr string, start, end time.Time) (flowStop, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.decide != nil {
		if s, ok := l.decide(addr, end); ok {
			l.stopped = append(l.stopped, addr)
			return s, nil
		}
	}
	return l.fakeFlowLedger.stop(addr, start, end)
}

func (l *windowFlowLedger) prefetchSlots() int { return l.slots }

// windowFlowDeps adds dependency answers to a windowFlowLedger.
type windowFlowDeps struct{ *windowFlowLedger }

func (l windowFlowDeps) stopDependsOnActive(addr string, from, prior, _ time.Time, active func(string) bool, _ string) (bool, error) {
	return l.deps(addr, active), nil
}

// resumeFrom traces to cut on first, keeps the state, and resumes it on next
// to end.
func resumeFrom(t *testing.T, first, next flowLoader, group []string, cut, end time.Time, active func(string) bool) (*flowTrace, flowResumeStats, error) {
	t.Helper()
	tr := newFlowTrace(flowTestValidator, flowTestStart, cut, first)
	tr.keepOpen = true
	require.NoError(t, tr.run(group))
	var buf bytes.Buffer
	_, err := tr.writeState(&buf)
	require.NoError(t, err)
	got, err := readFlowState(&buf, next)
	require.NoError(t, err)
	stats, err := got.resume(end, group, active)
	return got, stats, err
}

// A deposit address with no rows in the new days stops being one because
// its receiver, which has rows in the new days, is no longer a hot wallet
// over the longer window. A full trace then follows the deposit address;
// resume must not keep it stopped.
func TestFlowResumeRechecksStopWhoseReceiverIsActive(t *testing.T) {
	const deposit, hot, onward = "cosmos1deposit", "cosmos1hotwallet", "cosmos1onward"
	day := func(d int) time.Time { return flowTestStart.AddDate(0, 0, d) }
	base := newFakeFlowLedger()
	base.commission(flowAt(0, 5), flowTestReceiver, 500)
	base.send(flowAt(2, 10), flowTestReceiver, deposit, 100)
	base.send(flowAt(3, 10), deposit, hot, 100)
	base.send(flowAt(4, 10), flowTestReceiver, onward, 50)
	// The hot wallet stakes in the new days, so over the longer window it
	// is no longer a hot wallet and the deposit address is no longer one.
	stopAt := func(addr string, end time.Time) (flowStop, bool) {
		if addr != deposit {
			return flowStop{}, false
		}
		if end.After(day(10)) {
			return flowStop{}, true
		}
		return flowStop{Class: flowExchangeLike, Detail: flowDepositHeuristic}, true
	}
	group := []string{flowTestReceiver}
	active := func(addr string) bool { return addr == hot }
	l := &windowFlowLedger{fakeFlowLedger: base, decide: stopAt}
	full := newFlowTrace(flowTestValidator, flowTestStart, day(20), l)
	require.NoError(t, full.run(group))
	require.Equal(t, flowStop{}, full.stops[deposit], "a full trace follows the deposit address")

	// The old resume: only active addresses are decided again, so the
	// deposit address stays stopped and the result differs from a full
	// trace.
	got, stats, err := resumeFrom(t, l, l, group, day(10), day(20), active)
	require.NoError(t, err)
	require.Equal(t, 0, stats.Rechecked)
	require.NotEqual(t, flowTraceSummary(full), flowTraceSummary(got), "without dependencies the resumed trace keeps the stale stop")

	// With dependencies, the deposit address is decided again, the decision
	// changed, and resume refuses so the caller traces in full.
	deps := windowFlowDeps{&windowFlowLedger{fakeFlowLedger: base, decide: stopAt, deps: func(addr string, active func(string) bool) bool {
		return addr == deposit && active(hot)
	}}}
	_, _, err = resumeFrom(t, l, deps, group, day(10), day(20), active)
	require.ErrorIs(t, err, errFlowResumeRefused)
	require.Contains(t, err.Error(), "a stop decision changed over the longer window")

	// When the decision does not change, the dependent recheck is counted
	// and the resumed trace equals a full trace.
	same := windowFlowDeps{&windowFlowLedger{fakeFlowLedger: base, deps: func(addr string, active func(string) bool) bool {
		return addr == deposit && active(hot)
	}}}
	base.stops[deposit] = flowStop{Class: flowExchangeLike, Detail: flowDepositHeuristic}
	full = newFlowTrace(flowTestValidator, flowTestStart, day(20), same)
	require.NoError(t, full.run(group))
	got, stats, err = resumeFrom(t, same, same, group, day(10), day(20), active)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Rechecked)
	require.Equal(t, 1, stats.DependentRechecked)
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(got))
}

// Deciding many saved stops at once gives what deciding them one by one
// gives, in the same order, on the resume equivalence corpus.
func TestFlowResumeConcurrentRechecksEqualFullTrace(t *testing.T) {
	for seed := int64(1); seed <= 6; seed++ {
		base, group := randomFlowLedger(seed, 300)
		l := &windowFlowLedger{fakeFlowLedger: base, slots: 8}
		end := flowTestStart.AddDate(0, 0, 80)
		full := newFlowTrace(flowTestValidator, flowTestStart, end, l)
		full.maxHops = 5
		require.NoError(t, full.run(group))
		for _, cutDay := range []int{10, 45, 79} {
			first := newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, cutDay), l)
			first.maxHops, first.keepOpen = 5, true
			require.NoError(t, first.run(group))
			var buf bytes.Buffer
			_, err := first.writeState(&buf)
			require.NoError(t, err)
			got, err := readFlowState(&buf, l)
			require.NoError(t, err)
			stats, err := got.resume(end, group, everyAddress)
			require.NoError(t, err, "seed %d cut %d", seed, cutDay)
			require.Positive(t, stats.Rechecked)
			require.Equal(t, flowTraceSummary(full), flowTraceSummary(got), "seed %d cut %d", seed, cutDay)
		}
	}
	// A changed decision refuses whichever goroutine reads it.
	base, group := randomFlowLedger(3, 300)
	var changed string
	l := &windowFlowLedger{fakeFlowLedger: base, slots: 8}
	first := newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, 40), l)
	first.maxHops, first.keepOpen = 5, true
	require.NoError(t, first.run(group))
	for _, a := range sortedStopKeys(first.stops) {
		if first.stops[a].Class == "" {
			changed = a
		}
	}
	require.NotEmpty(t, changed)
	var buf bytes.Buffer
	_, err := first.writeState(&buf)
	require.NoError(t, err)
	l.decide = func(addr string, end time.Time) (flowStop, bool) {
		if addr == changed {
			return flowStop{Class: flowExchangeLike, Detail: flowHotHeuristic}, true
		}
		return flowStop{}, false
	}
	got, err := readFlowState(&buf, l)
	require.NoError(t, err)
	_, err = got.resume(flowTestStart.AddDate(0, 0, 80), group, everyAddress)
	require.ErrorIs(t, err, errFlowResumeRefused)
}
