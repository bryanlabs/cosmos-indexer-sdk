package taxapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestFlowHistoryMarksPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres history marks")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	connection.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	database = database.WithContext(ctx)
	for _, sql := range []string{
		"SET search_path = pg_temp",
		"CREATE TEMP TABLE chains (id bigint, chain_id text)",
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint, time_stamp timestamptz)",
		"CREATE TEMP TABLE txes (id bigint, block_id bigint)",
		"CREATE TEMP TABLE fees (id bigint, tx_id bigint)",
		"CREATE TEMP TABLE taxable_events (id bigint, timestamp timestamptz)",
		"CREATE TEMP TABLE message_parser_errors (id bigint)",
		"INSERT INTO chains VALUES (1,'cosmoshub-4'),(2,'other-1')",
		"INSERT INTO blocks VALUES (1,1,10,'2026-11-01'),(2,1,20,'2026-12-02'),(3,2,30,'2026-11-01'),(4,2,15,'2026-12-03')",
		"INSERT INTO txes VALUES (1,1),(2,2),(3,3)",
		"INSERT INTO fees VALUES (1,1)",
		"INSERT INTO taxable_events VALUES (1,'2026-11-01')",
		"CREATE TEMP TABLE report_evidence_log (xid xid8, block_id bigint)",
		"CREATE TEMP TABLE report_evidence_link (xid xid8, address text)",
		"CREATE TEMP TABLE report_evidence_state (trusted boolean, install_xid xid8)",
		"CREATE TEMP TABLE report_evidence_pruned (below xid8)",
		"INSERT INTO report_evidence_state VALUES (true, '1')",
		"INSERT INTO report_evidence_pruned VALUES ('1')",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	s := &Server{db: database, native: DefaultNativeAsset}
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	st, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.NoError(t, err)
	// The marks carry the snapshot they were read under.
	snap, err := parsePgSnapshotForTest(st.marks.Journal)
	require.NoError(t, err)
	var later bool
	require.NoError(t, database.Raw("SELECT pg_snapshot_xmin(pg_current_snapshot()) >= pg_snapshot_xmin(?::pg_snapshot)", st.marks.Journal).Scan(&later).Error)
	require.True(t, later, "a later snapshot starts no earlier")
	require.NotZero(t, snap)
	require.Equal(t, flowHistoryMarks{TaxableID: 1, FeeID: 1, Journal: st.marks.Journal}, st.marks)

	// The as-of height is the first block on the chain at or after the
	// as-of; another chain's blocks do not count, and none yet is 0.
	from, prior := time.Date(2024, 3, 21, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	withHeight, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil, prior)
	require.NoError(t, err)
	require.Equal(t, int64(20), withHeight.marks.AsOfHeight)
	require.Equal(t, st.marks.FeeID, withHeight.marks.FeeID)
	late, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Zero(t, late.marks.AsOfHeight)
	early, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, int64(10), early.marks.AsOfHeight)

	// The label set is kept once, private, under its digest.
	st.setLabels(map[string]AddressLabel{"cosmos1x": {Address: "cosmos1x", Kind: "exchange"}})
	require.NoError(t, st.keepLabels())
	kept, err := os.ReadFile(st.labelsPath(st.marks.Labels))
	require.NoError(t, err)
	require.Equal(t, st.marks.Labels, privateSHA(kept))
	info, err := os.Stat(st.labelsPath(st.marks.Labels))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.NoError(t, st.keepLabels())
	// A copy with the right bytes but a wider mode is written again.
	require.NoError(t, os.Chmod(st.labelsPath(st.marks.Labels), 0o644))
	st.labelsKept = false
	require.NoError(t, st.keepLabels())
	info, err = os.Stat(st.labelsPath(st.marks.Labels))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	saved := st.marks

	var last *flowStateStore
	check := func() string {
		next, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
		require.NoError(t, err)
		next.setLabels(map[string]AddressLabel{"cosmos1x": {Address: "cosmos1x", Kind: "exchange"}})
		reason, err := next.historyChanged(saved, from, prior)
		require.NoError(t, err)
		last = next
		return reason
	}
	require.Equal(t, "", check())

	// Rows after the saved as-of, or on another chain, are new days, not history.
	for _, sql := range []string{
		"INSERT INTO taxable_events VALUES (2,'2026-12-02')",
		"INSERT INTO fees VALUES (2,2),(3,3)",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	require.Equal(t, "", check())

	require.NoError(t, database.Exec("INSERT INTO fees VALUES (4,1)").Error)
	require.Equal(t, "fees were added before the saved as-of", check())
	require.NoError(t, database.Exec("DELETE FROM fees WHERE id = 4").Error)

	require.NoError(t, database.Exec("INSERT INTO taxable_events VALUES (3,'2026-11-30')").Error)
	require.Equal(t, "taxable rows were added before the saved as-of", check())
	require.NoError(t, database.Exec("DELETE FROM taxable_events WHERE id = 3").Error)

	// A row added before From changes what the memo, staking and deposit
	// rules read about an address, so it is history too.
	require.NoError(t, database.Exec("INSERT INTO taxable_events VALUES (4,'2024-01-01')").Error)
	require.Equal(t, "taxable rows were added before the saved as-of", check())
	require.NoError(t, database.Exec("DELETE FROM taxable_events WHERE id = 4").Error)

	// A rewrite or delete keeps the row ids, so only the change journal shows
	// it. An entry the saved run could not see that names a block before the
	// saved as-of refuses; one the saved run saw does not.
	after := "pg_snapshot_xmax(pg_current_snapshot())::text::xid8"
	require.NoError(t, database.Exec("INSERT INTO report_evidence_log VALUES ('1', 1)").Error)
	require.Equal(t, "", check())
	require.NoError(t, database.Exec("INSERT INTO report_evidence_log VALUES ("+after+", 1)").Error)
	require.Equal(t, "the index changed rows before the saved as-of", check())
	require.NoError(t, database.Exec("DELETE FROM report_evidence_log WHERE block_id = 1 AND xid <> '1'").Error)
	require.NoError(t, database.Exec("INSERT INTO report_evidence_log VALUES ("+after+", 99)").Error)
	require.Equal(t, "the index changed rows before the saved as-of", check(), "a block since removed")
	require.NoError(t, database.Exec("DELETE FROM report_evidence_log WHERE block_id = 99").Error)
	// A change in the new days makes its addresses active.
	require.NoError(t, database.Exec("INSERT INTO report_evidence_log VALUES ("+after+", 2)").Error)
	require.NoError(t, database.Exec("INSERT INTO report_evidence_link VALUES ("+after+", 'cosmos1new'), ('1', 'cosmos1seen')").Error)
	require.Equal(t, "", check())
	require.Equal(t, map[string]bool{"cosmos1new": true}, last.journalActive(saved, from, prior))
	require.NoError(t, database.Exec("INSERT INTO report_evidence_link VALUES ("+after+", NULL)").Error)
	require.Equal(t, "the index moved rows the change journal cannot name", check())
	require.NoError(t, database.Exec("DELETE FROM report_evidence_link WHERE address IS NULL").Error)

	// A trace saved before marks kept a snapshot counts every kept entry,
	// when the journal reaches back to the rows its marks counted.
	legacy := saved
	legacy.Journal = ""
	legacyCheck := func() string {
		next, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil)
		require.NoError(t, err)
		next.setLabels(map[string]AddressLabel{"cosmos1x": {Address: "cosmos1x", Kind: "exchange"}})
		reason, err := next.historyChanged(legacy, from, prior)
		require.NoError(t, err)
		last = next
		return reason
	}
	require.Equal(t, "the index changed rows before the saved as-of", legacyCheck(), "the old block's entry counts")
	require.NoError(t, database.Exec("DELETE FROM report_evidence_log WHERE block_id = 1").Error)
	require.Equal(t, "", legacyCheck())
	require.Equal(t, map[string]bool{"cosmos1new": true, "cosmos1seen": true}, last.journalActive(legacy, from, prior))
	require.NoError(t, database.Exec("UPDATE report_evidence_pruned SET below = "+after).Error)
	require.Equal(t, "the change journal does not reach back to the saved trace", legacyCheck())
	require.Equal(t, "the change journal does not reach back to the saved trace", check())
	require.NoError(t, database.Exec("UPDATE report_evidence_pruned SET below = '1'").Error)
	require.NoError(t, database.Exec("UPDATE report_evidence_state SET trusted = false").Error)
	require.Equal(t, "the change journal is not trusted", check())
	require.NoError(t, database.Exec("UPDATE report_evidence_state SET trusted = true").Error)
	require.NoError(t, database.Exec("DELETE FROM report_evidence_log; DELETE FROM report_evidence_link").Error)

	require.NoError(t, database.Exec("INSERT INTO message_parser_errors VALUES (1)").Error)
	require.Equal(t, "the index recorded a new parser error", check())
	require.NoError(t, database.Exec("DELETE FROM message_parser_errors").Error)

	next, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.NoError(t, err)
	next.setLabels(map[string]AddressLabel{"cosmos1x": {Address: "cosmos1x", Kind: "contract"}})
	reason, err := next.historyChanged(saved, from, prior)
	require.NoError(t, err)
	require.Equal(t, "labels changed", reason)

	// Without a journal no resume is checked against the index's rewrites.
	for _, table := range []string{"report_evidence_log", "report_evidence_link", "report_evidence_state", "report_evidence_pruned"} {
		require.NoError(t, database.Exec("DROP TABLE "+table).Error)
	}
	require.Equal(t, "no change journal to check the saved history against", check())
}

// The busy cutoff counts event attribute rows naming an address on any
// chain, so an address named only by an attribute in the new days is active.
func TestFlowActiveAddressesAttributesPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres active addresses")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	connection.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	database = database.WithContext(ctx)
	for _, sql := range []string{
		"SET search_path = pg_temp",
		"CREATE TEMP TABLE chains (id bigint, chain_id text)",
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint, time_stamp timestamptz)",
		"CREATE TEMP TABLE txes (id bigint, block_id bigint)",
		"CREATE TEMP TABLE addresses (id bigint, address text)",
		"CREATE TEMP TABLE fees (id bigint, tx_id bigint, payer_address_id bigint)",
		"CREATE TEMP TABLE taxable_events (id bigint, from_addr text, to_addr text, timestamp timestamptz)",
		"CREATE TEMP TABLE messages (id bigint, tx_id bigint)",
		"CREATE TEMP TABLE message_events (id bigint, message_id bigint)",
		"CREATE TEMP TABLE message_event_attributes (message_event_id bigint, value text)",
		"CREATE TEMP TABLE block_events (id bigint, block_id bigint)",
		"CREATE TEMP TABLE block_event_attributes (block_event_id bigint, value text)",
		"INSERT INTO chains VALUES (1,'cosmoshub-4'),(2,'other-1')",
		"INSERT INTO blocks VALUES (1,1,10,'2026-11-01'),(2,1,20,'2026-12-04 06:00'),(3,2,30,'2026-12-04 07:00')",
		"INSERT INTO txes VALUES (1,1),(2,2),(3,3)",
		"INSERT INTO messages VALUES (1,1),(2,2),(3,3)",
		"INSERT INTO message_events VALUES (1,1),(2,2),(3,3)",
		"INSERT INTO message_event_attributes VALUES (1,'cosmos1oldattribute'),(2,'cosmos1newattribute'),(2,'100uatom'),(2,'transfer'),(3,'cosmos1otherchain')",
		"INSERT INTO block_events VALUES (1,1),(2,2)",
		"INSERT INTO block_event_attributes VALUES (1,'cosmos1oldblock'),(2,'cosmos1newblock'),(2,'2')",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	s := &Server{db: database, native: DefaultNativeAsset}
	got, err := s.flowActiveAddresses(apiMainnet, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"cosmos1newattribute": true, "cosmos1otherchain": true, "cosmos1newblock": true}, got)
}

// parsePgSnapshotForTest checks a snapshot reads as xmin:xmax:xip and
// returns its xmin.
func parsePgSnapshotForTest(s string) (uint64, error) {
	var xmin, xmax uint64
	var rest string
	if _, err := fmt.Sscanf(strings.Replace(s, ":", " ", 2)+" .", "%d %d %s", &xmin, &xmax, &rest); err != nil {
		return 0, err
	}
	if xmax < xmin {
		return 0, fmt.Errorf("snapshot xmax before xmin")
	}
	return xmin, nil
}
