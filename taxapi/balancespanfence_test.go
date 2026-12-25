package taxapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFenceBalanceSpanPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db, s := sc.s.db, sc.s
	from, to := correctionDay(2), correctionDay(6)
	a, b, other := testAddress(t, 51), testAddress(t, 52), testAddress(t, 53)
	require.NoError(t, db.Create(&BalanceBuild{Chain: segChain, FromDay: &from, ToDay: &to}).Error)
	liquid := func(n string) string { return `{"liquid":{"uatom":"` + n + `"}}` }
	require.NoError(t, db.Create([]BalanceDay{
		{Chain: segChain, Address: a, Day: correctionDay(2), Holdings: liquid("10")},
		{Chain: segChain, Address: a, Day: correctionDay(4), Holdings: liquid("20")},
		{Chain: segChain, Address: a, Day: correctionDay(5), Holdings: liquid("30")},
		{Chain: segChain, Address: a, Day: correctionDay(6), Holdings: liquid("40")},
		{Chain: segChain, Address: b, Day: correctionDay(2), Status: balanceIncompleteS, Reason: "earlier walk", Holdings: "{}"},
		{Chain: segChain, Address: b, Day: correctionDay(3), Holdings: liquid("5")},
		{Chain: segChain, Address: b, Day: correctionDay(5), Holdings: liquid("7")},
		{Chain: segChain, Address: other, Day: correctionDay(2), Holdings: liquid("9")},
	}).Error)
	for d := 2; d <= 6; d++ {
		require.NoError(t, db.Exec("INSERT INTO tax_balance_supply_days (chain, day, wallets) VALUES (?, ?, 3)", segChain, correctionDay(d)).Error)
	}
	snapshot := func() []BalanceDay {
		var rows []BalanceDay
		require.NoError(t, db.Order("chain, address, day").Find(&rows).Error)
		return rows
	}
	rollupDays := func() int64 {
		var n int64
		require.NoError(t, db.Model(&BalanceSupplyDay{}).Where("chain = ?", segChain).Count(&n).Error)
		return n
	}
	initial := snapshot()
	listed := []string{a, b}
	fence := func(end time.Time, write bool, expect RebuildExpect, before, after, rollback io.Writer) (BalanceRebuild, error) {
		return s.FenceBalanceSpanFor(segChain, "cosmos", nil, listed, correctionDay(1), end, write, before, after, rollback, expect)
	}

	var before, after, rollback bytes.Buffer
	r, err := fence(correctionDay(4), false, RebuildExpect{}, &before, &after, &rollback)
	require.NoError(t, err)
	require.False(t, r.Written)
	require.True(t, from.Equal(r.From), "a fence predating the span starts at the span")
	require.Equal(t, 4, r.Before, "only rows inside the fenced days are replaced")
	require.Equal(t, 2, r.After)
	require.Equal(t, initial, snapshot(), "a dry run changes nothing")
	require.Equal(t, int64(5), rollupDays())
	require.NotContains(t, before.String(), "2025-03-05")
	require.Contains(t, after.String(), "before 2025-03-05")
	sum := func(p []byte) string { h := sha256.Sum256(p); return hex.EncodeToString(h[:]) }
	expect := RebuildExpect{Before: sum(before.Bytes()), After: sum(withoutAnchors(after.Bytes()))}

	_, err = fence(correctionDay(4), true, RebuildExpect{}, io.Discard, io.Discard, io.Discard)
	require.ErrorContains(t, err, "expect digests")
	_, err = fence(correctionDay(4), true, RebuildExpect{Before: expect.Before, After: "not the checked digest"}, io.Discard, io.Discard, io.Discard)
	require.ErrorContains(t, err, "differ")
	require.Equal(t, initial, snapshot())
	_, err = fence(correctionDay(6), false, RebuildExpect{}, io.Discard, io.Discard, io.Discard)
	require.ErrorContains(t, err, "end before the stored span")
	_, err = fence(correctionDay(3), false, RebuildExpect{}, io.Discard, io.Discard, io.Discard)
	require.ErrorContains(t, err, "1 of 2 listed wallets have a stored row on 2025-03-04")
	require.NoError(t, db.Create(&BalanceDeferred{Chain: segChain, Address: b, Rows: 1}).Error)
	_, err = fence(correctionDay(4), true, expect, io.Discard, io.Discard, io.Discard)
	require.ErrorContains(t, err, "deferred")
	require.NoError(t, db.Where("chain = ? AND address = ?", segChain, b).Delete(&BalanceDeferred{}).Error)
	require.NoError(t, db.Model(&BalanceDay{}).Where("chain = ? AND address = ? AND day = ?", segChain, a, correctionDay(6)).Update("status", balanceReindexPending).Error)
	_, err = fence(correctionDay(4), true, expect, io.Discard, io.Discard, io.Discard)
	require.ErrorContains(t, err, "pending correction")
	require.NoError(t, db.Model(&BalanceDay{}).Where("chain = ? AND address = ? AND day = ?", segChain, a, correctionDay(6)).Update("status", "").Error)
	require.Equal(t, initial, snapshot())

	r, err = fence(correctionDay(4), true, expect, io.Discard, io.Discard, io.Discard)
	require.NoError(t, err)
	require.True(t, r.Written)
	build, err := s.balanceBuild(segChain)
	require.NoError(t, err)
	for _, w := range listed {
		for d := 2; d <= 4; d++ {
			row, found, err := s.storedBalanceDay(build, w, correctionDay(d))
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, balanceIncompleteS, row.Status)
			require.Equal(t, spanFenceReason(correctionDay(5)), row.Reason)
		}
	}
	for _, tc := range []struct {
		addr string
		day  int
		want string
	}{{a, 5, "30"}, {a, 6, "40"}, {b, 5, "7"}, {b, 6, "7"}, {other, 4, "9"}} {
		row, found, err := s.storedBalanceDay(build, tc.addr, correctionDay(tc.day))
		require.NoError(t, err)
		require.True(t, found)
		require.Empty(t, row.Status, "days after the fence keep their stored rows")
		require.True(t, sameJSON(liquid(tc.want), row.Holdings))
	}
	var fenced []time.Time
	require.NoError(t, db.Model(&BalanceSupplyDay{}).Where("chain = ?", segChain).Order("day").Pluck("day", &fenced).Error)
	require.Len(t, fenced, 2, "only the fenced days lose their rollup")
	require.True(t, correctionDay(5).Equal(fenced[0].UTC()))
	var fences int64
	require.NoError(t, db.Model(&BalanceSupplyFence{}).Where("chain = ?", segChain).Count(&fences).Error)
	require.Equal(t, int64(1), fences)

	// A rollback refuses once the fenced days are no longer the fence's.
	require.NoError(t, db.Model(&BalanceDay{}).Where("chain = ? AND address = ? AND day = ?", segChain, b, from).Update("reason", "a later walk").Error)
	require.ErrorContains(t, db.Exec(rollback.String()).Error, "restores nothing")
	require.NoError(t, db.Exec("ROLLBACK").Error)
	require.Equal(t, int64(2), rollupDays(), "a refused rollback changes nothing")
	require.NoError(t, db.Model(&BalanceDay{}).Where("chain = ? AND address = ? AND day = ?", segChain, b, from).Update("reason", spanFenceReason(correctionDay(5))).Error)
	require.NoError(t, db.Exec("INSERT INTO tax_balance_supply_days (chain, day, wallets) VALUES (?, ?, 3)", segChain, correctionDay(3)).Error)
	mark := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, db.Model(&BalanceSupplyFence{}).Where("chain = ?", segChain).Update("changed_at", mark).Error)
	require.NoError(t, db.Exec(rollback.String()).Error)
	require.Equal(t, initial, snapshot(), "the rollback script restores every replaced row")
	require.Equal(t, int64(2), rollupDays(), "a rollup built over the fence is dropped with it")
	var moved BalanceSupplyFence
	require.NoError(t, db.Where("chain = ?", segChain).Take(&moved).Error)
	require.True(t, moved.ChangedAt.After(mark), "the rollback moves the supply fence on")
}
