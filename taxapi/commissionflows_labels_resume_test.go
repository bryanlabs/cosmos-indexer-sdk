package taxapi

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const flowTestOperator = "cosmos1newoperatoraccount"

func flowTestLabels(extra ...AddressLabel) map[string]AddressLabel {
	m := map[string]AddressLabel{
		"cosmos1exchange": {Address: "cosmos1exchange", Kind: labelExchange, Name: "an exchange", Source: "manual"},
		"cosmos1oldop":    {Address: "cosmos1oldop", Kind: labelValidatorOperator, Name: "cosmosvaloper1old", Source: "derived:operator-account"},
	}
	for _, l := range extra {
		m[l.Address] = l
	}
	return m
}

func flowTestOperatorLabel(addr string) AddressLabel {
	return AddressLabel{Address: addr, Kind: labelValidatorOperator, Name: "cosmosvaloper1new", Source: "derived:operator-account"}
}

// soleReceiverLedger answers the deposit rule's receiver read.
type soleReceiverLedger struct {
	flowLoader
	to map[string]string
}

func (l soleReceiverLedger) soleReceiver(addr string, start, end time.Time) (string, error) {
	return l.to[addr], nil
}

func TestFlowStateLabelsAddedAllowsOnlyNewOperatorAccounts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	saved, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.NoError(t, err)
	saved.setLabels(flowTestLabels())
	require.NoError(t, saved.keepLabels())
	info, err := os.Stat(saved.labelsPath(saved.marks.Labels))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the label set is private")
	require.NoError(t, saved.keepLabels(), "kept once")

	for _, c := range []struct {
		name   string
		labels map[string]AddressLabel
		added  []string
		reason string
	}{
		{"same", flowTestLabels(), []string{}, ""},
		{"new operator", flowTestLabels(flowTestOperatorLabel(flowTestOperator)), []string{flowTestOperator}, ""},
		{"new exchange", flowTestLabels(AddressLabel{Address: "cosmos1x2", Kind: labelExchange, Name: "x", Source: "manual"}), nil, "labels changed"},
		{"operator kind from another source", flowTestLabels(AddressLabel{Address: "cosmos1x2", Kind: labelValidatorOperator, Name: "x", Source: "manual"}), nil, "labels changed"},
		{"changed label", flowTestLabels(AddressLabel{Address: "cosmos1exchange", Kind: labelExchange, Name: "renamed", Source: "manual"}), nil, "labels changed"},
		{"removed label", func() map[string]AddressLabel { m := flowTestLabels(); delete(m, "cosmos1oldop"); return m }(), nil, "labels changed"},
	} {
		now, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
		require.NoError(t, err)
		now.setLabels(c.labels)
		added, reason := now.labelsAdded(saved.marks.Labels)
		require.Equal(t, c.reason, reason, c.name)
		if c.reason == "" {
			want := map[string]bool{}
			for _, a := range c.added {
				want[a] = true
			}
			require.Equal(t, want, added, c.name)
		}
	}

	// A digest with no kept label set, or one whose file does not hash to it,
	// refuses.
	now, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.NoError(t, err)
	now.setLabels(flowTestLabels(flowTestOperatorLabel(flowTestOperator)))
	_, reason := now.labelsAdded("0000")
	require.Equal(t, "labels changed", reason)
	require.NoError(t, os.WriteFile(saved.labelsPath(saved.marks.Labels), []byte("[]"), 0o600))
	now.added = nil
	_, reason = now.labelsAdded(saved.marks.Labels)
	require.Equal(t, "labels changed", reason)
}

func TestOperatorLabelsChangeTraceChecksHotAndDepositStops(t *testing.T) {
	from, prior := flowTestStart, flowTestStart.AddDate(0, 0, 30)
	added := map[string]bool{flowTestOperator: true}
	load := soleReceiverLedger{to: map[string]string{"cosmos1deposit": "cosmos1hot", "cosmos1deposit2": flowTestOperator}}
	trace := func(stops map[string]flowStop) *flowTrace {
		tr := newFlowTrace(flowTestValidator, from, prior, nil)
		tr.stops = stops
		return tr
	}
	for _, c := range []struct {
		name   string
		stops  map[string]flowStop
		reason string
	}{
		{"no stops", nil, ""},
		{"other stops at the account", map[string]flowStop{flowTestOperator: {Class: flowExchangeLike, Detail: flowMemoHeuristic}}, ""},
		{"unrelated hot and deposit stops", map[string]flowStop{
			"cosmos1hot":     {Class: flowExchangeLike, Detail: flowHotHeuristic},
			"cosmos1deposit": {Class: flowExchangeLike, Detail: flowDepositHeuristic},
		}, ""},
		{"hot stop at the account", map[string]flowStop{flowTestOperator: {Class: flowExchangeLike, Detail: flowHotHeuristic}},
			"a new operator label names a wallet the saved trace inferred exchange-like"},
		{"deposit stop at the account", map[string]flowStop{flowTestOperator: {Class: flowExchangeLike, Detail: flowDepositHeuristic}},
			"a new operator label names a wallet the saved trace inferred exchange-like"},
		{"deposit stop sending to the account", map[string]flowStop{"cosmos1deposit2": {Class: flowExchangeLike, Detail: flowDepositHeuristic}},
			"a new operator label names the receiver of a deposit address the saved trace inferred"},
	} {
		reason, err := operatorLabelsChangeTrace(trace(c.stops), load, added, from, prior)
		require.NoError(t, err)
		require.Equal(t, c.reason, reason, c.name)
	}
	// A loader that cannot read the receiver refuses a deposit stop.
	reason, err := operatorLabelsChangeTrace(trace(map[string]flowStop{"cosmos1deposit": {Class: flowExchangeLike, Detail: flowDepositHeuristic}}), newFakeFlowLedger(), added, from, prior)
	require.NoError(t, err)
	require.Equal(t, "labels changed", reason)
	reason, err = operatorLabelsChangeTrace(trace(map[string]flowStop{flowTestOperator: {Class: flowExchangeLike, Detail: flowHotHeuristic}}), load, nil, from, prior)
	require.NoError(t, err)
	require.Equal(t, "", reason, "no added labels change nothing")
	// A label or deposit-rule receiver the saved trace kept without a stop
	// came from rules a new operator label skips.
	tr := trace(nil)
	tr.savedLabels = []flowSavedLabel{{Label: AddressLabel{Address: flowTestOperator, Kind: "hot-wallet"}}}
	reason, err = operatorLabelsChangeTrace(tr, load, added, from, prior)
	require.NoError(t, err)
	require.Equal(t, "a new operator label names a wallet the saved trace labelled", reason)
	tr = trace(nil)
	for _, p := range []flowSavedProbe{{Parent: "cosmos1parent", Receiver: flowTestOperator}, {Parent: flowTestOperator, Receiver: "cosmos1receiver"}} {
		tr.probes = []flowSavedProbe{p}
		reason, err = operatorLabelsChangeTrace(tr, load, added, from, prior)
		require.NoError(t, err)
		require.Equal(t, "a new operator label names a wallet the saved trace's deposit rule read", reason)
	}
}

// A trace kept before a validator began earning commission resumes when the
// only label difference is that validator's operator account, and the trace
// it resumes to matches a full trace.
func TestFlowStateStoreResumesAcrossNewOperatorLabel(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	l, group := stakingFlowLedger(9, 40)
	var all []string
	for a := range l.rows {
		all = append(all, a)
	}
	day := func(d int) time.Time { return flowTestStart.AddDate(0, 0, d) }
	// history refuses any labels digest that differs, as the index check does.
	history := func(st *flowStateStore) func(flowHistoryMarks, time.Time, time.Time) (string, error) {
		return func(saved flowHistoryMarks, from, prior time.Time) (string, error) {
			if saved.Labels != st.marks.Labels {
				return "labels changed", nil
			}
			return "", nil
		}
	}
	first, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.NoError(t, err)
	first.setLabels(flowTestLabels())
	first.history = history(first)
	kept := newFlowTrace(flowTestValidator, flowTestStart, day(30), l)
	kept.keepOpen, kept.stateTag, kept.marks = true, first.tag, first.marks
	require.NoError(t, kept.run(group))
	tmp, _, err := first.stage(kept)
	require.NoError(t, err)
	require.NoError(t, first.commit(kept, tmp))
	require.FileExists(t, first.labelsPath(first.marks.Labels))

	full := newFlowTrace(flowTestValidator, flowTestStart, day(40), l)
	require.NoError(t, full.run(group))
	for _, c := range []struct {
		name   string
		labels map[string]AddressLabel
		reason string
	}{
		{"new operator account", flowTestLabels(flowTestOperatorLabel(flowTestOperator)), ""},
		{"two new operator accounts", flowTestLabels(flowTestOperatorLabel(flowTestOperator), flowTestOperatorLabel(flowTestOperator+"2")), ""},
		{"other label change", flowTestLabels(AddressLabel{Address: "cosmos1x2", Kind: labelExchange, Name: "x", Source: "manual"}), "labels changed"},
	} {
		next, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
		require.NoError(t, err)
		next.setLabels(c.labels)
		next.history = history(next)
		everyAddressStore(next, day(30), day(40), all)
		var ev CommissionFlowResumeEvidence
		got, err := next.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, day(40), l), group, &ev)
		require.NoError(t, err, c.name)
		require.Equal(t, c.reason, ev.Refused, c.name)
		if c.reason != "" {
			require.Nil(t, got, c.name)
			continue
		}
		require.NotNil(t, got, c.name)
		require.Equal(t, flowTraceSummary(full), flowTraceSummary(got), c.name)
		require.Equal(t, next.marks, got.marks, "the next kept trace carries this run's labels")
	}

}
