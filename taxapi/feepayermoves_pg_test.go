package taxapi

import (
	"context"
	"math/big"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// feePayerMovesDB holds, in connection-local temporary tables, four fees:
// tx 1 the member key's own; tx 2 a multisig transaction indexed against
// its first member key, with a move to the multisig; tx 3 the same kind of
// transaction whose stored payer was already corrected, with its move still
// listed; tx 4 the member key's, with a move whose indexed payer is not the
// stored one.
func feePayerMovesDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres ledger verification")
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
	for _, sql := range []string{
		"SET search_path = pg_temp",
		"CREATE TEMP TABLE chains (id bigint, chain_id text)",
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint, time_stamp timestamptz)",
		"CREATE TEMP TABLE txes (id bigint, block_id bigint, hash text, code bigint)",
		"CREATE TEMP TABLE messages (id bigint, tx_id bigint, opaque boolean NOT NULL DEFAULT false)",
		tempAddressesTable,
		tempDenomsTable,
		"CREATE TEMP TABLE fees (id bigint, tx_id bigint, denomination_id bigint, amount numeric, payer_address_id bigint)",
		"CREATE TEMP TABLE tax_fee_grants (tx_id bigint, granter text)",
		"CREATE TEMP TABLE tax_failed_tx_fees (tx_id bigint, charged text)",
		"CREATE TEMP TABLE tax_fee_payer_moves (tx_id bigint PRIMARY KEY, indexed_payer_id bigint NOT NULL, payer_id bigint NOT NULL)",
		tempInclusionsTable,
		tempClearancesTable,
		"INSERT INTO chains VALUES (1,'cosmoshub-4')",
		"INSERT INTO blocks VALUES (1,1,10,'2026-01-01T02:10:00Z'),(2,1,20,'2026-01-01T02:20:00Z'),(3,1,30,'2026-01-01T02:30:00Z'),(4,1,40,'2026-01-01T02:40:00Z')",
		"INSERT INTO addresses VALUES (1,'cosmos1member'),(2,'cosmos1multisig'),(3,'cosmos1other')",
		"INSERT INTO denoms VALUES (1,'uatom')",
		"INSERT INTO txes VALUES (1,1,'A',0),(2,2,'B',0),(3,3,'C',0),(4,4,'D',0)",
		"INSERT INTO messages VALUES (1,1),(2,2),(3,3),(4,4)",
		"INSERT INTO fees VALUES (1,1,1,5,1),(2,2,1,7,1),(3,3,1,9,2),(4,4,1,11,1)",
		"INSERT INTO tax_fee_payer_moves VALUES (2,1,2),(3,1,2),(4,3,2)",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	return database
}

func ledgerFeeTotal(t *testing.T, fees []ledgerFee) (int, int64) {
	t.Helper()
	var sum int64
	for _, f := range fees {
		sum += f.Coins.AmountOf("uatom").Int64()
	}
	return len(fees), sum
}

func reportFeeTotal(t *testing.T, fees []feeRec) (int, int64) {
	t.Helper()
	var sum int64
	for _, f := range fees {
		v, ok := new(big.Int).SetString(f.Amount, 10)
		require.True(t, ok)
		sum += v.Int64()
	}
	return len(fees), sum
}

// OPS-810 defect 5 part B: the chain charged a multisig transaction's fee to
// the multisig account, not to the member key the index stored.
func TestFeePayerMovesLedgerPostgres(t *testing.T) {
	s := &Server{db: feePayerMovesDB(t), native: DefaultNativeAsset}
	ids := []int64{1}

	member, unknown, err := s.ledgerFees(apiMainnet, ids, "cosmos1member", 0, 100, nil)
	require.NoError(t, err)
	require.Zero(t, unknown)
	n, sum := ledgerFeeTotal(t, member)
	require.Equal(t, 2, n, "the member key keeps its own fee and the fee whose move names another indexed payer")
	require.Equal(t, int64(16), sum)

	multisig, _, err := s.ledgerFees(apiMainnet, ids, "cosmos1multisig", 0, 100, nil)
	require.NoError(t, err)
	n, sum = ledgerFeeTotal(t, multisig)
	require.Equal(t, 2, n, "the multisig pays its moved fee and its corrected one, once each")
	require.Equal(t, int64(16), sum)

	other, _, err := s.ledgerFees(apiMainnet, ids, "cosmos1other", 0, 100, nil)
	require.NoError(t, err)
	require.Empty(t, other)
}

func TestFeePayerMovesReportFeesPostgres(t *testing.T) {
	db := feePayerMovesDB(t)
	start, end := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)
	for _, readOnly := range []bool{false, true} {
		s := &Server{db: db, native: DefaultNativeAsset, readOnlyLedger: readOnly}
		member, err := s.walletFees(apiMainnet, "cosmos1member", start, end)
		require.NoError(t, err)
		n, sum := reportFeeTotal(t, member)
		require.Equal(t, 2, n, "read only %v", readOnly)
		require.Equal(t, int64(16), sum, "read only %v", readOnly)
		require.Equal(t, "A", member[0].Hash)
		require.Equal(t, "D", member[1].Hash)

		multisig, err := s.walletFees(apiMainnet, "cosmos1multisig", start, end)
		require.NoError(t, err)
		n, sum = reportFeeTotal(t, multisig)
		require.Equal(t, 2, n, "read only %v", readOnly)
		require.Equal(t, int64(16), sum, "read only %v", readOnly)
		require.Equal(t, "B", multisig[0].Hash, "fees stay in time order across the stored and moved branches")
		require.Equal(t, "C", multisig[1].Hash)
	}
}

// Commission flows read every fee at its stored payer, and a read-only check
// can stand a file of moves in for the table.
func TestFeePayerMovesOffAndPreviewPostgres(t *testing.T) {
	db := feePayerMovesDB(t)
	ids := []int64{1}
	start, end := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)

	off := &Server{db: db, native: DefaultNativeAsset, feeMovesOff: true}
	member, _, err := off.ledgerFees(apiMainnet, ids, "cosmos1member", 0, 100, nil)
	require.NoError(t, err)
	n, sum := ledgerFeeTotal(t, member)
	require.Equal(t, 3, n)
	require.Equal(t, int64(23), sum)
	for _, readOnly := range []bool{false, true} {
		off.readOnlyLedger = readOnly
		multisig, err := off.walletFees(apiMainnet, "cosmos1multisig", start, end)
		require.NoError(t, err)
		n, sum = reportFeeTotal(t, multisig)
		require.Equal(t, 1, n, "read only %v", readOnly)
		require.Equal(t, int64(9), sum, "read only %v", readOnly)
	}

	// The preview replaces the table, here emptied.
	require.NoError(t, db.Exec("DELETE FROM tax_fee_payer_moves").Error)
	preview := &Server{db: db, native: DefaultNativeAsset}
	preview.UseFeePayerMovePreview([]FeePayerMove{{TxID: 2, IndexedPayerID: 1, PayerID: 2}, {TxID: 3, IndexedPayerID: 1, PayerID: 2}, {TxID: 4, IndexedPayerID: 3, PayerID: 2}})
	multisig, _, err := preview.ledgerFees(apiMainnet, ids, "cosmos1multisig", 0, 100, nil)
	require.NoError(t, err)
	n, sum = ledgerFeeTotal(t, multisig)
	require.Equal(t, 2, n)
	require.Equal(t, int64(16), sum)
	for _, readOnly := range []bool{false, true} {
		preview.readOnlyLedger = readOnly
		fees, err := preview.walletFees(apiMainnet, "cosmos1member", start, end)
		require.NoError(t, err)
		n, sum = reportFeeTotal(t, fees)
		require.Equal(t, 2, n, "read only %v", readOnly)
		require.Equal(t, int64(16), sum, "read only %v", readOnly)
	}
	wallets, err := preview.failedFeeWallets([]uint{2}, false)
	require.NoError(t, err)
	require.Equal(t, []string{"cosmos1member", "cosmos1multisig"}, wallets, "a fee outcome recorded later marks both payers' reports stale")

	// An empty preview reads no moves, even with rows in the table.
	require.NoError(t, db.Exec("INSERT INTO tax_fee_payer_moves VALUES (2,1,2)").Error)
	preview.UseFeePayerMovePreview(nil)
	preview.readOnlyLedger = false
	member, _, err = preview.ledgerFees(apiMainnet, ids, "cosmos1member", 0, 100, nil)
	require.NoError(t, err)
	n, _ = ledgerFeeTotal(t, member)
	require.Equal(t, 3, n)
}

// A database this release has not migrated yet, and a fixture without the
// table, read every fee at its stored payer; the moves apply once the table
// exists, without a restart.
func TestFeePayerMovesMissingTablePostgres(t *testing.T) {
	db := feePayerMovesDB(t)
	ids := []int64{1}
	start, end := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)
	require.NoError(t, db.Exec("DROP TABLE tax_fee_payer_moves").Error)
	s := NewServer(db, nil, DefaultNativeAsset)
	member, _, err := s.ledgerFees(apiMainnet, ids, "cosmos1member", 0, 100, nil)
	require.NoError(t, err)
	n, sum := ledgerFeeTotal(t, member)
	require.Equal(t, 3, n)
	require.Equal(t, int64(23), sum)
	for _, readOnly := range []bool{false, true} {
		s.readOnlyLedger = readOnly
		multisig, err := s.walletFees(apiMainnet, "cosmos1multisig", start, end)
		require.NoError(t, err)
		n, sum = reportFeeTotal(t, multisig)
		require.Equal(t, 1, n, "read only %v", readOnly)
		require.Equal(t, int64(9), sum, "read only %v", readOnly)
	}
	require.False(t, s.feeMovesSeen.Load())

	require.NoError(t, db.Exec("CREATE TEMP TABLE tax_fee_payer_moves (tx_id bigint PRIMARY KEY, indexed_payer_id bigint NOT NULL, payer_id bigint NOT NULL)").Error)
	require.NoError(t, db.Exec("INSERT INTO tax_fee_payer_moves VALUES (2,1,2),(3,1,2),(4,3,2)").Error)
	s.readOnlyLedger = false
	member, _, err = s.ledgerFees(apiMainnet, ids, "cosmos1member", 0, 100, nil)
	require.NoError(t, err)
	n, sum = ledgerFeeTotal(t, member)
	require.Equal(t, 2, n)
	require.Equal(t, int64(16), sum)
	require.True(t, s.feeMovesSeen.Load())
}

// Readers made from a commission trace keep reading stored payers, so the
// commission results do not change; every derived reader keeps the preview
// and the table check.
func TestFeePayerMoveSettingsReachDerivedReaders(t *testing.T) {
	preview := []FeePayerMove{{TxID: 2, IndexedPayerID: 1, PayerID: 2}}
	s := &Server{feeMovesOff: true, feeMovePreview: preview, feeMovesSeen: new(atomic.Bool)}
	for name, r := range map[string]*Server{"prefetch": s.prefetchReader(), "shared": s.sharedReader(), "backward": s.walletReader(nil)} {
		require.True(t, r.feeMovesOff, name)
		require.Equal(t, preview, r.feeMovePreview, name)
		require.Same(t, s.feeMovesSeen, r.feeMovesSeen, name)
	}
}

func TestReadFeePayerMoves(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := dir + "/moves.tsv"
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}
	moves, err := ReadFeePayerMoves(write("# tx indexed payer\n2\t1\t2\n\n3 1 2\n"))
	require.NoError(t, err)
	require.Equal(t, []FeePayerMove{{TxID: 2, IndexedPayerID: 1, PayerID: 2}, {TxID: 3, IndexedPayerID: 1, PayerID: 2}}, moves)
	for _, bad := range []string{"2\t1\n", "2\t1\t1\n", "2\t1\t2\n2\t3\t4\n", "0\t1\t2\n", "x\t1\t2\n"} {
		_, err := ReadFeePayerMoves(write(bad))
		require.Error(t, err, bad)
	}
}
