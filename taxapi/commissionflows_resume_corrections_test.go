package taxapi

import (
	"bytes"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// correctionFlowLedger records, the way the native correction step does, one
// receipt per wallet window read, and names some wallets in corrections.
type correctionFlowLedger struct {
	*fakeFlowLedger
	corrected map[string]time.Time
	receipts  []string
	read      []string
}

func (l *correctionFlowLedger) events(addr string, start, end time.Time) ([]flowEvent, error) {
	l.read = append(l.read, addr)
	l.receipts = append(l.receipts, fmt.Sprint(addr, start.Unix(), end.Unix()))
	return l.fakeFlowLedger.events(addr, start, end)
}

func (l *correctionFlowLedger) correctionWallet(addr string, start, end time.Time) bool {
	at, ok := l.corrected[addr]
	return ok && !at.Before(start) && at.Before(end)
}

func (l *correctionFlowLedger) correctionReceipts(wallets []*flowWallet, end time.Time, step func()) error {
	for _, w := range wallets {
		if l.correctionWallet(w.Addr, w.Since, end) {
			return fmt.Errorf("corrected wallet left unread")
		}
		l.receipts = append(l.receipts, fmt.Sprint(w.Addr, w.Since.Unix(), end.Unix()))
		step()
	}
	return nil
}

// A resume keeps the same source correction receipts a full trace keeps,
// and reads again every wallet a correction names in the new days.
func TestFlowResumeKeepsFullCorrectionReceipts(t *testing.T) {
	base, group := stakingFlowLedger(11, 60)
	cut, end := flowTestStart.AddDate(0, 0, 59), flowTestStart.AddDate(0, 0, 60)
	l := &correctionFlowLedger{fakeFlowLedger: base, corrected: map[string]time.Time{}}
	full := newFlowTrace(flowTestValidator, flowTestStart, end, l)
	require.NoError(t, full.run(group))
	want := append([]string(nil), l.receipts...)
	sort.Strings(want)
	require.Greater(t, len(want), 3)
	quiet := ""
	for _, a := range full.order {
		if a.Addr != group[0] && !activeIn(base, a.Addr, cut, end) {
			quiet = a.Addr
			break
		}
	}
	require.NotEmpty(t, quiet)
	l.corrected[quiet] = cut.Add(time.Hour)

	first := newFlowTrace(flowTestValidator, flowTestStart, cut, l)
	first.keepOpen = true
	require.NoError(t, first.run(group))
	var buf bytes.Buffer
	_, err := first.writeState(&buf)
	require.NoError(t, err)
	tr, err := readFlowState(&buf, l)
	require.NoError(t, err)
	active := map[string]bool{}
	for a, rows := range base.rows {
		for _, e := range rows {
			if !e.Key.Time.Before(cut) && e.Key.Time.Before(end) {
				active[a] = true
			}
		}
	}
	require.False(t, active[quiet])
	l.receipts, l.read = nil, nil
	_, err = tr.resume(end, group, func(a string) bool { return active[a] })
	require.NoError(t, err)
	got := append([]string(nil), l.receipts...)
	sort.Strings(got)
	require.Equal(t, want, got)
	require.Contains(t, l.read, quiet)
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(tr))
}

// Receipts list in an order that does not follow the snapshot they were
// read in.
func TestCorrectionReceiptOrderIgnoresSnapshot(t *testing.T) {
	list := func(snaps ...string) []string {
		j := newCorrectionJournal()
		for i, s := range snaps {
			j.retain(CommissionSourceCorrectionReceipt{WalletSHA256: privateSHA([]byte(fmt.Sprint(i))), Snapshot: s, Status: "not_applicable_to_this_observed_wallet_period"})
		}
		var out []string
		for _, r := range j.receipts() {
			out = append(out, r.WalletSHA256)
		}
		return out
	}
	require.Equal(t, list("1:1:", "2:2:", "3:3:"), list("9:9:", "1:1:", "5:5:"))
}

func activeIn(l *fakeFlowLedger, addr string, start, end time.Time) bool {
	for _, e := range l.rows[addr] {
		if !e.Key.Time.Before(start) && e.Key.Time.Before(end) {
			return true
		}
	}
	return false
}

// A refused resume's receipts are dropped, the ones kept before it stay.
func TestRestoreReceiptJournalsDropsRefusedResume(t *testing.T) {
	s := &Server{sourceCorrectionReceipts: newCorrectionJournal(), privateProjectionReceipts: &commissionProjectionJournal{rows: map[string]CommissionPrivateProjectionReceipt{}}}
	s.sourceCorrectionReceipts.retain(CommissionSourceCorrectionReceipt{WalletSHA256: "before"})
	kept := s.receiptJournals()
	s.sourceCorrectionReceipts.retain(CommissionSourceCorrectionReceipt{WalletSHA256: "resume", Snapshot: "1:1:"})
	s.privateProjectionReceipts.retain([]string{"a"}, flowTestStart, flowTestStart.AddDate(0, 0, 1), CommissionPrivateProjectionReceipt{Snapshot: "1:1:"})
	s.restoreReceiptJournals(kept)
	got := s.sourceCorrectionReceipts.receipts()
	require.Len(t, got, 1)
	require.Equal(t, "before", got[0].WalletSHA256)
	require.Empty(t, s.privateProjectionReceipts.receipts())
	(&Server{}).restoreReceiptJournals((&Server{}).receiptJournals())
}
