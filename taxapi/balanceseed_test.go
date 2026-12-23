package taxapi

import (
	"bytes"
	"io"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"
)

func TestLateIndexedAndUnseededAddressesPostgres(t *testing.T) {
	database := appendTestDB(t)
	s := &Server{db: database}
	msg, blk, payer, granter, oper, stored := testAddress(t, 1), testAddress(t, 2), testAddress(t, 3), testAddress(t, 4), testAddress(t, 5), testAddress(t, 6)
	valoper, err := bech32.ConvertAndEncode("cosmosvaloper", append([]byte{5}, make([]byte, 19)...))
	require.NoError(t, err)
	for _, sql := range []struct {
		q    string
		args []any
	}{
		{"INSERT INTO message_event_attributes VALUES (105, ?), (105, 'ibc/ABC'), (125, ?)", []any{msg, stored}},
		{"INSERT INTO block_event_attributes VALUES (110, 1, ?), (128, 3, ?)", []any{blk, valoper}},
		{"INSERT INTO addresses VALUES (1, ?)", []any{payer}},
		{"INSERT INTO fees VALUES (115, 1)", nil},
		{"INSERT INTO tax_fee_grants VALUES (120, ?)", []any{granter}},
	} {
		require.NoError(t, database.Exec(sql.q, sql.args...).Error, sql.q)
	}

	got, err := s.LateIndexedAddresses("cosmos", 104, 110)
	require.NoError(t, err)
	require.Equal(t, sortedCopy([]string{msg, blk}), got)
	got, err = s.LateIndexedAddresses("cosmos", 110, 130)
	require.NoError(t, err)
	require.Equal(t, sortedCopy([]string{payer, granter, stored, oper}), got, "a valoper names its account")
	_, err = s.LateIndexedAddresses("cosmos", 120, 120)
	require.Error(t, err)

	// A stored wallet, a filtered module and a consensus account are not
	// unseeded; the rest are.
	require.NoError(t, database.Create(&BalanceDay{Chain: "mainnet", Address: stored, Day: rollupDay(1), Holdings: "{}"}).Error)
	cons := testAddress(t, 7)
	valcons, err := bech32.ConvertAndEncode("cosmosvalcons", append([]byte{7}, make([]byte, 19)...))
	require.NoError(t, err)
	require.NoError(t, database.Create(&ValidatorConsensus{ConsAddress: valcons, Operator: valoper}).Error)
	module := FilteredModuleAddress("mainnet", moduleFeeMarketCollector)
	list := []string{msg, stored, module, cons, payer}
	for i := 0; i < 1500; i++ {
		list = append(list, testLongAddress(t, byte(i%250)))
	}
	got, err = s.UnseededAddresses("mainnet", list)
	require.NoError(t, err)
	require.NotContains(t, got, stored)
	require.NotContains(t, got, module)
	require.NotContains(t, got, cons)
	require.Contains(t, got, msg)
	require.Contains(t, got, payer)
	require.Len(t, got, len(list)-3)
}

func TestSeedBalanceDaysPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db, s := sc.s.db, sc.s
	from, to := correctionDay(2), correctionDay(6)
	require.NoError(t, db.Exec("CREATE TEMP TABLE tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))").Error)
	require.NoError(t, db.Create(&BalanceBuild{Chain: segChain, FromDay: &from, ToDay: &to}).Error)
	days, ends := spanDays(t, sc, from, to)
	built, missed := sc.wallets[0], sc.wallets[1]
	_, err := s.buildWalletDays(segChain, sc.ids, sc.node, built, days, ends, nil)
	require.NoError(t, err)
	want, err := s.walletDayRows(segChain, sc.ids, sc.node, missed, days, ends)
	require.NoError(t, err)
	require.NotEmpty(t, want)

	// A listed wallet that already has stored days is refused, whole.
	_, err = s.SeedBalanceDaysFor(segChain, "cosmos", sc.node, []string{missed, built}, 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.ErrorContains(t, err, "unseeded")
	_, err = s.SeedBalanceDaysFor(segChain, "cosmos", nil, []string{missed}, 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.Error(t, err)

	// The dry run stores nothing and writes what it would store.
	var after bytes.Buffer
	r, err := s.SeedBalanceDaysFor(segChain, "cosmos", sc.node, []string{missed}, 1, false, io.Discard, &after, io.Discard, RebuildExpect{}, t.Logf)
	require.NoError(t, err)
	require.False(t, r.Written)
	require.NotZero(t, after.Len())
	var n int64
	require.NoError(t, db.Model(&BalanceDay{}).Where("address = ?", missed).Count(&n).Error)
	require.Zero(t, n)

	// The write stores exactly the rows a full build would have, and moves
	// the supply rollup fence.
	r, err = s.SeedBalanceDaysFor(segChain, "cosmos", sc.node, []string{missed}, 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.NoError(t, err)
	require.True(t, r.Written)
	var rows []BalanceDay
	require.NoError(t, db.Where("address = ?", missed).Order("day").Find(&rows).Error)
	require.Len(t, rows, len(want))
	for i := range rows {
		require.True(t, rows[i].Day.Equal(want[i].Day))
		require.Equal(t, want[i].Status, rows[i].Status)
		require.True(t, sameJSON(want[i].Holdings, rows[i].Holdings))
	}
	var fences int64
	require.NoError(t, db.Model(&BalanceSupplyFence{}).Where("chain = ?", segChain).Count(&fences).Error)
	require.EqualValues(t, 1, fences)

	// Seeding it again is refused: it is stored now.
	_, err = s.SeedBalanceDaysFor(segChain, "cosmos", sc.node, []string{missed}, 1, false, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.ErrorContains(t, err, "unseeded")
}
