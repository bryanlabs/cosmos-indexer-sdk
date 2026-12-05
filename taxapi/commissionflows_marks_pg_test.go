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

	check := func() string {
		next, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
		require.NoError(t, err)
		next.setLabels(map[string]AddressLabel{"cosmos1x": {Address: "cosmos1x", Kind: "exchange"}})
		reason, err := next.historyChanged(saved, from, prior)
		require.NoError(t, err)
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

	require.NoError(t, database.Exec("INSERT INTO message_parser_errors VALUES (1)").Error)
	require.Equal(t, "the index recorded a new parser error", check())
	require.NoError(t, database.Exec("DELETE FROM message_parser_errors").Error)

	next, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.NoError(t, err)
	next.setLabels(map[string]AddressLabel{"cosmos1x": {Address: "cosmos1x", Kind: "contract"}})
	reason, err := next.historyChanged(saved, from, prior)
	require.NoError(t, err)
	require.Equal(t, "labels changed", reason)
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
