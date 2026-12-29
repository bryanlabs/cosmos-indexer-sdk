package taxapi

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// This is an explicit, test-only rewind candidate. The fixture knows the first
// use of the changed decision; production state does not record that provenance.
// Do not infer a clean boundary from a wallet's Since or its absence in Wallets:
// terminal stops, distributor decisions and receiver probes can precede loading.
func TestFlowDepth10ChangedStopRewindControl(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed bool
		clean   bool
	}{
		{"unchanged_latest", false, true},
		{"changed_explicit_clean_checkpoint", true, true},
		{"changed_no_clean_checkpoint_full_fallback", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			day := func(d int) time.Time { return flowTestStart.AddDate(0, 0, d) }
			const target = "cosmos1rewind10"
			chain := []string{flowTestReceiver,
				"cosmos1rewind1", "cosmos1rewind2", "cosmos1rewind3",
				"cosmos1rewind4", "cosmos1rewind5", "cosmos1rewind6",
				"cosmos1rewind7", "cosmos1rewind8", "cosmos1rewind9", target,
				"cosmos1rewind11"}
			l := newFakeFlowLedger()
			l.commission(flowAt(0, 1), flowTestReceiver, 100)
			for i := 1; i <= 10; i++ {
				l.send(flowAt(2, i), chain[i-1], chain[i], 100)
			}
			l.send(flowAt(3, 1), target, chain[11], 100)
			group := []string{flowTestReceiver}
			end, latestDay, cleanDay := day(6), day(4), day(1)
			firstUse := flowAt(2, 10).Time

			dir := filepath.Join(t.TempDir(), "state")
			require.NoError(t, os.Mkdir(dir, 0o700))
			st, err := newFlowStateStore(nil, apiMainnet, dir, "fixture", "depth10", nil, time.Time{})
			require.NoError(t, err)
			// No DB: both history and active-address answers are constructed.
			st.history = func(flowHistoryMarks, time.Time, time.Time) (string, error) { return "", nil }
			fresh := func(asOf time.Time) *flowTrace {
				tr := newFlowTrace(flowTestValidator, flowTestStart, asOf, l)
				tr.maxHops = 10
				return tr
			}
			var cleanState bytes.Buffer
			if tc.clean {
				tr := fresh(cleanDay)
				tr.keepOpen, tr.stateTag = true, st.tag
				require.NoError(t, tr.run(group))
				// Exhaustive for this deliberately simple fixture: there are no
				// evidence-loader probes or other indirect stop dependencies.
				require.True(t, tr.AsOf.Before(firstUse))
				require.NotContains(t, tr.stops, target)
				require.NotContains(t, tr.sources, target)
				require.NotContains(t, tr.Wallets, target)
				_, err := tr.writeState(&cleanState)
				require.NoError(t, err)
				tmp, _, err := st.stage(tr)
				require.NoError(t, err)
				require.NoError(t, st.commit(tr, tmp))
			}
			latest := fresh(latestDay)
			latest.keepOpen, latest.stateTag = true, st.tag
			require.NoError(t, latest.run(group))
			require.Equal(t, 10, latest.Wallets[target].Hop, "actually exercises hop ten")
			require.NotContains(t, latest.Wallets, chain[11])
			require.Equal(t, "100", fate(latest, flowRuleFIFO, "2025-01", flowBeyondHops, "", false))
			tmp, _, err := st.stage(latest)
			require.NoError(t, err)
			require.NoError(t, st.commit(latest, tmp))
			path, prior, err := st.latest(flowTestValidator, end)
			require.NoError(t, err)
			require.Equal(t, latestDay, prior)
			require.Equal(t, latestDay.Format(time.DateOnly)+".state", filepath.Base(path))
			everyAddressStore(st, latestDay, end, chain)

			// Only the stop input changes. Full and resumed/replayed paths
			// below see exactly the same final events and decision inputs.
			l.wide[target] = tc.changed
			full := fresh(end)
			require.NoError(t, full.run(group))
			candidate := fresh(end)
			var ev CommissionFlowResumeEvidence
			got, err := st.resumeTrace(candidate, group, &ev)
			require.NoError(t, err)
			require.Equal(t, latestDay.Format(time.DateOnly), ev.PriorAsOf)
			if !tc.changed {
				require.NotNil(t, got, ev.Refused)
				require.Empty(t, ev.Refused)
				assertRewindControlOutput(t, full, got)
				return
			}

			// A candidate that silently reuses the latest state is incorrect:
			// its hop-ten decision and terminal fate differ from the full run.
			require.Nil(t, got)
			require.Equal(t, "a stop decision changed over the longer window", ev.Refused)
			require.NotEqual(t, flowTraceSummary(latest), flowTraceSummary(full))
			require.Equal(t, "100", fate(full, flowRuleFIFO, "2025-01", flowWideDistributor, flowFanoutHeuristic, false))
			require.NotContains(t, full.Wallets, target)

			// The existing caller's safe branch remains full tracing from a
			// fresh engine, never draining the partially attempted resume.
			require.NoError(t, candidate.run(group))
			assertRewindControlOutput(t, full, candidate)
			if !tc.clean {
				_, earlier, err := st.latest(flowTestValidator, latestDay)
				require.NoError(t, err)
				require.True(t, earlier.IsZero(), "no earlier clean state to select")
				return
			}

			// Explicit fixture-supplied rewind, not automatic production
			// selection. Loading the latest checkpoint here must fail parity.
			rewound, err := readFlowState(bytes.NewReader(cleanState.Bytes()), l)
			require.NoError(t, err)
			require.Equal(t, cleanDay, rewound.AsOf)
			require.Equal(t, 10, rewound.maxHops)
			require.True(t, rewound.AsOf.Before(firstUse))
			_, err = rewound.resume(end, group, everyAddress)
			require.NoError(t, err)
			assertRewindControlOutput(t, full, rewound)
		})
	}
}

// Compare the engine output, not compressed gob bytes or only grand totals.
// This does not claim database RunJSON/RowsJSON or loader-evidence equality.
func assertRewindControlOutput(t *testing.T, full, got *flowTrace) {
	t.Helper()
	require.Equal(t, full.Validator, got.Validator)
	require.Equal(t, full.From, got.From)
	require.Equal(t, full.AsOf, got.AsOf)
	require.Equal(t, full.maxHops, got.maxHops)
	require.Equal(t, full.Unresolved, got.Unresolved)
	require.Equal(t, full.stops, got.stops)
	require.Equal(t, full.sources, got.sources)
	// These are exactly the positive fate keys and amount strings from
	// which the persisted CommissionFlow rows are constructed.
	rows := func(tr *flowTrace) map[FlowFateKey]string {
		out := map[FlowFateKey]string{}
		for key, amount := range tr.Fates {
			if amount.IsPositive() {
				out[key] = amount.String()
			}
		}
		return out
	}
	require.Equal(t, rows(full), rows(got))
	require.Equal(t, commissionFlowStopEvidence(full.Stops), commissionFlowStopEvidence(got.Stops))
	require.Equal(t, len(full.order), len(got.order))
	for i, want := range full.order {
		have := got.order[i]
		require.Equal(t, want.Addr, have.Addr)
		require.Equal(t, want.Known, have.Known)
		require.Equal(t, want.OpeningSource, have.OpeningSource)
	}
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(got))
}
