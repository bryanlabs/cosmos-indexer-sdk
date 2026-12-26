package taxapi

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The correction changes only stored "charged nothing" outcomes that the
// block the row is dated at shows were charged, pins what it stores to the
// checked dry run, marks the payers', granters' and signers' ready reports
// stale, and its rollback script puts the rows back.
func TestCorrectFailedTxFeesPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres fee correction verification")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	connection.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	database = database.WithContext(ctx)

	const height = 20000000
	dir := t.TempDir()
	feeOnly := protoTx(t, "fee-only", "2500uatom", "")
	stale := protoTx(t, "stale", "900uatom", backTestGranter)
	rejected := protoTx(t, "rejected", "40uatom", "")
	storedCharged := protoTx(t, "stored", "7uatom", "")
	undeducted := protoTx(t, "undeducted", "30uatom", "")
	sig := []event{{Type: "tx", Attributes: []attr{{"acc_seq", backTestSigner + "/1"}}}}
	raw := [][]byte{feeOnly, stale, rejected, storedCharged, undeducted}
	txs := make([]string, len(raw))
	for i, x := range raw {
		txs[i] = b64(string(x))
	}
	writeCached(t, dir, height, "block", map[string]any{
		"block": map[string]any{"header": map[string]any{"height": "20000000"}, "data": map[string]any{"txs": txs}},
	})
	writeCached(t, dir, height, "block_results", map[string]any{
		"height":             "20000000",
		"begin_block_events": []event{{Type: "coin_received", Attributes: []attr{{"receiver", backTestGranter}, {"amount", "1uatom"}}}},
		"txs_results": []pgTxResult{
			{Code: 11, Events: append([]event{{Type: "tx", Attributes: []attr{{b64("fee"), b64("2500uatom")}}}}, sig...)},
			{Code: 11, Events: append(sig, event{Type: "coin_spent", Attributes: []attr{{"spender", backTestGranter}, {"amount", "900uatom"}}})},
			{Code: 11},
			{Code: 11, Events: append(sig, event{Type: "coin_spent", Attributes: []attr{{"spender", backTestSigner}, {"amount", "9uatom"}}})},
			{Code: 11, Events: sig},
		},
	})
	for _, sql := range []string{
		tempSearchPath,
		tempChainsTable,
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint)",
		tempTxesTable,
		"CREATE TEMP TABLE tax_failed_tx_fees (tx_id bigint PRIMARY KEY, charged text)",
		"CREATE TEMP TABLE tax_fee_grants (tx_id bigint PRIMARY KEY, granter text)",
		"CREATE TEMP TABLE addresses (id bigint, address text)",
		"CREATE TEMP TABLE fees (tx_id bigint, payer_address_id bigint)",
		"CREATE TEMP TABLE tx_signer_addresses (tx_id bigint, address_id bigint)",
		"CREATE TEMP TABLE report_jobs (key text, addresses text, status text, computed_through timestamptz)",
		"CREATE TEMP TABLE report_evidence_log (xid xid8 NOT NULL, block_id bigint, UNIQUE NULLS NOT DISTINCT (xid, block_id))",
		"CREATE TEMP TABLE report_evidence_link (xid xid8 NOT NULL, address text, UNIQUE NULLS NOT DISTINCT (address, xid))",
		tempHubChainRow,
		"INSERT INTO blocks VALUES (1,1,20000000)",
		"INSERT INTO txes VALUES (1,1,'" + txHash(string(feeOnly)) + "',11),(2,1,'" + txHash(string(stale)) + "',11),(3,1,'" + txHash(string(rejected)) + "',11)," +
			"(4,1,'" + txHash(string(storedCharged)) + "',11),(5,1,'" + txHash(string(undeducted)) + "',11)",
		"INSERT INTO tax_failed_tx_fees VALUES (1,''),(2,''),(3,''),(4,'7uatom'),(5,'')",
		"INSERT INTO tax_fee_grants VALUES (2,'" + backTestGranter + "')",
		"INSERT INTO addresses VALUES (1,'payer-a'),(2,'payer-b'),(3,'signer-a'),(4,'payer-c')",
		"INSERT INTO fees VALUES (1,1),(2,2),(3,4)",
		"INSERT INTO tx_signer_addresses VALUES (1,3),(3,4)",
		"INSERT INTO report_jobs VALUES ('signer','other,signer-a','ready','2026-01-01'),('granter','" + backTestGranter + "','ready','2026-01-01'),('rejected','payer-c','ready','2026-01-01')",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	s := &Server{db: database, native: DefaultNativeAsset}
	node := &ledgerNode{cache: dir}
	stored := func() string {
		var rows []string
		require.NoError(t, database.Raw("SELECT tx_id || '=' || charged FROM tax_failed_tx_fees ORDER BY tx_id").Scan(&rows).Error)
		return strings.Join(rows, " ")
	}
	const original = "1= 2= 3= 4=7uatom 5="
	run := func(write bool, expect RebuildExpect) (FailedFeeCorrection, string, error) {
		var before, after, rollback bytes.Buffer
		r, err := s.CorrectFailedTxFees("mainnet", node, []uint{1, 2, 3, 4, 5, 2}, write, &before, &after, &rollback, expect, t.Logf)
		return r, rollback.String(), err
	}

	var differ bytes.Buffer
	audit, err := s.AuditFailedTxFees("mainnet", node, height-10, height+10, 5, 2, &differ, t.Logf)
	require.NoError(t, err)
	require.Equal(t, FailedFeeAudit{Rows: 5, Same: 2, Missed: 2, Other: 1, Blocks: 1, MissedPayers: 2, ByCode: map[int64]int{11: 2}}, audit)
	require.Contains(t, differ.String(), `{"kind":"missed","tx_id":2,"height":20000000,"code":11,"payer_id":2,"stored":"","chain":"900uatom"}`)
	require.Equal(t, 3, strings.Count(differ.String(), "\n"))
	audit, err = s.AuditFailedTxFees("mainnet", &ledgerNode{cache: t.TempDir()}, height, height+1, 5, 2, io.Discard, t.Logf)
	require.NoError(t, err)
	require.Equal(t, 5, audit.NotCachedRows)
	require.Equal(t, original, stored())

	dry, _, err := run(false, RebuildExpect{})
	require.NoError(t, err)
	require.Equal(t, []string{backTestGranter, "payer-a", "payer-b"}, dry.Walk)
	require.Equal(t, FailedFeeCorrection{Listed: 5, Unchanged: 2, Corrected: 2, Refused: 1, Wallets: 3, Reported: 4, Walk: dry.Walk, BeforeSHA: dry.BeforeSHA, AfterSHA: dry.AfterSHA}, dry)
	require.Equal(t, original, stored())

	_, _, err = run(true, RebuildExpect{Before: dry.BeforeSHA, After: strings.Repeat("0", 64)})
	require.ErrorContains(t, err, "differ from the pinned ones")
	require.Equal(t, original, stored())

	// A row no longer the failed inclusion that was read stops the write.
	failedFeeBeforeWrite = func(tx *gorm.DB) {
		require.NoError(t, tx.Exec("UPDATE txes SET hash = 'MOVED' WHERE id = 1").Error)
	}
	_, _, err = run(true, RebuildExpect{Before: dry.BeforeSHA, After: dry.AfterSHA})
	failedFeeBeforeWrite = nil
	require.ErrorContains(t, err, "no longer the failed inclusion")
	require.Equal(t, original, stored())

	done, rollback, err := run(true, RebuildExpect{Before: dry.BeforeSHA, After: dry.AfterSHA})
	require.NoError(t, err)
	require.True(t, done.Written)
	require.Equal(t, int64(2), done.StaleMarked)
	require.Equal(t, "1=2500uatom 2=900uatom 3= 4=7uatom 5=", stored())
	var fresh []string
	require.NoError(t, database.Raw("SELECT key FROM report_jobs WHERE computed_through > '1970-01-01' ORDER BY key").Scan(&fresh).Error)
	require.Equal(t, []string{"rejected"}, fresh)
	journaled := func() string {
		var blocks, links []string
		require.NoError(t, database.Raw("SELECT DISTINCT coalesce(block_id::text, 'all') FROM report_evidence_log ORDER BY 1").Scan(&blocks).Error)
		require.NoError(t, database.Raw("SELECT DISTINCT address FROM report_evidence_link ORDER BY 1").Scan(&links).Error)
		return strings.Join(blocks, ",") + " / " + strings.Join(links, ",")
	}
	require.Equal(t, "1 / "+strings.Join([]string{backTestGranter, "payer-a", "payer-b", "signer-a"}, ","), journaled())

	again, _, err := run(true, RebuildExpect{Before: dry.BeforeSHA, After: dry.AfterSHA})
	require.ErrorContains(t, err, "differ from the pinned ones")
	require.Equal(t, 0, again.Corrected)

	require.NoError(t, database.Exec("UPDATE report_jobs SET computed_through = '2026-02-01'").Error)
	var logged int
	require.NoError(t, database.Raw("SELECT count(DISTINCT xid) FROM report_evidence_log").Scan(&logged).Error)
	require.NoError(t, database.Exec(rollback).Error)
	require.Equal(t, original, stored())
	require.NoError(t, database.Raw("SELECT key FROM report_jobs WHERE computed_through > '1970-01-01' ORDER BY key").Scan(&fresh).Error)
	require.Equal(t, []string{"rejected"}, fresh, "the rollback marks the same reports stale")
	var after int
	require.NoError(t, database.Raw("SELECT count(DISTINCT xid) FROM report_evidence_log").Scan(&after).Error)
	require.Equal(t, logged+1, after, "the rollback is journaled")

	_, _, err = func() (FailedFeeCorrection, string, error) {
		var b bytes.Buffer
		r, err := s.CorrectFailedTxFees("mainnet", node, []uint{1, 99}, false, &b, &b, &b, RebuildExpect{}, t.Logf)
		return r, "", err
	}()
	require.ErrorContains(t, err, "2 listed transactions, 1 are failed")
}
