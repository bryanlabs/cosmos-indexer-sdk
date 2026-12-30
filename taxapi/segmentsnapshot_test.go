package taxapi

import (
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSegmentSnapshotReaders(t *testing.T) {
	db := balanceDaysTestDB(t)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(3)
	s := &Server{db: db, readOnlyLedger: true, segmentReaders: 2}
	// Allocate a transaction ID after the export. Both readers must see
	// the same earlier revision even after this transaction commits.
	var xid string
	require.NoError(t, s.withSegmentSnapshot(func(_ *Server, readers segmentSnapshot) error {
		require.Len(t, readers, 2)
		require.NoError(t, db.Raw("SELECT txid_current()::text").Scan(&xid).Error)
		pids := map[int]bool{}
		for range 2 {
			r := <-readers
			var pid int
			require.NoError(t, r.db.Raw("SELECT pg_backend_pid()").Scan(&pid).Error)
			pids[pid] = true
			require.Error(t, segmentScope(r.db, func() error { return r.db.Exec("SELECT 1/0").Error }))
			var hidden bool
			require.NoError(t, r.db.Raw("SELECT NOT txid_visible_in_snapshot(?::bigint,txid_current_snapshot())", xid).Scan(&hidden).Error)
			require.True(t, hidden)
			readers <- r
		}
		require.Len(t, pids, 2)
		return nil
	}))
	require.Zero(t, pool.Stats().InUse)
	require.NoError(t, s.withSegmentSnapshot(func(r *Server, _ segmentSnapshot) error {
		var visible bool
		require.NoError(t, r.db.Raw("SELECT txid_visible_in_snapshot(?::bigint,txid_current_snapshot())", xid).Scan(&visible).Error)
		require.True(t, visible)
		return nil
	}))
	for _, level := range []sql.IsolationLevel{sql.LevelReadCommitted, sql.LevelRepeatableRead} {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			err := s.walletReader(tx).withSegmentSnapshot(func(_ *Server, readers segmentSnapshot) error { require.Len(t, readers, 1); return nil })
			if level == sql.LevelReadCommitted {
				require.ErrorContains(t, err, "stable snapshot")
			} else {
				require.NoError(t, err)
			}
			return nil
		}, &sql.TxOptions{Isolation: level}))
	}
}

func TestSegmentSnapshotPrefix(t *testing.T) {
	sc := newSegScenario(t)
	a, v := testAddress(t, 74), testValoper(t, 75)
	f := sc.f
	var probes, prefixes atomic.Int32
	require.NoError(t, f.db.Callback().Row().Before("gorm:row").Register("count_settlement", func(db *gorm.DB) {
		q := db.Statement.SQL.String()
		if strings.Contains(q, "SELECT DISTINCT v.value AS validator") && !strings.Contains(q, "LIMIT 2") {
			probes.Add(1)
		}
		if strings.Contains(q, "wallet WHERE phase = 2") {
			prefixes.Add(1)
		}
	}))
	targets := []heightTime{{Height: 239}, {Height: 229}, {Height: 219}, {Height: 209}}
	walk := func(prefix int32) []walletDay {
		t.Helper()
		got, anchor, failed, err := sc.s.segmentedHoldings(segChain, sc.ids, sc.node, []string{a}, targets, 5, nil)
		require.NoError(t, err)
		require.Equal(t, int64(250), anchor)
		require.Empty(t, failed)
		require.Len(t, got[a], len(targets))
		require.Equal(t, int32(1), probes.Swap(0))
		require.Equal(t, prefix, prefixes.Swap(0))
		return got[a]
	}
	f.move(a, "uatom", 100)
	for _, d := range walk(0) {
		require.Empty(t, d.Status)
	}
	// The new marker must invalidate a previous negative. Creation is
	// outside the walk, and payout and maturity are in separate spans.
	when := time.Date(2025, 3, 1, 0, 30, 0, 0, time.UTC).Add(120 * time.Hour)
	f.msg(201, fxe("unbond", "delegator", a, "validator", v, "amount", "51uatom", "completion_time", when.Format(time.RFC3339)))
	f.block(220, 2, fxe("complete_unbonding", "delegator", a, "validator", v, "amount", ""))
	f.block(230, 2, fxe("coin_spent", "spender", moduleAccount("not_bonded_tokens_pool"), "amount", "51uatom"), fxe("coin_received", "receiver", a, "amount", "51uatom"))
	require.NoError(t, f.db.Exec(`WITH x AS (SELECT id,row_number() OVER(ORDER BY id) AS i FROM block_events WHERE block_id=230) UPDATE block_events SET index=x.i FROM x WHERE block_events.id=x.id`).Error)
	f.move(a, "uatom", 51)
	for i, d := range walk(1) {
		require.Empty(t, d.Status)
		if i > 0 {
			require.NotNil(t, d.Holdings.Unbonding[v])
			require.True(t, d.Holdings.Unbonding[v].Int64() == 51)
			require.True(t, d.Holdings.Liquid["uatom"].Int64() == 100)
		} else {
			require.Empty(t, d.Holdings.Unbonding)
			require.True(t, d.Holdings.Liquid["uatom"].Int64() == 151)
		}
	}
	// Same tip, new evidence. A stale positive would silently accept it.
	require.NoError(t, f.db.Exec(`INSERT INTO tax_tx_inclusions(chain,height,tx_index,tx_id,block_id,code,effective) SELECT 'testnet',222,0,id,222,0,true FROM txes WHERE block_id=201`).Error)
	for i, d := range walk(1) {
		// The payment at 230 settles whatever was in doubt before it.
		want := balanceIncompleteS
		if i == 0 {
			want = ""
		}
		require.Equal(t, want, d.Status)
	}
}
