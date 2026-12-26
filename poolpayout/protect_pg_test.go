package poolpayout

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// siteDB is the site's accounts database in a schema of its own, empty.
func siteDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres verification")
	}
	schema := fmt.Sprintf("pool_payout_site_%d", time.Now().UnixNano())
	at, err := url.Parse(dsn)
	require.NoError(t, err)
	q := at.Query()
	q.Set("search_path", schema)
	at.RawQuery = q.Encode()
	db, err := sql.Open("pgx", at.String())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = db.Close()
	})
	ddl, err := os.ReadFile(filepath.Join("testdata", "site.sql"))
	require.NoError(t, err)
	siteExec(t, db, "CREATE SCHEMA "+schema)
	siteExec(t, db, string(ddl))
	return db
}

func siteExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	_, err := db.Exec(q, args...)
	require.NoError(t, err)
}

func namesWallet(key, addr string) string {
	data, _ := json.Marshal(map[string]any{key: []string{addr}})
	return string(data)
}

// Every kind of record protects the wallets it names, for any period, in any
// state and also when its report has since dropped them.
func TestLookupProtectedPostgres(t *testing.T) {
	site := siteDB(t)
	w := func(n int) string { return testAddress(t, 100+n) }
	report := "INSERT INTO saved_reports (id, email, name, chain, addresses) VALUES ($1::int, 'e', 'r' || $1::int, 'cosmoshub', ARRAY[$2])"
	siteExec(t, site, report, 1, " "+w(1)+" ")
	siteExec(t, site, report, 2, w(2))
	siteExec(t, site, "INSERT INTO tax_entities (id, email, name, type, addresses) VALUES (1, 'e', 'n', 'llc', ARRAY[$1, upper($2)]), (2, 'e', 'none', 'llc', '{}')", w(3), w(4))
	closed := "INSERT INTO saved_report_closes (report_id, report_revision, state, closed_by, period_start, period_end, query, reopened_at) VALUES (2, 0, $1, 'e', $2, $3, $4, $5)"
	siteExec(t, site, closed, "active", "2021-01-01", "2021-12-31", namesWallet("addresses", w(5)), nil)
	siteExec(t, site, closed, "active", "2025-01-01", "2025-12-31", namesWallet("addresses", w(6)), "2026-02-01")
	siteExec(t, site, closed, "building", "2023-01-01", "2023-12-31", namesWallet("addresses", w(7)), nil)
	siteExec(t, site, "INSERT INTO tax_report_shares (report_id, email, token_hash, snapshot, expires_at) VALUES (2, 'e', 'h', $1, '2024-01-01')", namesWallet("wallets", w(8)))
	siteExec(t, site, "INSERT INTO tax_close_schedules (id, user_id, report_id, entity_id, active, next_run_at) VALUES (1, 'u', 2, 1, false, now())")
	siteExec(t, site, "INSERT INTO tax_close_package_runs (schedule_id, report_id, period_start, period_end, manifest) VALUES (1, 2, '2024-01-01', '2024-01-31', $1), (1, 2, '2024-02-01', '2024-02-29', NULL)", namesWallet("wallets", w(9)))

	p, err := LookupProtected(t.Context(), site, map[string]bool{w(5): true, w(50): true})
	require.NoError(t, err)
	var all []string
	for n := 1; n <= 9; n++ {
		all = append(all, w(n))
		require.Equal(t, n != 5, p.Protects(w(n)), "wallet %d", n)
	}
	require.False(t, p.Protects(w(50)))
	protected, allowed := p.Count(append(all, w(50), w(51)))
	require.Equal(t, 9, protected)
	require.Equal(t, 1, allowed)
	require.Equal(t, "9 wallets, 2 by saved report, 2 by entity, 4 by close, 2 by shared report, 4 by scheduled close", p.Summary())
	require.NotContains(t, p.Summary(), "cosmos1")
}

// The site makes its tables on first use, so an absent optional one has no
// record. Without the two it always has, or when one cannot be read, this is
// not the accounts database or not all of it, and nothing may be stored.
func TestLookupProtectedRefusesWhatItCannotReadPostgres(t *testing.T) {
	_, err := LookupProtected(t.Context(), nil, nil)
	require.ErrorContains(t, err, "is required")

	site := siteDB(t)
	siteExec(t, site, "ALTER TABLE saved_report_closes RENAME COLUMN query TO other")
	_, err = LookupProtected(t.Context(), site, nil)
	require.ErrorContains(t, err, "close")
	siteExec(t, site, "DROP TABLE tax_close_package_runs")
	siteExec(t, site, "ALTER TABLE saved_report_closes RENAME COLUMN other TO query")
	_, err = LookupProtected(t.Context(), site, nil)
	require.ErrorContains(t, err, "only some of the tables")
	siteExec(t, site, "DROP TABLE tax_close_schedules, saved_report_closes, tax_report_shares")
	p, err := LookupProtected(t.Context(), site, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"saved_report_closes", "tax_report_shares", "tax_close_schedules", "tax_close_package_runs"}, p.Absent)
	for _, table := range []string{"tax_entities", "saved_reports"} {
		siteExec(t, site, "DROP TABLE "+table)
		_, err = LookupProtected(t.Context(), site, nil)
		require.ErrorContains(t, err, "no table "+table)
	}
}

// Apply needs a plan made with a lookup, and looks again before it commits.
func TestApplyRefusesProtectedAccountsPostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	before := dump(t, db)
	unread, err := BuildPlan(in, Selection{}, nil)
	require.NoError(t, err)
	_, _, err = Apply(t.Context(), db, site, unread, rollbackPath(t, "1"))
	require.ErrorContains(t, err, "without looking up")
	_, _, err = Apply(t.Context(), db, nil, mustPlan(t, in, Selection{}), rollbackPath(t, "2"))
	require.ErrorContains(t, err, "is required")

	plan := mustPlan(t, in, Selection{})
	siteExec(t, site, "INSERT INTO saved_reports (email, name, chain, addresses) VALUES ('e', 'n', 'cosmoshub', ARRAY[$1])", in.Holders[1].Address)
	file := rollbackPath(t, "3")
	_, _, err = Apply(t.Context(), db, site, plan, file)
	require.ErrorIs(t, err, errProtected)
	require.ErrorContains(t, err, "1 of the accounts")
	require.NotContains(t, err.Error(), "cosmos1")
	require.NoFileExists(t, file)
	require.Equal(t, before, dump(t, db))

	allowed := map[string]bool{in.Holders[1].Address: true}
	for want, allow := range map[int]map[string]bool{5: nil, 6: allowed} {
		p, err := LookupProtected(t.Context(), site, allow)
		require.NoError(t, err)
		plan, err := BuildPlan(in, Selection{}, p)
		require.NoError(t, err)
		require.Len(t, plan.Accounts, want)
		require.Equal(t, 6-want, plan.Protected)
		require.Equal(t, want-5, plan.Allowed)
	}
	p, err := LookupProtected(t.Context(), site, allowed)
	require.NoError(t, err)
	plan, err = BuildPlan(in, Selection{}, p)
	require.NoError(t, err)
	_, rb, err := Apply(t.Context(), db, site, plan, file)
	require.NoError(t, err)
	require.Contains(t, rb.Accounts(), in.Holders[1].Address)

	// The wallet's report now rests on the stored rows, so they stay unless
	// the operator says otherwise.
	loaded := dump(t, db)
	_, err = Undo(t.Context(), db, site, rb, UndoOptions{})
	require.ErrorIs(t, err, errProtected)
	_, err = Undo(t.Context(), db, nil, rb, UndoOptions{})
	require.ErrorContains(t, err, "is required")
	require.Equal(t, loaded, dump(t, db))
	_, err = Undo(t.Context(), db, nil, rb, UndoOptions{Protected: true})
	require.NoError(t, err)
	require.Empty(t, content(t, db))
}
