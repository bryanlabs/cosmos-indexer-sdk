package taxapi

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeferredWriterKeepsCorrectedWalletPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	from, to := correctionDay(2), correctionDay(6)
	a := sc.wallets[0]
	require.NoError(t, db.Create(&BalanceBuild{Chain: segChain, FromDay: &from, ToDay: &to}).Error)
	require.NoError(t, db.Create(&BalanceDeferred{Chain: segChain, Address: a, Rows: ledgerHeavyRows + 1}).Error)
	corrected := false
	err := sc.s.BuildDeferredBalanceDays(segChain, sc.node, 1000, []string{a}, func(format string, args ...any) {
		if corrected || !strings.HasPrefix(format, "balance days: walking ") {
			return
		}
		corrected = true
		// Simulate an explicit correction that took the wallet out of the
		// deferred queue while this writer was preparing its old batch.
		require.NoError(t, db.Where("chain = ? AND address = ?", segChain, a).Delete(&BalanceDeferred{}).Error)
		require.NoError(t, db.Create(&BalanceDay{Chain: segChain, Address: a, Day: from, Holdings: "{}", Reason: "corrected independently"}).Error)
	})
	require.NoError(t, err)
	require.True(t, corrected)
	var rows []BalanceDay
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, "corrected independently", rows[0].Reason, "old deferred output must not overwrite the correction")
}
