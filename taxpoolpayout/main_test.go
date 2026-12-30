package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	dbpkg "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/poolpayout"
	"github.com/DefiantLabs/cosmos-indexer/taxapi"
)

func testAddress(t *testing.T, n byte) string {
	t.Helper()
	key := make([]byte, 20)
	key[19] = n
	a, err := bech32.ConvertAndEncode("cosmos", key)
	require.NoError(t, err)
	return a
}

// testOptions is one made-up pool of two equal holders. The upgrade pays each
// half of both reserve coins and leaves nothing.
func testOptions(t *testing.T) options {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, records ...any) string {
		path := filepath.Join(dir, name)
		var data []byte
		for _, r := range records {
			line, err := json.Marshal(r)
			require.NoError(t, err)
			data = append(append(data, line...), '\n')
		}
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	type m = map[string]any
	one, two := testAddress(t, 1), testAddress(t, 2)
	return options{
		files: poolpayout.InputFiles{
			Pools: write("pools", []m{{
				"id": 1, "pool_denom": "poolA", "reserve": testAddress(t, 200), "supply_before": "200", "supply_after": "0",
				"reserve_16595999": m{"uatom": "20", "uother": "40"}, "reserve_16596000": m{"uatom": "0", "uother": "0"},
			}}),
			Indexes: write("indexes", m{"1": m{"batch_index": 5, "msg_index": 9}}),
			Delta:   write("delta", m{"delta": m{}}),
		},
		holders: write("holders", m{"a": one, "bal": m{"poolA": "100", "uatom": "1"}, "seq": 3}, m{"a": two, "bal": m{"poolA": "100"}, "seq": 0, "pk": true}) + ", " + write("found", m{"a": two, "bal": m{"poolA": "100"}}),
		after:   write("after", m{"a": one, "bal": m{"uatom": "11", "uother": "20"}}, m{"a": two, "bal": m{"uatom": "10", "uother": "20"}}),
		all:     true,
	}
}

func TestDryRunNeedsNoDatabase(t *testing.T) {
	o := testOptions(t)
	o.noDB = true
	require.NoError(t, run(t.Context(), o))
}

// said is what a run prints, which never names a wallet.
func said(t *testing.T, o options) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = w
	failed := run(t.Context(), o)
	os.Stdout = stdout
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NotContains(t, string(out), "cosmos1")
	if failed != nil {
		require.NotContains(t, failed.Error(), "cosmos1")
	}
	return string(out), failed
}

func TestPlanWithoutADatabaseSaysNobodyWasLookedUp(t *testing.T) {
	o := testOptions(t)
	o.noDB = true
	out, err := said(t, o)
	require.NoError(t, err)
	require.Contains(t, out, "selected: 2 accounts")
	require.Contains(t, out, "protected wallets: NOT LOOKED UP; this plan cannot be written")
}

// Nothing here may reach a database: the port is closed.
func TestRunRefuses(t *testing.T) {
	for _, db := range []string{"DB", "ACCOUNTS_DB"} {
		t.Setenv(db+"_HOST", "127.0.0.1")
		t.Setenv(db+"_PORT", "1")
	}
	t.Setenv("ACCOUNTS_DB_NAME", "site")
	t.Setenv("ACCOUNTS_DB_USER", "reader")
	rollback := filepath.Join(t.TempDir(), "rollback")
	require.NoError(t, os.WriteFile(rollback, []byte("{}"), 0o600))
	for name, c := range map[string]struct {
		change func(*options)
		want   string
		unset  string
	}{
		"no accounts chosen":         {change: func(o *options) { o.all = false }, want: "choose accounts"},
		"a write without a digest":   {change: func(o *options) { o.write, o.rollback = true, "r" }, want: "-write needs"},
		"a write without a rollback": {change: func(o *options) { o.write, o.digest = true, "d" }, want: "-write needs"},
		"a write without a database": {change: func(o *options) { o.write, o.noDB, o.digest, o.rollback = true, true, "d", "r" }, want: "-write needs"},
		"no accounts database host":  {change: func(*options) {}, want: "set ACCOUNTS_DB_HOST", unset: "ACCOUNTS_DB_HOST"},
		"no accounts database name":  {change: func(*options) {}, want: "set ACCOUNTS_DB_HOST", unset: "ACCOUNTS_DB_NAME"},
		"no accounts database user":  {change: func(o *options) { o.write, o.digest, o.rollback = true, "d", "r" }, want: "set ACCOUNTS_DB_HOST", unset: "ACCOUNTS_DB_USER"},
		"accounts database away":     {change: func(o *options) { o.write, o.digest, o.rollback = true, "d", "r" }, want: "accounts database"},
		"no such allowed file":       {change: func(o *options) { o.allow = filepath.Join(t.TempDir(), "none") }, want: "no such file"},
		"no such rollback file":      {change: func(o *options) { o.undo = filepath.Join(t.TempDir(), "none") }, want: "no such file"},
		"a rollback file of no run":  {change: func(o *options) { o.undo = rollback }, want: "rollback"},
	} {
		t.Run(name, func(t *testing.T) {
			if c.unset != "" {
				t.Setenv(c.unset, "")
			}
			o := testOptions(t)
			c.change(&o)
			_, err := said(t, o)
			require.ErrorContains(t, err, c.want)
		})
	}
}

// commandDBs points the command at an index and an accounts database, each in
// a schema of its own.
func commandDBs(t *testing.T) (index, site *sql.DB) {
	t.Helper()
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres verification")
	}
	at, err := url.Parse(dsn)
	require.NoError(t, err)
	password, _ := at.User.Password()
	name := strings.TrimPrefix(at.Path, "/")
	stamp := time.Now().UnixNano()
	schemas := map[string]string{"DB": fmt.Sprintf("payout_cmd_%d", stamp), "ACCOUNTS_DB": fmt.Sprintf("payout_cmd_site_%d", stamp)}
	for prefix := range schemas {
		t.Setenv(prefix+"_HOST", at.Hostname())
		t.Setenv(prefix+"_PORT", at.Port())
		t.Setenv(prefix+"_USER", at.User.Username())
		t.Setenv(prefix+"_PASS", password)
		t.Setenv(prefix+"_NAME", name)
	}
	t.Setenv("DB_NAME", name+" search_path="+schemas["DB"])
	t.Setenv("ACCOUNTS_DB_SCHEMA", schemas["ACCOUNTS_DB"])
	index, err = connect()
	require.NoError(t, err)
	site, err = connectAccounts()
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, schema := range schemas {
			_, _ = index.Exec("DROP SCHEMA " + schema + " CASCADE")
		}
		_ = index.Close()
		_ = site.Close()
	})
	for _, schema := range schemas {
		exec(t, index, "CREATE SCHEMA "+schema)
	}
	ddl, err := os.ReadFile(filepath.Join("..", "poolpayout", "testdata", "site.sql"))
	require.NoError(t, err)
	exec(t, site, string(ddl))
	database, err := gorm.Open(postgres.New(postgres.Config{Conn: index}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, dbpkg.MigrateModels(database))
	require.NoError(t, database.AutoMigrate(&taxapi.ReportJob{}, &taxapi.ReportBuild{}))
	exec(t, index, "INSERT INTO chains (id, chain_id) VALUES (3, 'cosmoshub-4')")
	exec(t, index, "INSERT INTO addresses (id, address) VALUES (1, 'proposer')")
	for i, height := range []int64{16595999, 16596000, 16596001} {
		exec(t, index, "INSERT INTO blocks (id, chain_id, proposer_cons_address_id, height, time_stamp, tx_indexed, block_events_indexed) VALUES ($1, 3, 1, $2, '2023-08-16T15:00:00Z', true, true)", 6+i, height)
	}
	exec(t, index, "INSERT INTO block_event_types (type) VALUES ('coin_spent')")
	exec(t, index, "INSERT INTO block_events (index, lifecycle_position, block_id, block_event_type_id) SELECT n, 1, 7, 1 FROM generate_series(0, 3) n")
	return index, site
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	_, err := db.Exec(q, args...)
	require.NoError(t, err)
}

func rowsOf(t *testing.T, db *sql.DB, table string) (out []string) {
	t.Helper()
	rows, err := db.Query("SELECT t::text FROM " + table + " t ORDER BY id")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}

var (
	planDigest = regexp.MustCompile(`plan digest: (\S+)`)
	indexed    = []string{"block_events", "block_event_types", "block_event_attribute_keys", "report_jobs"}
)

func tablesOf(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, table := range indexed {
		out[table] = rowsOf(t, db, table)
	}
	return out
}

// writes makes the dry run, then the write it pins.
func writes(t *testing.T, o options, rollback string) string {
	t.Helper()
	out, err := said(t, o)
	require.NoError(t, err)
	require.Contains(t, out, "dry run: nothing written")
	o.write, o.rollback, o.digest = true, rollback, planDigest.FindStringSubmatch(out)[1]
	out, err = said(t, o)
	require.NoError(t, err)
	return out
}

// The whole command: a run and its undo leave every report cached before it as
// it was, to the byte, and not marked stale again. A second run marks only the
// reports of what it stores itself, not those rebuilt since the first.
func TestCommandUndoRestoresTheReportsPostgres(t *testing.T) {
	index, _ := commandDBs(t)
	one, two := testAddress(t, 1), testAddress(t, 2)
	job := func(id int, addresses string) {
		exec(t, index, `INSERT INTO report_jobs (id, key, chain, addresses, format, status, csv, computed_through, created_at, updated_at, evidence_check, evidence_snapshot)
 VALUES ($1::int, $1::int, 'mainnet', $2, 'koinly', 'ready', 'as served', $3, $3, $3, 'check', 'snapshot')`, id, addresses, "2023-09-01T10:11:12.123456Z")
	}
	job(1, one)
	job(2, one+","+two)
	job(3, two)
	job(4, testAddress(t, 99))
	before := tablesOf(t, index)
	stale := func() (ids []string) {
		for i, row := range rowsOf(t, index, "report_jobs") {
			if row != before["report_jobs"][i] {
				ids = append(ids, strconv.Itoa(i+1))
			}
		}
		return ids
	}

	all, first := testOptions(t), testOptions(t)
	first.all, first.limit = false, 1
	path := filepath.Join(t.TempDir(), "all")
	require.Contains(t, writes(t, all, path), "3 reports marked stale")
	require.Equal(t, []string{"1", "2", "3"}, stale())
	out, err := said(t, options{undo: path})
	require.NoError(t, err)
	require.Contains(t, out, "3 reports restored, 0 reports marked stale")
	require.Contains(t, out, "0 finished meanwhile and marked stale")
	require.Equal(t, before, tablesOf(t, index))

	// One account, its reports rebuilt, then the rest.
	one1, rest := filepath.Join(t.TempDir(), "1"), filepath.Join(t.TempDir(), "2")
	require.Contains(t, writes(t, first, one1), "2 reports marked stale")
	marked := stale()
	require.Len(t, marked, 2)
	exec(t, index, "UPDATE report_jobs SET computed_through = now(), updated_at = now(), csv = 'rebuilt' WHERE computed_through < '2000-01-01'")
	rebuilt := tablesOf(t, index)
	require.Contains(t, writes(t, all, rest), "2 reports marked stale")
	alone := map[bool]int{true: 0, false: 2}[marked[0] == "1"]
	require.Equal(t, rebuilt["report_jobs"][alone], rowsOf(t, index, "report_jobs")[alone], "the first account's own report was rebuilt with its rows")
	_, err = said(t, options{undo: rest})
	require.NoError(t, err)
	require.Equal(t, rebuilt, tablesOf(t, index))
	// The first run's reports were rebuilt with its rows, so they are not the
	// ones from before it: undoing it marks them stale.
	out, err = said(t, options{undo: one1})
	require.NoError(t, err)
	require.Contains(t, out, "0 reports restored, 2 reports marked stale")
	after := tablesOf(t, index)
	delete(before, "report_jobs")
	delete(after, "report_jobs")
	require.Equal(t, before, after)
}

// A protected wallet is refused by the command itself, whatever the operator
// passes, until it is listed; the undo of its rows asks once more.
func TestCommandLeavesProtectedWalletsPostgres(t *testing.T) {
	index, site := commandDBs(t)
	one := testAddress(t, 1)
	exec(t, site, "INSERT INTO saved_reports (id, email, name, chain, addresses) VALUES (1, 'e', 'n', 'cosmoshub', '{}')")
	exec(t, site, `INSERT INTO saved_report_closes (report_id, report_revision, state, closed_by, period_start, period_end, query, reopened_at)
 VALUES (1, 0, 'active', 'e', '2021-01-01', '2021-12-31', jsonb_build_object('addresses', jsonb_build_array($1::text)), now())`, one)
	list := filepath.Join(t.TempDir(), "list")
	require.NoError(t, os.WriteFile(list, []byte(one+"\n"), 0o600))

	named := testOptions(t)
	named.all, named.accounts = false, list
	out, err := said(t, named)
	require.NoError(t, err)
	require.Contains(t, out, "selected: 0 accounts")
	require.Contains(t, out, "left out: 1 protected")
	require.Contains(t, out, "protected wallets on the site: 1 wallets, 0 by saved report, 0 by entity, 1 by close, 0 by shared report, 0 by scheduled close; 0 of the selected accounts")
	path := filepath.Join(t.TempDir(), "rollback")
	require.Contains(t, writes(t, named, path), "nothing written")
	require.Len(t, rowsOf(t, index, "block_events"), 4)

	named.allow = list
	out = writes(t, named, path)
	require.Contains(t, out, "1 of the selected accounts are protected and allowed")
	require.Greater(t, len(rowsOf(t, index, "block_events")), 4)
	_, err = said(t, options{undo: path})
	require.ErrorContains(t, err, "nothing removed")
	require.Greater(t, len(rowsOf(t, index, "block_events")), 4)
	_, err = said(t, options{undo: path, undoProtected: true})
	require.NoError(t, err)
	require.Len(t, rowsOf(t, index, "block_events"), 4)
}
