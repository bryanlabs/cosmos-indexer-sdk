package taxapi

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// plainLedgerMessages is ledgerQueries' message event read with both
// branches as single joins and the create_validator match read from the
// operator; the live read must return exactly its rows.
func plainLedgerMessages(rel string) string {
	return `SELECT * FROM (` + datedBranches(`
SELECT me.id AS event_id, me.message_id, b.height, b.time_stamp, 1 AS phase, t.type, k.key, a.value, a.index AS attr_index
FROM message_events me
JOIN message_event_types t ON t.id = me.message_event_type_id
JOIN messages m ON m.id = me.message_id
JOIN txes x ON x.id = m.tx_id
{{BLOCK}}
JOIN message_event_attributes a ON a.message_event_id = me.id
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id
WHERE {{HIT}} AND (t.type IN @types OR t.type = 'create_validator')
AND b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi {{OWN}}`, rel, plainLedgerHit, plainLedgerHit) + `) u
ORDER BY height, event_id, attr_index`
}

const plainLedgerHit = `(EXISTS (SELECT 1 FROM message_event_attributes a0 WHERE a0.message_event_id = me.id AND a0.value = @addr)
  OR (t.type = 'create_validator' AND EXISTS (SELECT 1 FROM message_event_attributes a1 WHERE a1.message_event_id = me.id AND a1.value = @op)))`

// Transactions at their own block, moved by an effective inclusion to
// another block, and left alone by a non-effective one, each with events that
// name the wallet once, many times or not at all, and with the wallet's
// create_validator, whose event names only the operator.
func TestLedgerMessagesMatchSingleJoinPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres ledger message read verification")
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
	for _, sql := range []string{
		"SET search_path = pg_temp",
		"CREATE TEMP TABLE blocks (id bigint PRIMARY KEY, chain_id bigint, height bigint, time_stamp timestamptz)",
		"CREATE TEMP TABLE txes (id bigint PRIMARY KEY, block_id bigint, hash text, code bigint)",
		"CREATE TEMP TABLE messages (id bigint PRIMARY KEY, tx_id bigint, message_index bigint)",
		"CREATE INDEX ON messages (tx_id)",
		"CREATE TEMP TABLE message_event_types (id bigint PRIMARY KEY, type text)",
		"CREATE TEMP TABLE message_event_attribute_keys (id bigint PRIMARY KEY, key text)",
		"CREATE TEMP TABLE message_events (id bigint PRIMARY KEY, message_id bigint, index bigint, message_event_type_id bigint, UNIQUE (message_id, index))",
		"CREATE TEMP TABLE message_event_attributes (id bigserial PRIMARY KEY, message_event_id bigint, value text, index bigint, message_event_attribute_key_id bigint, UNIQUE (message_event_id, index))",
		`CREATE INDEX ON message_event_attributes ("left"(value, 100))`,
		tempInclusionsTable,
		"CREATE UNIQUE INDEX ON tax_tx_inclusions (tx_id) WHERE effective",
		// Block 7 is another chain's.
		"INSERT INTO blocks SELECT g, CASE WHEN g = 7 THEN 2 ELSE 1 END, 1000 - 10 * g, timestamptz '2026-03-01T00:00:00Z' - g * interval '6 seconds' FROM generate_series(1, 7) g",
		"INSERT INTO txes SELECT g, (g - 1) % 6 + 1, 'LMTX' || g, 0 FROM generate_series(1, 12) g",
		// Moved: tx 2 to 940, tx 4 to 990, tx 5 to the other chain. At its own
		// block: tx 3. Not effective: tx 6.
		`INSERT INTO tax_tx_inclusions (chain, height, tx_index, hash, tx_id, block_id, code, effective, recorded_at) VALUES
('cosmoshub-4', 940, 0, 'LMTX2', 2, 6, 0, true, now()),
('cosmoshub-4', 970, 0, 'LMTX3', 3, 3, 0, true, now()),
('cosmoshub-4', 990, 0, 'LMTX4', 4, 1, 0, true, now()),
('cosmoshub-4', 930, 0, 'LMTX5', 5, 7, 0, true, now()),
('cosmoshub-4', 990, 1, 'LMTX6', 6, 1, 0, false, now())`,
		"INSERT INTO messages SELECT g, (g - 1) / 2 + 1, (g - 1) % 2 FROM generate_series(1, 24) g",
		"INSERT INTO message_event_types VALUES (1,'coin_received'),(2,'coin_spent'),(3,'create_validator'),(4,'message'),(5,'delegate')",
		"INSERT INTO message_event_attribute_keys VALUES (1,'receiver'),(2,'amount'),(3,'validator'),(4,'sender')",
		"INSERT INTO message_events SELECT 10 * m + i, m, i, i + 1 FROM generate_series(1, 24) m, generate_series(0, 4) i",
		// Every message's 'message' event names its sender; a create_validator
		// event names only the operator.
		`INSERT INTO message_event_attributes (message_event_id, value, index, message_event_attribute_key_id)
SELECT me.id, CASE
  WHEN me.message_event_type_id = 3 THEN CASE WHEN i = 0 THEN 'op' || me.message_id % 3 ELSE 'x' END
  WHEN i = 1 THEN me.id || 'uatom'
  ELSE 'acct' || (me.message_id + CASE WHEN me.message_event_type_id = 4 THEN 0 ELSE me.index * i END) % 3 END, i, i % 4 + 1
FROM message_events me, generate_series(5, 0, -1) i`,
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}

	equal := func(t *testing.T, s *Server, moved bool) {
		t.Helper()
		rel, rp := s.effectiveRel()
		got := map[int64]bool{}
		for _, w := range [][2]string{{"acct0", "op0"}, {"acct1", "op1"}, {"acct2", "op2"}, {"acct1", "op2"}, {"acct1", ""}, {"nobody", "op1"}, {"nobody", "none"}} {
			for _, span := range [][2]int64{{0, 2000}, {940, 980}, {939, 940}, {980, 990}} {
				params := withParams(rp, map[string]any{qpAddr: w[0], "op": w[1], "types": ledgerMessageTypes, qpIDs: []int64{1}, "lo": span[0], "hi": span[1]})
				var want, rows []ledgerAttrRow
				require.NoError(t, s.db.Raw(plainLedgerMessages(rel), params).Scan(&want).Error)
				msgQuery, _, _ := s.ledgerQueries(rel)
				require.NoError(t, s.db.Raw(msgQuery, params).Scan(&rows).Error)
				if w[0] == "nobody" || w[1] == "op2" && w[0] == "acct1" {
					// A create_validator is the wallet's own: its message names
					// the wallet, as every chain-built one does.
					continue
				}
				require.Equal(t, want, rows, "%v %v", w, span)
				for _, r := range rows {
					if m := r.MessageID; r.Height == 940 && (m == 3 || m == 4) || r.Height == 990 && (m == 7 || m == 8) {
						got[int64(m)] = true //nolint:gosec // fixture ids
					}
					require.NotEqual(t, int64(930), r.Height, "another chain's block")
				}
			}
		}
		require.Equal(t, moved, len(got) == 4, "moved messages read at their new blocks: %v", got)
	}

	t.Run("inclusion table", func(t *testing.T) { equal(t, &Server{db: database}, true) })
	t.Run("empty preview", func(t *testing.T) { equal(t, &Server{db: database, preview: &inclusionPreview{}}, false) })
	t.Run("preview rows", func(t *testing.T) {
		equal(t, &Server{db: database, preview: &inclusionPreview{effective: []TxInclusion{{TxID: 1, BlockID: 5, Effective: true}}}}, false)
	})
	t.Run("plan never scans the attributes", func(t *testing.T) {
		for _, sql := range []string{
			"INSERT INTO txes SELECT g, g % 6 + 1, 'LMFILL' || g, 0 FROM generate_series(13, 2012) g",
			"INSERT INTO messages SELECT g, g % 2000 + 13, 0 FROM generate_series(1001, 21000) g",
			"INSERT INTO message_events SELECT 10 * m + i, m, i, i + 1 FROM generate_series(1001, 21000) m, generate_series(0, 2) i",
			`INSERT INTO message_event_attributes (message_event_id, value, index, message_event_attribute_key_id)
SELECT me.id, 'f' || me.id || '/' || i, i, i + 1 FROM message_events me, generate_series(0, 2) i WHERE me.message_id > 1000`,
			"ANALYZE blocks, txes, messages, message_events, message_event_attributes, message_event_types, message_event_attribute_keys, tax_tx_inclusions",
			// What production's statistics say of this column, and what a
			// commission run sets: together they chose a scan of the table.
			"ALTER TABLE message_event_attributes ALTER COLUMN message_event_id SET (n_distinct = 20)",
			"ANALYZE message_event_attributes",
			"SET work_mem = '32MB'",
			"SET max_parallel_workers_per_gather = 0",
		} {
			require.NoError(t, database.Exec(sql).Error, sql)
		}
		// The plain read is the scan itself under these settings, so its rows
		// are compared above and only the live read runs here.
		s := &Server{db: database}
		rel, rp := s.effectiveRel()
		msgQuery, _, _ := s.ledgerQueries(rel)
		var rows []ledgerAttrRow
		require.NoError(t, s.db.Raw(msgQuery, withParams(rp, map[string]any{qpAddr: "acct1", "op": "op1", "types": ledgerMessageTypes, qpIDs: []int64{1}, "lo": 939, "hi": 940})).Scan(&rows).Error)
		require.NotEmpty(t, rows)
		var plan []string
		require.NoError(t, s.db.Raw("EXPLAIN (COSTS OFF) "+placedMessageEvents(rel), withParams(rp, map[string]any{qpAddr: "acct1", "op": "op1", "types": ledgerMessageTypes, qpIDs: []int64{1}, "lo": 0, "hi": 2000})).Scan(&plan).Error)
		text := strings.Join(plan, "\n")
		for _, table := range []string{"message_event_attributes", "message_events", "messages", "txes"} {
			require.NotContains(t, text, "Seq Scan on "+table+" ", text)
		}
	})
}
