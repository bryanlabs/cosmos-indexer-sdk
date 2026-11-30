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

func knownHolesDB(t *testing.T, sqls ...string) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres index hole verification")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	connection.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	database = database.WithContext(ctx)
	for _, sql := range append([]string{tempSearchPath, tempHolesKeyed, tempHoleAddrsKeyed}, sqls...) {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	return database
}

// A recheck that finds a missing pre-v7 failure whose payer the bytes do not
// name keeps the hole and marks every wallet affected, on apply as in the
// dry run.
func TestRecheckIndexHolesUnnamedPayerPostgres(t *testing.T) {
	dir := t.TempDir()
	paid := "tx-paid " + backTestSigner
	writeCached(t, dir, 300, cachedBlock, func() cachedBlockBody {
		var blk cachedBlockBody
		blk.Block.Header.Height, blk.Block.Data.Txs = "300", []string{b64(paid)}
		return blk
	}())
	writeCached(t, dir, 300, "block_results", map[string]any{pgHeightKey: "300", pgResultsKey: []pgTxResult{{Code: 5, Codespace: codespaceSDK, Log: logMsgFailed, Events: []event{}}}})
	database := knownHolesDB(t,
		tempChainsTable,
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint, tx_indexed boolean, block_events_indexed boolean)",
		tempTxesTable,
		tempMsgsTable,
		tempInclusionsTable,
		tempClearancesTable,
		tempHubChainRow,
		"INSERT INTO blocks VALUES (1,1,300,true,true)",
		"INSERT INTO tax_index_holes VALUES ('mainnet',300,1,true)",
		"INSERT INTO tax_index_hole_addresses VALUES ('mainnet',300,'"+backTestSigner+"')",
	)
	s := &Server{db: database, native: DefaultNativeAsset}
	node := &ledgerNode{cache: dir}

	dropped, left, err := s.RecheckIndexHoles(apiMainnet, node, RecheckIndexHolesOptions{}, t.Logf)
	require.NoError(t, err)
	require.Zero(t, dropped)
	require.Equal(t, 1, left)
	var holes []IndexHole
	require.NoError(t, database.Find(&holes).Error)
	require.Equal(t, []IndexHole{{Chain: apiMainnet, Height: 300, ChainTxs: 1, AddressesKnown: true}}, holes, "a dry run writes nothing")

	dropped, left, err = s.RecheckIndexHoles(apiMainnet, node, RecheckIndexHolesOptions{Apply: true, BackupPath: filepath.Join(t.TempDir(), "apply.jsonl")}, t.Logf)
	require.NoError(t, err)
	require.Zero(t, dropped)
	require.Equal(t, 1, left)
	require.NoError(t, database.Find(&holes).Error)
	require.Equal(t, []IndexHole{{Chain: apiMainnet, Height: 300, ChainTxs: 1}}, holes, "the payer is unnamed, so every wallet is affected")
	var addrs []string
	require.NoError(t, database.Model(&IndexHoleAddress{}).Order("address").Pluck("address", &addrs).Error)
	require.Equal(t, addAccounts(nil, backTestSigner, feeCollectorAddress()), addrs)
	n, _, err := s.indexHoles(apiMainnet, backTestGranter, 0, 400)
	require.NoError(t, err)
	require.Equal(t, int64(1), n, "a wallet the hole does not name is still affected")
	// A cleared hole whose recheck would name more refuses and stays as it is.
	require.NoError(t, database.Exec("UPDATE tax_index_holes SET addresses_known = true").Error)
	require.NoError(t, database.Exec("DELETE FROM tax_index_hole_addresses WHERE address <> ?", backTestSigner).Error)
	require.NoError(t, database.Exec("INSERT INTO tax_index_hole_clearances VALUES ('mainnet',300,1,1,1,now())").Error)
	_, _, err = s.RecheckIndexHoles(apiMainnet, node, RecheckIndexHolesOptions{Apply: true, BackupPath: filepath.Join(t.TempDir(), "cleared.jsonl")}, t.Logf)
	require.ErrorContains(t, err, "clearance did not check")
	require.NoError(t, database.Find(&holes).Error)
	require.Equal(t, []IndexHole{{Chain: apiMainnet, Height: 300, ChainTxs: 1, AddressesKnown: true}}, holes)
	require.NoError(t, database.Model(&IndexHoleAddress{}).Order("address").Pluck("address", &addrs).Error)
	require.Equal(t, []string{backTestSigner}, addrs)
}

// A sweep that records a hole again may lower its certainty, never raise it.
func TestRecordIndexHoleOnlyLowersCertaintyPostgres(t *testing.T) {
	database := knownHolesDB(t, tempClearancesTable)
	s := &Server{db: database, native: DefaultNativeAsset}
	for _, step := range []struct{ known, want bool }{{true, true}, {false, false}, {true, false}} {
		require.NoError(t, s.recordIndexHole(apiMainnet, 300, 1, []string{backTestSigner}, step.known))
		var holes []IndexHole
		require.NoError(t, database.Find(&holes).Error)
		require.Equal(t, []IndexHole{{Chain: apiMainnet, Height: 300, ChainTxs: 1, AddressesKnown: step.want}}, holes)
	}
	// Once cleared, a retry that would widen the hole is refused.
	require.NoError(t, database.Exec("UPDATE tax_index_holes SET addresses_known = true").Error)
	require.NoError(t, database.Exec("INSERT INTO tax_index_hole_clearances VALUES ('mainnet',300,1,1,1,now())").Error)
	require.NoError(t, s.recordIndexHole(apiMainnet, 300, 1, []string{backTestSigner, feeCollectorAddress()}, true), "naming the fee collector widens nothing")
	require.ErrorContains(t, s.recordIndexHole(apiMainnet, 300, 1, []string{backTestSigner}, false), "clearance did not check")
	require.ErrorContains(t, s.recordIndexHole(apiMainnet, 300, 1, []string{backTestSigner, backTestGranter}, true), "clearance did not check")
	var holes []IndexHole
	require.NoError(t, database.Find(&holes).Error)
	require.Equal(t, []IndexHole{{Chain: apiMainnet, Height: 300, ChainTxs: 1, AddressesKnown: true}}, holes)
}

// A resumed back scan refuses a recorded hole whose address flag differs from
// its plan, even when the transaction counts agree.
func TestExistingBackRowsComparesAddressesKnownPostgres(t *testing.T) {
	database := knownHolesDB(t, "INSERT INTO tax_index_holes VALUES ('mainnet',9000000,2,true)")
	s := &Server{db: database, native: DefaultNativeAsset}
	for _, unknown := range []bool{false, true} {
		plan := ledgerBackChunk{Holes: []ledgerBackHole{{Height: 9000000, ChainTxs: 2, UnknownAddresses: unknown}}}
		same, differ, err := s.existingBackRows(apiMainnet, plan, 9000000, 9000000)
		require.NoError(t, err)
		if unknown {
			require.Zero(t, same)
			require.Equal(t, []string{"index hole at 9000000"}, differ)
			continue
		}
		require.Equal(t, 1, same)
		require.Empty(t, differ)
	}
}
