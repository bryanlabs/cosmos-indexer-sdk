package taxapi

import (
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func backDay(n int) time.Time { return time.Date(2025, 3, n, 0, 0, 0, 0, time.UTC) }

// rowsFrom is every wallet's stored rows on or after day.
func rowsFrom(t *testing.T, sc *segScenario, day string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, w := range sc.wallets {
		for _, line := range storedDays(t, sc.s.db, w) {
			if line[:10] >= day {
				out[w] = append(out[w], line)
			}
		}
	}
	return out
}

func backRows(t *testing.T, sc *segScenario) map[string][]string { return rowsFrom(t, sc, "") }

// newBackScenario is the segmented scenario with days 4 and 5 built and the
// append's tables in place, rates sampled at the ends of days 5 and 6.
func newBackScenario(t *testing.T) *segScenario {
	sc := newSegScenario(t)
	db := sc.s.db
	require.NoError(t, db.Exec("CREATE TEMP TABLE tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))").Error)
	_, ends := spanDays(t, sc, backDay(5), backDay(6))
	for _, e := range ends {
		require.NoError(t, db.Exec("INSERT INTO tax_validator_rates VALUES (?, 'v', ?, 1, 1)", segChain, e.Height).Error)
	}
	require.NoError(t, sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, backDay(4), backDay(5), 2000, 2, t.Logf))
	return sc
}

var errStopBack = errors.New("stopped by the test")

// A backward build keeps its own state: stopped part way, the hourly append
// still runs and stores exactly what it stores with no backward build, the
// built rows from the built span on are untouched, and the resumed build
// does not build a finished wallet again and ends as one uninterrupted
// build does.
func TestBackwardBuildBesideAppendPostgres(t *testing.T) {
	a := newBackScenario(t)
	b := newBackScenario(t)
	db := a.s.db
	require.Equal(t, backRows(t, a), backRows(t, b), "the twin scenarios start the same")
	forward := rowsFrom(t, a, "2025-03-04")

	// Stop after two wallets are stored, with batches of two addresses so
	// the cursor moves too.
	var first []string
	a.s.backBuildHook = func(addr string) error {
		first = append(first, addr)
		if len(first) == 2 {
			return errStopBack
		}
		return nil
	}
	err := a.s.BuildBalanceDays(segChain, "cosmos", a.node, backDay(2), backDay(3), 2, 1, t.Logf)
	require.ErrorIs(t, err, errStopBack)
	require.Len(t, first, 2)
	var bb BalanceBackBuild
	require.NoError(t, db.Where("chain = ?", segChain).First(&bb).Error)
	require.True(t, bb.FromDay.Equal(backDay(2)) && bb.ToDay.Equal(backDay(3)))
	build, err := a.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.True(t, build.FromDay.Equal(backDay(4)), "the built span has not taken the unfinished days")
	require.Nil(t, build.BuildingFrom, "the build row carries no backward state")
	require.Equal(t, forward, rowsFrom(t, a, "2025-03-04"), "a stopped backward build leaves the built span as it was")

	// A different backward span is refused while this one is unfinished.
	a.s.backBuildHook = nil
	require.ErrorContains(t, a.s.BuildBalanceDays(segChain, "cosmos", a.node, backDay(3), backDay(3), 2, 1, t.Logf), "unfinished")

	// The hourly append runs while the backward build is unfinished.
	require.NoError(t, a.s.AppendBalanceDays(segChain, "cosmos", a.node, backDay(6), 2, t.Logf))
	require.NoError(t, b.s.AppendBalanceDays(segChain, "cosmos", b.node, backDay(6), 2, t.Logf))
	appended := rowsFrom(t, b, "2025-03-04")
	require.Equal(t, appended, rowsFrom(t, a, "2025-03-04"), "the append stores the same rows beside an unfinished backward build")
	build, err = a.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.True(t, build.ToDay.Equal(backDay(6)))

	// Resumed, no wallet stored before is stored again.
	var second []string
	a.s.backBuildHook = func(addr string) error {
		second = append(second, addr)
		return nil
	}
	require.NoError(t, a.s.BuildBalanceDays(segChain, "cosmos", a.node, backDay(2), backDay(3), 2, 1, t.Logf))
	for _, w := range second {
		require.NotContains(t, first, w, "a finished wallet is not built again")
	}
	require.Equal(t, appended, rowsFrom(t, a, "2025-03-04"), "the built span is unchanged by the backward build")

	// One uninterrupted backward build after the append ends the same.
	var all []string
	b.s.backBuildHook = func(addr string) error {
		all = append(all, addr)
		return nil
	}
	require.NoError(t, b.s.BuildBalanceDays(segChain, "cosmos", b.node, backDay(2), backDay(3), 2000, 2, t.Logf))
	got := append(append([]string{}, first...), second...)
	sort.Strings(got)
	sort.Strings(all)
	require.Equal(t, all, got, "the stopped and resumed build stored each wallet once")
	require.Equal(t, backRows(t, b), backRows(t, a), "the stopped and resumed build ends as one uninterrupted build")
	for _, sc := range []*segScenario{a, b} {
		build, err := sc.s.balanceBuild(segChain)
		require.NoError(t, err)
		require.True(t, build.FromDay.Equal(backDay(2)) && build.ToDay.Equal(backDay(6)))
		var left int64
		require.NoError(t, sc.s.db.Model(&BalanceBackBuild{}).Count(&left).Error)
		require.Zero(t, left)
		require.NoError(t, sc.s.db.Model(&BalanceBackBuilt{}).Count(&left).Error)
		require.Zero(t, left)
	}
	for _, w := range all {
		got := storedDays(t, db, w)
		require.NotEmpty(t, got)
		require.Less(t, got[0][:10], "2025-03-04", "every wallet built has days before the built span")
	}
	require.GreaterOrEqual(t, len(all), len(a.wallets))
}

// A wallet with no row on the built span's first day when the listing
// passes it, and seeded there before the listing ends, is built by the
// sweep.
func TestBackwardBuildSweepsSeededWalletPostgres(t *testing.T) {
	sc := newBackScenario(t)
	ref := newBackScenario(t)
	require.NoError(t, ref.s.BuildBalanceDays(segChain, "cosmos", ref.node, backDay(2), backDay(3), 2000, 1, t.Logf))
	db := sc.s.db
	sorted := append([]string{}, sc.wallets...)
	sort.Strings(sorted)
	seeded := sorted[0]
	kept := storedDays(t, db, seeded)
	require.NoError(t, db.Exec("DELETE FROM tax_balance_days WHERE chain = ? AND address = ?", segChain, seeded).Error)
	days, ends := spanDays(t, sc, backDay(4), backDay(5))
	once := false
	sc.s.backBuildHook = func(addr string) error {
		if once || addr <= seeded {
			return nil
		}
		once = true
		// What a seed run does: it builds the wallet over the built span.
		_, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, seeded, days, ends, nil)
		return err
	}
	require.NoError(t, sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, backDay(2), backDay(3), 2000, 1, t.Logf))
	require.True(t, once)
	got := storedDays(t, db, seeded)
	require.Equal(t, storedDays(t, ref.s.db, seeded), got, "the sweep built the seeded wallet")
	require.Greater(t, len(got), len(kept))
	require.Equal(t, backRows(t, ref), backRows(t, sc))
}

// A heavy wallet the walk cannot build is left as it is, never deferred,
// so its built rows stay.
func TestBackwardBuildKeepsHeavyWalletPostgres(t *testing.T) {
	sc := newBackScenario(t)
	db := sc.s.db
	heavy := sc.wallets[0]
	before := storedDays(t, db, heavy)
	require.NotEmpty(t, before)
	require.NoError(t, db.Exec("INSERT INTO message_event_attributes (value) SELECT ? FROM generate_series(1, ?)", heavy, ledgerHeavyRows+1).Error)
	require.NoError(t, db.Create(&BalanceDeferred{Chain: segChain, Address: heavy, Rows: ledgerHeavyRows + 1}).Error)
	require.NoError(t, sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, backDay(2), backDay(3), 2000, 2, t.Logf))
	require.Equal(t, before, storedDays(t, db, heavy), "the heavy wallet's rows are untouched")
	var deferred int64
	require.NoError(t, db.Model(&BalanceDeferred{}).Count(&deferred).Error)
	require.Equal(t, int64(1), deferred)
	for _, w := range sc.wallets[1:] {
		require.Equal(t, "2025-03-02", storedDays(t, db, w)[0][:10], "the other wallets are built")
	}
}

// The dry run compares rows a partial earlier build left inside the walked
// days with the walk: equal rows count as equal, and a changed one is found.
func TestDryRunWalkBackComparesPriorRowsPostgres(t *testing.T) {
	sc := newBackScenario(t)
	db := sc.s.db
	days, ends := spanDays(t, sc, backDay(2), backDay(3))
	partial := sc.wallets[:4]
	for _, w := range partial {
		_, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, w, days, ends, nil)
		require.NoError(t, err)
	}
	before := backRows(t, sc)
	run := func(name string) WalkBackDryRun {
		res, err := sc.s.DryRunWalkBack(segChain, sc.node, backDay(1), backDay(4), sc.wallets, 2, t.TempDir()+"/"+name, WalkBackOptions{}, t.Logf)
		require.NoError(t, err)
		require.Equal(t, before, backRows(t, sc), "the dry run wrote nothing")
		return res
	}
	res := run("equal")
	require.Equal(t, len(sc.wallets), res.Identical, "%+v", res)
	require.Equal(t, len(partial), res.PriorWallets)
	require.Equal(t, 2*len(partial), res.PriorDays, "days 2 and 3 of each partial wallet")
	require.Zero(t, res.PriorDayDiffers+res.PriorRowDiffers, "%+v", res)

	// A stored row on day 3 that the walk does not give is found.
	w := partial[1]
	require.NoError(t, db.Exec("INSERT INTO tax_balance_days (chain, address, day, height, anchor_height, status, reason, holdings) VALUES (?, ?, ?, 1, 1, '', '', '{}') ON CONFLICT (chain, address, day) DO UPDATE SET holdings = '{}'", segChain, w, backDay(3)).Error)
	before = backRows(t, sc)
	res = run("changed")
	require.Equal(t, 1, res.PriorDayDiffers, "%+v", res)
	require.Equal(t, 1, res.PriorRowDiffers, "%+v", res)
}

// A walk over days 1 to 4 meets a slash it cannot attribute at height 175,
// inside day 4, and refuses every day; the backward walk gives each day what
// a walk to it alone gives, so day 4 is exact again.
func TestBackwardWalkGivesEachDayItsOwnWalkPostgres(t *testing.T) {
	sc := newBackScenario(t)
	days, ends := spanDays(t, sc, backDay(1), backDay(4))
	refined := 0
	for i, w := range sc.wallets {
		plain, _, err := sc.s.walletDayChange(segChain, sc.ids, sc.node, w, days, ends)
		require.NoError(t, err)
		rows, deferRows, err := sc.s.backwardDayChange(segChain, sc.ids, sc.node, w, days, ends)
		require.NoError(t, err)
		require.Zero(t, deferRows)
		inForce := func(rs []BalanceDay, d time.Time) BalanceDay {
			var at BalanceDay
			for _, r := range rs {
				if !r.Day.After(d) {
					at = r
				}
			}
			return at
		}
		for k, d := range days {
			alone, _, err := sc.s.walletDayChange(segChain, sc.ids, sc.node, w, days[k:k+1], ends[k:k+1])
			require.NoError(t, err)
			require.Len(t, alone, 1)
			got := inForce(rows, d)
			require.Equal(t, alone[0].Status, got.Status, "wallet %d day %d", i, k+1)
			require.Equal(t, alone[0].Reason, got.Reason, "wallet %d day %d", i, k+1)
			require.True(t, sameJSON(alone[0].Holdings, got.Holdings), "wallet %d day %d", i, k+1)
		}
		if p, r := inForce(plain, backDay(4)), inForce(rows, backDay(4)); p.Status != r.Status {
			require.NotEmpty(t, p.Status)
			require.Empty(t, r.Status)
			refined++
		}
	}
	require.Equal(t, 1, refined, "the one wallet the slash refuses")
}
