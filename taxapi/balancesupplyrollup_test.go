package taxapi

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"
)

func rollupDay(n int) time.Time { return time.Date(2025, 3, n, 0, 0, 0, 0, time.UTC) }

func rollupRow(t *testing.T, addr string, day int, status string, h storedHoldings) BalanceDay {
	t.Helper()
	b, err := json.Marshal(h)
	require.NoError(t, err)
	return BalanceDay{Chain: "mainnet", Address: addr, Day: rollupDay(day), Height: int64(day), Status: status, Holdings: string(b)}
}

// expectedRollup sums, for day, every wallet's latest row on or before it,
// the definition the rollup must match.
func expectedRollup(t *testing.T, rows []BalanceDay, consensus map[string]bool, day time.Time) BalanceSupplyDay {
	t.Helper()
	latest := map[string]BalanceDay{}
	for _, r := range rows {
		if r.Day.After(day) {
			continue
		}
		if cur, ok := latest[r.Address]; !ok || r.Day.After(cur.Day) {
			latest[r.Address] = r
		}
	}
	total := newSupplyTotals()
	for a, r := range latest {
		total.wallets++
		require.NoError(t, total.add("mainnet", r, consensus[a], 1))
	}
	out, err := total.row("mainnet", day, consensusDigest(consensus))
	require.NoError(t, err)
	return out
}

func sameRollup(t *testing.T, want, got BalanceSupplyDay) {
	t.Helper()
	want.ComputedAt, got.ComputedAt = time.Time{}, time.Time{}
	require.True(t, want.Day.Equal(got.Day), "day %s against %s", got.Day, want.Day)
	want.Day, got.Day = time.Time{}, time.Time{}
	var ws, gs, wl, gl map[string]any
	require.NoError(t, json.Unmarshal([]byte(want.Statuses), &ws))
	require.NoError(t, json.Unmarshal([]byte(got.Statuses), &gs))
	require.NoError(t, json.Unmarshal([]byte(want.Liquid), &wl))
	require.NoError(t, json.Unmarshal([]byte(got.Liquid), &gl))
	require.Equal(t, ws, gs)
	require.Equal(t, wl, gl)
	want.Statuses, got.Statuses, want.Liquid, got.Liquid = "", "", "", ""
	require.Equal(t, want, got)
}

func TestSupplyRollupPostgres(t *testing.T) {
	database := balanceDaysTestDB(t)
	require.NoError(t, database.Exec("CREATE TEMP TABLE IF NOT EXISTS tax_validator_consensus (cons_address text PRIMARY KEY, operator text)").Error)
	s := &Server{db: database}

	a, b, d, e := testAddress(t, 1), testAddress(t, 2), testAddress(t, 4), testAddress(t, 5)
	cons := testAddress(t, 3)
	raw := make([]byte, 20)
	raw[0] = 3
	valcons, err := bech32.ConvertAndEncode("cosmosvalcons", raw)
	require.NoError(t, err)
	require.NoError(t, database.Create(&ValidatorConsensus{ConsAddress: valcons, Operator: "op"}).Error)
	module := FilteredModuleAddress("mainnet", moduleFeeMarketCollector)
	require.NotEmpty(t, module)
	consensus := map[string]bool{cons: true}

	rows := []BalanceDay{
		rollupRow(t, a, 1, "", storedHoldings{Liquid: map[string]string{"uatom": "100"}, Delegations: map[string]string{"v1": "50"}}),
		rollupRow(t, a, 3, "", storedHoldings{Liquid: map[string]string{"uatom": "70"}}),
		rollupRow(t, b, 2, balanceIncompleteS, storedHoldings{Liquid: map[string]string{"uatom": "1"}}),
		rollupRow(t, b, 4, "", storedHoldings{Liquid: map[string]string{"uatom": "5", "ibc/X": "9"}}),
		rollupRow(t, cons, 1, "", storedHoldings{Liquid: map[string]string{"uatom": "1000"}}),
		rollupRow(t, module, 1, "", storedHoldings{Liquid: map[string]string{"uatom": "77"}}),
		rollupRow(t, d, 5, "", storedHoldings{Unbonding: map[string]string{"v1": "3"}, DelegationError: map[string]string{"v2": "2"}, UnbondingError: map[string]string{"v3": "4"}}),
	}
	// Enough wallets that the table spans several pages, each read in
	// its own statement.
	for i := 0; i < 400; i++ {
		data := make([]byte, 20)
		data[0], data[1], data[2] = 0xee, byte(i>>8), byte(i)
		f, err := bech32.ConvertAndEncode("cosmos", data)
		require.NoError(t, err)
		rows = append(rows,
			rollupRow(t, f, 1+i%3, "", storedHoldings{Liquid: map[string]string{"uatom": "1", "ibc/0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF": "2"}}),
			rollupRow(t, f, 4, "", storedHoldings{Delegations: map[string]string{"v1": "3"}}))
	}
	require.NoError(t, database.CreateInBatches(&rows, 500).Error)
	from, to := rollupDay(1), rollupDay(5)
	require.NoError(t, database.Create(&BalanceBuild{Chain: "mainnet", FromDay: &from, ToDay: &to, UpdatedAt: time.Now().UTC()}).Error)

	// Without a rollup the append stores none and says why.
	got, why, err := s.appendSupplyRows("mainnet", []string{a}, rollupDay(6), rollupDay(6))
	require.NoError(t, err)
	require.Empty(t, got)
	require.Contains(t, why, "no supply rollup")

	// One page per statement and one statement for all give the same days.
	dry, err := s.BackfillSupplyRollup("mainnet", 1000, false, t.Logf)
	require.NoError(t, err)
	require.Equal(t, 2, dry.Statements)
	require.EqualValues(t, len(rows), dry.Rows)
	// A wait before each statement (the quiet minutes) changes nothing stored.
	waits := 0
	SupplyBackfillWait = func() { waits++ }
	out, err := s.BackfillSupplyRollup("mainnet", 1, true, t.Logf)
	SupplyBackfillWait = nil
	require.NoError(t, err)
	require.True(t, out.Written)
	require.Equal(t, 2*int(out.Pages), out.Statements)
	require.Equal(t, out.Statements, waits)
	require.Equal(t, 5, out.Days)
	require.EqualValues(t, 405, out.Wallets)
	require.Greater(t, out.Pages, int64(3))
	for n := 1; n <= 5; n++ {
		stored, ok, err := s.SupplyRollupDay("mainnet", rollupDay(n))
		require.NoError(t, err)
		require.True(t, ok)
		sameRollup(t, expectedRollup(t, rows, consensus, rollupDay(n)), stored)
	}
	last, _, err := s.SupplyRollupDay("mainnet", rollupDay(5))
	require.NoError(t, err)
	var liquid map[string]string
	require.NoError(t, json.Unmarshal([]byte(last.Liquid), &liquid))
	require.Equal(t, map[string]string{"uatom": "75", "ibc/X": "9"}, liquid)
	require.Equal(t, "1200", last.Delegated)
	require.Equal(t, "3", last.Unbonding)
	var st map[string]int64
	require.NoError(t, json.Unmarshal([]byte(last.Statuses), &st))
	require.Equal(t, map[string]int64{"": 403, "filtered_module": 1, closingConsensus: 1}, st)
	day2, _, err := s.SupplyRollupDay("mainnet", rollupDay(2))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(day2.Statuses), &st))
	require.Equal(t, map[string]int64{"": 1 + 267, balanceIncompleteS: 1, "filtered_module": 1, closingConsensus: 1}, st)

	// An append adds the rebuilt wallets' change to the day before.
	appended := []BalanceDay{
		rollupRow(t, a, 6, "", storedHoldings{}),
		rollupRow(t, e, 7, "", storedHoldings{Liquid: map[string]string{"uatom": "11"}}),
		rollupRow(t, b, 7, balanceNotReached, storedHoldings{}),
	}
	require.NoError(t, database.Create(&appended).Error)
	all := append(append([]BalanceDay(nil), rows...), appended...)
	got, why, err = s.appendSupplyRows("mainnet", []string{e, b, a, d}, rollupDay(6), rollupDay(7))
	require.NoError(t, err)
	require.Empty(t, why)
	require.Len(t, got, 2)
	for i, r := range got {
		sameRollup(t, expectedRollup(t, all, consensus, rollupDay(6+i)), r)
	}
	require.NoError(t, storeSupplyRows(database, got))

	// A rewrite from day 3 drops the rollup from day 3 on, so the next
	// append stores none, and moves the fence.
	var before BalanceSupplyFence
	require.NoError(t, database.Where("chain = ?", "mainnet").Limit(1).Find(&before).Error)
	require.NoError(t, fenceSupplyRollup(database, "mainnet", rollupDay(3)))
	var left int64
	require.NoError(t, database.Model(&BalanceSupplyDay{}).Where("chain = ?", "mainnet").Count(&left).Error)
	require.EqualValues(t, 2, left)
	var after BalanceSupplyFence
	require.NoError(t, database.Where("chain = ?", "mainnet").Limit(1).Find(&after).Error)
	require.True(t, after.ChangedAt.After(before.ChangedAt))
	got, why, err = s.appendSupplyRows("mainnet", []string{a}, rollupDay(8), rollupDay(8))
	require.NoError(t, err)
	require.Empty(t, got)
	require.NotEmpty(t, why)

	// A consensus account recorded after the rollup was summed stops the
	// append from adding to it.
	out, err = s.BackfillSupplyRollup("mainnet", 3, true, t.Logf)
	require.NoError(t, err)
	raw[0] = 9
	more, err := bech32.ConvertAndEncode("cosmosvalcons", raw)
	require.NoError(t, err)
	require.NoError(t, database.Create(&ValidatorConsensus{ConsAddress: more, Operator: "op2"}).Error)
	got, why, err = s.appendSupplyRows("mainnet", []string{a}, rollupDay(6), rollupDay(6))
	require.NoError(t, err)
	require.Empty(t, got)
	require.Contains(t, why, "consensus accounts changed")
}

func TestSupplyDeltasReplaceThePriorRow(t *testing.T) {
	a := testAddress(t, 1)
	prior := rollupRow(t, a, 1, "", storedHoldings{Liquid: map[string]string{"uatom": "10"}})
	next := []BalanceDay{
		rollupRow(t, a, 2, balanceIncompleteS, storedHoldings{Liquid: map[string]string{"uatom": "4"}}),
		rollupRow(t, a, 3, "", storedHoldings{Liquid: map[string]string{"uatom": "6"}}),
	}
	out := map[string]*supplyTotals{}
	require.NoError(t, supplyDeltas("mainnet", false, &prior, next, out))
	d2, d3 := out["2025-03-02"], out["2025-03-03"]
	require.EqualValues(t, 0, d2.wallets)
	require.Equal(t, "-10", d2.liquid["uatom"].String())
	require.Equal(t, map[string]int64{"": -1, balanceIncompleteS: 1}, d2.statuses)
	require.Equal(t, "6", d3.liquid["uatom"].String())
	require.Equal(t, map[string]int64{"": 1, balanceIncompleteS: -1}, d3.statuses)

	// A negative total is refused rather than stored.
	neg := newSupplyTotals()
	require.NoError(t, neg.add("mainnet", prior, false, -1))
	_, err := neg.row("mainnet", rollupDay(1), "")
	require.Error(t, err)
}

func TestSupplyFenceBeforeTablesPostgres(t *testing.T) {
	database := balanceDaysTestDB(t)
	require.NoError(t, fenceSupplyRollup(database, "mainnet", rollupDay(1)))
	var n int64
	require.NoError(t, database.Model(&BalanceSupplyFence{}).Count(&n).Error)
	require.EqualValues(t, 1, n)
	require.NoError(t, database.Exec("DROP TABLE pg_temp.tax_balance_supply_fences").Error)
	var real bool
	require.NoError(t, database.Raw("SELECT to_regclass('tax_balance_supply_fences') IS NOT NULL").Scan(&real).Error)
	if real {
		t.Skip("the scratch database has the rollup tables")
	}
	require.NoError(t, fenceSupplyRollup(database, "mainnet", rollupDay(1)), "no tables, no rollup to drop")
}
