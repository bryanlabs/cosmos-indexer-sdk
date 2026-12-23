package taxapi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHeldBefore(t *testing.T) {
	a := testAddress(t, 1)
	empty := rollupRow(t, a, 1, "", storedHoldings{})
	held := rollupRow(t, a, 2, "", storedHoldings{Liquid: map[string]string{"uatom": "5"}})
	gone := rollupRow(t, a, 3, "", storedHoldings{})
	later := rollupRow(t, a, 6, "", storedHoldings{Liquid: map[string]string{"uatom": "9"}})
	incomplete := rollupRow(t, a, 2, balanceIncompleteS, storedHoldings{})

	early, err := heldBefore([]BalanceDay{empty, later}, rollupDay(6))
	require.NoError(t, err)
	require.Nil(t, early, "an account empty on every earlier day stores only the appended days")

	early, err = heldBefore([]BalanceDay{empty, held, gone, later}, rollupDay(6))
	require.NoError(t, err)
	require.Len(t, early, 3, "an account that held and emptied keeps every earlier row")

	early, err = heldBefore([]BalanceDay{empty, incomplete, later}, rollupDay(6))
	require.NoError(t, err)
	require.Len(t, early, 2, "a day that is not exact is kept, never read as empty")

	early, err = heldBefore([]BalanceDay{later}, rollupDay(6))
	require.NoError(t, err)
	require.Nil(t, early)
}

func TestAddEarlySupplyMatchesBackfillPostgres(t *testing.T) {
	database := balanceDaysTestDB(t)
	s := &Server{db: database}
	a, b, late := testAddress(t, 1), testAddress(t, 2), testAddress(t, 7)
	rows := []BalanceDay{
		rollupRow(t, a, 1, "", storedHoldings{Liquid: map[string]string{"uatom": "100"}}),
		rollupRow(t, a, 4, "", storedHoldings{Liquid: map[string]string{"uatom": "60"}}),
		rollupRow(t, b, 2, "", storedHoldings{Liquid: map[string]string{"uatom": "7"}, Delegations: map[string]string{"v": "3"}}),
	}
	require.NoError(t, database.Create(&rows).Error)
	from, to := rollupDay(1), rollupDay(5)
	require.NoError(t, database.Create(&BalanceBuild{Chain: "mainnet", FromDay: &from, ToDay: &to}).Error)
	_, err := s.BackfillSupplyRollup("mainnet", 1000, true, t.Logf)
	require.NoError(t, err)

	// An account stored for the first time on day 6 that held from day 2,
	// emptied on day 3 and held again on day 5.
	early := []BalanceDay{
		rollupRow(t, late, 2, "", storedHoldings{Liquid: map[string]string{"uatom": "40", "ibc/X": "2"}}),
		rollupRow(t, late, 3, "", storedHoldings{}),
		rollupRow(t, late, 5, balanceIncompleteS, storedHoldings{}),
	}
	consensus, err := s.mainnetConsensus("mainnet")
	require.NoError(t, err)
	sha := consensusDigest(consensus)
	require.NoError(t, database.Create(&early).Error)
	n, err := addEarlySupply(database, "mainnet", false, sha, early, rollupDay(6))
	require.NoError(t, err)
	require.Equal(t, 4, n)

	all := append(append([]BalanceDay(nil), rows...), early...)
	for d := 1; d <= 5; d++ {
		stored, ok, err := s.SupplyRollupDay("mainnet", rollupDay(d))
		require.NoError(t, err)
		require.True(t, ok)
		sameRollup(t, expectedRollup(t, all, consensus, rollupDay(d)), stored)
	}

	// The append's own rollup of day 6 then starts from day 5 and reads the
	// new account's day 5 row as the one in force before it.
	appended := rollupRow(t, late, 6, "", storedHoldings{Liquid: map[string]string{"uatom": "8"}})
	require.NoError(t, database.Create(&appended).Error)
	got, why, err := s.appendSupplyRows("mainnet", []string{late}, rollupDay(6), rollupDay(6))
	require.NoError(t, err)
	require.Empty(t, why)
	require.Len(t, got, 1)
	sameRollup(t, expectedRollup(t, append(all, appended), consensus, rollupDay(6)), got[0])

	// A day with no rollup, or one summed with other consensus accounts,
	// is left for the backfill.
	require.NoError(t, database.Where("chain = ? AND day = ?", "mainnet", rollupDay(3).Format(apiDateLayout)).Delete(&BalanceSupplyDay{}).Error)
	other := testAddress(t, 8)
	more := []BalanceDay{rollupRow(t, other, 2, "", storedHoldings{Liquid: map[string]string{"uatom": "1"}})}
	require.NoError(t, database.Create(&more).Error)
	n, err = addEarlySupply(database, "mainnet", false, "other", more, rollupDay(6))
	require.NoError(t, err)
	require.Equal(t, 0, n)
	n, err = addEarlySupply(database, "mainnet", false, sha, more, rollupDay(6))
	require.NoError(t, err)
	require.Equal(t, 3, n)
	all = append(all, more...)
	for _, d := range []int{2, 4, 5} {
		stored, ok, err := s.SupplyRollupDay("mainnet", rollupDay(d))
		require.NoError(t, err)
		require.True(t, ok)
		sameRollup(t, expectedRollup(t, all, consensus, rollupDay(d)), stored)
	}
	_, ok, err := s.SupplyRollupDay("mainnet", rollupDay(3))
	require.NoError(t, err)
	require.False(t, ok)
}

// An account the append stores for the first time that held since before
// the built span gets the whole span, matching a full rebuild of it, and the
// earlier days of the supply rollup gain it; one funded in the appended days
// stores only those days, as before.
func TestAppendStoresHistoryOfFirstStoredHolderPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db, s := sc.s.db, sc.s
	s.SetSupplyRollup(true)
	dormant, fresh, other := testAddress(t, 90), testAddress(t, 91), testAddress(t, 40)
	sc.f.move(dormant, "uatom", 500)
	sc.f.transfer(230, other, dormant, 9, "uatom")
	sc.f.transfer(231, other, fresh, 4, "uatom")
	sc.node = sc.f.serve()

	spanFrom, spanTo, appended := correctionDay(2), correctionDay(5), correctionDay(6)
	pre, preEnds := spanDays(t, sc, spanFrom, spanTo)
	for _, a := range sc.wallets {
		_, err := s.buildWalletDays(segChain, sc.ids, sc.node, a, pre, preEnds, nil)
		require.NoError(t, err)
	}
	build := BalanceBuild{Chain: segChain, FromDay: &spanFrom, ToDay: &spanTo, UpdatedAt: time.Now().UTC()}
	require.NoError(t, db.Create(&build).Error)
	_, err := s.BackfillSupplyRollup(segChain, 1000, true, t.Logf)
	require.NoError(t, err)

	days, ends := spanDays(t, sc, appended, appended)
	wallets := []string{sc.wallets[0], dormant, fresh}
	h, err := s.appendHistory(segChain, sc.ids, build, wallets, days, ends)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{dormant: true, fresh: true}, h.fresh)
	require.Len(t, h.days, 5)

	n, done, err := s.buildFreshWalletDays(segChain, sc.ids, sc.node, fresh, h, nil)
	require.NoError(t, err)
	require.False(t, done, "an account funded in the appended days stores only those days")
	require.Zero(t, n)
	n, done, err = s.buildFreshWalletDays(segChain, sc.ids, sc.node, dormant, h, nil)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, 2, n)
	require.EqualValues(t, 1, h.held.Load())
	require.EqualValues(t, 4, h.rollupDays.Load())

	var stored []BalanceDay
	require.NoError(t, db.Where("chain = ? AND address = ?", segChain, dormant).Order("day").Find(&stored).Error)
	full, err := s.walletDayRows(segChain, sc.ids, sc.node, dormant, append(append([]time.Time(nil), pre...), days...), append(append([]heightTime(nil), preEnds...), ends...))
	require.NoError(t, err)
	require.Len(t, stored, len(full))
	for i := range full {
		require.True(t, full[i].Day.Equal(stored[i].Day))
		require.True(t, sameJSON(full[i].Holdings, stored[i].Holdings))
		require.Equal(t, full[i].Status, stored[i].Status)
	}
	require.True(t, stored[0].Day.Equal(spanFrom))
	held, err := decodeHoldings(stored[0].Height, stored[0].Holdings)
	require.NoError(t, err)
	require.Equal(t, "500", held.Liquid["uatom"].String())

	// The earlier rollup days now equal a backfill of the stored days.
	var after []BalanceSupplyDay
	require.NoError(t, db.Where("chain = ?", segChain).Order("day").Find(&after).Error)
	require.Len(t, after, 4)
	require.NoError(t, db.Where("chain = ?", segChain).Delete(&BalanceSupplyDay{}).Error)
	_, err = s.BackfillSupplyRollup(segChain, 1000, true, t.Logf)
	require.NoError(t, err)
	for _, r := range after {
		again, ok, err := s.SupplyRollupDay(segChain, r.Day)
		require.NoError(t, err)
		require.True(t, ok)
		sameRollup(t, again, r)
	}
}
