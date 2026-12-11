package taxapi

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Saved stop facts give a resume the same dependency answers as live reads,
// read nothing for a quiet address whose rules cannot reach an active one,
// and move to the new window only for addresses that stayed quiet. Every
// quiet address whose decision a full trace to the new as-of changes is one
// the saved facts say depends on an active address.
func TestStopFactsResumePostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres stop facts")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	connection.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	database = database.WithContext(ctx)
	const hot, deposit, funder, small, sink = "cosmos1hot", "cosmos1deposit", "cosmos1funder", "cosmos1small", "cosmos1sink"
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
	// wallet; a deposit address forwards all it received to the hot wallet;
	// a small wallet forwards all it received to a sink that is no hot
	// wallet.
	exec(`INSERT INTO taxable_events (from_addr, to_addr, category, denom, amount, timestamp)
SELECT ?, 'cosmos1s' || g, 'transfer', ?, '10', '2025-02-01'::timestamptz + g * interval '1 hour' FROM generate_series(1, 210) g
UNION ALL SELECT 'cosmos1s' || g, ?, 'transfer', ?, '10', '2025-02-02'::timestamptz + g * interval '1 hour' FROM generate_series(1, 210) g`, funder, denom, hot, denom)
	exec(`INSERT INTO message_event_attributes SELECT g, ? FROM generate_series(1, 450) g`, hot)
	exec(`INSERT INTO taxable_events (from_addr, to_addr, category, denom, amount, timestamp) VALUES
		(?, ?, 'transfer', ?, '100', '2025-03-01'), (?, ?, 'transfer', ?, '100', '2025-03-02'),
		(?, ?, 'transfer', ?, '50', '2025-03-01'), (?, ?, 'transfer', ?, '50', '2025-03-02')`,
		funder, deposit, denom, deposit, hot, denom, funder, small, denom, small, sink, denom)
	exec(`INSERT INTO message_event_attributes VALUES (1, ?), (2, ?), (3, ?), (4, ?), (5, ?)`, deposit, deposit, small, small, sink)

	from, prior, asOf := time.Date(2024, 3, 21, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	addrs := []string{hot, deposit, funder, "cosmos1s7", small, sink}
	server := &Server{db: database, native: DefaultNativeAsset}
	loader := func(s *Server) *dbFlowLoader {
		st := &flowStateStore{}
		st.setLabels(nil)
		return &dbFlowLoader{s: s, state: st, labels: map[string]AddressLabel{}, mu: &sync.Mutex{}, targets: map[string]flowStop{}, facts: newFlowFactBook()}
	}
	set := func(addrs ...string) func(string) bool {
		m := map[string]bool{}
		for _, a := range addrs {
			m[a] = true
		}
		return func(a string) bool { return m[a] }
	}
	decide := func(l *dbFlowLoader, end time.Time) (map[string]flowStop, *flowTrace) {
		t.Helper()
		stops := map[string]flowStop{}
		for _, a := range addrs {
			s, err := l.stop(a, from, end)
			require.NoError(t, err)
			stops[a] = s
		}
		return stops, &flowTrace{From: from, AsOf: end, load: l, stops: stops}
	}

	// The saved trace decides every address over [from, prior) and keeps
	// its facts, through the state's encoding.
	savedStops, savedTrace := decide(loader(server), prior)
	require.Equal(t, flowStop{Class: flowExchangeLike, Detail: flowDepositHeuristic}, savedStops[deposit])
	var buf bytes.Buffer
	require.NoError(t, gob.NewEncoder(&buf).Encode(&flowStateHeader{StopFacts: savedTrace.stopFacts()}))
	var hdr flowStateHeader
	require.NoError(t, gob.NewDecoder(&buf).Decode(&hdr))
	for _, a := range addrs {
		require.NotZero(t, hdr.StopFacts[a].Has&flowFactMemo, a)
		require.Zero(t, hdr.StopFacts[a].Has&flowFactRows, "%s: the ledger row count is read again", a)
	}
	seeded := func(s *Server) *dbFlowLoader {
		l := loader(s)
		l.seedFacts(from, prior, hdr.StopFacts)
		return l
	}

	// Seeded answers equal live ones for every address and active set.
	sets := [][]string{{}, {"cosmos1s7"}, {hot}, {funder}, {sink}, {small}, {"cosmos1other"}}
	for i, names := range sets {
		for _, a := range addrs {
			key := fmt.Sprint("set", i)
			want, err := loader(server).stopDependsOnActive(a, from, prior, asOf, set(names...), key)
			require.NoError(t, err)
			got, err := seeded(server).stopDependsOnActive(a, from, prior, asOf, set(names...), key)
			require.NoError(t, err)
			require.Equal(t, want, got, "%s with %v active", a, names)
		}
	}

	// With its facts kept, a quiet address whose rules reach no active
	// address reads only its ledger row count: with that count in memory
	// the index is not even reachable.
	dead, stop := context.WithCancel(context.Background())
	stop()
	offline := &Server{db: database.WithContext(dead), native: DefaultNativeAsset}
	withRows := func(s *Server, _ string) *dbFlowLoader {
		l := loader(s)
		l.seedFacts(from, prior, hdr.StopFacts)
		for _, a := range addrs {
			n, err := server.walletRowsBefore(a, ledgerHeavyRows, prior)
			require.NoError(t, err)
			l.noteFacts(a, from, prior, func(f *flowStopFacts) { f.Rows, f.Has = n, f.Has|flowFactRows })
		}
		return l
	}
	for _, a := range []string{small, sink, funder} {
		dep, err := withRows(offline, a).stopDependsOnActive(a, from, prior, asOf, set("cosmos1other"), "offline")
		require.NoError(t, err, a)
		require.False(t, dep, a)
		_, err = seeded(offline).stopDependsOnActive(a, from, prior, asOf, set("cosmos1other"), "offline")
		require.Error(t, err, "%s: the ledger row count is read live", a)
	}
	_, err = withRows(offline, hot).stopDependsOnActive(hot, from, prior, asOf, set("cosmos1other"), "offline")
	require.Error(t, err, "whether a sender is active is always read")

	// The new days: a sender of the hot wallet pays it again, the hot
	// wallet stakes, so it is no hot wallet any more, and the small
	// wallet's sink moves. A full trace to asOf decides every address
	// again; each quiet address whose decision changed must depend on an
	// active one through the saved facts, and the deposit address, whose
	// receiver was the hot wallet, does change.
	exec(`INSERT INTO taxable_events (from_addr, to_addr, category, denom, amount, timestamp) VALUES
		('cosmos1s7', ?, 'transfer', ?, '1', '2026-12-04 06:00'), (?, 'cosmos1elsewhere', 'transfer', ?, '1', '2026-12-04 07:00'),
		(?, 'cosmosvaloper1x', ?, ?, '1', '2026-12-04 08:00')`, hot, denom, sink, denom, hot, apiDelegate, denom)
	active := set("cosmos1s7", hot, sink, "cosmos1elsewhere", "cosmosvaloper1x")
	changed, err := loader(server).stop(deposit, from, asOf)
	require.NoError(t, err)
	require.NotEqual(t, savedStops[deposit], changed, "the fixture must change a quiet address's stop")
	resumed := seeded(server)
	for _, a := range addrs {
		dep, err := resumed.stopDependsOnActive(a, from, prior, asOf, active, "new days")
		require.NoError(t, err)
		if active(a) {
			continue
		}
		now, err := loader(server).stop(a, from, asOf)
		require.NoError(t, err)
		if now != savedStops[a] {
			require.True(t, dep, "%s changed from %v to %v without depending on an active address", a, savedStops[a], now)
		}
	}
	require.True(t, func() bool {
		dep, err := resumed.stopDependsOnActive(deposit, from, prior, asOf, active, "new days")
		require.NoError(t, err)
		return dep
	}(), "the deposit address's receiver is active")

	// The facts that move to the new window are those of quiet addresses,
	// and each equals a live read over [from, asOf).
	moved := (&flowTrace{From: from, AsOf: asOf, load: resumed, stops: savedStops, factsPrior: prior, rowActive: active}).stopFacts()
	live := loader(server)
	decide(live, asOf)
	for _, a := range addrs {
		_, err := live.stopDependsOnActive(a, from, asOf, asOf.AddDate(0, 0, 1), set(), "")
		require.NoError(t, err)
	}
	liveFacts := live.factsOver(from, asOf)
	for _, a := range addrs {
		f, ok := moved[a]
		if active(a) {
			require.False(t, ok, "%s has rows in the new days; its facts are read again", a)
			continue
		}
		require.True(t, ok, a)
		g := liveFacts[a]
		both := f.Has & g.Has
		require.Zero(t, f.Has&flowFactRows, a)
		require.NotZero(t, both&flowFactMemo, a)
		if both&flowFactMemo != 0 {
			require.Equal(t, g.Memo, f.Memo, a)
		}
		if both&flowFactRows != 0 {
			require.Equal(t, g.Rows, f.Rows, a)
		}
		if both&flowFactHotSenders != 0 {
			require.Equal(t, g.HotSenders, f.HotSenders, a)
		}
		if both&flowFactStaked != 0 {
			require.Equal(t, g.Staked, f.Staked, a)
		}
		if both&flowFactReceiver != 0 {
			require.Equal(t, g.Receiver, f.Receiver, a)
		}
		if both&flowFactPass != 0 {
			require.Equal(t, g.Pass, f.Pass, a)
		}
	}
}

// merge fills only what is missing, and a receiver's pass-through answer
// goes with that receiver.
func TestFlowStopFactsMerge(t *testing.T) {
	a := flowStopFacts{Has: flowFactMemo | flowFactReceiver, Memo: 1, Receiver: "r1"}
	b := flowStopFacts{Has: flowFactMemo | flowFactRows | flowFactReceiver | flowFactPass, Memo: 9, Rows: 4, Receiver: "r2", Pass: true}
	m := a.merge(b)
	require.Equal(t, 1, m.Memo)
	require.Equal(t, int64(4), m.Rows)
	require.Equal(t, "r1", m.Receiver)
	require.Zero(t, m.Has&flowFactPass, "a pass-through answer for another receiver is dropped")
	b.Receiver = "r1"
	m = a.merge(b)
	require.True(t, m.Pass)
	require.NotZero(t, m.Has&flowFactPass)
	var nilBook *flowFactBook
	nilBook.note(newFlowFactKey("a", time.Time{}, time.Time{}), func(*flowStopFacts) {})
	require.Empty(t, nilBook.over(time.Time{}, time.Time{}))
	nilBook.snapshot()()
}
