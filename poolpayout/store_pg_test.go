package poolpayout

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	dbpkg "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/DefiantLabs/cosmos-indexer/taxapi"
)

const (
	testBlockID    = 7
	testComputed   = "2023-09-01T10:11:12.123456Z"
	testEmittedOwn = 4
)

// storeDB is a schema of its own with the block as production stores it: a few
// transaction-side EndBlock events, none of the BeginBlock ones.
func storeDB(t *testing.T, in *Inputs) (*gorm.DB, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres verification")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	db, err := database.DB()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	schema := fmt.Sprintf("pool_payout_%d", time.Now().UnixNano())
	exec := func(q string, args ...any) {
		_, err := db.Exec(q, args...)
		require.NoError(t, err, q)
	}
	exec("CREATE SCHEMA " + schema)
	t.Cleanup(func() { _, _ = db.Exec("DROP SCHEMA " + schema + " CASCADE") })
	exec("SET search_path = " + schema)
	require.NoError(t, dbpkg.MigrateModels(database))
	require.NoError(t, database.AutoMigrate(&tax.TaxableEvent{}, &taxapi.ReportJob{}, &taxapi.ReportBuild{}))
	exec("INSERT INTO chains (id, chain_id) VALUES (3, 'cosmoshub-4')")
	exec("INSERT INTO addresses (id, address) VALUES (1, 'proposer')")
	for i, height := range []int64{16595999, 16596000, 16596001} {
		exec("INSERT INTO blocks (id, chain_id, proposer_cons_address_id, height, time_stamp, tx_indexed, block_events_indexed) VALUES ($1, 3, 1, $2, '2023-08-16T15:00:00Z', true, true)", testBlockID-1+i, height)
	}
	exec("INSERT INTO block_event_types (id, type) VALUES (1, 'coin_spent'), (2, 'coin_received'), (3, 'transfer')")
	exec("SELECT setval(pg_get_serial_sequence('block_event_types', 'id'), 3)")
	exec("INSERT INTO block_event_attribute_keys (id, key) VALUES (1, 'amount'), (2, 'spender'), (3, 'receiver')")
	exec("SELECT setval(pg_get_serial_sequence('block_event_attribute_keys', 'id'), 3)")
	for i := range testEmittedOwn {
		var id int64
		require.NoError(t, db.QueryRow("INSERT INTO block_events (index, lifecycle_position, block_id, block_event_type_id) VALUES ($1, 1, $2, 1) RETURNING id", i, testBlockID).Scan(&id))
		exec("INSERT INTO block_event_attributes (block_event_id, value, index, block_event_attribute_key_id) VALUES ($1, $2, 0, 2), ($1, '5uatom', 1, 1)", id, in.Holders[0].Address)
	}
	for i, r := range []struct{ status, addresses string }{
		{"ready", in.Holders[0].Address},
		{"ready", in.Holders[1].Address + "," + in.Holders[6].Address},
		{"ready", testAddress(t, 900)},
		{"failed", in.Holders[0].Address},
	} {
		exec(`INSERT INTO report_jobs (id, key, chain, addresses, format, status, csv, computed_through, created_at, updated_at, evidence_check, evidence_snapshot)
 VALUES ($1, $2, 'mainnet', $3, 'koinly', $4, 'the report as served', $5, $5, $5, 'check', 'snapshot')`, i+1, fmt.Sprint("k", i), r.addresses, r.status, testComputed)
	}
	exec("SELECT setval(pg_get_serial_sequence('report_jobs', 'id'), 10)")
	return database, db
}

// dump is every row of every table of the schema as Postgres prints it.
func dump(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	list := func(q string) (out []string) {
		rows, err := db.Query(q)
		require.NoError(t, err, q)
		defer rows.Close()
		for rows.Next() {
			var s string
			require.NoError(t, rows.Scan(&s))
			out = append(out, s)
		}
		require.NoError(t, rows.Err())
		return out
	}
	out := map[string]string{}
	for _, table := range list("SELECT table_name::text FROM information_schema.tables WHERE table_schema = current_schema() ORDER BY 1") {
		rows := list("SELECT t::text FROM " + table + " t")
		sort.Strings(rows)
		out[table] = strings.Join(rows, "\n")
	}
	require.Greater(t, len(out), 15)
	return out
}

func changed(before, after map[string]string) []string {
	var out []string
	for table := range after {
		if before[table] != after[table] {
			out = append(out, table)
		}
	}
	sort.Strings(out)
	return out
}

func rollbackPath(t *testing.T, name string) string { return filepath.Join(t.TempDir(), name) }

// content is the block's rebuilt events without the ids they were given.
func content(t *testing.T, db *sql.DB) (out map[uint64]Event) {
	t.Helper()
	require.NoError(t, inTx(t.Context(), db, nil, func(tx *sql.Tx) (err error) {
		out, err = storedEvents(t.Context(), tx, testBlockID)
		return err
	}))
	return out
}

func TestDryRunWritesNothingPostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	before := dump(t, db)
	plan := mustPlan(t, in, Selection{})
	events, _ := plan.Events()
	st, err := Check(t.Context(), db, plan)
	require.NoError(t, err)
	require.Equal(t, events, st.Missing)
	require.Zero(t, st.Stored+st.Other)
	require.Equal(t, 2, st.Reports)
	require.Equal(t, testEmittedOwn, st.OwnEvents)
	require.Contains(t, st.NewLookups, "key reconstructed")
	require.Equal(t, before, dump(t, db))
	_, err = db.Exec("SELECT nextval(pg_get_serial_sequence('block_events', 'id'))")
	require.NoError(t, err)
}

// Rungs of one account, one pool and everything end where one load ends, each
// repeat writes nothing, and undoing them newest first restores every table
// byte for byte after each step.
func TestRungsRepeatAndRollBackByteForBytePostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	states := []map[string]string{dump(t, db)}
	var files []string
	for i, sel := range []Selection{{Pool: 2, Limit: 1}, {Pool: 2}, {}} {
		plan := mustPlan(t, in, sel)
		file := rollbackPath(t, fmt.Sprint(i))
		st, rb, err := Apply(t.Context(), db, site, plan, file)
		require.NoError(t, err)
		require.NotNil(t, rb)
		require.Len(t, rb.Events, st.Missing)
		now := dump(t, db)
		for _, table := range changed(states[len(states)-1], now) {
			require.Contains(t, []string{"block_events", "block_event_attributes", "block_event_types", "block_event_attribute_keys", "report_jobs"}, table)
		}
		states, files = append(states, now), append(files, file)

		again := rollbackPath(t, "again")
		st, rb, err = Apply(t.Context(), db, site, plan, again)
		require.NoError(t, err)
		require.Nil(t, rb)
		require.Zero(t, st.Missing)
		require.NoFileExists(t, again)
		require.Equal(t, now, dump(t, db))
	}
	all := mustPlan(t, in, Selection{})
	got := content(t, db)
	require.Len(t, got, len(all.Known))
	for index, e := range all.Known {
		require.True(t, sameEvent(e, got[index]))
	}
	var ordered bool
	require.NoError(t, db.QueryRow("SELECT bool_and(ok) FROM (SELECT index > lag(index, 1, -1::bigint) OVER (ORDER BY id) AS ok FROM block_events WHERE id = ANY($1::bigint[])) x", mustRollback(t, files[2]).Events).Scan(&ordered))
	require.True(t, ordered, "a run's ids follow its indexes")

	for i := len(files) - 1; i >= 0; i-- {
		data, err := os.ReadFile(files[i])
		require.NoError(t, err)
		require.NotContains(t, string(data), "cosmos1")
		rb := mustRollback(t, files[i])
		done, err := Undo(t.Context(), db, site, rb, UndoOptions{})
		require.NoError(t, err)
		require.Equal(t, rb.Rows, done.Rows)
		n, _, err := RemoveLookups(t.Context(), db, rb)
		require.NoError(t, err)
		require.Equal(t, len(rb.Types)+len(rb.Keys), n)
		require.Equal(t, states[i], dump(t, db), "after undoing run %d", i)

		done, err = Undo(t.Context(), db, site, rb, UndoOptions{})
		require.NoError(t, err)
		require.True(t, done.AlreadyGone)
		n, _, err = RemoveLookups(t.Context(), db, rb)
		require.NoError(t, err)
		require.Zero(t, n)
	}
}

func mustRollback(t *testing.T, path string) *Rollback {
	t.Helper()
	rb, err := ReadRollback(path)
	require.NoError(t, err)
	return rb
}

// A run undone while a later one stands takes only its own rows. The lookup
// rows the later one uses stay and are named, and go when the undo is repeated
// after the later run's.
func TestUndoOlderRunKeepsNewerPostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	before := dump(t, db)
	first, second := rollbackPath(t, "1"), rollbackPath(t, "2")
	_, _, err := Apply(t.Context(), db, site, mustPlan(t, in, Selection{Pool: 2, Limit: 1}), first)
	require.NoError(t, err)
	_, later, err := Apply(t.Context(), db, site, mustPlan(t, in, Selection{}), second)
	require.NoError(t, err)
	_, err = Undo(t.Context(), db, site, mustRollback(t, first), UndoOptions{})
	require.NoError(t, err)
	require.Len(t, content(t, db), len(later.Events))
	added := len(mustRollback(t, first).Types) + len(mustRollback(t, first).Keys)
	require.Positive(t, added)
	removed, used, err := RemoveLookups(t.Context(), db, mustRollback(t, first))
	require.NoError(t, err)
	require.Contains(t, used, "key reconstructed")
	require.Equal(t, added, removed+len(used))
	_, rb, err := Apply(t.Context(), db, site, mustPlan(t, in, Selection{}), rollbackPath(t, "3"))
	require.NoError(t, err)
	require.Len(t, rb.Events, 22, "the one account's four movements return")

	for _, r := range []*Rollback{rb, later, mustRollback(t, first)} {
		_, err = Undo(t.Context(), db, site, r, UndoOptions{})
		require.NoError(t, err)
		_, used, err = RemoveLookups(t.Context(), db, r)
		require.NoError(t, err)
	}
	require.Empty(t, used)
	require.Equal(t, before, dump(t, db))
}

// A report of two wallets, each stored by its own run, was made without either
// one's rows. Undoing one run must not bring it back while the other stands.
func TestUndoLeavesReportsALaterRunChangedPostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	before := dump(t, db)["report_jobs"]
	only := func(h *Holder) Selection { return Selection{Accounts: map[string]bool{h.Address: true}} }
	var runs []*Rollback
	for _, h := range []*Holder{in.Holders[1], in.Holders[6]} {
		_, rb, err := Apply(t.Context(), db, site, mustPlan(t, in, only(h)), rollbackPath(t, "1"))
		require.NoError(t, err)
		require.Equal(t, []string{h.Address}, rb.Accounts())
		runs = append(runs, rb)
	}
	require.Len(t, runs[0].Reports, 1)
	require.Empty(t, runs[1].Reports, "it is stale already")
	both := dump(t, db)["report_jobs"]
	done, err := Undo(t.Context(), db, site, runs[0], UndoOptions{})
	require.NoError(t, err)
	require.Empty(t, done.Restored)
	require.Equal(t, both, dump(t, db)["report_jobs"])

	_, rb, err := Apply(t.Context(), db, site, mustPlan(t, in, only(in.Holders[1])), rollbackPath(t, "2"))
	require.NoError(t, err)
	_, err = Undo(t.Context(), db, site, rb, UndoOptions{})
	require.NoError(t, err)
	_, err = Undo(t.Context(), db, site, runs[1], UndoOptions{})
	require.NoError(t, err)
	require.NotEqual(t, before, dump(t, db)["report_jobs"], "out of order it stays stale, which is safe")
}

// A run that cannot keep its rollback file, or fails any check, stores nothing.
func TestFailedRunStoresNothingPostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	plan := mustPlan(t, in, Selection{})
	before := dump(t, db)
	existing := rollbackPath(t, "old")
	require.NoError(t, os.WriteFile(existing, []byte("keep"), 0o600))
	_, _, err := Apply(t.Context(), db, site, plan, existing)
	require.ErrorContains(t, err, "rollback file")
	require.Equal(t, before, dump(t, db))
	kept, err := os.ReadFile(existing)
	require.NoError(t, err)
	require.Equal(t, "keep", string(kept))

	_, err = db.Exec("UPDATE blocks SET block_events_indexed = false WHERE id = $1", testBlockID)
	require.NoError(t, err)
	_, _, err = Apply(t.Context(), db, site, plan, rollbackPath(t, "n"))
	require.ErrorContains(t, err, "not indexed")
	_, err = db.Exec("UPDATE blocks SET block_events_indexed = true WHERE id = $1", testBlockID)
	require.NoError(t, err)
	require.Equal(t, before, dump(t, db))
}

// Stored rebuilt rows that these inputs do not give stop a run, and rows
// changed since a run stop its undo. Nothing is written either way.
func TestForeignAndChangedRowsAreRefusedPostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	file := rollbackPath(t, "1")
	_, rb, err := Apply(t.Context(), db, site, mustPlan(t, in, Selection{Pool: 2}), file)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE block_event_attributes SET value = '1uatom' WHERE id = (SELECT min(id) FROM block_event_attributes WHERE block_event_id = $1)", rb.Events[0])
	require.NoError(t, err)
	before := dump(t, db)
	_, err = Check(t.Context(), db, mustPlan(t, in, Selection{}))
	require.ErrorContains(t, err, "do not give")
	_, _, err = Apply(t.Context(), db, site, mustPlan(t, in, Selection{}), rollbackPath(t, "2"))
	require.ErrorContains(t, err, "do not give")
	_, err = Undo(t.Context(), db, site, rb, UndoOptions{})
	require.ErrorContains(t, err, "nothing removed")
	require.Equal(t, before, dump(t, db))
}

// Marking a report stale changes only when it was computed: the report as
// served, its evidence and updated_at stay. Reports of other wallets, and
// failed ones, are not touched.
func TestOnlyAffectedReadyReportsAreMarkedStalePostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	state := func() (out []string) {
		rows, err := db.Query("SELECT (computed_through = 'epoch')::text || ' ' || (to_jsonb(r) - 'computed_through')::text FROM report_jobs r ORDER BY id")
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var s string
			require.NoError(t, rows.Scan(&s))
			out = append(out, s)
		}
		return out
	}
	before := state()
	_, rb, err := Apply(t.Context(), db, site, mustPlan(t, in, Selection{}), rollbackPath(t, "1"))
	require.NoError(t, err)
	require.Len(t, rb.Reports, 2)
	after := state()
	for i := range before {
		want := before[i]
		if i < 2 {
			want = strings.Replace(want, "false ", "true ", 1)
		}
		require.Equal(t, want, after[i])
	}

	// Report 1 is viewed and rebuilt after the run: undoing must not give it
	// back its old time, but have it rebuilt again.
	_, err = db.Exec("UPDATE report_jobs SET computed_through = now(), updated_at = now(), csv = 'with the payout' WHERE id = 1")
	require.NoError(t, err)
	done, err := Undo(t.Context(), db, site, rb, UndoOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 1, done.Marked)
	require.Equal(t, []int64{2}, done.Restored)
	last := state()
	require.True(t, strings.HasPrefix(last[0], "true "))
	require.Equal(t, before[1:], last[1:])
}

// A report being built when a run commits is marked stale when it finishes if
// it started before the commit, and left alone if it started after.
func TestReportsBuiltAcrossARunAreMarkedStalePostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	plan := mustPlan(t, in, Selection{})
	_, err := db.Exec("UPDATE report_jobs SET status = 'pending', updated_at = now() WHERE id IN (1, 2)")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO report_jobs (id, key, addresses, status, updated_at) VALUES (5, 'abandoned', $1, 'pending', now() - interval '2 hours')", in.Holders[0].Address)
	require.NoError(t, err)
	_, rb, err := Apply(t.Context(), db, site, plan, rollbackPath(t, "1"))
	require.NoError(t, err)
	require.Empty(t, rb.Reports)
	committed := time.Now()
	finished := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, err := db.Exec("UPDATE report_jobs SET status = 'ready', computed_through = CASE id WHEN 1 THEN $1::timestamptz ELSE $2::timestamptz END WHERE id IN (1, 2)",
			committed.Add(-time.Minute), committed.Add(time.Minute))
		finished <- err
	}()
	var marked, pending int
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		n, p, err := SettleReports(t.Context(), db, rb.Accounts(), nil, committed, 100*time.Millisecond)
		require.NoError(t, err)
		marked, pending = marked+n, p
		if p == 0 {
			break
		}
	}
	require.NoError(t, <-finished)
	require.Zero(t, pending)
	require.Equal(t, 1, marked)
	var stale int
	require.NoError(t, db.QueryRow("SELECT min(id) FROM report_jobs WHERE computed_through = 'epoch'").Scan(&stale))
	require.Equal(t, 1, stale)
}

// Indexing the block again stores what the chain returned and leaves the
// rebuilt events as they are.
func TestReindexKeepsRebuiltEventsPostgres(t *testing.T) {
	in := smallInputs(t)
	database, db := storeDB(t, in)
	site := siteDB(t)
	_, _, err := Apply(t.Context(), db, site, mustPlan(t, in, Selection{}), rollbackPath(t, "1"))
	require.NoError(t, err)
	before := content(t, db)
	var block models.Block
	require.NoError(t, database.First(&block, testBlockID).Error)
	kind := models.BlockEventType{Type: "coin_spent"}
	key := models.BlockEventAttributeKey{Key: "spender"}
	wrapper := &dbpkg.BlockDBWrapper{Block: &block, UniqueBlockEventTypes: map[string]models.BlockEventType{kind.Type: kind}, UniqueBlockEventAttributeKeys: map[string]models.BlockEventAttributeKey{key.Key: key}}
	block.ProposerConsAddress = models.Address{Address: "proposer"}
	for i := range tax.GaiaV11ForcedWithdrawal.Emitted {
		wrapper.BeginBlockEvents = append(wrapper.BeginBlockEvents, dbpkg.BlockEventDBWrapper{
			BlockEvent: models.BlockEvent{Index: i, LifecyclePosition: models.BeginBlockEvent, BlockEventType: kind},
			Attributes: []models.BlockEventAttribute{{Value: "someone", Index: 0, BlockEventAttributeKey: key}},
		})
	}
	_, err = dbpkg.IndexBlockEvents(database, false, wrapper, "test")
	require.NoError(t, err)
	require.Equal(t, before, content(t, db))
	var own int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM block_events WHERE block_id = $1 AND lifecycle_position = 0 AND index < $2", testBlockID, int64(tax.GaiaV11ForcedWithdrawal.Emitted)).Scan(&own))
	require.EqualValues(t, tax.GaiaV11ForcedWithdrawal.Emitted, own)
}

// A pool that does not add up is left out; the others are stored.
func TestRefusedPoolStoresNothingPostgres(t *testing.T) {
	in := smallInputs(t)
	in.Pools[2].SupplyBefore = in.Pools[2].SupplyBefore.Add(sdkmath.NewInt(1))
	_, db := storeDB(t, in)
	site := siteDB(t)
	plan := mustPlan(t, in, Selection{})
	require.Equal(t, 2, plan.RefusedPool)
	_, _, err := Apply(t.Context(), db, site, plan, rollbackPath(t, "1"))
	require.NoError(t, err)
	for index := range content(t, db) {
		require.Less(t, (index-tax.GaiaV11ForcedWithdrawal.Emitted)/poolSpan%maxPoolID, uint64(2))
	}
}

func TestTwoRunsAtOncePostgres(t *testing.T) {
	in := smallInputs(t)
	_, db := storeDB(t, in)
	site := siteDB(t)
	other, err := sql.Open("pgx", os.Getenv("COSMOS_TAX_TEST_DSN"))
	require.NoError(t, err)
	defer other.Close()
	tx, err := other.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, lock(t.Context(), tx))
	_, _, err = Apply(t.Context(), db, site, mustPlan(t, in, Selection{}), rollbackPath(t, "1"))
	require.EqualError(t, err, "another run is in progress")
}
