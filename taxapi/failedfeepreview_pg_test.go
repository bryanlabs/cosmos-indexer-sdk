package taxapi

import (
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	dbpkg "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A planned correction of a failed transaction another account's fee grant
// paid for charges the granter and never the signer, and stands in for the
// recorded outcome only in the reader that was given it.
func TestFailedFeePreviewChargesTheGranterPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres fee preview verification")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	connection.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	database = database.WithContext(ctx)
	schema := fmt.Sprintf("failed_fee_preview_%d", time.Now().UnixNano())
	require.NoError(t, database.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() {
		_ = database.WithContext(context.Background()).Exec("DROP SCHEMA " + schema + " CASCADE").Error
	})
	require.NoError(t, database.Exec("SET search_path = "+schema).Error)
	require.NoError(t, dbpkg.MigrateModels(database))
	require.NoError(t, database.AutoMigrate(&tax.TaxableEvent{}, &ReportJob{}, &FailedTxFee{}, &FeeGrantUse{}, &TxInclusion{}))

	signer, granter := "cosmos1previewsignerwallet", "cosmos1previewgranterwallet"
	for _, q := range []string{
		"INSERT INTO addresses(id,address) VALUES (1,'" + signer + "'),(2,'" + granter + "')",
		"INSERT INTO chains(id,chain_id) VALUES (1,'cosmoshub-4')",
		"INSERT INTO denoms(id,base) VALUES (1,'uatom')",
		"INSERT INTO blocks(id,chain_id,proposer_cons_address_id,height,time_stamp,tx_indexed) VALUES (1,1,1,33000000,'2026-10-25T12:00:00Z',true)",
		"INSERT INTO txes(id,block_id,hash,code) VALUES (1,1,'GRANTED',11),(2,1,'OWN',11)",
		"INSERT INTO fees(tx_id,amount,denomination_id,payer_address_id) VALUES (1,900,1,1),(2,300,1,1)",
		"INSERT INTO tax_failed_tx_fees(tx_id,charged) VALUES (1,''),(2,'')",
		"INSERT INTO tax_fee_grants(tx_id,granter) VALUES (1,'" + granter + "')",
	} {
		require.NoError(t, database.Exec(q).Error, q)
	}
	paid := func(s *Server, addr string) (total int64) {
		fees, unknown, err := s.ledgerFees(apiMainnet, []int64{1}, addr, 0, 40000000, nil)
		require.NoError(t, err)
		require.Zero(t, unknown)
		for _, f := range fees {
			total += f.Coins.AmountOf("uatom").Int64()
		}
		return total
	}
	recorded, planned := NewServer(database, nil, DefaultNativeAsset), NewServer(database, nil, DefaultNativeAsset)
	n, err := planned.UseFailedFeePreview([]byte(`{"tx_id":1,"charged":"900uatom"}` + "\n" + `{"tx_id":2,"charged":"300uatom"}` + "\n"))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Zero(t, paid(recorded, signer))
	require.Zero(t, paid(recorded, granter))
	for _, s := range []*Server{planned, planned.walletReader(database), planned.balanceReader(), planned.balanceReader().walletReader(database)} {
		require.Equal(t, int64(300), paid(s, signer))
		require.Equal(t, int64(900), paid(s, granter))
	}
	require.Equal(t, 2, planned.FailedFeePreviewUsed())
	require.Zero(t, recorded.FailedFeePreviewUsed())
	var stored int64
	require.NoError(t, database.Raw("SELECT count(*) FROM tax_failed_tx_fees WHERE charged <> ''").Scan(&stored).Error)
	require.Zero(t, stored)

	_, err = planned.rebuildBalanceDays(apiMainnet, "cosmos", nil, []string{signer}, time.Time{}, 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.ErrorContains(t, err, "planned failed-fee outcomes")
	for _, bad := range []string{``, `{"tx_id":1,"charged":""}`, `{"tx_id":0,"charged":"1uatom"}`, `{"tx_id":1,"charged":"x"}`, "{\"tx_id\":1,\"charged\":\"1uatom\"}\n{\"tx_id\":1,\"charged\":\"1uatom\"}"} {
		_, err := NewServer(database, nil, DefaultNativeAsset).UseFailedFeePreview([]byte(bad))
		require.Error(t, err, bad)
	}
}
