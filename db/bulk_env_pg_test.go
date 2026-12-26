package db

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A bulk Job's sessions carry report_evidence.bulk=on; others do not.
func TestReportEvidenceBulkSettingPostgres(t *testing.T) {
	if os.Getenv("COSMOS_TAX_TEST_PG_HOST") == "" {
		t.Skip("set COSMOS_TAX_TEST_PG_HOST")
	}
	show := func() string {
		db, err := PostgresDbConnect(os.Getenv("COSMOS_TAX_TEST_PG_HOST"), os.Getenv("COSMOS_TAX_TEST_PG_PORT"), "test", "test", "test", "silent")
		require.NoError(t, err)
		var v string
		require.NoError(t, db.Raw("SELECT coalesce(current_setting('report_evidence.bulk', true), '')").Row().Scan(&v))
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
		return v
	}
	t.Setenv("REPORT_EVIDENCE_BULK", "")
	require.Equal(t, "", show())
	t.Setenv("REPORT_EVIDENCE_BULK", "on")
	require.Equal(t, "on", show())
}

// A writer names each block it indexes in the evidence journal, so the
// balance top-up can find the accounts.
func TestIndexNamesBlockPostgres(t *testing.T) {
	database := publicationDatabase(t)
	named := func() (n int64) {
		require.NoError(t, database.Raw("SELECT count(*) FROM report_evidence_log").Scan(&n).Error)
		return n
	}
	name := func(block uint) error {
		return database.Transaction(func(tx *gorm.DB) error { return nameBlock(tx, block) })
	}
	t.Setenv("REPORT_EVIDENCE_BULK", "on")
	require.NoError(t, name(7), "no journal installed")
	require.NoError(t, database.Exec("CREATE TEMP TABLE report_evidence_log (xid xid8 NOT NULL, block_id bigint, logged_at timestamptz NOT NULL DEFAULT clock_timestamp())").Error)
	require.NoError(t, database.Exec("CREATE UNIQUE INDEX ON report_evidence_log (xid, block_id) NULLS NOT DISTINCT").Error)
	block, txs, conf, trackers := publicationInput("bulk-names-block", &publicationParser{})
	indexed, _, err := IndexBlockData(database, block, txs, conf, trackers)
	require.NoError(t, err)
	require.EqualValues(t, 1, named())
	var got uint
	require.NoError(t, database.Raw("SELECT block_id FROM report_evidence_log").Scan(&got).Error)
	require.Equal(t, indexed.ID, got)
	t.Setenv("REPORT_EVIDENCE_BULK", "")
	require.NoError(t, name(8))
	require.NoError(t, name(8))
	require.EqualValues(t, 3, named(), "one name for each transaction, bulk or not")

	// A role that may not write the journal still indexes.
	role := fmt.Sprintf("no_journal_%d", os.Getpid())
	require.NoError(t, database.Exec("CREATE ROLE "+role).Error)
	require.NoError(t, database.Exec("SET ROLE "+role).Error)
	err = name(9)
	require.NoError(t, database.Exec("RESET ROLE").Error)
	require.NoError(t, database.Exec("DROP ROLE "+role).Error)
	require.NoError(t, err)
	require.EqualValues(t, 3, named())
}
