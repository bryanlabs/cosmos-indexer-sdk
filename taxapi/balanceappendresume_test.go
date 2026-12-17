package taxapi

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func spanDays(t *testing.T, sc *segScenario, from, to time.Time) ([]time.Time, []heightTime) {
	t.Helper()
	var days []time.Time
	var ends []heightTime
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		ht, err := sc.s.dayEndBlock(sc.ids, d)
		require.NoError(t, err)
		days, ends = append(days, d), append(ends, ht)
	}
	return days, ends
}

// A node that restarts behind after the run checked it must not leave a
// wallet's days stored as not reached: every wallet rebuild, the segmented
// and the deferred ones too, refuses a walk anchored below its last day.
func TestWalletRebuildRefusesBelowEndPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	from, to := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 6, 0, 0, 0, 0, time.UTC)
	days, ends := spanDays(t, sc, from, to)
	latest := sc.f.latest
	sc.f.latest = ends[len(ends)-1].Height - 1

	light := sc.wallets[1]
	_, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, light, days, ends, nil)
	var below belowEnd
	require.ErrorAs(t, err, &below)
	require.True(t, transientReadError(err), "the node catches up, so the append retries")
	require.True(t, rebuildTransient(err))
	require.Empty(t, storedDays(t, db, light), "nothing is stored as not reached")

	heavy := sc.wallets[0]
	require.NoError(t, db.Exec("INSERT INTO message_event_attributes (value) SELECT ? FROM generate_series(1, ?)", heavy, ledgerHeavyRows+1).Error)
	require.NoError(t, db.Create(&BalanceDay{Chain: segChain, Address: heavy, Day: from.AddDate(0, 0, -1), Status: balanceIncompleteS, Reason: "before", Holdings: "{}"}).Error)
	before := storedDays(t, db, heavy)
	_, err = sc.s.buildWalletDays(segChain, sc.ids, sc.node, heavy, days, ends, nil)
	require.ErrorAs(t, err, &below, "the segmented walk refuses too")
	require.Equal(t, before, storedDays(t, db, heavy))
	var deferred int64
	require.NoError(t, db.Model(&BalanceDeferred{}).Count(&deferred).Error)
	require.Zero(t, deferred, "a heavy wallet is not deferred for a node behind")

	require.NoError(t, db.Exec("INSERT INTO tax_balance_builds (chain, from_day, to_day) VALUES (?, ?, ?)", segChain, from, to).Error)
	waiting := sc.wallets[2]
	require.NoError(t, db.Create(&BalanceDeferred{Chain: segChain, Address: waiting, Rows: ledgerHeavyRows + 1}).Error)
	err = sc.s.BuildDeferredBalanceDays(segChain, sc.node, 4, []string{waiting}, t.Logf)
	require.ErrorAs(t, err, &below, "the deferred build refuses too")
	require.Empty(t, storedDays(t, db, waiting))
	require.NoError(t, db.Model(&BalanceDeferred{}).Where("address = ?", waiting).Count(&deferred).Error)
	require.Equal(t, int64(1), deferred)

	sc.f.latest = latest
	n, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, light, days, ends, nil)
	require.NoError(t, err)
	require.Positive(t, n)
}

// A wallet's rows and the record that it was rebuilt commit together: a run
// stopped between them leaves neither, and the resumed run stores both.
func TestAppendMarkerCommitsWithRowsPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	require.NoError(t, db.Exec("CREATE TEMP TABLE tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))").Error)
	from, to := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 6, 0, 0, 0, 0, time.UTC)
	days, ends := spanDays(t, sc, from, to)
	light, heavy := sc.wallets[1], sc.wallets[0]
	require.NoError(t, db.Exec("INSERT INTO message_event_attributes (value) SELECT ? FROM generate_series(1, ?)", heavy, ledgerHeavyRows+1).Error)
	stopped := errors.New("stopped before the commit")
	marked := func() []string {
		var out []string
		require.NoError(t, db.Model(&BalanceAppended{}).Order("address").Pluck("address", &out).Error)
		return out
	}

	_, err := sc.s.appendEach(segChain, []string{light, heavy}, to, 1, nil, func(a string, mark func(*gorm.DB) error) (int, error) {
		return sc.s.buildWalletDays(segChain, sc.ids, sc.node, a, days, ends, func(tx *gorm.DB) error {
			if err := mark(tx); err != nil {
				return err
			}
			return stopped
		})
	}, t.Logf)
	require.ErrorIs(t, err, stopped)
	require.Empty(t, storedDays(t, db, light), "the rows roll back with the record")
	require.Empty(t, marked())
	var deferred int64
	require.NoError(t, db.Model(&BalanceDeferred{}).Count(&deferred).Error)
	require.Zero(t, deferred, "a deferral rolls back with the record too")

	_, err = sc.s.appendEach(segChain, []string{light, heavy}, to, 1, nil, func(a string, mark func(*gorm.DB) error) (int, error) {
		return sc.s.buildWalletDays(segChain, sc.ids, sc.node, a, days, ends, mark)
	}, t.Logf)
	require.NoError(t, err)
	require.NotEmpty(t, storedDays(t, db, light))
	require.ElementsMatch(t, []string{light, heavy}, marked())
	require.NoError(t, db.Model(&BalanceDeferred{}).Count(&deferred).Error)
	require.Equal(t, int64(1), deferred)
}

// The same with the writer's session killed by the server between the
// record and the commit, as when the Job's pod is deleted: Postgres aborts
// the open transaction and nothing of the wallet is left.
func TestAppendKillBeforeCommitPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres balance day verification")
	}
	open := func() *gorm.DB {
		db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		require.NoError(t, err)
		conn, err := db.DB()
		require.NoError(t, err)
		conn.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = conn.Close() })
		return db
	}
	admin := open()
	schema := fmt.Sprintf("append_kill_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE").Error })
	for _, sql := range []string{
		"CREATE TABLE %s.tax_balance_days (chain text, address text, day date, height bigint, anchor_height bigint, status text, reason text, holdings jsonb, PRIMARY KEY (chain, address, day))",
		"CREATE TABLE %s.tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))",
		"CREATE TABLE %s.tax_balance_deferred (chain text, address text, rows bigint, created_at timestamptz, PRIMARY KEY (chain, address))",
	} {
		require.NoError(t, admin.Exec(fmt.Sprintf(sql, schema)).Error)
	}
	writer := func() *Server {
		db := open()
		require.NoError(t, db.Exec("SET search_path = "+schema).Error)
		return &Server{db: db, native: DefaultNativeAsset}
	}
	count := func(table string) int64 {
		var n int64
		require.NoError(t, admin.Raw("SELECT count(*) FROM "+schema+"."+table).Scan(&n).Error)
		return n
	}
	day := time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC)
	days := []time.Time{day}
	addr := testAddress(t, 1)
	rows := []BalanceDay{{Chain: "mainnet", Address: addr, Day: day, Height: 120, AnchorHeight: 125, Holdings: `{"liquid":{"uatom":"5"}}`}}

	s := writer()
	_, err := s.appendEach("mainnet", []string{addr}, day, 1, nil, func(a string, mark func(*gorm.DB) error) (int, error) {
		return s.storeWalletDays("mainnet", a, days, rows, 0, func(tx *gorm.DB) error {
			if err := mark(tx); err != nil {
				return err
			}
			var pid int
			if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			return admin.Exec("SELECT pg_terminate_backend(?)", pid).Error
		})
	}, t.Logf)
	require.Error(t, err, "the commit fails on the killed session")
	require.Zero(t, count("tax_balance_days"), "no row of the killed wallet is left")
	require.Zero(t, count("tax_balance_appended"), "and no record that it was rebuilt")

	s = writer()
	_, err = s.appendEach("mainnet", []string{addr}, day, 1, nil, func(a string, mark func(*gorm.DB) error) (int, error) {
		return s.storeWalletDays("mainnet", a, days, rows, 0, mark)
	}, t.Logf)
	require.NoError(t, err)
	require.Equal(t, int64(1), count("tax_balance_days"))
	require.Equal(t, int64(1), count("tax_balance_appended"))
}

// A replay walks every wallet from the tip it was cut at, not the live one,
// through the ordinary and the segmented walk alike.
func TestReplayPinsTheScanPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	day := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC)
	_, ends := spanDays(t, sc, day, day)
	end := ends[0].Height
	require.NoError(t, db.Exec("INSERT INTO tax_balance_builds (chain, from_day, to_day) VALUES (?, ?, ?)", segChain, day.AddDate(0, 0, -1), day).Error)
	require.NoError(t, db.Exec("INSERT INTO tax_validator_rates VALUES (?, 'v', ?, 1, 1)", segChain, end).Error)
	a := sc.wallets[1]
	_, liveAnchor, err := sc.s.rebuildHoldings(segChain, sc.ids, sc.node, a, ends)
	require.NoError(t, err)

	r := sc.s.dryRunReader()
	sp, err := r.pastAppend(segChain, AppendDryRunPast{Day: day, TipBlocks: 3})
	require.NoError(t, err)
	cut := end + 3
	require.Equal(t, cut, sp.scan.FeeGrantsTo)
	require.Less(t, cut, liveAnchor, "the fixture's live tip is past the cut")
	scan, err := r.ledgerScan(segChain)
	require.NoError(t, err)
	require.Equal(t, cut, scan.FeeGrantsTo, "every later read takes the cut scan")
	live, err := sc.s.ledgerScan(segChain)
	require.NoError(t, err)
	require.Greater(t, live.FeeGrantsTo, cut, "the server the reader came from is not pinned")

	_, anchor, err := r.rebuildHoldings(segChain, sc.ids, sc.node, a, ends)
	require.NoError(t, err)
	require.Equal(t, cut, anchor)
	_, segAnchor, failed, err := r.segmentedHoldings(segChain, sc.ids, sc.node, []string{a}, ends, 4, nil)
	require.NoError(t, err)
	require.Nil(t, failed[a])
	require.Equal(t, cut, segAnchor, "the segmented walk takes the cut too")
}

// A wallet delegating to one slashed validator and unbonding from another is
// listed as unbonding, so the replay always rebuilds it.
func TestSlashedStakerListsUnbondingFirst(t *testing.T) {
	w, d := testAddress(t, 1), testAddress(t, 2)
	read := func(v string) ([]stakerShares, []string, error) {
		switch v {
		case "a":
			return []stakerShares{{addr: w}, {addr: d}}, nil, nil
		case "b":
			return nil, []string{w}, nil
		}
		return nil, nil, nil
	}
	unb, dels, missing, err := slashedStakerLists("cosmos", map[string]bool{"a": true, "b": true}, read, map[string]bool{w: true})
	require.NoError(t, err)
	require.Equal(t, []string{w}, unb)
	require.Equal(t, []string{d}, dels)
	require.Equal(t, 1, missing)
}

// An older build whose node was behind stored days as not reached and still
// recorded the wallet rebuilt. Resuming its window, those wallets are rebuilt
// whatever the record says, even when the narrowed plan does not name them.
func TestResumeRebuildsUnreachedPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	require.NoError(t, db.Exec("CREATE TEMP TABLE tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))").Error)
	from, to := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 4, 0, 0, 0, 0, time.UTC)
	days, ends := spanDays(t, sc, from, to)
	stale, fine := sc.wallets[1], sc.wallets[2]
	for _, a := range []string{stale, fine} {
		_, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, a, days, ends, nil)
		require.NoError(t, err)
		require.NoError(t, db.Create(&BalanceAppended{Chain: segChain, Address: a, Through: to}).Error)
	}
	want := storedDays(t, db, stale)
	keep := storedDays(t, db, fine)
	require.NoError(t, db.Exec("INSERT INTO tax_balance_days (chain, address, day, height, anchor_height, status, reason, holdings) VALUES (?, ?, ?, 1, 1, ?, 'the index has not reached the end of this day yet', '{}') ON CONFLICT (chain, address, day) DO UPDATE SET status = excluded.status, reason = excluded.reason, holdings = excluded.holdings", segChain, stale, to, balanceNotReached).Error)
	require.NotEqual(t, want, storedDays(t, db, stale))
	require.NoError(t, db.Exec("INSERT INTO tax_balance_days (chain, address, day, height, anchor_height, status, reason, holdings) VALUES (?, ?, ?, 1, 1, ?, 'before the window', '{}')", segChain, sc.wallets[3], from.AddDate(0, 0, -2), balanceNotReached).Error)
	require.NoError(t, db.Exec("INSERT INTO tax_balance_days (chain, address, day, height, anchor_height, status, reason, holdings) VALUES (?, ?, ?, 1, 1, '', '', '{}')", segChain, sc.wallets[3], from.AddDate(0, 0, -1)).Error)

	redo, err := sc.s.unreachedWallets(segChain, from, to)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{stale: true}, redo, "a row superseded before the window does not count")
	wallets := withWallets(nil, redo)
	require.Equal(t, []string{stale}, wallets)
	var built []string
	_, err = sc.s.appendEach(segChain, withWallets([]string{fine}, redo), to, 1, redo, func(a string, mark func(*gorm.DB) error) (int, error) {
		built = append(built, a)
		return sc.s.buildWalletDays(segChain, sc.ids, sc.node, a, days, ends, mark)
	}, t.Logf)
	require.NoError(t, err)
	require.Equal(t, []string{stale}, built, "the recorded wallet with no unreached day is still skipped")
	require.Equal(t, want, storedDays(t, db, stale), "the unreached day is rebuilt")
	require.Equal(t, keep, storedDays(t, db, fine))
	redo, err = sc.s.unreachedWallets(segChain, from, to)
	require.NoError(t, err)
	require.Empty(t, redo)
}

// A not reached day an older run stored before the window stays in force
// through it when the window's days equal it, as no row repeats it. The
// resumed append rebuilds that wallet even though the run recorded it.
func TestResumeRebuildsCarriedUnreachedPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	require.NoError(t, db.Exec("CREATE TEMP TABLE tax_balance_appended (chain text, address text, through date, PRIMARY KEY (chain, address))").Error)
	from, to := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 4, 0, 0, 0, 0, time.UTC)
	days, ends := spanDays(t, sc, from, to)
	carried := sc.wallets[3]
	reason := "the index has not reached the end of this day yet"
	require.NoError(t, db.Exec("INSERT INTO tax_balance_days (chain, address, day, height, anchor_height, status, reason, holdings) VALUES (?, ?, ?, 1, 1, ?, ?, '{}')", segChain, carried, from.AddDate(0, 0, -1), balanceNotReached, reason).Error)
	prev := BalanceDay{Day: from.AddDate(0, 0, -1), Status: balanceNotReached, Reason: reason, Holdings: "{}"}
	var older []BalanceDay
	for _, d := range days {
		older = append(older, BalanceDay{Chain: segChain, Address: carried, Day: d, Status: balanceNotReached, Reason: reason, Holdings: "{}"})
	}
	require.Empty(t, changedDays(&prev, older), "the older run stored no row in the window")
	require.NoError(t, db.Create(&BalanceAppended{Chain: segChain, Address: carried, Through: to}).Error)

	redo, err := sc.s.unreachedWallets(segChain, from, to)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{carried: true}, redo)
	var built []string
	_, err = sc.s.appendEach(segChain, withWallets(nil, redo), to, 1, redo, func(a string, mark func(*gorm.DB) error) (int, error) {
		built = append(built, a)
		return sc.s.buildWalletDays(segChain, sc.ids, sc.node, a, days, ends, mark)
	}, t.Logf)
	require.NoError(t, err)
	require.Equal(t, []string{carried}, built)
	var first BalanceDay
	require.NoError(t, db.Where("chain = ? AND address = ? AND day = ?", segChain, carried, from.Format(apiDateLayout)).First(&first).Error)
	require.Empty(t, first.Status)
	require.GreaterOrEqual(t, first.AnchorHeight, ends[len(ends)-1].Height)
	redo, err = sc.s.unreachedWallets(segChain, from, to)
	require.NoError(t, err)
	require.Empty(t, redo)
}

// An unfinished full build resumes after its cursor, past wallets an earlier
// run built while its node was behind. Those are built again first.
func TestBuildResumeRebuildsUnreachedPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	from, to := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 4, 0, 0, 0, 0, time.UTC)
	days, ends := spanDays(t, sc, from, to)
	stale := sc.wallets[1]
	_, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, stale, days, ends, nil)
	require.NoError(t, err)
	want := storedDays(t, db, stale)
	require.NoError(t, db.Exec("INSERT INTO tax_balance_days (chain, address, day, height, anchor_height, status, reason, holdings) VALUES (?, ?, ?, 1, 1, ?, 'the index has not reached the end of this day yet', '{}') ON CONFLICT (chain, address, day) DO UPDATE SET status = excluded.status, reason = excluded.reason, holdings = excluded.holdings", segChain, stale, to, balanceNotReached).Error)
	require.NotEqual(t, want, storedDays(t, db, stale))

	all, next, err := sc.s.LedgerAddresses("cosmos", "", 10000)
	require.NoError(t, err)
	require.Empty(t, next)
	require.Contains(t, all, stale)
	cursor := all[len(all)-1]
	require.NoError(t, db.Exec("INSERT INTO tax_balance_builds (chain, from_day, to_day, building_from, building_to, cursor) VALUES (?, ?, ?, ?, ?, ?)", segChain, from.AddDate(0, 0, -1), from.AddDate(0, 0, -1), from, to, cursor).Error)

	require.NoError(t, sc.s.BuildBalanceDays(segChain, "cosmos", sc.node, from, to, 2000, 1, t.Logf))
	require.Equal(t, want, storedDays(t, db, stale), "the wallet behind the cursor is rebuilt")
	b, err := sc.s.balanceBuild(segChain)
	require.NoError(t, err)
	require.Nil(t, b.BuildingFrom)
	require.True(t, b.ToDay.Equal(to))
}

// A replay resolves its tip once: a node that falls below it fails the
// rebuild instead of walking back from a lower block.
func TestReplayPinsTheTipPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	day := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC)
	_, ends := spanDays(t, sc, day, day)
	end := ends[0].Height
	require.NoError(t, db.Exec("INSERT INTO tax_balance_builds (chain, from_day, to_day) VALUES (?, ?, ?)", segChain, day.AddDate(0, 0, -1), day).Error)
	require.NoError(t, db.Exec("INSERT INTO tax_validator_rates VALUES (?, 'v', ?, 1, 1)", segChain, end).Error)
	a := sc.wallets[1]
	cut := end + 3

	r := sc.s.dryRunReader()
	sp, err := r.pastAppend(segChain, AppendDryRunPast{Day: day, TipBlocks: 3})
	require.NoError(t, err)
	unpinned := sc.s.dryRunReader()
	unpinned.pinnedScan = r.pinnedScan
	require.NoError(t, r.pinTip(sp, sc.node))
	require.Equal(t, cut, r.pinnedTip.Height)

	sc.f.latest = cut - 1
	_, anchor, err := unpinned.rebuildHoldings(segChain, sc.ids, sc.node, a, ends)
	require.NoError(t, err)
	require.Equal(t, cut-1, anchor, "without the pin the walk takes the lower block")
	_, _, err = r.rebuildHoldings(segChain, sc.ids, sc.node, a, ends)
	require.ErrorContains(t, err, "below the pinned tip")
	_, _, _, err = r.segmentedHoldings(segChain, sc.ids, sc.node, []string{a}, ends, 4, nil)
	require.ErrorContains(t, err, "below the pinned tip")

	sc.f.latest = cut + 50
	_, anchor, err = r.rebuildHoldings(segChain, sc.ids, sc.node, a, ends)
	require.NoError(t, err)
	require.Equal(t, cut, anchor)
	_, segAnchor, _, err := r.segmentedHoldings(segChain, sc.ids, sc.node, []string{a}, ends, 4, nil)
	require.NoError(t, err)
	require.Equal(t, cut, segAnchor)
}
