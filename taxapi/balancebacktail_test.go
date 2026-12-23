package taxapi

import (
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// makeHeavy has addr name more event attribute rows than one walk loads.
func makeHeavy(t *testing.T, sc *segScenario, addr string) {
	t.Helper()
	require.NoError(t, sc.s.db.Exec("INSERT INTO message_event_attributes (value) SELECT ? FROM generate_series(1, ?)", addr, ledgerHeavyRows+1).Error)
}

func tailRows(t *testing.T, sc *segScenario) map[string]string {
	t.Helper()
	var rows []BalanceBackTail
	require.NoError(t, sc.s.db.Where("chain = ?", segChain).Find(&rows).Error)
	out := map[string]string{}
	for _, r := range rows {
		out[r.Address] = r.Kind + "/" + r.Failed
	}
	return out
}

// A heavy wallet and the wallets walked past the per-wallet limit are left
// to the tail queue: nothing is stored for them in the new days and the
// built span does not take the days. The hourly append runs while they
// wait. The tail, stopped after one wallet and resumed, builds each once,
// then the built span takes the days, and everything ends as a build with
// no limit whose tail ran right after its main pass.
func TestBackwardBuildTailQueuePostgres(t *testing.T) {
	a := newBackScenario(t)
	ref := newBackScenario(t)
	heavy := a.wallets[1]
	for _, sc := range []*segScenario{a, ref} {
		makeHeavy(t, sc, heavy)
	}
	before := backRows(t, a)

	// Main pass with a limit no walk can meet.
	a.s.SetBackwardWalletLimit(time.Nanosecond)
	require.NoError(t, a.s.BuildBalanceDays(segChain, "cosmos", a.node, backDay(2), backDay(3), 2, 2, t.Logf))
	require.Equal(t, before, backRows(t, a), "nothing is stored for a tail wallet")
	// Every listed address with a row on the built span's first day: the
	// scenario's wallets and the share record accounts.
	tail := tailRows(t, a)
	require.GreaterOrEqual(t, len(tail), len(a.wallets))
	var all []string
	for w, kind := range tail {
		want := backTailSlow + "/"
		if w == heavy {
			want = backTailHeavy + "/"
		}
		require.Equal(t, want, kind)
		all = append(all, w)
	}
	for _, w := range a.wallets {
		require.Contains(t, tail, w)
	}
	build, err := a.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.True(t, build.FromDay.Equal(backDay(4)), "the built span waits for the tail")
	var bb BalanceBackBuild
	require.NoError(t, a.s.db.Where("chain = ?", segChain).First(&bb).Error)
	require.True(t, bb.Swept)

	// Run again, the main pass is done and only says the tail waits.
	require.NoError(t, a.s.BuildBalanceDays(segChain, "cosmos", a.node, backDay(2), backDay(3), 2, 2, t.Logf))
	require.Equal(t, before, backRows(t, a))

	// The append goes on while the tail waits.
	require.NoError(t, a.s.AppendBalanceDays(segChain, "cosmos", a.node, backDay(6), 2, t.Logf))
	build, err = a.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.True(t, build.FromDay.Equal(backDay(4)) && build.ToDay.Equal(backDay(6)), "the append extended the built span")

	// The tail, stopped after its first wallet, then resumed.
	var first, second []string
	a.s.backBuildHook = func(addr string) error {
		first = append(first, addr)
		return errStopBack
	}
	require.ErrorIs(t, a.s.BuildBalanceDaysBackwardTail(segChain, a.node, 2000, 8, 2, t.Logf), errStopBack)
	require.Equal(t, []string{heavy}, first, "the heavy wallets walk first")
	require.Len(t, tailRows(t, a), len(all)-1)
	build, err = a.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.True(t, build.FromDay.Equal(backDay(4)), "a stopped tail does not join")
	a.s.backBuildHook = func(addr string) error {
		second = append(second, addr)
		return nil
	}
	require.NoError(t, a.s.BuildBalanceDaysBackwardTail(segChain, a.node, 2000, 8, 2, t.Logf))
	require.NotContains(t, second, heavy, "a built tail wallet is not built again")
	got := append(append([]string{}, first...), second...)
	sort.Strings(got)
	sort.Strings(all)
	require.Equal(t, all, got, "the tail built each wallet once")

	// The reference: no limit, so only the heavy wallet waits; its tail runs
	// straight after, then the append.
	require.NoError(t, ref.s.BuildBalanceDays(segChain, "cosmos", ref.node, backDay(2), backDay(3), 2000, 2, t.Logf))
	require.Equal(t, map[string]string{heavy: backTailHeavy + "/"}, tailRows(t, ref))
	require.NoError(t, ref.s.BuildBalanceDaysBackwardTail(segChain, ref.node, 2000, 8, 2, t.Logf))
	require.NoError(t, ref.s.AppendBalanceDays(segChain, "cosmos", ref.node, backDay(6), 2, t.Logf))
	require.Equal(t, backRows(t, ref), backRows(t, a), "the tail ends as the build with no limit")

	// The heavy wallet's new days are what the segmented walk gives.
	days, ends := spanDays(t, ref, backDay(2), backDay(3))
	seg, deferRows, err := ref.s.walletDayChange(segChain, ref.ids, ref.node, heavy, days, ends)
	require.NoError(t, err)
	require.Zero(t, deferRows)
	require.NotEmpty(t, seg)
	stored := storedDays(t, ref.s.db, heavy)
	require.Equal(t, "2025-03-02", stored[0][:10], "the heavy wallet has its new days")

	for _, sc := range []*segScenario{a, ref} {
		build, err := sc.s.balanceBuild(segChain)
		require.NoError(t, err)
		require.True(t, build.FromDay.Equal(backDay(2)) && build.ToDay.Equal(backDay(6)))
		for _, m := range []any{&BalanceBackBuild{}, &BalanceBackBuilt{}, &BalanceBackTail{}} {
			var left int64
			require.NoError(t, sc.s.db.Model(m).Count(&left).Error)
			require.Zero(t, left)
		}
	}
}

// The tail waits for the main pass.
func TestBackwardTailWaitsForMainPassPostgres(t *testing.T) {
	sc := newBackScenario(t)
	require.ErrorContains(t, sc.s.BuildBalanceDaysBackwardTail(segChain, sc.node, 2000, 8, 2, t.Logf), "no backward build")
	sc.s.backBuildHook = func(string) error { return errStopBack }
	require.ErrorIs(t, sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, backDay(2), backDay(3), 2, 1, t.Logf), errStopBack)
	sc.s.backBuildHook = nil
	require.ErrorContains(t, sc.s.BuildBalanceDaysBackwardTail(segChain, sc.node, 2000, 8, 2, t.Logf), "main pass is not done")
}

// The dry run counts the tail wallets of a main pass with a limit apart, and
// in the tail mode walks them as the tail does and compares them.
func TestDryRunWalkBackTailPostgres(t *testing.T) {
	sc := newBackScenario(t)
	heavy := sc.wallets[1]
	makeHeavy(t, sc, heavy)
	before := backRows(t, sc)
	res, err := sc.s.DryRunWalkBack(segChain, sc.node, backDay(1), backDay(4), sc.wallets, 2, t.TempDir()+"/limit", WalkBackOptions{Limit: time.Nanosecond}, t.Logf)
	require.NoError(t, err)
	require.Equal(t, 1, res.TailHeavy, "%+v", res)
	require.Equal(t, len(sc.wallets)-1, res.TailSlow, "%+v", res)
	require.Zero(t, res.Identical+res.Differs+res.Errors, "%+v", res)

	res, err = sc.s.DryRunWalkBack(segChain, sc.node, backDay(1), backDay(4), sc.wallets, 2, t.TempDir()+"/tail", WalkBackOptions{Tail: true, Group: 8}, t.Logf)
	require.NoError(t, err)
	require.Zero(t, res.Errors+res.Differs+res.TailHeavy+res.TailSlow, "%+v", res)
	require.Equal(t, len(sc.wallets), res.Identical+res.BoundOnly+res.WithinBound, "%+v", res)

	res, err = sc.s.DryRunWalkBack(segChain, sc.node, backDay(1), backDay(4), sc.wallets, 2, t.TempDir()+"/plain", WalkBackOptions{}, t.Logf)
	require.NoError(t, err)
	require.Equal(t, len(sc.wallets)-1, res.Identical, "%+v", res)
	require.Equal(t, 1, res.TailHeavy, "a main pass leaves a heavy wallet to the tail with no limit too: %+v", res)
	require.Equal(t, before, backRows(t, sc), "the dry runs wrote nothing")
}

// A wallet walked within the limit is walked through its own deadline-bound
// reader and stores what a walk with no limit stores.
func TestBackwardBuildWithinLimitPostgres(t *testing.T) {
	a := newBackScenario(t)
	ref := newBackScenario(t)
	a.s.SetBackwardWalletLimit(time.Hour)
	walked := BackwardProgress()
	require.NoError(t, a.s.BuildBalanceDays(segChain, "cosmos", a.node, backDay(1), backDay(3), 2000, 2, t.Logf))
	require.NoError(t, ref.s.BuildBalanceDays(segChain, "cosmos", ref.node, backDay(1), backDay(3), 2000, 2, t.Logf))
	require.Empty(t, tailRows(t, a))
	require.GreaterOrEqual(t, BackwardProgress()-walked, int64(len(a.wallets)), "the heartbeat counts every walked address")
	require.Equal(t, backRows(t, ref), backRows(t, a))
	build, err := a.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.True(t, build.FromDay.Equal(backDay(1)))
}
