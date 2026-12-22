package taxapi

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The batched stored closing read against the per-wallet read on Postgres:
// the same row in force for every address and day, the same holdings and
// source for every wallet it answers, and the wallets it leaves to the
// per-wallet read left for the reason historicalBalances would not serve them.
func TestStoredFlowClosingsMatchPerWalletPostgres(t *testing.T) {
	database := balanceDaysTestDB(t)
	for _, sql := range []string{
		"CREATE TEMP TABLE chains (id bigint, chain_id text)",
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint, time_stamp timestamptz)",
		"CREATE INDEX ON blocks (chain_id, height)",
		"INSERT INTO chains VALUES (1, 'cosmoshub-4')",
		// One block an hour from Dec 14 00:30 UTC to Dec 18 23:30 UTC.
		"INSERT INTO blocks SELECT h, 1, h, timestamptz '2026-12-14 00:30:00+00' + (h - 100) * interval '1 hour' FROM generate_series(100, 219) h",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	// Never contacted: every wallet the per-wallet read is asked for here is
	// served from its stored row.
	t.Setenv("NODE_REST_API", "http://127.0.0.1:9")
	s := &Server{db: database, native: DefaultNativeAsset}
	chain := apiMainnet
	d := func(m time.Month, day int) time.Time { return time.Date(2026, m, day, 0, 0, 0, 0, time.UTC) }
	closing := d(12, 16)
	from, to := d(12, 1), closing
	require.NoError(t, database.Save(&BalanceBuild{Chain: chain, FromDay: &from, ToDay: &to}).Error)

	module := moduleAccount("distribution")
	w := map[string]string{}
	for i, name := range []string{"none", "incomplete", "zero", "staked_unbonding", "approximate", "over_bound", "pending", "before_span", "zero_liquid_staked", "after_day", "inherits"} {
		w[name] = testAddress(t, byte(i+1))
	}
	w["module"] = module
	row := func(name string, day time.Time, status, holdings string) BalanceDay {
		return BalanceDay{Chain: chain, Address: w[name], Day: day, Height: 1, AnchorHeight: 7, Status: status, Holdings: holdings}
	}
	require.NoError(t, database.Create([]BalanceDay{
		row("incomplete", d(12, 10), balanceIncompleteS, "{}"),
		row("zero", d(12, 5), "", "{}"),
		row("module", d(12, 5), "", `{"liquid":{"uatom":"44"}}`),
		row("staked_unbonding", d(12, 2), "", `{"liquid":{"uatom":"1"}}`),
		row("staked_unbonding", d(12, 16), "", `{"liquid":{"ibc/AB":"9","uatom":"5"},"delegations":{"cosmosvaloper1a":"100","cosmosvaloper1b":"7"},"unbonding":{"cosmosvaloper1a":"3"}}`),
		row("approximate", d(12, 3), "", `{"liquid":{"uatom":"5"},"delegations":{"cosmosvaloper1a":"100"},"delegation_error":{"cosmosvaloper1a":"50"}}`),
		row("over_bound", d(12, 3), "", `{"unbonding":{"cosmosvaloper1a":"100"},"unbonding_error":{"cosmosvaloper1a":"101"}}`),
		row("pending", d(12, 4), balanceReindexPending, "{}"),
		row("before_span", d(11, 20), "", `{"liquid":{"uatom":"3"}}`),
		row("zero_liquid_staked", d(12, 1), "", `{"delegations":{"cosmosvaloper1a":"12"}}`),
		row("after_day", d(12, 17), "", `{"liquid":{"uatom":"8"}}`),
		row("inherits", d(12, 1), "", `{"liquid":{"uatom":"11"}}`),
		row("inherits", d(12, 9), "", `{"liquid":{"uatom":"12"}}`),
	}).Error)

	var addrs []string
	for _, name := range []string{"none", "incomplete", "zero", "module", "staked_unbonding", "approximate", "over_bound", "pending", "before_span", "zero_liquid_staked", "after_day", "inherits"} {
		addrs = append(addrs, w[name])
	}

	// The row in force, address by address, on days before, inside and
	// past the built span.
	build, err := s.balanceBuild(chain)
	require.NoError(t, err)
	for _, day := range []time.Time{d(11, 30), d(12, 1), d(12, 4), d(12, 9), closing, closing.Add(13 * time.Hour), d(12, 17), d(12, 20)} {
		rows, err := s.storedBalanceDays(build, addrs, day)
		require.NoError(t, err)
		for _, a := range addrs {
			want, ok, err := s.storedBalanceDay(build, a, day)
			require.NoError(t, err)
			got, found := rows[a]
			require.Equal(t, ok, found, "%s %s", a, day)
			if ok {
				require.Equal(t, want.Day.Format(apiDateLayout), got.Day.Format(apiDateLayout))
				require.Equal(t, want.Status, got.Status)
				require.True(t, sameJSON(want.Holdings, got.Holdings))
				require.Equal(t, want.AnchorHeight, got.AnchorHeight)
			}
		}
	}

	wantWhy := map[string]string{
		"none": closingNoRow, "incomplete": closingStatusRow, "module": closingFilteredModule,
		"pending": closingReindexPending, "before_span": closingNoRow, "after_day": closingNoRow,
	}
	for _, strict := range []bool{true, false} {
		reads, why, err := s.storedFlowClosings(chain, addrs, closing, strict)
		require.NoError(t, err)
		served := 0
		for i, a := range addrs {
			name := ""
			for k, v := range w {
				if v == a {
					name = k
				}
			}
			label := fmt.Sprintf("%s strict=%v", name, strict)
			require.Equal(t, wantWhy[name], why[i], label)
			if reads[i] == nil {
				require.NotEmpty(t, why[i], label)
				continue
			}
			served++
			h, source, err := s.readFlowHoldingsAt(chain, a, closing, strict)
			require.NoError(t, err, label)
			require.Equal(t, flowHoldingRead{h: h, source: source}, *reads[i], label)
		}
		require.Equal(t, 6, served)
	}
	reads, _, err := s.storedFlowClosings(chain, []string{w["staked_unbonding"]}, closing, true)
	require.NoError(t, err)
	require.Equal(t, "ledger_exact", reads[0].source.Kind)
	require.Equal(t, int64(171), reads[0].source.Height, "the last block of the day")
	require.Equal(t, "5", reads[0].h.Liquid.String())

	// The whole closing read-ahead, stored rows on and off, over the wallets
	// whose per-wallet read needs no live walk.
	var order []*flowWallet
	for _, name := range []string{"zero", "staked_unbonding", "approximate", "over_bound", "pending", "zero_liquid_staked", "inherits"} {
		order = append(order, &flowWallet{Addr: w[name]})
	}
	loader := func(stored bool) *dbFlowLoader {
		l := &dbFlowLoader{s: s, chain: chain, private: true, mu: &sync.Mutex{}, labels: map[string]AddressLabel{}, waits: &flowWaits{}}
		l.pre = newFlowPrefetch(l, 2)
		if !stored {
			l.closingStoredRead = func(a []string, _ time.Time, _ bool) ([]*flowHoldingRead, error) {
				return make([]*flowHoldingRead, len(a)), nil
			}
		}
		return l
	}
	on, off := loader(true), loader(false)
	got, want := readClosingsAt(on, order, closing), readClosingsAt(off, order, closing)
	require.Equal(t, want, got)
	require.Len(t, got, len(order))
	require.Equal(t, int64(6), on.waits.counts[flowCountClosingStored].Load())
	require.Equal(t, int64(1), on.waits.counts[flowCountClosingPerWallet].Load())
	require.Equal(t, int64(len(order)), off.waits.counts[flowCountClosingPerWallet].Load())

	// A day past the built span: only a pending reindex is in force, so
	// nothing is served from stored rows.
	reads, why, err := s.storedFlowClosings(chain, addrs, d(12, 17), true)
	require.NoError(t, err)
	for i := range addrs {
		require.Nil(t, reads[i])
		require.NotEmpty(t, why[i])
	}
}

func readClosingsAt(l *dbFlowLoader, order []*flowWallet, day time.Time) []closingAnswer {
	var out []closingAnswer
	err := l.closingHoldings(order, day, func(i int, h flowHoldings, known bool) error {
		out = append(out, closingAnswer{H: h, Known: known})
		return nil
	})
	if err != nil {
		out = append(out, closingAnswer{Err: err.Error()})
	}
	return out
}

// The live closing check's selection and comparison, run on Postgres
// against stored versions made here, so its own code runs before it reads
// production.
func TestClosingLiveComparisonPostgres(t *testing.T) {
	database := balanceDaysTestDB(t)
	for _, sql := range []string{
		"CREATE TEMP TABLE chains (id bigint, chain_id text)",
		"CREATE TEMP TABLE blocks (id bigint, chain_id bigint, height bigint, time_stamp timestamptz)",
		"INSERT INTO chains VALUES (1, 'cosmoshub-4')",
		"INSERT INTO blocks SELECT h, 1, h, timestamptz '2026-12-14 00:30:00+00' + (h - 100) * interval '1 hour' FROM generate_series(100, 219) h",
		`CREATE TEMP TABLE tax_commission_flow_versions (version text, chain text, validator text, build text NOT NULL,
			private_profile_sha256 text, computed_at timestamptz, run_json jsonb NOT NULL, rows_json jsonb NOT NULL,
			evidence_json jsonb NOT NULL, PRIMARY KEY (version, chain, validator))`,
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	t.Setenv("NODE_REST_API", "http://127.0.0.1:9")
	s := &Server{db: database, native: DefaultNativeAsset}
	chain := apiMainnet
	closing := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.Save(&BalanceBuild{Chain: chain, FromDay: &from, ToDay: &closing}).Error)
	staked, zero, none, other := testAddress(t, 1), testAddress(t, 2), testAddress(t, 3), testAddress(t, 4)
	require.NoError(t, database.Create([]BalanceDay{
		{Chain: chain, Address: staked, Day: closing, Height: 1, AnchorHeight: 7, Holdings: `{"liquid":{"uatom":"5"},"delegations":{"cosmosvaloper1a":"100"},"unbonding":{"cosmosvaloper1a":"3"}}`},
		{Chain: chain, Address: zero, Day: from, Height: 1, AnchorHeight: 7, Holdings: "{}"},
		{Chain: chain, Address: other, Day: from, Height: 1, AnchorHeight: 7, Holdings: `{"liquid":{"uatom":"2"}}`},
	}).Error)

	wallet := func(addr, kind string, height int64, liquid string, staked, unbonding map[string]string) CommissionFlowWalletEvidence {
		return CommissionFlowWalletEvidence{Address: addr, ClosingDay: closing, ClosingSource: CommissionFlowHoldingSource{Kind: kind, Height: height},
			ActualLiquidBase: liquid, ActualStakedBase: staked, ActualUnbondingBase: unbonding}
	}
	version := func(validator string, wallets int, ev ...CommissionFlowWalletEvidence) {
		b, err := json.Marshal(CommissionFlowEvidence{Wallets: ev})
		require.NoError(t, err)
		require.NoError(t, database.Exec("INSERT INTO tax_commission_flow_versions VALUES ('v1', ?, ?, 'b', '', now(), ?, '[]', ?)",
			chain, validator, fmt.Sprintf(`{"Wallets":%d}`, wallets), string(b)).Error)
	}
	version("val-small", 1, wallet(other, "ledger_exact", 171, "2", map[string]string{}, map[string]string{}))
	version("val-in-range", 3,
		wallet(staked, "ledger_exact", 171, "5", map[string]string{"cosmosvaloper1a": "100"}, map[string]string{"cosmosvaloper1a": "3"}),
		// Stored before a later row changed it: counted as differing.
		wallet(zero, "ledger_exact", 171, "7", map[string]string{}, map[string]string{}),
		wallet(none, "archive_exact", 171, "1", map[string]string{}, map[string]string{}))
	version("val-large", 50)

	picked, err := closingLiveValidators(s, "v1", chain, 2, 10, 5)
	require.NoError(t, err)
	require.Equal(t, []string{"val-in-range"}, picked)
	again, err := closingLiveValidators(s, "v1", chain, 1, 100, 5)
	require.NoError(t, err)
	require.Len(t, again, 3)

	out, err := runClosingLive(s, "v1", chain, []string{"val-in-range", "val-small"})
	require.NoError(t, err)
	r := out["validator_1"]
	require.Equal(t, closingLiveResult{Wallets: 3, Served: 2, Declined: map[string]int{closingNoRow: 1}, StoredEqual: 1, StoredDiffers: 1,
		BulkSeconds: r.BulkSeconds, PerWalletSeconds: r.PerWalletSeconds}, *r)
	r = out["validator_2"]
	require.Equal(t, 1, r.StoredEqual)
	require.Zero(t, r.PerWalletMismatch+r.StoredDiffers)

	_, err = runClosingLive(s, "v1", chain, []string{"val-missing"})
	require.Error(t, err)
}
