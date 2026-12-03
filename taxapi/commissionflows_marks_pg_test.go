package taxapi

import (
	"context"
	"os"
	"path/filepath"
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
		"INSERT INTO blocks VALUES (1,1,10,'2026-11-01'),(2,1,20,'2026-12-02'),(3,2,30,'2026-11-01')",
		"INSERT INTO txes VALUES (1,1),(2,2),(3,3)",
		"INSERT INTO fees VALUES (1,1)",
		"INSERT INTO taxable_events VALUES (1,'2026-11-01')",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	s := &Server{db: database, native: DefaultNativeAsset}
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	st, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil)
	require.NoError(t, err)
	require.Equal(t, flowHistoryMarks{TaxableID: 1, FeeID: 1}, st.marks)
	st.setLabels(map[string]AddressLabel{"cosmos1x": {Address: "cosmos1x", Kind: "exchange"}})
	saved := st.marks
	from, prior := time.Date(2024, 3, 21, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	check := func() string {
		next, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil)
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

	next, err := newFlowStateStore(s, apiMainnet, dir, "sha256:b", "rules", nil)
	require.NoError(t, err)
	next.setLabels(map[string]AddressLabel{"cosmos1x": {Address: "cosmos1x", Kind: "contract"}})
	reason, err := next.historyChanged(saved, from, prior)
	require.NoError(t, err)
	require.Equal(t, "labels changed", reason)
}
