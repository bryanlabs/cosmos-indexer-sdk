package main

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// A granted fee is its granter's, whichever account the index stored, and a
// failed transaction the chain charged nothing for has no fee at all.
func TestFeesFollowTheGranterPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	for _, q := range []string{
		"CREATE TEMP TABLE addresses (id bigint, address text)",
		"CREATE TEMP TABLE denoms (id bigint, base text)",
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint)",
		"CREATE TEMP TABLE txes (id bigint, block_id bigint, code bigint)",
		"CREATE TEMP TABLE fees (tx_id bigint, amount numeric, denomination_id bigint, payer_address_id bigint)",
		"CREATE TEMP TABLE tax_fee_grants (tx_id bigint, granter text)",
		"CREATE TEMP TABLE tax_failed_tx_fees (tx_id bigint, charged text)",
		"CREATE TEMP TABLE messages (tx_id bigint, opaque boolean)",
		"INSERT INTO addresses VALUES (1,'signer'),(2,'granter')",
		"INSERT INTO denoms VALUES (1,'uatom')",
		"INSERT INTO blocks VALUES (1,1,10),(2,1,20)",
		"INSERT INTO txes VALUES (1,1,0),(2,1,0),(3,1,0),(4,2,0),(5,1,5),(6,1,5),(7,1,5),(8,1,5),(9,1,5)",
		"INSERT INTO fees VALUES (1,900,1,1),(2,100,1,1),(3,50,1,2),(4,7,1,1),(5,11,1,1),(6,12,1,1),(7,13,1,1),(8,14,1,1),(9,15,1,1)",
		"INSERT INTO tax_fee_grants VALUES (1,'granter'),(3,'granter'),(4,'granter'),(9,'granter')",
		// 5 and 9 were charged nothing, 6 was charged, 7 has no recorded
		// outcome, and 8 is the rejected copy of a transaction that ran.
		"INSERT INTO tax_failed_tx_fees VALUES (5,''),(6,'12uatom'),(8,''),(9,'')",
		"INSERT INTO messages VALUES (5,true),(8,false)",
	} {
		_, err := conn.Exec(ctx, q)
		require.NoError(t, err, q)
	}
	for addr, want := range map[string][]string{"signer": {"100", "12", "13", "14"}, "granter": {"900", "50"}, "absent": nil} {
		rows, err := conn.Query(ctx, feesSQL, addr, int64(1), int64(5), int64(15))
		require.NoError(t, err)
		got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
			var amount, denom string
			err := r.Scan(&amount, &denom)
			return amount, err
		})
		require.NoError(t, err)
		require.ElementsMatch(t, want, got, addr)
	}
}
