package taxapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/stretchr/testify/require"
)

// No database is contacted: the mock rejects any attempted walk or write
// after the queue read. Permanent and long holds stay excluded even in Held mode.
func TestAppenderMergeZeroBudgetKeepsQueue(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "retry-held"}[held], func(t *testing.T) {
			s, m := coverageTestServer(t)
			m.ExpectQuery("SELECT to_regclass").WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(true))
			query := `SELECT \* FROM "tax_balance_stale" WHERE chain = \$1 AND held IN \('', \$2\)`
			args := []any{"cosmoshub", staleHeldGap}
			if held {
				query = `SELECT \* FROM "tax_balance_stale" WHERE chain = \$1 AND held NOT IN \(\$2,\$3\)`
				args = []any{"cosmoshub", staleHeldKept, staleHeldLong}
			}
			q := m.ExpectQuery(query)
			if held {
				q.WithArgs(args[0], args[1], args[2])
			} else {
				q.WithArgs(args[0], args[1])
			}
			q.WillReturnRows(sqlmock.NewRows([]string{"chain", "address", "marked_at", "held"}).AddRow("cosmoshub", "queued-account", time.Now(), ""))
			s.SetStaleOptions(StaleOptions{Budget: 0, Rows: 7, Held: held})
			require.Equal(t, time.Duration(0), s.staleOptions().Budget)
			require.Equal(t, 7, s.staleOptions().Rows)
			require.NoError(t, s.rebuildStale("cosmoshub", nil, 2, time.Now().Add(-time.Second), s.staleOptions(), t.Logf))
		})
	}
}

// Failed scans keep the saved budget start without even looking up the
// cursor. Success (or scanning disabled) clears it only after the tail.
func TestAppenderMergeTailSharesRetryBudget(t *testing.T) {
	t.Run("scan failed", func(t *testing.T) {
		s, _ := coverageTestServer(t)
		failure := errors.New("scan failed")
		require.ErrorIs(t, s.finishBalanceAppend("cosmoshub", func() error { return failure }), failure)
	})
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "successful scan"}[enabled], func(t *testing.T) {
			s, m := coverageTestServer(t)
			ran := false
			var tail func() error
			if enabled {
				tail = func() error { ran = true; return nil }
			}
			m.ExpectQuery("SELECT to_regclass").WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(true))
			m.ExpectBegin()
			m.ExpectExec(`UPDATE "tax_balance_stale_cursors" SET "budget_from"=\$1 WHERE chain = \$2 AND budget_from IS NOT NULL`).WithArgs(nil, "cosmoshub").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
			require.NoError(t, s.finishBalanceAppend("cosmoshub", tail))
			require.Equal(t, enabled, ran)
		})
	}
}

// The merged node must keep both slash pacing and per-walk cancellation.
// Cancelled reads do not count as transient outages, nor cancel the shared node.
func TestAppenderMergeNodeCancellationIsIsolated(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	endpoint, err := servicehttp.New(http.DefaultClient, server.URL)
	require.NoError(t, err)
	base := &ledgerNode{rest: endpoint, rpc: endpoint, pace: &abciPacer{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	walk := base.until(ctx)
	require.Same(t, base.pace, walk.pace)
	done := make(chan error, 1)
	go func() { _, err := walk.latestHeight(); done <- err }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request never started")
	}
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("walk read ignored cancellation")
	}
	require.Zero(t, walk.transient.Load())
	require.Nil(t, base.ctx)
	require.Nil(t, base.transient)
	require.NotSame(t, base.rest, walk.rest)
	require.NotSame(t, base.rpc, walk.rpc)
}
