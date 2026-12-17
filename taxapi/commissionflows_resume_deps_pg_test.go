package taxapi

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The dependency reads against native Postgres: a hot wallet whose senders
// pass through to it, and a deposit address whose one receiver is that hot
// wallet.
func TestStopDependsOnActivePostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres stop dependencies")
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
	const hot, deposit, funder = "cosmos1hot", "cosmos1deposit", "cosmos1funder"
	exec := func(sql string, args ...any) {
		t.Helper()
		require.NoError(t, database.Exec(sql, args...).Error, sql)
	}
	for _, sql := range []string{
		"SET search_path = pg_temp",
		"CREATE TEMP TABLE taxable_events (id bigserial, message_id bigint, from_addr text, to_addr text, category text, denom text, amount text, timestamp timestamptz, reward_trigger text)",
		"CREATE TEMP TABLE messages (id bigint, tx_id bigint)",
		"CREATE TEMP TABLE txes (id bigint, block_id bigint, memo text)",
		"CREATE TEMP TABLE message_event_attributes (message_event_id bigint, value text)",
		"CREATE TEMP TABLE block_event_attributes (block_event_id bigint, value text)",
	} {
		exec(sql)
	}
	denom := DefaultNativeAsset.Denom
	// 210 senders each receive 10 from a funder and send all 10 to the hot
	// wallet in 2025; the hot wallet names enough rows for the rule.
	exec(`INSERT INTO taxable_events (from_addr, to_addr, category, denom, amount, timestamp)
SELECT ?, 'cosmos1s' || g, 'transfer', ?, '10', '2025-02-01'::timestamptz + g * interval '1 hour' FROM generate_series(1, 210) g
UNION ALL SELECT 'cosmos1s' || g, ?, 'transfer', ?, '10', '2025-02-02'::timestamptz + g * interval '1 hour' FROM generate_series(1, 210) g`, funder, denom, hot, denom)
	exec(`INSERT INTO message_event_attributes SELECT g, ? FROM generate_series(1, 450) g`, hot)
	// The deposit address receives 100 and forwards all of it to the hot wallet.
	exec(`INSERT INTO taxable_events (from_addr, to_addr, category, denom, amount, timestamp) VALUES (?, ?, 'transfer', ?, '100', '2025-03-01'), (?, ?, 'transfer', ?, '100', '2025-03-02')`,
		funder, deposit, denom, deposit, hot, denom)
	exec(`INSERT INTO message_event_attributes VALUES (1, ?), (2, ?)`, deposit, deposit)

	from, prior, asOf := time.Date(2024, 3, 21, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	loader := func(labels map[string]AddressLabel, shared bool) *dbFlowLoader {
		s := &Server{db: database, native: DefaultNativeAsset}
		if shared {
			s.flowShared = NewCommissionSharedHistory(1 << 20)
		}
		st := &flowStateStore{}
		st.setLabels(labels)
		return &dbFlowLoader{s: s, state: st}
	}
	set := func(addrs ...string) func(string) bool {
		m := map[string]bool{}
		for _, a := range addrs {
			m[a] = true
		}
		return func(a string) bool { return m[a] }
	}
	depends := func(l *dbFlowLoader, addr string, active func(string) bool) bool {
		t.Helper()
		dep, err := l.stopDependsOnActive(addr, from, prior, asOf, active, "set")
		require.NoError(t, err)
		return dep
	}
	l := loader(nil, false)
	// The classify answers the saved trace had.
	stop, err := (&dbFlowLoader{s: l.s, labels: map[string]AddressLabel{}, mu: &sync.Mutex{}, targets: map[string]flowStop{}}).stop(deposit, from, prior)
	require.NoError(t, err)
	require.Equal(t, flowStop{Class: flowExchangeLike, Detail: flowDepositHeuristic}, stop)

	require.True(t, depends(l, hot, set("cosmos1s7")), "a sender of the hot wallet has new rows")
	require.False(t, depends(l, hot, set(funder, "cosmos1other")), "only the senders' own rows are read")
	require.True(t, depends(l, deposit, set("cosmos1s7")), "a sender of the deposit address's receiver has new rows")
	require.True(t, depends(l, deposit, set(hot)), "the deposit address's receiver has new rows")
	require.False(t, depends(l, deposit, set("cosmos1other")))
	require.True(t, depends(l, "cosmos1s7", set(hot)), "each sender is itself a deposit address of the hot wallet")
	require.True(t, depends(l, "cosmos1s7", set("cosmos1s8")), "another sender decides the receiver of this one")
	require.False(t, depends(l, "cosmos1s7", set("cosmos1other")))
	require.False(t, depends(l, funder, set(hot, "cosmos1s7")), "a wallet sending to many has no deposit receiver")

	// Labels decide without reads: the address's own, or its receiver's.
	require.False(t, depends(loader(map[string]AddressLabel{deposit: {Address: deposit, Kind: labelExchange, Source: "file"}}, false), deposit, set(hot)))
	require.False(t, depends(loader(map[string]AddressLabel{hot: {Address: hot, Kind: labelValidatorOperator, Source: "derived:operator-account"}}, false), deposit, set("cosmos1s7")))
	require.False(t, depends(loader(map[string]AddressLabel{hot: {Address: hot, Kind: labelValidatorOperator, Source: "derived:operator-account"}}, false), hot, set("cosmos1s7")))

	// The run's shared reads keep the answer per window and as-of date.
	sl := loader(nil, true)
	require.True(t, depends(sl, deposit, set(hot)))
	require.True(t, depends(sl, deposit, set()), "kept for the same window and as-of date")
	dep, err := sl.stopDependsOnActive(deposit, from, prior, asOf.AddDate(0, 0, 1), set(), "set")
	require.NoError(t, err)
	require.False(t, dep, "another as-of date is another key")
	// Another active set or other labels is another key: a run whose labels
	// or new days differ never takes this run's answer.
	dep, err = sl.stopDependsOnActive(deposit, from, prior, asOf, set(), "other")
	require.NoError(t, err)
	require.False(t, dep, "another active set is another key")

	// A deposit address that keeps part of what it received is no deposit
	// address, whatever its receiver turns out to be.
	exec(`INSERT INTO taxable_events (from_addr, to_addr, category, denom, amount, timestamp) VALUES (?, ?, 'transfer', ?, '100', '2025-03-03')`, funder, deposit, denom)
	require.False(t, depends(l, deposit, set(hot)))
	exec(`DELETE FROM taxable_events WHERE to_addr = ? AND timestamp = '2025-03-03'`, deposit)
	// A second receiver: no deposit rule either.
	exec(`INSERT INTO taxable_events (from_addr, to_addr, category, denom, amount, timestamp) VALUES (?, 'cosmos1two', 'transfer', ?, '0', '2025-03-04')`, deposit, denom)
	require.False(t, depends(l, deposit, set(hot)))
	exec(`DELETE FROM taxable_events WHERE to_addr = 'cosmos1two'`)
	require.True(t, depends(l, deposit, set(hot)))
	// A hot wallet that ever staked is not one, whoever its senders are.
	exec(`INSERT INTO taxable_events (from_addr, category, denom, amount, timestamp) VALUES (?, 'delegate', ?, '1', '2025-04-01')`, hot, denom)
	require.False(t, depends(l, hot, set("cosmos1s7")))
	require.False(t, depends(l, deposit, set("cosmos1s7")))
	require.True(t, depends(l, deposit, set(hot)), "the receiver itself has new rows")
}
