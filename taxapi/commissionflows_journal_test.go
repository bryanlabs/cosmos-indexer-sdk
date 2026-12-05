package taxapi

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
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
	j := &flowJournal{install: 10, below: 100, trusted: true,
		blocks: []flowJournalBlock{{xid: 150, known: true, time: prior.Add(-time.Hour)}, {xid: 210, known: true, time: prior.Add(time.Hour)}},
		links:  []flowJournalLink{{xid: 150, addr: "cosmos1old"}, {xid: 210, addr: "cosmos1new"}},
	}
	// The saved run saw the rewrite of an old block (150) and not the new
	// block (210): nothing before the as-of changed, and the new block's
	// address is active.
	c := j.check(flowHistoryMarks{Journal: "200:205:"}, 0, prior)
	require.Empty(t, c.reason)
	require.Equal(t, map[string]bool{"cosmos1new": true}, c.active)

	// It did not see the rewrite of the old block: the index changed
	// history the saved trace decided from.
	c = j.check(flowHistoryMarks{Journal: "140:155:150"}, 0, prior)
	require.Equal(t, "the index changed rows before the saved as-of", c.reason)

	// An entry with no block cannot be placed, so it refuses too.
	nb := &flowJournal{install: 10, below: 100, trusted: true, blocks: []flowJournalBlock{{xid: 210}}}
	require.Equal(t, "the index changed rows before the saved as-of", nb.check(flowHistoryMarks{Journal: "200:205:"}, 0, prior).reason)

	// A change the journal could not tie to an address refuses.
	nl := &flowJournal{install: 10, below: 100, trusted: true, links: []flowJournalLink{{xid: 210}}}
	require.Equal(t, "the index moved rows the change journal cannot name", nl.check(flowHistoryMarks{Journal: "200:205:"}, 0, prior).reason)

	// The journal no longer reaches the saved run.
	require.Equal(t, "the change journal does not reach back to the saved trace", j.check(flowHistoryMarks{Journal: "90:95:"}, 0, prior).reason)
	require.Equal(t, "the change journal does not reach back to the saved trace", j.check(flowHistoryMarks{}, 90, prior).reason)
	require.Equal(t, "the change journal does not reach back to the saved trace", j.check(flowHistoryMarks{}, 0, prior).reason)

	// A trace saved without a snapshot counts every kept entry, so the old
	// block's rewrite refuses it.
	require.Equal(t, "the index changed rows before the saved as-of", j.check(flowHistoryMarks{}, 120, prior).reason)
	ok := &flowJournal{install: 10, below: 100, trusted: true, blocks: j.blocks[1:], links: j.links}
	c = ok.check(flowHistoryMarks{}, 120, prior)
	require.Empty(t, c.reason)
	require.Equal(t, map[string]bool{"cosmos1old": true, "cosmos1new": true}, c.active)

	require.Equal(t, "the change journal is not trusted", (&flowJournal{below: 1}).check(flowHistoryMarks{Journal: "200:205:"}, 0, prior).reason)
	require.NotEmpty(t, (*flowJournal)(nil).check(flowHistoryMarks{Journal: "200:205:"}, 0, prior).reason)
}

func TestFlowJournalExport(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "export.private.tsv")
	body := "meta\t300:310:305\t50\ttrue\t10\t2026-12-05T07:53:35Z\n" +
		"log\t60\t7\t1\t2026-12-04T06:00:00Z\n" +
		"log\t70\t\t\t\n" +
		"link\t60\tcosmos1early\n"
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	h := sha256.Sum256([]byte(body))
	sum := hex.EncodeToString(h[:])

	e, err := readFlowJournalExport(path, sum)
	require.NoError(t, err)
	require.Equal(t, uint64(50), e.below)
	require.Equal(t, uint64(10), e.install)
	require.Equal(t, []flowJournalBlock{{xid: 60, known: true, time: time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)}, {xid: 70}}, e.blocks)
	require.Equal(t, []flowJournalLink{{xid: 60, addr: "cosmos1early"}}, e.links)

	_, err = readFlowJournalExport(path, hex.EncodeToString(make([]byte, 32)))
	require.ErrorContains(t, err, "digest mismatch")

	// The live journal reaches the export's snapshot: together they reach
	// the export's horizon.
	live := &flowJournal{install: 10, below: 280, trusted: true}
	require.Empty(t, live.extend(e))
	require.Equal(t, uint64(50), live.below)
	require.Len(t, live.blocks, 2)

	// A gap between the export and the live journal, another install, or
	// an untrusted export adds nothing; the journal keeps its own horizon.
	gap := &flowJournal{install: 10, below: 301, trusted: true}
	require.Equal(t, "the journal no longer reaches the export", gap.extend(e))
	require.Equal(t, uint64(301), gap.below)
	require.Empty(t, gap.blocks)
	require.Equal(t, "the journal was reinstalled since the export", (&flowJournal{install: 11, below: 280, trusted: true}).extend(e))
	e.trusted = false
	require.Equal(t, "the export was taken while the journal was not trusted", (&flowJournal{install: 10, below: 280, trusted: true}).extend(e))
	e.trusted = true

	st := &flowStateStore{}
	require.ErrorContains(t, st.addJournalExports([]string{path}, t.Logf), "path@sha256")
	require.ErrorContains(t, st.addJournalExports([]string{path + "@" + sum}, t.Logf), "no journal")
	st.journal = &flowJournal{install: 10, below: 280, trusted: true}
	require.ErrorContains(t, st.addJournalExports([]string{path + "@" + hex.EncodeToString(make([]byte, 32))}, t.Logf), "digest mismatch")
	require.NoError(t, st.addJournalExports([]string{path + "@" + sum}, t.Logf))
	require.Equal(t, uint64(50), st.journal.below)
	st.journal = &flowJournal{install: 10, below: 400, trusted: true}
	require.NoError(t, st.addJournalExports([]string{path + "@" + sum}, t.Logf), "a journal past the export runs without it")
	require.Equal(t, uint64(400), st.journal.below)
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
