package taxapi

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func correctionDay(n int) time.Time {
	return time.Date(2025, 3, n, 0, 0, 0, 0, time.UTC)
}

func TestBalanceRebuildStart(t *testing.T) {
	from, to := correctionDay(2), correctionDay(6)
	b := BalanceBuild{FromDay: &from, ToDay: &to}
	for _, tc := range []struct{ in, want time.Time }{
		{time.Time{}, from}, {correctionDay(1), from}, {correctionDay(4).Add(23 * time.Hour), correctionDay(4)}, {to, to},
	} {
		got, err := balanceRebuildStart(b, tc.in)
		require.NoError(t, err)
		require.True(t, tc.want.Equal(got))
	}
	_, err := balanceRebuildStart(b, correctionDay(7))
	require.Error(t, err)
	_, err = balanceRebuildStart(BalanceBuild{}, from)
	require.Error(t, err)
}

type failedCorrectionWriter struct{}

func (failedCorrectionWriter) Write([]byte) (int, error) {
	return 0, errors.New("evidence storage failed")
}

func TestInvalidateBalanceDaysPostgres(t *testing.T) {
	db := balanceDaysTestDB(t)
	s := &Server{db: db, native: DefaultNativeAsset}
	from, to := correctionDay(2), correctionDay(6)
	a, other, added := testAddress(t, 1), testAddress(t, 2), testLongAddress(t, 3)
	require.NoError(t, db.Exec("CREATE TEMP TABLE addresses (id bigint, address text)").Error)
	require.NoError(t, db.Exec("INSERT INTO addresses VALUES (1, ?)", a).Error)
	require.NoError(t, db.Exec("CREATE TEMP TABLE tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))").Error)
	require.NoError(t, db.Create(&BalanceBuild{Chain: segChain, FromDay: &from, ToDay: &to}).Error)
	require.NoError(t, db.Create([]BalanceDay{
		{Chain: segChain, Address: a, Day: from, Holdings: `{"liquid":{"uatom":"10"}}`},
		{Chain: segChain, Address: a, Day: correctionDay(5), Holdings: `{"liquid":{"uatom":"20"}}`},
		{Chain: segChain, Address: other, Day: from, Holdings: `{"liquid":{"uatom":"30"}}`},
		{Chain: apiMainnet, Address: a, Day: correctionDay(5), Holdings: `{"liquid":{"uatom":"40"}}`},
	}).Error)
	require.NoError(t, db.Create([]BalanceAppended{{Chain: segChain, Address: a, Through: to}, {Chain: segChain, Address: other, Through: to}, {Chain: apiMainnet, Address: a, Through: to}}).Error)
	snapshot := func() []BalanceDay {
		var rows []BalanceDay
		require.NoError(t, db.Order("chain, address, day").Find(&rows).Error)
		return rows
	}
	initial := snapshot()
	invalidate := func(write bool, before io.Writer) (BalanceRebuild, error) {
		return s.InvalidateBalanceDaysFor(segChain, "cosmos", []int64{1}, []string{added}, correctionDay(4), write, before, io.Discard, io.Discard)
	}
	var evidence bytes.Buffer
	r, err := invalidate(false, &evidence)
	require.NoError(t, err)
	require.False(t, r.Written)
	require.Equal(t, 2, r.Addresses)
	require.Equal(t, initial, snapshot(), "preview must not change any row")
	require.Contains(t, evidence.String(), "2025-03-05")

	_, err = invalidate(true, failedCorrectionWriter{})
	require.ErrorContains(t, err, "evidence storage failed")
	require.Equal(t, initial, snapshot())

	for _, col := range []string{"appending_to", "building_from"} {
		require.NoError(t, db.Exec("UPDATE tax_balance_builds SET "+col+" = ?, building_to = ?", to, to).Error)
		_, err = invalidate(true, io.Discard)
		require.ErrorContains(t, err, "unfinished")
		require.Equal(t, initial, snapshot())
		require.NoError(t, db.Exec("UPDATE tax_balance_builds SET "+col+" = NULL, building_to = NULL").Error)
	}

	require.NoError(t, db.Exec(`CREATE FUNCTION pg_temp.stop_marker_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'marker delete stopped'; END $$`).Error)
	require.NoError(t, db.Exec("CREATE TRIGGER stop_marker BEFORE DELETE ON tax_balance_appended FOR EACH ROW EXECUTE FUNCTION pg_temp.stop_marker_delete()").Error)
	_, err = invalidate(true, io.Discard)
	require.ErrorContains(t, err, "marker delete stopped")
	require.Equal(t, initial, snapshot(), "a failure after the row write rolls back the entire invalidation")
	require.NoError(t, db.Exec("DROP TRIGGER stop_marker ON tax_balance_appended").Error)

	r, err = invalidate(true, io.Discard)
	require.NoError(t, err)
	require.True(t, r.Written)
	build, err := s.balanceBuild(segChain)
	require.NoError(t, err)
	for _, d := range []time.Time{correctionDay(4), to, correctionDay(10)} {
		row, found, err := s.storedBalanceDay(build, a, d)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, balanceReindexPending, row.Status, "no stale carry-forward even beyond the built span")
	}
	row, found, err := s.storedBalanceDay(build, a, correctionDay(3))
	require.NoError(t, err)
	require.True(t, found)
	require.Empty(t, row.Status)
	require.True(t, sameJSON(`{"liquid":{"uatom":"10"}}`, row.Holdings))
	var markers []BalanceAppended
	require.NoError(t, db.Find(&markers).Error)
	require.Len(t, markers, 2, "only touched wallets on this chain lose resume markers")
	require.Error(t, s.lockBalanceBuild(segChain, func(*gorm.DB, *BalanceBuild) error {
		t.Fatal("ordinary writer must not clear a reindex fence")
		return nil
	}))
	_, err = s.nextAppend(segChain, to, t.Logf)
	require.ErrorContains(t, err, "await a reindex rebuild")
	_, err = s.InvalidateBalanceDaysFor(segChain, "cosmos", []int64{1}, nil, correctionDay(5), true, io.Discard, io.Discard, io.Discard)
	require.ErrorContains(t, err, "earlier pending")
	_, err = invalidate(true, io.Discard)
	require.NoError(t, err, "same boundary is safe to repeat")
	var n int64
	require.NoError(t, db.Model(&BalanceDay{}).Where("chain = ? AND address = ? AND day > ?", segChain, a, correctionDay(4)).Count(&n).Error)
	require.Zero(t, n, "all stale suffix rows were removed")
	require.NoError(t, db.Model(&BalanceDay{}).Where("chain = ? AND address = ?", apiMainnet, a).Count(&n).Error)
	require.Equal(t, int64(1), n)
}

func TestReindexSuffixRebuildPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db, s := sc.s.db, sc.s
	from, to, corrected := correctionDay(2), correctionDay(6), correctionDay(5)
	require.NoError(t, db.Exec("CREATE TEMP TABLE tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))").Error)
	require.NoError(t, db.Create(&BalanceBuild{Chain: segChain, FromDay: &from, ToDay: &to}).Error)
	days, ends := spanDays(t, sc, from, to)
	wallets := sc.wallets[:2]
	for _, a := range wallets {
		_, err := s.buildWalletDays(segChain, sc.ids, sc.node, a, days, ends, nil)
		require.NoError(t, err)
	}
	prefix := func() []BalanceDay {
		var rows []BalanceDay
		require.NoError(t, db.Where("day < ?", corrected).Order("address, day").Find(&rows).Error)
		return rows
	}
	keep := prefix()
	// Reindex adds a previously absent transfer on March 6. The fixture's
	// forward state and node tip are updated independently of stored days.
	sc.f.transfer(225, wallets[0], wallets[1], 17, "uatom")
	want := map[string][]BalanceDay{}
	for _, a := range wallets {
		rows, err := s.walletDayRows(segChain, sc.ids, sc.node, a, days, ends)
		require.NoError(t, err)
		want[a] = rows
	}
	// Exercise the segmented rebuild of an already built heavy wallet too.
	require.NoError(t, db.Exec("INSERT INTO message_event_attributes (value) SELECT ? FROM generate_series(1, ?)", wallets[0], ledgerHeavyRows+1).Error)
	require.NoError(t, db.Create(&BalanceDeferred{Chain: segChain, Address: wallets[0], Rows: ledgerHeavyRows + 1}).Error)
	r, err := s.InvalidateBalanceDaysFor(segChain, "cosmos", nil, wallets, corrected, true, io.Discard, io.Discard, io.Discard)
	require.NoError(t, err)
	require.True(t, r.Written)
	require.Equal(t, keep, prefix())
	var nodeReads atomic.Int64
	blockedNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nodeReads.Add(1)
		http.Error(w, "must not read partially reindexed history", http.StatusServiceUnavailable)
	}))
	t.Cleanup(blockedNode.Close)
	t.Setenv("NODE_REST_API", blockedNode.URL)
	t.Setenv("NODE_RPC_API", "")
	pending, err := s.historicalBalances(segChain, wallets[0], []time.Time{corrected, to, to.AddDate(0, 0, 3)}, true)
	require.NoError(t, err)
	for _, b := range pending {
		require.Equal(t, balanceIncompleteS, b.Status)
		require.Equal(t, balanceReindexReason, b.Reason)
		require.Empty(t, b.Lines, "pending days never serve a partial holding")
	}
	require.Zero(t, nodeReads.Load(), "pending days must not fall back to a live walk")

	// A failed expectation must retain every fence, not publish half a batch.
	_, err = s.RebuildBalanceDaysFrom(segChain, "cosmos", sc.node, nil, wallets, corrected, 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{After: "wrong"}, t.Logf)
	require.ErrorContains(t, err, "differ")
	require.Error(t, refusePendingReindex(db, segChain))
	_, err = s.RebuildBalanceDaysFrom(segChain, "cosmos", sc.node, nil, wallets, corrected.AddDate(0, 0, 1), 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.ErrorContains(t, err, "earlier pending")
	// A second invalidation after a rebuild captured its generation must
	// prevent that rebuild from replacing the newer fence.
	freezes := rebuildFreezes
	t.Cleanup(func() { rebuildFreezes = freezes })
	rebuildFreezes = func(<-chan struct{}) *atomic.Int64 {
		_, err := s.InvalidateBalanceDaysFor(segChain, "cosmos", nil, wallets, corrected, true, io.Discard, io.Discard, io.Discard)
		require.NoError(t, err)
		return new(atomic.Int64)
	}
	_, err = s.RebuildBalanceDaysFrom(segChain, "cosmos", sc.node, nil, wallets, corrected, 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.ErrorContains(t, err, "fence changed")
	require.Error(t, refusePendingReindex(db, segChain))
	rebuildFreezes = freezes
	// The successful suffix must equal a fresh full walk, including the
	// boundary day that has no change and thus carries the preserved prefix.
	r, err = s.RebuildBalanceDaysFrom(segChain, "cosmos", sc.node, nil, wallets, corrected, 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.NoError(t, err)
	require.True(t, r.Written)
	require.NoError(t, refusePendingReindex(db, segChain))
	require.Equal(t, keep, prefix())
	build, err := s.balanceBuild(segChain)
	require.NoError(t, err)
	for _, a := range wallets {
		for _, d := range days {
			got, found, err := s.storedBalanceDay(build, a, d)
			require.NoError(t, err)
			require.True(t, found)
			var expected BalanceDay
			for _, row := range want[a] {
				if !row.Day.After(d) {
					expected = row
				}
			}
			require.Equal(t, expected.Status, got.Status)
			require.Equal(t, expected.Reason, got.Reason)
			require.True(t, sameJSON(expected.Holdings, got.Holdings), "suffix differs from full rebuild")
		}
	}
}
