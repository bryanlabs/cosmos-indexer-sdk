package taxapi

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func testValoper(t *testing.T, n byte) string {
	t.Helper()
	data := make([]byte, 20)
	data[0] = n
	v, err := bech32.ConvertAndEncode("cosmos"+apiValoper, data)
	require.NoError(t, err)
	return v
}

// appendTestNode answers the node reads the append makes: the latest
// height, the validators' tokens and shares, the slashing parameters and
// each validator's stakers, recording the height every staker read asked
// for. A delegator is its address and shares.
type appendTestNode struct {
	mu         sync.Mutex
	delegators map[string][][2]string
	unbonding  map[string][]string
	rates      map[string][2]string
	heights    map[string]bool
}

func (f *appendTestNode) serve(t *testing.T, latest string) *ledgerNode {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		var body any
		switch {
		case p == "/cosmos/base/tendermint/v1beta1/blocks/latest":
			body = map[string]any{"block": map[string]any{"header": map[string]any{"height": latest}}}
		case p == "/cosmos/staking/v1beta1/validators":
			var vals []any
			for v, r := range f.rates {
				vals = append(vals, map[string]any{"operator_address": v, "tokens": r[0], "delegator_shares": r[1]})
			}
			body = map[string]any{"validators": vals, "pagination": map[string]any{}}
		case p == "/cosmos/slashing/v1beta1/params":
			body = map[string]any{"params": map[string]any{"slash_fraction_downtime": "0.0001", "slash_fraction_double_sign": "0.05"}}
		case strings.HasSuffix(p, "/unbonding_delegations"):
			v := strings.Split(p, "/")[5]
			var out []any
			for _, a := range f.unbonding[v] {
				out = append(out, map[string]any{"delegator_address": a})
			}
			f.mu.Lock()
			f.heights[r.Header.Get(heightHeader)] = true
			f.mu.Unlock()
			body = map[string]any{"unbonding_responses": out, "pagination": map[string]any{}}
		case strings.HasSuffix(p, "/delegations"):
			v := strings.Split(p, "/")[5]
			var out []any
			for _, d := range f.delegators[v] {
				out = append(out, map[string]any{"delegation": map[string]any{"delegator_address": d[0], "shares": d[1]}})
			}
			f.mu.Lock()
			f.heights[r.Header.Get(heightHeader)] = true
			f.mu.Unlock()
			body = map[string]any{"delegation_responses": out, "pagination": map[string]any{}}
		default:
			http.NotFound(w, r)
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(body))
	}))
	t.Cleanup(srv.Close)
	rest, err := servicehttp.New(http.DefaultClient, srv.URL)
	require.NoError(t, err)
	return &ledgerNode{rest: rest}
}

func appendTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	database := balanceDaysTestDB(t)
	for _, sql := range []string{
		"ALTER TABLE block_event_attributes ADD COLUMN index bigint",
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint, time_stamp timestamptz, tx_indexed boolean, block_events_indexed boolean)",
		"CREATE TEMP TABLE txes (id bigint, block_id bigint)",
		"CREATE TEMP TABLE messages (id bigint, tx_id bigint)",
		"CREATE TEMP TABLE message_events (id bigint, message_id bigint)",
		"CREATE TEMP TABLE block_events (id bigint, block_id bigint, block_event_type_id bigint)",
		tempBlockEventTypes,
		tempBlockEventKeys,
		tempAddressesTable,
		"CREATE TEMP TABLE fees (tx_id bigint, payer_address_id bigint)",
		"CREATE TEMP TABLE tax_fee_grants (tx_id bigint, granter text)",
		"CREATE TEMP TABLE tax_index_holes (chain text, height bigint, chain_txs bigint, addresses_known boolean NOT NULL DEFAULT false)",
		"CREATE TEMP TABLE tax_index_hole_addresses (chain text, height bigint, address text)",
		tempInclusionsTable,
		tempClearancesTable,
		"CREATE TEMP TABLE IF NOT EXISTS tax_validator_consensus (cons_address text PRIMARY KEY, operator text)",
		"CREATE TEMP TABLE tax_validator_rates (chain text, operator text, height bigint, tokens numeric, shares numeric)",
		"INSERT INTO block_event_types VALUES (1, 'slash'), (2, 'transfer')",
		"INSERT INTO block_event_attribute_keys VALUES (1, 'address'), (2, 'reason'), (3, 'recipient')",
		// One indexed block per height, each with one transaction carrying
		// one message event, all keyed by the height.
		"INSERT INTO blocks SELECT h, 1, h, timestamptz '2025-03-01' + h * interval '1 minute', true, true FROM generate_series(100, 130) h",
		"INSERT INTO txes SELECT h, h FROM generate_series(100, 130) h",
		"INSERT INTO messages SELECT h, h FROM generate_series(100, 130) h",
		"INSERT INTO message_events SELECT h, h FROM generate_series(100, 130) h",
		"INSERT INTO block_events SELECT h, h, 2 FROM generate_series(100, 130) h",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	return database
}

func TestChangedRatesPostgres(t *testing.T) {
	database := appendTestDB(t)
	s := &Server{db: database}
	same, moved, gone, added := testValoper(t, 1), testValoper(t, 2), testValoper(t, 3), testValoper(t, 4)
	require.NoError(t, database.Exec(`INSERT INTO tax_validator_rates VALUES
('mainnet', ?, 10, 100, 100), ('mainnet', ?, 20, 300, 300), ('mainnet', ?, 30, 7, 7),
('mainnet', ?, 10, 100, 100), ('mainnet', ?, 20, 100, 100), ('mainnet', ?, 30, 99, 100),
('mainnet', ?, 10, 5, 5),
('mainnet', ?, 30, 5, 5)`, same, same, same, moved, moved, moved, gone, added).Error)

	changed, err := s.changedRates("mainnet", []int64{10, 20, 30})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{moved: true, gone: true, added: true}, changed, "an equal ratio in other numbers is unchanged")
	changed, err = s.changedRates("mainnet", []int64{10, 20})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{gone: true}, changed)

	_, err = s.changedRates("mainnet", []int64{10, 25})
	require.ErrorContains(t, err, "no validator rates are recorded at height 25")
}

func testLongAddress(t *testing.T, n byte) string {
	t.Helper()
	data := make([]byte, 32)
	data[0] = n
	addr, err := bech32.ConvertAndEncode("cosmos", data)
	require.NoError(t, err)
	return addr
}

func TestAppendWalletsPostgres(t *testing.T) {
	database := appendTestDB(t)
	s := &Server{db: database, native: DefaultNativeAsset}
	a := func(n byte) string { return testAddress(t, n) }
	slashed, moved, steady := testValoper(t, 50), testValoper(t, 51), testValoper(t, 52)
	named := testValoper(t, 53)
	nudged := testValoper(t, 54)
	namedAcct, err := OperatorAccount(named)
	require.NoError(t, err)
	long := testLongAddress(t, 1)

	// The last stored day ends at block 110, the new day at 120, and the
	// node and the ledger scan reach 125.
	const lo, end = 110, 120
	exec := func(sql string, args ...any) {
		t.Helper()
		require.NoError(t, database.Exec(sql, args...).Error, sql)
	}
	exec("INSERT INTO message_event_attributes VALUES (115, ?), (108, ?), (126, ?), (116, ?), (117, 'cosmos1zzzz'), (117, '1000uatom'), (117, 'cosmos1notbech32')",
		a(1), a(3), a(4), named)
	exec("INSERT INTO block_event_attributes (block_event_id, block_event_attribute_key_id, value) VALUES (109, 3, ?), (125, 3, ?)", a(2), a(14))
	exec("INSERT INTO addresses VALUES (1, ?), (2, ?)", a(5), a(15))
	exec("INSERT INTO fees VALUES (118, 1), (100, 2)")
	exec("INSERT INTO tax_fee_grants VALUES (119, ?)", a(6))
	exec("INSERT INTO tax_index_holes VALUES ('mainnet', 112, 1, true), ('mainnet', 123, 1, true)")
	exec("INSERT INTO tax_index_hole_addresses VALUES ('mainnet', 112, ?), ('mainnet', 140, ?), ('mainnet', 123, ?)", a(7), a(16), a(30))
	// nudged gains a tenth of a percent of tokens per share: one share stays
	// one token, 999 stay 999, 1000 become 1001.
	exec(`INSERT INTO tax_validator_rates VALUES ('mainnet', ?, 110, 100, 100), ('mainnet', ?, 120, 99, 100),
('mainnet', ?, 110, 100, 100), ('mainnet', ?, 120, 200, 200), ('mainnet', ?, 110, 1, 1), ('mainnet', ?, 120, 1, 1),
('mainnet', ?, 110, 1000, 1000), ('mainnet', ?, 120, 1001, 1000)`,
		moved, moved, steady, steady, slashed, slashed, nudged, nudged)
	exec("INSERT INTO tax_validator_consensus VALUES ('cosmosvalcons1known', ?), ('cosmosvalcons1nudged', ?)", slashed, nudged)
	exec("INSERT INTO block_events VALUES (1000, 117, 1)")
	exec("INSERT INTO block_event_attributes VALUES (1000, 1, 'cosmosvalcons1known', 0), (1000, 2, 'missing_signature', 1)")

	from, to := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return time.Date(2025, 3, d, 0, 0, 0, 0, time.UTC) }
	held := func(dels string) string { return `{"liquid":{"uatom":"5"},"delegations":{` + dels + `}}` }
	del := func(v, amt string) string { return `"` + v + `":"` + amt + `"` }
	require.NoError(t, database.Create([]BalanceDay{
		{Chain: "mainnet", Address: a(11), Day: day(8), Status: balanceIncompleteS, Holdings: "{}"},
		{Chain: "mainnet", Address: a(12), Day: day(5), Status: balanceIncompleteS, Holdings: "{}"},
		{Chain: "mainnet", Address: a(12), Day: day(7), Holdings: `{"liquid":{"uatom":"1"}}`},
		{Chain: "mainnet", Address: a(17), Day: day(2), Holdings: `{"liquid":{"uatom":"1"}}`},
		{Chain: "mainnet", Address: a(20), Day: day(3), Holdings: held(del(nudged, "999"))},
		{Chain: "mainnet", Address: a(21), Day: day(9), Holdings: held(del(nudged, "1000"))},
		{Chain: "mainnet", Address: a(22), Day: day(9), Holdings: held(del(nudged, "999"))},
		{Chain: "mainnet", Address: a(23), Day: day(9), Holdings: held(del(nudged, "999") + "," + del(moved, "100"))},
		{Chain: "mainnet", Address: a(24), Day: day(9), Holdings: held(del(nudged, "998"))},
		{Chain: "mainnet", Address: a(25), Day: day(9), Holdings: `{"delegations":{` + del(nudged, "999") + `},"delegation_error":{` + del(nudged, "1") + `}}`},
		{Chain: "mainnet", Address: a(27), Day: day(9), Status: balanceIncompleteS, Holdings: "{}"},
		{Chain: "mainnet", Address: a(28), Day: day(9), Holdings: held(del(nudged, "999"))},
		{Chain: "mainnet", Address: a(28), Day: day(11), Holdings: held(del(nudged, "999"))},
		{Chain: "mainnet", Address: a(29), Day: day(9), Holdings: `{"unbonding":{"` + nudged + `":"7"}}`},
		{Chain: "mainnet", Address: a(30), Day: day(9), Holdings: held(del(nudged, "999"))},
		{Chain: "mainnet", Address: a(31), Day: day(9), Holdings: held(del(nudged, "999") + "," + del(moved, "50"))},
		{Chain: "mainnet", Address: long, Day: day(9), Holdings: held(del(nudged, "999"))},
	}).Error)
	build := BalanceBuild{Chain: "mainnet", FromDay: &from, ToDay: &to}

	fake := &appendTestNode{
		delegators: map[string][][2]string{
			moved:   {{a(8), "100"}, {a(22), "0.5"}, {a(23), "100"}, {a(31), "50.9"}},
			steady:  {{a(10), "5"}},
			slashed: {{a(13), "5"}},
			nudged: {
				{a(20), "999"}, {a(21), "1000"}, {a(22), "999"}, {a(23), "999"}, {a(24), "999"},
				{a(25), "999"}, {a(26), "999"}, {a(27), "999"}, {a(28), "999"}, {a(30), "999"},
				{a(31), "999"}, {long, "999"}, {a(32), "x"},
			},
		},
		unbonding: map[string][]string{moved: {a(9)}, nudged: {a(29)}},
		rates:     map[string][2]string{moved: {"99", "100"}, steady: {"200", "200"}, slashed: {"1", "1"}, nudged: {"1001", "1000"}},
		heights:   map[string]bool{},
	}
	node := fake.serve(t, "125")
	scan := LedgerScan{Chain: "mainnet", FeeGrantsTo: 125}
	ends := []heightTime{{Height: end}}
	days := []time.Time{day(11)}

	plan, why, err := s.appendWallets("mainnet", "cosmos", []int64{1}, node, scan, build, lo, days, ends)
	require.NoError(t, err)
	require.Empty(t, why)
	want := []string{
		a(1),      // named in the window
		a(2),      // named one block before it, where a slash can still reach
		a(5),      // paid a fee
		a(6),      // granted a fee
		a(7),      // named by a known index hole
		a(8),      // its stake on moved went from 100 to 99
		a(9),      // unbonding from moved, with no stored day
		a(11),     // its last stored day is a status row
		a(13),     // staked with a slashed validator
		a(14),     // named after the window, before the tip
		namedAcct, // an operator address, as its account
		a(21),     // 1000 shares on nudged went from 1000 to 1001 tokens
		a(23),     // unchanged on nudged, moved on moved
		a(24),     // its stored stake is not what the shares show
		a(25),     // its stored day is bounded
		a(26),     // no stored day
		a(27),     // its stored day is unbuilt
		a(28),     // a row is already stored in the new day
		a(30),     // an index hole after the window names it
		a(32),     // its shares cannot be read
		long,      // a 32-byte account in a window below shareRecordsNamedFrom
	}
	sort.Strings(want)
	require.Equal(t, want, plan.wallets)
	require.Equal(t, sortedCopy([]string{a(20), a(22), a(29), a(31)}), sortedCopy(plan.skipped), "an unchanged stake that the stored row holds is left on it")
	require.Equal(t, map[string]bool{"125": true}, fake.heights, "stakers are read at the tip")
	for _, out := range []string{a(3), a(4), a(10), a(12), a(15), a(16), a(17)} {
		require.NotContains(t, plan.wallets, out)
	}
	sum := plan.summary()
	for _, part := range []string{
		"named by an event, fee or grant 6", "named by an index hole 1", "last stored day not built 2",
		stakeSlashedInWindow + " 1", stakeMoved + " 3", "stakers skipped with an unchanged stake 4 (32-byte accounts 0)",
		stakeKept + " (" + stakeRecordUnnamed + ") 1",
	} {
		require.Contains(t, sum, part)
	}
	total := 0
	for _, c := range plan.counts {
		total += c.n
	}
	require.Equal(t, len(plan.wallets), total, "every selected wallet is counted once: %s", sum)

	rerun := func(t *testing.T) appendPlan {
		t.Helper()
		fresh := &Server{db: database, native: DefaultNativeAsset}
		plan, why, err := fresh.appendWallets("mainnet", "cosmos", []int64{1}, node, scan, build, lo, days, ends)
		require.NoError(t, err)
		require.Empty(t, why)
		return plan
	}
	t.Run("slash after the window", func(t *testing.T) {
		exec("INSERT INTO block_events VALUES (1002, 122, 1)")
		exec("INSERT INTO block_event_attributes VALUES (1002, 1, 'cosmosvalcons1nudged', 0), (1002, 2, 'missing_signature', 1)")
		t.Cleanup(func() {
			exec("DELETE FROM block_events WHERE id = 1002")
			exec("DELETE FROM block_event_attributes WHERE block_event_id = 1002")
		})
		plan := rerun(t)
		require.Empty(t, plan.skipped)
		require.Subset(t, plan.wallets, []string{a(20), a(22), a(29), a(31)})
		require.Contains(t, plan.summary(), stakeAfterSlash)
	})
	t.Run("block unindexed after the window", func(t *testing.T) {
		exec("UPDATE blocks SET tx_indexed = false WHERE height = 124")
		t.Cleanup(func() { exec("UPDATE blocks SET tx_indexed = true WHERE height = 124") })
		plan := rerun(t)
		require.Empty(t, plan.skipped)
		require.Contains(t, plan.summary(), "blocks after the window are not indexed")
		require.Contains(t, plan.wallets, a(10), "a staker of a validator whose rate did not change is rebuilt too")
	})
	t.Run("only an unbonding from an unchanged validator slashed after the window", func(t *testing.T) {
		exec("INSERT INTO tax_validator_consensus VALUES ('cosmosvalcons1steady', ?)", steady)
		exec("INSERT INTO block_events VALUES (1004, 121, 1)")
		exec("INSERT INTO block_event_attributes VALUES (1004, 1, 'cosmosvalcons1steady', 0), (1004, 2, 'missing_signature', 1)")
		require.NoError(t, database.Create(&BalanceDay{Chain: "mainnet", Address: a(40), Day: day(9), Holdings: `{"unbonding":{"` + steady + `":"500"}}`}).Error)
		fake.mu.Lock()
		fake.unbonding[steady] = []string{a(40)}
		fake.mu.Unlock()
		t.Cleanup(func() {
			exec("DELETE FROM tax_validator_consensus WHERE cons_address = 'cosmosvalcons1steady'")
			exec("DELETE FROM block_events WHERE id = 1004")
			exec("DELETE FROM block_event_attributes WHERE block_event_id = 1004")
			exec("DELETE FROM tax_balance_days WHERE address = ?", a(40))
			fake.mu.Lock()
			delete(fake.unbonding, steady)
			fake.mu.Unlock()
		})
		plan := rerun(t)
		require.Subset(t, plan.wallets, []string{a(10), a(40)}, "the rebuild walks the unbonding on steady back across the slash at 121")
		require.Contains(t, plan.summary(), stakeAfterSlash+" 2")
		require.Equal(t, sortedCopy([]string{a(20), a(22), a(29), a(31)}), sortedCopy(plan.skipped))
	})
	t.Run("rate not recorded at the start", func(t *testing.T) {
		exec("DELETE FROM tax_validator_rates WHERE operator = ? AND height = 110", nudged)
		t.Cleanup(func() { exec("INSERT INTO tax_validator_rates VALUES ('mainnet', ?, 110, 1000, 1000)", nudged) })
		plan := rerun(t)
		require.Empty(t, plan.skipped, "a validator added in the window keeps every staker, and every staker skipped before also stakes with it")
		require.Subset(t, plan.wallets, []string{a(20), a(22), a(29), a(31)})
		require.Contains(t, plan.summary(), stakeWhole+" (rate not recorded at every day end)")
	})

	t.Run("unknown hole", func(t *testing.T) {
		exec("INSERT INTO tax_index_holes VALUES ('mainnet', 113, 1, false)")
		t.Cleanup(func() { exec("DELETE FROM tax_index_holes WHERE height = 113") })
		_, why, err := s.appendWallets("mainnet", "cosmos", []int64{1}, node, scan, build, lo, days, ends)
		require.NoError(t, err)
		require.Contains(t, why, "addresses are unknown")
	})
	t.Run("unmapped slash", func(t *testing.T) {
		exec("INSERT INTO block_events VALUES (1001, 118, 1)")
		exec("INSERT INTO block_event_attributes VALUES (1001, 1, 'cosmosvalcons1unknown', 0), (1001, 2, 'missing_signature', 1)")
		t.Cleanup(func() {
			exec("DELETE FROM block_events WHERE id = 1001")
			exec("DELETE FROM block_event_attributes WHERE block_event_id = 1001")
		})
		_, why, err := s.appendWallets("mainnet", "cosmos", []int64{1}, node, scan, build, lo, days, ends)
		require.NoError(t, err)
		require.Contains(t, why, "cannot be matched to an operator")
	})
	t.Run("double sign", func(t *testing.T) {
		exec("UPDATE block_event_attributes SET value = 'double_sign' WHERE block_event_id = 1000 AND block_event_attribute_key_id = 2")
		t.Cleanup(func() {
			exec("UPDATE block_event_attributes SET value = 'missing_signature' WHERE block_event_id = 1000 AND block_event_attribute_key_id = 2")
		})
		_, why, err := s.appendWallets("mainnet", "cosmos", []int64{1}, node, scan, build, lo, days, ends)
		require.NoError(t, err)
		require.Contains(t, why, "double sign")
	})
	t.Run("unbonding from a validator slashed after the window", func(t *testing.T) {
		exec("INSERT INTO tax_validator_consensus VALUES ('cosmosvalcons1steady', ?)", steady)
		exec("INSERT INTO block_events VALUES (1003, 121, 1)")
		exec("INSERT INTO block_event_attributes VALUES (1003, 1, 'cosmosvalcons1steady', 0), (1003, 2, 'missing_signature', 1)")
		exec("UPDATE tax_balance_days SET holdings = ? WHERE address = ?", `{"delegations":{"`+nudged+`":"999"},"unbonding":{"`+steady+`":"500"}}`, a(22))
		t.Cleanup(func() {
			exec("DELETE FROM tax_validator_consensus WHERE cons_address = 'cosmosvalcons1steady'")
			exec("DELETE FROM block_events WHERE id = 1003")
			exec("DELETE FROM block_event_attributes WHERE block_event_id = 1003")
			exec("UPDATE tax_balance_days SET holdings = ? WHERE address = ?", held(del(nudged, "999")), a(22))
		})
		plan := rerun(t)
		require.Contains(t, plan.wallets, a(22), "its unbonding from steady is walked across the slash at 121")
		require.Equal(t, sortedCopy([]string{a(20), a(29), a(31)}), sortedCopy(plan.skipped))
		require.Contains(t, plan.summary(), stakeKept+" ("+stakeSlashedAfter+") 1")
	})
	t.Run("a replay of a built day plans as if its rows were not stored", func(t *testing.T) {
		replay := &Server{db: database, native: DefaultNativeAsset, appendStoredBefore: true}
		plan, why, err := replay.appendWallets("mainnet", "cosmos", []int64{1}, node, scan, build, lo, days, ends)
		require.NoError(t, err)
		require.Empty(t, why)
		require.NotContains(t, plan.wallets, a(28))
		require.Equal(t, sortedCopy([]string{a(20), a(22), a(28), a(29), a(31)}), sortedCopy(plan.skipped))
	})
	t.Run("node below the end of the window", func(t *testing.T) {
		_, _, err := s.appendWallets("mainnet", "cosmos", []int64{1}, fake.serve(t, "119"), scan, build, lo, days, ends)
		require.ErrorContains(t, err, "the node serves height 119, below the end of the window at 120")
	})
	t.Run("rates missing", func(t *testing.T) {
		_, _, err := s.appendWallets("mainnet", "cosmos", []int64{1}, node, scan, build, lo, days, []heightTime{{Height: 121}})
		require.ErrorContains(t, err, "no validator rates are recorded at height 121")
	})
}

func TestAppendFinishBelowTipPostgres(t *testing.T) {
	database := appendTestDB(t)
	s := &Server{db: database, native: DefaultNativeAsset}
	for _, sql := range []string{
		"CREATE TEMP TABLE chains (id bigint, chain_id text)",
		"CREATE TEMP TABLE tax_ledger_scans (chain text PRIMARY KEY, fee_grants_from bigint, fee_grants_to bigint)",
		"INSERT INTO chains VALUES (1, 'cosmoshub-4')",
		"INSERT INTO tax_ledger_scans VALUES ('mainnet', 100, 130)",
		"UPDATE blocks SET time_stamp = timestamptz '2025-03-01 00:30:00+00' + (height - 100) * interval '1 hour'",
		"INSERT INTO tax_balance_builds (chain, from_day, to_day, building_from, building_to) VALUES ('mainnet', '2025-02-01', '2025-02-28', '2025-03-01', '2025-03-01')",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	fake := &appendTestNode{heights: map[string]bool{}}
	day := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)

	err := s.AppendBalanceDays("mainnet", "cosmos", fake.serve(t, "119"), day.AddDate(0, 0, 2), 1, t.Logf)
	require.ErrorContains(t, err, "the node serves height 119, below the end of the unfinished build at 123")
	var rows int64
	require.NoError(t, database.Raw("SELECT count(*) FROM tax_balance_days").Scan(&rows).Error)
	require.Zero(t, rows, "nothing is stored as not reached")
	var build BalanceBuild
	require.NoError(t, buildFields(database).Where("chain = ?", "mainnet").First(&build).Error)
	require.NotNil(t, build.BuildingFrom, "the build stays unfinished")
	require.True(t, build.ToDay.Equal(day.AddDate(0, 0, -1)))

	require.NoError(t, s.finishReached("mainnet", fake.serve(t, "123"), day))
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func testRate(t *testing.T, tokens, shares string) validatorRate {
	t.Helper()
	tk, err := parseInt(tokens)
	require.NoError(t, err)
	sh, err := decimal.NewFromString(shares)
	require.NoError(t, err)
	return validatorRate{Tokens: tk, Shares: sh}
}

func TestStakeShown(t *testing.T) {
	v := "cosmosvaloper1x"
	dec := func(s string) decimal.Decimal { return decimal.RequireFromString(s) }
	samples := func(rates ...[2]string) []rateSample {
		var out []rateSample
		for i, r := range rates {
			out = append(out, rateSample{int64(100 + 10*i), testRate(t, r[0], r[1])})
		}
		return out
	}
	tenth := samples([2]string{"1000", "1000"}, [2]string{"1001", "1000"})

	amt, moved := stakeShown(v, dec("999"), tenth)
	require.False(t, moved, "999.999 tokens still show as 999")
	require.Equal(t, "999", amt.String())

	_, moved = stakeShown(v, dec("1000"), tenth)
	require.True(t, moved, "1000 shares go from 1000 to 1001 tokens, one uatom")

	amt, moved = stakeShown(v, dec("0.5"), samples([2]string{"100", "100"}, [2]string{"99", "100"}))
	require.False(t, moved)
	require.Equal(t, "0", amt.String(), "an emptied delegation stays empty")

	// A drop of a millionth over several days moves 1,000,000 shares by one
	// uatom on the last day only.
	drift := samples([2]string{"1000000", "1000000"}, [2]string{"1000000", "1000000"}, [2]string{"999999", "1000000"})
	_, moved = stakeShown(v, dec("1000000"), drift)
	require.True(t, moved)
	amt, moved = stakeShown(v, dec("999.5"), drift)
	require.False(t, moved, "999.5 and 999.499 both show as 999")
	require.Equal(t, "999", amt.String())

	// The figure is what the walk's rate book shows, rounding included.
	odd := samples([2]string{"3", "7"}, [2]string{"300000001", "700000000"})
	for _, sh := range []string{"7", "700", "7000000", "1234567.891"} {
		book := rateBook{unit: map[string]bool{}, samples: map[string][]rateSample{v: odd}, slashes: map[string][]ledgerSlash{}, unread: map[rateRead]bool{}, absent: map[rateRead]bool{}}
		first, _, err := book.shown(v, 100, shareSpan{dec(sh), dec(sh)})
		require.NoError(t, err)
		last, _, err := book.shown(v, 110, shareSpan{dec(sh), dec(sh)})
		require.NoError(t, err)
		amt, moved := stakeShown(v, dec(sh), odd)
		require.Equal(t, first.Cmp(last) != 0, moved, sh)
		if !moved {
			require.Equal(t, first.String(), amt.String(), sh)
		}
	}
}

func TestStakeValidators(t *testing.T) {
	ok, gone, unit, slashedLater, missing, empty, absent := "v-ok", "v-gone", "v-unit", "v-slashed", "v-missing", "v-empty", "v-absent"
	changed := map[string]bool{ok: true, gone: true, unit: true, slashedLater: true, missing: true, empty: true, absent: true}
	heights := []int64{100, 110, 125}
	rates := map[string]map[int64]validatorRate{}
	for v := range changed {
		rates[v] = map[int64]validatorRate{100: testRate(t, "100", "100"), 110: testRate(t, "99", "100")}
	}
	delete(rates[missing], 110)
	rates[empty][110] = testRate(t, "0", "0")
	tip := map[string]validatorRate{}
	for v := range changed {
		tip[v] = testRate(t, "98", "100")
	}
	delete(tip, gone)
	tip[unit] = testRate(t, "100", "100")
	narrow, whole := stakeValidators(changed, map[string]bool{slashedLater: true}, rates, heights, 125, tip, map[AbsentAt]bool{{absent, 110}: true})
	require.Equal(t, map[string]string{
		gone:         "not a validator at the tip",
		unit:         "one token per share at the tip",
		slashedLater: "slashed after the window",
		missing:      "rate not recorded at every day end",
		empty:        "no delegator shares at a day end",
		absent:       "proved absent at a day end",
	}, whole)
	require.Len(t, narrow, 1)
	require.Equal(t, []rateSample{{100, rates[ok][100]}, {110, rates[ok][110]}, {125, tip[ok]}}, narrow[ok], "the tip's rate comes from the node")
}

func TestStakeStoredReason(t *testing.T) {
	v, w := "v1", "v2"
	row := func(h string) storedStake { return storedStake{Found: true, Holdings: h} }
	n := big.NewInt
	require.Equal(t, "", stakeStoredReason(row(`{"delegations":{"v1":"5","v2":"7"}}`), []stakeAmount{{v, n(5)}, {w, n(7)}}, nil))
	require.Equal(t, "stored stake differs", stakeStoredReason(row(`{"delegations":{"v1":"5","v2":"7"}}`), []stakeAmount{{v, n(5)}, {w, n(8)}}, nil), "one validator of several")
	require.Equal(t, "", stakeStoredReason(row(`{"unbonding":{"v1":"5"}}`), []stakeAmount{{v, nil}, {w, n(0)}}, nil))
	require.Equal(t, "stored stake differs", stakeStoredReason(row(`{"delegations":{"v1":"5"}}`), []stakeAmount{{v, nil}}, nil))
	require.Equal(t, "stored stake differs", stakeStoredReason(row(`{}`), []stakeAmount{{v, n(5)}}, nil))
	require.Equal(t, "stored day is bounded", stakeStoredReason(row(`{"delegations":{"v1":"5"},"unbonding_error":{"v1":"1"}}`), []stakeAmount{{v, n(5)}}, nil))
	require.Equal(t, "no stored day before the new days", stakeStoredReason(storedStake{}, nil, nil))
	require.Equal(t, "rows already stored in the new days", stakeStoredReason(storedStake{Found: true, Inside: true, Holdings: `{}`}, nil, nil))
	require.Equal(t, "last stored day not built", stakeStoredReason(storedStake{Found: true, Status: balanceIncompleteS, Holdings: `{}`}, nil, nil))

	// Unbonding from, or a delegation on, another validator slashed after the
	// window: the rebuild walks back across that slash, which can bound the
	// entry, so the row is not left in force.
	later := map[string]bool{"v3": true}
	require.Equal(t, stakeSlashedAfter, stakeStoredReason(row(`{"delegations":{"v1":"9"},"unbonding":{"v3":"500"}}`), []stakeAmount{{v, n(9)}}, later))
	require.Equal(t, stakeSlashedAfter, stakeStoredReason(row(`{"delegations":{"v1":"9","v3":"4"}}`), []stakeAmount{{v, n(9)}}, later))
	require.Equal(t, "", stakeStoredReason(row(`{"delegations":{"v1":"9"},"unbonding":{"v2":"500"}}`), []stakeAmount{{v, n(9)}}, later))
}

func TestTransientReadError(t *testing.T) {
	timeout := &url.Error{Op: "Get", URL: "http://node/x", Err: context.DeadlineExceeded}
	require.True(t, transientReadError(fmt.Errorf("anchor state at height 1: bank balances: %w", timeout)))
	require.True(t, transientReadError(fmt.Errorf("x: %w", &servicehttp.StatusError{Code: 503})))
	require.True(t, transientReadError(&servicehttp.StatusError{Code: 429}))
	require.True(t, transientReadError(&servicehttp.StatusError{Code: 408}))
	require.False(t, transientReadError(&servicehttp.StatusError{Code: 400}))
	require.True(t, transientReadError(fmt.Errorf("x: %w", io.EOF)), "a 200 that closed before its body")
	refused := &url.Error{Op: "Get", URL: "http://node/x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	require.True(t, transientReadError(refused))
	untrusted := &url.Error{Op: "Get", URL: "https://node/x", Err: x509.UnknownAuthorityError{}}
	require.False(t, transientReadError(untrusted), "a certificate the client refuses stays refused")
	require.False(t, transientReadError(errors.New("rebuilt shares go below zero")))
}

func TestAppendEachResumesPostgres(t *testing.T) {
	database := balanceDaysTestDB(t)
	require.NoError(t, database.Exec("CREATE TEMP TABLE tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))").Error)
	s := &Server{db: database}
	waits := appendRetryWaits
	appendRetryWaits = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { appendRetryWaits = waits })
	to := time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC)
	wallets := []string{"a", "b", "c", "d"}
	timeout := &url.Error{Op: "Get", URL: "http://node/x", Err: context.DeadlineExceeded}

	var mu sync.Mutex
	calls := map[string]int{}
	// b times out once and then succeeds; c always times out; d fails for
	// good on its first try.
	build := func(a string, mark func(*gorm.DB) error) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		calls[a]++
		switch {
		case a == "b" && calls[a] == 1, a == "c":
			return 0, timeout
		case a == "d":
			return 0, errors.New("rebuilt shares go below zero")
		}
		return 1, database.Transaction(mark)
	}
	stored, err := s.appendEach("mainnet", wallets, to, 2, nil, build, t.Logf)
	require.Error(t, err)
	require.Equal(t, 2, stored)
	require.Equal(t, map[string]int{"a": 1, "b": 2, "c": 3, "d": 1}, calls, "only a read that may succeed later is retried, and every wallet is tried")

	var done []string
	require.NoError(t, database.Model(&BalanceAppended{}).Where("chain = 'mainnet'").Order("address").Pluck("address", &done).Error)
	require.Equal(t, []string{"a", "b"}, done)

	// A rerun of the same days rebuilds only the wallets that failed.
	calls = map[string]int{}
	_, err = s.appendEach("mainnet", wallets, to, 2, nil, func(a string, mark func(*gorm.DB) error) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		calls[a]++
		return 1, database.Transaction(mark)
	}, t.Logf)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"c": 1, "d": 1}, calls)

	// A record from another append's days is not a reason to skip.
	calls = map[string]int{}
	_, err = s.appendEach("mainnet", wallets, to.AddDate(0, 0, 1), 1, nil, func(a string, mark func(*gorm.DB) error) (int, error) {
		calls[a]++
		return 0, database.Transaction(mark)
	}, t.Logf)
	require.NoError(t, err)
	require.Len(t, calls, 4)
}

func TestShareRecordsNamedFrom(t *testing.T) {
	for _, chain := range []string{apiMainnet, apiCosmoshub, apiHubChainID} {
		require.Equal(t, int64(hubStakingDelegatorFrom), shareRecordsNamedFrom(chain), chain)
	}
	require.Zero(t, shareRecordsNamedFrom("testnet"), "the testnet names share records throughout")
}

// Which unchanged stakers are rebuilt anyway. A 32-byte account is checked by
// its stake like any other once the window lies where every message that
// moves a share record names it, whether it is a share record, an interchain
// account or a contract.
func TestStakerKeptWhy(t *testing.T) {
	cut := int64(hubStakingDelegatorFrom)
	plain := testAddress(t, 1)
	record := testRecord(t, "170001")
	ica := testAccount(t, "cosmos", 9, 32)
	contract := testLongAddress(t, 7)
	holes := map[string]bool{testAddress(t, 2): true, testLongAddress(t, 3): true}
	day := int64(29_000_000)
	for _, tc := range []struct {
		name, chain, addr string
		lo                int64
		want              string
	}{
		{"20-byte wallet", "mainnet", plain, day, ""},
		{"share record on an ordinary day", "mainnet", record, day, ""},
		{"interchain account on an ordinary day", "mainnet", ica, day, ""},
		{"contract on an ordinary day", apiHubChainID, contract, day, ""},
		{"share record, window from two blocks below lo at the cutoff", "mainnet", record, cut + 2, ""},
		{"share record, window one block below the cutoff", "mainnet", record, cut + 1, stakeRecordUnnamed},
		{"interchain account before records were named", "mainnet", ica, cut - 1000, stakeRecordUnnamed},
		{"20-byte wallet before records were named", "mainnet", plain, cut - 1000, ""},
		{"32-byte account on the testnet", "testnet", record, 10, ""},
		{"20-byte wallet named by a later hole", "mainnet", testAddress(t, 2), day, "named by an index hole after the window"},
		{"32-byte account named by a later hole", "mainnet", testLongAddress(t, 3), day, "named by an index hole after the window"},
		{"32-byte account named by a later hole before the cutoff", "mainnet", testLongAddress(t, 3), cut, stakeRecordUnnamed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, stakerKeptWhy(tc.chain, tc.lo, tc.addr, holes))
		})
	}
}

// Above the cutoff a share record with no event in the window walks back
// exactly as a 20-byte wallet with the same holdings does: its anchor's
// shares at the rate of each day end, which is what the stake check compares
// with its stored row. Below the cutoff the record is refused while the
// 20-byte wallet is answered, which is why the rule stays there.
func TestWalkBackUnnamedLongAccountMatchesPlainWallet(t *testing.T) {
	val := testAccount(t, "cosmosvaloper", 7, 20)
	plain := testAccount(t, "cosmos", 3, 20)
	walk := func(addr string, cut int64, heights []int64) (map[int64]ledgerHoldings, error) {
		in := shareRecordInput(addr, val, "600", nil)
		in.Anchor.Bank["uatom"] = big.NewInt(5)
		in.Anchor.Rates[val] = rate(1001, 1000)
		in.Samples = map[string][]rateSample{val: {{60, rate(1000, 1000)}, {80, rate(1001, 1000)}}}
		in.RecordsNamedFrom = cut
		return walkBack(in, heights)
	}
	heights := []int64{80, 60}
	for _, long := range []string{testRecord(t, "42"), testAccount(t, "cosmos", 9, 32)} {
		want, err := walk(plain, 50, heights)
		require.NoError(t, err)
		got, err := walk(long, 50, heights)
		require.NoError(t, err)
		for _, h := range heights {
			require.Equal(t, fmt.Sprint(want[h].Delegations), fmt.Sprint(got[h].Delegations), "h%d", h)
			require.Equal(t, fmt.Sprint(want[h].Liquid), fmt.Sprint(got[h].Liquid), "h%d", h)
			require.Empty(t, got[h].DelegationError, "h%d", h)
		}
		require.Equal(t, int64(600), got[60].Delegations[val].Int64())
		require.Equal(t, int64(600), got[80].Delegations[val].Int64(), "600 shares at 1.001 still show 600")
	}
	_, err := walk(testRecord(t, "42"), 70, heights)
	var unk ledgerUnknown
	require.ErrorAs(t, err, &unk, "a share record walked below the cutoff is refused")
	_, err = walk(plain, 70, heights)
	require.NoError(t, err)
}

func TestAppendPlanSummaryCountsLongSkipped(t *testing.T) {
	plan := appendPlan{
		skipped: sortedCopy([]string{testAddress(t, 1), testRecord(t, "42"), testLongAddress(t, 5)}),
		counts:  []appendCount{{"named by an event, fee or grant", 2}},
	}
	require.Equal(t, sortedCopy([]string{testRecord(t, "42"), testLongAddress(t, 5)}), plan.skippedLong())
	require.Equal(t, "named by an event, fee or grant 2, stakers skipped with an unchanged stake 3 (32-byte accounts 2)", plan.summary())
	require.Empty(t, appendPlan{}.skippedLong())
}
