package taxapi

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// everyAddressStore marks every address active for [start, end) without a
// database.
func everyAddressStore(st *flowStateStore, start, end time.Time, addrs []string) {
	a := &flowActiveSet{addrs: map[string]bool{}}
	for _, x := range addrs {
		a.addrs[x] = true
	}
	a.once.Do(func() {})
	st.active[[2]time.Time{start, end}] = a
}

func TestFlowStateStoreResumesLatestAcceptedTrace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o755))
	_, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.Error(t, err, "a shared directory is refused")
	require.NoError(t, os.Chmod(dir, 0o700))
	st, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", []string{"sha256:a"}, time.Time{})
	require.NoError(t, err)
	var ev CommissionFlowResumeEvidence
	got, err := st.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, flowTestStart, nil), nil, &ev)
	require.NoError(t, err)
	require.Nil(t, got)
	unchanged := func(flowHistoryMarks, time.Time, time.Time) (string, error) { return "", nil }
	st.history = unchanged

	l, group := stakingFlowLedger(9, 40)
	var all []string
	for a := range l.rows {
		all = append(all, a)
	}
	day := func(d int) time.Time { return flowTestStart.AddDate(0, 0, d) }
	// Two kept traces under the accepted earlier build; the later one is used.
	for _, d := range []int{20, 30} {
		tr := newFlowTrace(flowTestValidator, flowTestStart, day(d), l)
		tr.keepOpen, tr.stateTag = true, flowStateTag{Build: "sha256:a", Rules: "rules"}
		require.NoError(t, tr.run(group))
		tmp, _, err := st.stage(tr)
		require.NoError(t, err)
		require.NoError(t, st.commit(tr, tmp))
	}
	path, prior, err := st.latest(flowTestValidator, day(40))
	require.NoError(t, err)
	require.Equal(t, day(30), prior)
	require.FileExists(t, path)
	path, prior, err = st.latest(flowTestValidator, day(30))
	require.NoError(t, err)
	require.Equal(t, day(20), prior, "a trace at the run's own as-of is never resumed")

	full := newFlowTrace(flowTestValidator, flowTestStart, day(40), l)
	require.NoError(t, full.run(group))
	everyAddressStore(st, day(30), day(40), all)
	ev = CommissionFlowResumeEvidence{}
	got, err = st.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, day(40), l), group, &ev)
	require.NoError(t, err)
	require.NotNil(t, got, ev.Refused)
	require.Equal(t, "", ev.Refused)
	require.Equal(t, day(30).Format(time.DateOnly), ev.PriorAsOf)
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(got))
	require.Equal(t, st.tag, got.stateTag, "the next kept trace carries this build")

	// Another build's or other rules' traces are not resumed.
	for _, other := range []*flowStateStore{
		{dir: dir, tag: flowStateTag{Build: "sha256:c", Rules: "rules"}, accept: map[string]bool{"sha256:c": true}, active: st.active, history: unchanged},
		{dir: dir, tag: flowStateTag{Build: "sha256:b", Rules: "other"}, accept: map[string]bool{"sha256:a": true, "sha256:b": true}, active: st.active, history: unchanged},
	} {
		ev = CommissionFlowResumeEvidence{}
		got, err = other.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, day(40), l), group, &ev)
		require.NoError(t, err)
		require.Nil(t, got)
		require.NotEmpty(t, ev.Refused)
	}
	// Nor at another hop limit.
	ev = CommissionFlowResumeEvidence{}
	fresh := newFlowTrace(flowTestValidator, flowTestStart, day(40), l)
	fresh.maxHops = 5
	got, err = st.resumeTrace(fresh, group, &ev)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, "saved trace hop limit mismatch", ev.Refused)

	// History before the saved as-of that changed since the saved run began
	// is a full trace's to decide: a later row, a new slash, a gap now read.
	st.history = func(saved flowHistoryMarks, from, prior time.Time) (string, error) {
		require.Equal(t, st.marks, saved, "the saved trace carries the marks its run began at")
		require.Equal(t, day(30), prior)
		return "taxable rows were added before the saved as-of", nil
	}
	st.changed = nil
	ev = CommissionFlowResumeEvidence{}
	got, err = st.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, day(40), l), group, &ev)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, "taxable rows were added before the saved as-of", ev.Refused)
	st.history, st.changed = unchanged, nil

	l.slash(flowAt(25, 900), flowTestValidator, "0.01")
	ev = CommissionFlowResumeEvidence{}
	got, err = st.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, day(40), l), group, &ev)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, "slashes before the saved as-of changed", ev.Refused)
	l.slashed = l.slashed[:len(l.slashed)-1]

	ev = CommissionFlowResumeEvidence{}
	got, err = st.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, day(40), l), group, &ev)
	require.NoError(t, err)
	require.NotNil(t, got, ev.Refused)
}

// A wallet the saved trace stopped at an index gap is read again once the
// index can read it.
func TestFlowStateStoreRefusesRepairedIndexGap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	st, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.NoError(t, err)
	st.history = func(flowHistoryMarks, time.Time, time.Time) (string, error) { return "", nil }
	l, group := stakingFlowLedger(9, 40)
	day := func(d int) time.Time { return flowTestStart.AddDate(0, 0, d) }
	var gapWallet string
	for _, w := range []string{"cosmos1w0", "cosmos1w1", "cosmos1w2", "cosmos1w3"} {
		if len(l.rows[w]) > 0 {
			gapWallet = w
			break
		}
	}
	require.NotEmpty(t, gapWallet)
	l.fail = map[string]error{gapWallet: reportReadinessRequired{Readiness: ReportReadiness{RemainingParserErrors: 1}}}
	tr := newFlowTrace(flowTestValidator, flowTestStart, day(30), l)
	tr.keepOpen, tr.stateTag = true, st.tag
	require.NoError(t, tr.run(group))
	gaps := 0
	for k := range tr.Stops {
		if k.Class == flowIndexGap && k.To == gapWallet {
			gaps++
		}
	}
	require.NotZero(t, gaps, "the trace stopped at the gap")
	tmp, _, err := st.stage(tr)
	require.NoError(t, err)
	require.NoError(t, st.commit(tr, tmp))
	var all []string
	for a := range l.rows {
		all = append(all, a)
	}
	everyAddressStore(st, day(30), day(40), all)

	ev := CommissionFlowResumeEvidence{}
	got, err := st.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, day(40), l), group, &ev)
	require.NoError(t, err)
	require.NotNil(t, got, "a gap still unreadable resumes: %s", ev.Refused)

	delete(l.fail, gapWallet)
	ev = CommissionFlowResumeEvidence{}
	got, err = st.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, day(40), l), group, &ev)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, "an index gap the saved trace stopped at is now readable", ev.Refused)
}

func TestCommissionStateRulesIgnoreOnlyTheAsOf(t *testing.T) {
	from := time.Date(2024, 3, 21, 0, 0, 0, 0, time.UTC)
	c := &CommissionSourceCorrections{Schema: commissionCorrectionSchema, From: from, AsOf: time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC), BaseProfileSHA256: "a", Windows: []CommissionCorrectionWindow{{}}}
	p := &CommissionPrivateProfile{Schema: "s", From: from, AsOf: c.AsOf}
	base := commissionStateRules(CommissionFlowBuildOptions{SourceCorrections: c, PrivateProfile: p, MaxHops: 10}, from)
	later := *c
	later.AsOf, later.BaseProfileSHA256 = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), "b"
	laterP := *p
	laterP.AsOf = later.AsOf
	require.Equal(t, base, commissionStateRules(CommissionFlowBuildOptions{SourceCorrections: &later, PrivateProfile: &laterP, MaxHops: 10}, from))
	require.NotEqual(t, base, commissionStateRules(CommissionFlowBuildOptions{SourceCorrections: c, PrivateProfile: p, MaxHops: 8}, from))
	changed := later
	changed.Windows = nil
	require.NotEqual(t, base, commissionStateRules(CommissionFlowBuildOptions{SourceCorrections: &changed, PrivateProfile: &laterP, MaxHops: 10}, from))
}
