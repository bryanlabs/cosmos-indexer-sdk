package taxapi

import (
	"context"
	"fmt"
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

// emptyFeeGrantsTable is the grant table for fixtures that read wallet fees.
const emptyFeeGrantsTable = "CREATE TEMP TABLE tax_fee_grants (tx_id bigint PRIMARY KEY, granter text)"

const (
	grantSigner   = "cosmos1grantreportsigner"
	grantGranter  = "cosmos1grantreportgranter"
	grantUnlisted = "cosmos1grantreportunlisted"
	grantMultisig = "cosmos1grantreportmultisig"
	grantBystand  = "cosmos1grantreportbystander"
)

// feeGrantReportDB holds, in a schema of its own, fees stored under the signer
// that a fee grant paid, beside ones that stay with their stored payer.
func feeGrantReportDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres report fee verification")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	connection.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	schema := fmt.Sprintf("grant_report_%d", time.Now().UnixNano())
	require.NoError(t, database.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() {
		_ = database.WithContext(context.Background()).Exec("DROP SCHEMA " + schema + " CASCADE").Error
	})
	require.NoError(t, database.Exec("SET search_path = "+schema).Error)
	require.NoError(t, dbpkg.MigrateModels(database))
	require.NoError(t, database.AutoMigrate(&tax.TaxableEvent{}, &ReportJob{}, &ReportBuild{}, &FailedTxFee{}, &FeeGrantUse{}, &FeePayerMove{}))
	at := func(id int, text string) string {
		return fmt.Sprintf("INSERT INTO blocks(id,chain_id,proposer_cons_address_id,height,time_stamp,tx_indexed) VALUES (%d,1,1,%d,'%s',true)", id, 33000000+id, text)
	}
	for _, q := range []string{
		"INSERT INTO addresses(id,address) VALUES (1,'" + grantSigner + "'),(2,'" + grantGranter + "'),(3,'" + grantMultisig + "'),(4,'" + grantBystand + "')",
		"INSERT INTO chains (id, chain_id) VALUES (1,'cosmoshub-4')",
		"INSERT INTO denoms (id, base) VALUES (1,'uatom')",
		at(1, "2026-10-25T12:00:00Z"),
		at(2, "2025-06-01T00:00:00Z"),
		"INSERT INTO txes(id,block_id,hash,code) VALUES (1,1,'GRANTEDOK',0),(2,1,'GRANTEDFAILED',11),(3,1,'OWNOK',0),(4,1,'STOREDUNDERGRANTER',0)," +
			"(5,1,'GRANTEDUNLISTED',0),(6,1,'GRANTEDANDMOVED',0),(7,1,'MOVED',0),(8,1,'BYSTANDER',0),(9,1,'GRANTEDUNCHARGED',5),(10,2,'GRANTEDEARLIER',0)",
		"INSERT INTO fees(tx_id,amount,denomination_id,payer_address_id) VALUES (1,900,1,1),(2,700,1,1),(3,100,1,1),(4,50,1,2),(5,30,1,1),(6,20,1,1),(7,10,1,1),(8,5,1,4),(9,3,1,1),(10,2,1,1)",
		"INSERT INTO tax_failed_tx_fees(tx_id,charged) VALUES (2,'700uatom'),(9,'')",
		"INSERT INTO tax_fee_grants(tx_id,granter) VALUES (1,'" + grantGranter + "'),(2,'" + grantGranter + "'),(4,'" + grantGranter + "'),(5,'" + grantUnlisted + "'),(6,'" + grantGranter + "'),(9,'" + grantGranter + "'),(10,'" + grantGranter + "')",
		"INSERT INTO tax_fee_payer_moves(tx_id,indexed_payer_id,payer_id) VALUES (6,1,3),(7,1,3)",
	} {
		require.NoError(t, database.Exec(q).Error, q)
	}
	return database
}

func grantReportFees(t *testing.T, s *Server, addrs ...string) (out [][]string) {
	t.Helper()
	in, err := s.readReportInput(apiMainnet, addrs, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), false)
	require.NoError(t, err)
	for _, w := range in.Wallets {
		hashes := []string{}
		for _, f := range w.Fees {
			hashes = append(hashes, f.Hash)
		}
		out = append(out, hashes)
	}
	return out
}

// A fee another account's fee grant paid belongs on the granter's report and
// never on the signer's, even when the index stores the signer as payer.
func TestReportChargesGrantedFeesToTheGranterPostgres(t *testing.T) {
	db := feeGrantReportDB(t)
	// The fees are the same read from the wallet and from the period.
	for _, most := range []int64{indexedFees, 1, -1} {
		t.Run(fmt.Sprint(most), func(t *testing.T) {
			was := indexedFees
			t.Cleanup(func() { indexedFees = was })
			indexedFees = most
			requireGrantedFeesAtGranter(t, NewServer(db, nil, DefaultNativeAsset))
		})
	}
}

func requireGrantedFeesAtGranter(t *testing.T, s *Server) {
	t.Helper()
	granted := []string{"GRANTEDOK", "GRANTEDFAILED", "STOREDUNDERGRANTER", "GRANTEDANDMOVED"}
	require.Equal(t, [][]string{{"OWNOK"}}, grantReportFees(t, s, grantSigner))
	require.Equal(t, [][]string{granted}, grantReportFees(t, s, grantGranter))
	require.Equal(t, [][]string{{"MOVED"}}, grantReportFees(t, s, grantMultisig), "a grant decides before a move")
	require.Equal(t, [][]string{{"BYSTANDER"}}, grantReportFees(t, s, grantBystand))
	require.Equal(t, [][]string{{"GRANTEDUNLISTED"}}, grantReportFees(t, s, grantUnlisted), "a granter needs no addresses row")
	require.ElementsMatch(t, [][]string{{"OWNOK"}, granted}, grantReportFees(t, s, grantSigner, grantGranter), "a report on both wallets counts each fee once")
}

// The report's fees and the balance ledger's are the same fees.
func TestReportGrantedFeesMatchLedgerPostgres(t *testing.T) {
	db := feeGrantReportDB(t)
	require.NoError(t, db.AutoMigrate(&TxInclusion{}, &IndexHoleClearance{}))
	s := NewServer(db, nil, DefaultNativeAsset)
	start, end := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, addr := range []string{grantSigner, grantGranter, grantUnlisted, grantMultisig, grantBystand} {
		report, err := s.walletFees(apiMainnet, addr, start, end)
		require.NoError(t, err)
		ledger, unknown, err := s.ledgerFees(apiMainnet, []int64{1}, addr, 0, 40000000, nil)
		require.NoError(t, err)
		require.Zero(t, unknown)
		_, reported := reportFeeTotal(t, report)
		_, walked := ledgerFeeTotal(t, ledger)
		require.Equal(t, walked, reported, addr)
	}
}

// Commission flows read every fee at its stored payer.
func TestCommissionInputKeepsStoredFeePayersPostgres(t *testing.T) {
	s := NewServer(feeGrantReportDB(t), nil, DefaultNativeAsset)
	for addr, want := range map[string]int{grantSigner: 6, grantGranter: 1, grantUnlisted: 0} {
		in, err := s.readCurrentChainInput(apiMainnet, []string{addr}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		require.Len(t, in.Wallets[0].Fees, want, addr)
	}
}

// A cached report is rebuilt once its wallet's granted fees read differently.
// Every other wallet, and a granter whose fees were all stored under it, keeps
// the digest it had.
func TestReviewFingerprintGrantedFeesPostgres(t *testing.T) {
	db := feeGrantReportDB(t)
	s := NewServer(db, nil, DefaultNativeAsset)
	digests := func() map[string]string {
		out := map[string]string{}
		for _, addr := range []string{grantSigner, grantGranter, grantUnlisted, grantMultisig, grantBystand} {
			digest, err := s.currentReviewFingerprint(apiMainnet, []string{addr}, time.Time{}, time.Time{})
			require.NoError(t, err)
			out[addr] = digest
		}
		return out
	}
	all := digests()
	require.NoError(t, db.Exec("DELETE FROM tax_fee_grants WHERE tx_id <> 4").Error)
	stored := digests()
	for _, addr := range []string{grantSigner, grantGranter, grantUnlisted, grantMultisig} {
		require.NotEqual(t, stored[addr], all[addr], addr)
	}
	require.Equal(t, stored[grantBystand], all[grantBystand])
	require.NoError(t, db.Exec("DELETE FROM tax_fee_grants").Error)
	require.Equal(t, stored, digests(), "a grant whose fee is stored under the granter adds nothing")
}

// What a granter's fees say changes when a failed transaction's messages are
// decoded or its place in the block is filled in, so its digest changes too.
func TestReviewFingerprintFollowsGrantedTransactionReplayPostgres(t *testing.T) {
	db := feeGrantReportDB(t)
	s := NewServer(db, nil, DefaultNativeAsset)
	digest := func(addr string) string {
		d, err := s.currentReviewFingerprint(apiMainnet, []string{addr}, time.Time{}, time.Time{})
		require.NoError(t, err)
		return d
	}
	granted := []string{"GRANTEDOK", "GRANTEDFAILED", "STOREDUNDERGRANTER", "GRANTEDANDMOVED"}
	require.Equal(t, [][]string{granted}, grantReportFees(t, s, grantGranter))
	before, bystander := digest(grantGranter), digest(grantBystand)
	require.NoError(t, db.Exec("INSERT INTO message_types(id,message_type) VALUES (1,'/cosmos.bank.v1beta1.MsgSend')").Error)
	require.NoError(t, db.Exec("INSERT INTO messages(id,tx_id,message_type_id,message_index,opaque) VALUES (1,9,1,0,false)").Error)
	require.Equal(t, [][]string{append(granted, "GRANTEDUNCHARGED")}, grantReportFees(t, s, grantGranter))
	ran := digest(grantGranter)
	require.NotEqual(t, before, ran)
	require.NoError(t, db.Exec("INSERT INTO tx_block_positions(tx_id,block_index) VALUES (1,4)").Error)
	require.NotEqual(t, ran, digest(grantGranter))
	require.Equal(t, bystander, digest(grantBystand))
}

// Readiness and the classification digest link a transaction to its signer,
// not to the granter that paid its fee: an undecoded message there is a gap in
// the signer's report and changes no figure of the granter's. An unknown fee
// outcome is a gap in the granter's, and in nobody else's.
func TestGrantedTransactionGapsStayWithWhoseReportTheyChangePostgres(t *testing.T) {
	db := feeGrantReportDB(t)
	s := NewServer(db, nil, DefaultNativeAsset)
	start, end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	digest := func(addr string) string {
		d, err := s.currentReviewFingerprint(apiMainnet, []string{addr}, time.Time{}, time.Time{})
		require.NoError(t, err)
		return d
	}
	signer, granter, before := digest(grantSigner), digest(grantGranter), grantReportFees(t, s, grantGranter)
	for _, q := range []string{
		"INSERT INTO tx_signer_addresses(tx_id,address_id) VALUES (1,1)",
		"INSERT INTO message_types(id,message_type) VALUES (1,'/unreviewed.Msg')",
		"INSERT INTO messages(id,tx_id,message_type_id,message_index,opaque) VALUES (1,1,1,0,true)",
	} {
		require.NoError(t, db.Exec(q).Error, q)
	}
	opaque := func(addr string) int64 {
		r, err := s.classificationReadiness(apiMainnet, []string{addr}, start, end)
		require.NoError(t, err)
		return r.OpaqueMessages
	}
	require.EqualValues(t, 1, opaque(grantSigner))
	require.Zero(t, opaque(grantGranter))
	require.NotEqual(t, signer, digest(grantSigner))
	require.Equal(t, granter, digest(grantGranter))
	require.Equal(t, before, grantReportFees(t, s, grantGranter))

	require.NoError(t, db.Exec("DELETE FROM tax_failed_tx_fees WHERE tx_id = 2").Error)
	unknown := func(addr string) (n int) {
		fees, err := s.walletFees(apiMainnet, addr, start, end)
		require.NoError(t, err)
		for _, f := range fees {
			if f.OutcomeUnknown {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, unknown(grantGranter))
	require.Zero(t, unknown(grantSigner))
	require.NotEqual(t, granter, digest(grantGranter))
}
