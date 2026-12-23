package taxapi

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A build that extends the built span backward stores the days before it and
// leaves every row inside the span untouched, also for a wallet with no row
// on the span's first day, which is skipped instead of built through the
// whole span.
func TestBackwardBuildKeepsBuiltRowsPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	d := func(n int) time.Time { return time.Date(2025, 3, n, 0, 0, 0, 0, time.UTC) }
	require.NoError(t, sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, d(4), d(5), 2000, 2, t.Logf))
	skipped := sc.wallets[2]
	require.NoError(t, db.Exec("DELETE FROM tax_balance_days WHERE chain = ? AND address = ?", segChain, skipped).Error)
	before := map[string][]string{}
	for _, w := range sc.wallets {
		before[w] = storedDays(t, db, w)
	}
	require.Empty(t, before[skipped])

	// The read-only walk over the first built day reproduces its stored row.
	dir := filepath.Join(t.TempDir(), "walk")
	var named []string
	for _, w := range sc.wallets {
		if w != skipped {
			named = append(named, w)
		}
	}
	res, err := sc.s.DryRunWalkBack(segChain, sc.node, d(3), d(4), named, 2, dir, WalkBackOptions{}, t.Logf)
	require.NoError(t, err)
	require.Equal(t, len(named), res.Identical, "%+v", res)
	require.Zero(t, res.Differs+res.Errors+res.NoStored+res.Deferred)
	for _, w := range sc.wallets {
		require.Equal(t, before[w], storedDays(t, db, w), "the dry run wrote nothing")
	}

	require.NoError(t, sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, d(2), d(3), 2000, 2, t.Logf))
	b, err := sc.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.Nil(t, b.BuildingFrom)
	require.True(t, b.FromDay.Equal(d(2)))
	require.True(t, b.ToDay.Equal(d(5)))
	for _, w := range sc.wallets {
		got := storedDays(t, db, w)
		if w == skipped {
			require.Empty(t, got, "a wallet with no row on the first built day keeps what it has")
			continue
		}
		var inside []string
		for _, line := range got {
			if line[:10] >= "2025-03-04" {
				inside = append(inside, line)
			}
		}
		require.Equal(t, before[w], inside, "rows inside the built span are unchanged")
		require.Greater(t, len(got), len(before[w]), "days before the span are stored")
	}
}
