package taxapi

import (
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// backRef is a backward build of days 2 and 3 one address at a time, and
// the wallets it stored, in the order stored.
func backRef(t *testing.T) (*segScenario, []string) {
	t.Helper()
	ref := newBackScenario(t)
	var stored []string
	ref.s.backBuildHook = func(addr string) error {
		stored = append(stored, addr)
		return nil
	}
	require.NoError(t, ref.s.BuildBalanceDays(segChain, "cosmos", ref.node, backDay(2), backDay(3), 2000, 1, t.Logf))
	ref.s.backBuildHook = nil
	require.NotEmpty(t, stored)
	return ref, stored
}

// buildBack runs a backward build of days 2 and 3 and returns its error, or
// fails the test if it has not ended within limit.
func buildBack(t *testing.T, sc *segScenario, batch, workers int, limit time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, backDay(2), backDay(3), batch, workers, t.Logf)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("the backward build did not end within %s", limit)
		return nil
	}
}

func backCursor(t *testing.T, sc *segScenario) string {
	t.Helper()
	var bb BalanceBackBuild
	require.NoError(t, sc.s.db.Where("chain = ?", segChain).First(&bb).Error)
	return bb.Cursor
}

// A wallet still walking holds only its own worker: every other wallet is
// built meanwhile, pages listed past it included, while the saved cursor
// stays before it. Released, the build ends as a build one address at a
// time does.
func TestBackwardFeedSlowWalletHoldsOnlyItsWorkerPostgres(t *testing.T) {
	ref, want := backRef(t)
	sc := newBackScenario(t)
	sorted := append([]string{}, want...)
	sort.Strings(sorted)
	slow := sorted[0]

	var mu sync.Mutex
	var stored []string
	release := make(chan struct{})
	othersDone := make(chan struct{})
	sc.s.backBuildHook = func(addr string) error {
		mu.Lock()
		stored = append(stored, addr)
		n := len(stored)
		mu.Unlock()
		if n == len(want) {
			close(othersDone)
		}
		if addr == slow {
			<-release
		}
		return nil
	}
	// One address a page, so the slow wallet's page is one of many.
	done := make(chan error, 1)
	go func() {
		done <- sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, backDay(2), backDay(3), 1, 2, t.Logf)
	}()
	select {
	case <-othersDone:
	case err := <-done:
		t.Fatalf("the build ended while a wallet was still walking: %v", err)
	case <-time.After(3 * time.Minute):
		close(release)
		t.Fatal("a wallet still walking held the other workers")
	}
	cursor := backCursor(t, sc)
	require.Less(t, cursor, slow, "no saved cursor passes a wallet still walking")
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Minute):
		t.Fatal("the build did not end once the wallet finished")
	}
	got := append([]string{}, stored...)
	sort.Strings(got)
	require.Equal(t, sorted, got, "each wallet stored once")
	require.Equal(t, backRows(t, ref), backRows(t, sc), "the fed build stores what a build one address at a time stores")
	build, err := sc.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.True(t, build.FromDay.Equal(backDay(2)))
	for _, m := range []any{&BalanceBackBuild{}, &BalanceBackBuilt{}, &BalanceBackTail{}} {
		var left int64
		require.NoError(t, sc.s.db.Model(m).Count(&left).Error)
		require.Zero(t, left)
	}
}

// A wallet that fails stops the build with its error, even when the listing
// waits for room ahead of the saved cursor; no saved cursor passes it, and
// the wallets finished after it keep their markers, so the resumed build
// builds only the rest and ends as one uninterrupted build.
func TestBackwardFeedFailureResumesPostgres(t *testing.T) {
	ref, want := backRef(t)
	sorted := append([]string{}, want...)
	sort.Strings(sorted)
	require.GreaterOrEqual(t, len(sorted), 3)
	for _, ahead := range []int{1, 1000} {
		sc := newBackScenario(t)
		sc.s.SetBackwardFeedAhead(ahead)
		failAt := sorted[len(sorted)/2]
		var mu sync.Mutex
		var first []string
		sc.s.backBuildHook = func(addr string) error {
			mu.Lock()
			first = append(first, addr)
			mu.Unlock()
			if addr == failAt {
				return errStopBack
			}
			return nil
		}
		err := buildBack(t, sc, 1, 3, 3*time.Minute)
		require.ErrorIs(t, err, errStopBack, "feed ahead %d", ahead)
		require.Less(t, backCursor(t, sc), failAt, "feed ahead %d: no saved cursor passes the failed wallet", ahead)
		build, err := sc.s.balanceBuild(segChain)
		require.NoError(t, err)
		require.True(t, build.FromDay.Equal(backDay(4)), "the stopped build has not joined")

		var second []string
		sc.s.backBuildHook = func(addr string) error {
			mu.Lock()
			second = append(second, addr)
			mu.Unlock()
			return nil
		}
		require.NoError(t, buildBack(t, sc, 1, 3, 3*time.Minute))
		for _, w := range second {
			require.NotContains(t, first, w, "feed ahead %d: a finished wallet is not built again", ahead)
		}
		got := append(append([]string{}, first...), second...)
		sort.Strings(got)
		require.Equal(t, sorted, got, "feed ahead %d: each wallet stored once", ahead)
		require.Equal(t, backRows(t, ref), backRows(t, sc), "feed ahead %d", ahead)
	}
}

// State a page-at-a-time build left when it stopped (a saved cursor, and
// markers for wallets of the unfinished page past it) is resumed: wallets up
// to the cursor are not listed again, marked wallets are not built again,
// and the rest are built, ending as one uninterrupted build.
func TestBackwardFeedResumesPageStatePostgres(t *testing.T) {
	ref, want := backRef(t)
	sorted := append([]string{}, want...)
	sort.Strings(sorted)
	require.GreaterOrEqual(t, len(sorted), 4)
	sc := newBackScenario(t)
	var stopped []string
	sc.s.backBuildHook = func(addr string) error {
		stopped = append(stopped, addr)
		if len(stopped) == 3 {
			return errStopBack
		}
		return nil
	}
	// One worker and pages of two leave the state the batch-at-a-time pass
	// left on a stop: a cursor at a page end and a marker for each wallet of
	// the next page it had stored.
	require.ErrorIs(t, buildBack(t, sc, 2, 1, 3*time.Minute), errStopBack)
	cursor := backCursor(t, sc)
	var marked []BalanceBackBuilt
	require.NoError(t, sc.s.db.Where("chain = ?", segChain).Find(&marked).Error)
	for _, m := range marked {
		require.Greater(t, m.Address, cursor, "markers up to the cursor are cleared")
	}
	var mu sync.Mutex
	var resumed []string
	sc.s.backBuildHook = func(addr string) error {
		mu.Lock()
		defer mu.Unlock()
		resumed = append(resumed, addr)
		return nil
	}
	sc.s.SetBackwardFeedAhead(1)
	require.NoError(t, buildBack(t, sc, 500, 8, 3*time.Minute))
	for _, w := range resumed {
		require.NotContains(t, stopped, w, "a wallet finished before the stop is not built again")
		require.Greater(t, w, cursor, "no wallet up to the saved cursor is listed again")
	}
	got := append(append([]string{}, stopped...), resumed...)
	sort.Strings(got)
	require.Equal(t, sorted, got, "each wallet stored once")
	require.Equal(t, backRows(t, ref), backRows(t, sc))
}

func TestBackFeedPages(t *testing.T) {
	s := &Server{}
	require.Equal(t, 58, s.backFeedPages(500, 96), "five minutes of 96 workers by default")
	s.SetBackwardWalletLimit(5 * time.Minute)
	require.Equal(t, 58, s.backFeedPages(500, 96))
	s.SetBackwardWalletLimit(30 * time.Second)
	require.Equal(t, 6, s.backFeedPages(500, 96))
	s.SetBackwardFeedAhead(1)
	require.Equal(t, 2, s.backFeedPages(500, 96), "at least two pages")
	s.SetBackwardFeedAhead(10000)
	require.Equal(t, 20, s.backFeedPages(500, 96))
	require.Equal(t, 10000, s.backFeedPages(1, 1))
}
