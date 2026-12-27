package taxapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	holdReason = "rebuild not proven against chain state"
	holdSetBy  = "ops809 review"
)

// everything rebuilds without a bound, held accounts included.
var everything = StaleOptions{Budget: -1, Rows: -1, Held: true}

// moved is a scenario whose wallets a and b later turn out to have moved 40
// between them at block 186, on a day already stored.
func movedScenario(t *testing.T) (sc *staleScenario, a, b string) {
	sc = newStaleScenario(t)
	a, b = sc.wallets[2], testAddress(t, 90)
	sc.f.move(a, "uatom", -40)
	sc.f.move(b, "uatom", 40)
	sc.build(b)
	return sc, a, b
}

func (sc *staleScenario) versionsOf(addr string) map[string]string {
	out := map[string]string{}
	for k, v := range sc.versions() {
		if strings.HasPrefix(k, addr) {
			out[k] = v
		}
	}
	return out
}

func (sc *staleScenario) held(addr string) string {
	sc.t.Helper()
	var q BalanceStale
	require.NoError(sc.t, sc.db.Where("chain = ? AND address = ?", segChain, addr).Take(&q).Error)
	return q.Held
}

// A permanent hold outlives every new mark of the account and a run that
// also tries held accounts; only its release lets the days be rebuilt.
func TestStaleKeepsPermanentHoldPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	set, err := sc.s.HoldBalanceDays(segChain, "cosmos", []string{a}, holdReason, holdSetBy)
	require.NoError(t, err)
	require.Equal(t, BalanceHoldResult{Listed: 1, Changed: 1}, set)
	before := sc.versionsOf(a)

	sc.lateTransfer(186, a, b, 40)
	require.False(t, sameDays(sc.walked(a), sc.stored(a)), "the rebuild would change the held account")
	for i, opts := range []StaleOptions{DefaultStaleOptions, everything, DefaultStaleOptions} {
		sc.s.SetStaleOptions(opts)
		require.NoError(t, sc.run())
		require.Equal(t, before, sc.versionsOf(a), "run %d rewrote a held account", i)
		require.Equal(t, staleHeldKept, sc.held(a))
		require.Len(t, sc.queued(), 1, "the other account is rebuilt")
		require.NotContains(t, strings.Join(sc.log, "\n"), a)
		// A change of nothing at another old block marks it again.
		sc.lateTransfer(int64(187+i), a, b, 0)
	}
	sc.s.SetStaleOptions(DefaultStaleOptions)

	// The first reason stands.
	set, err = sc.s.HoldBalanceDays(segChain, "cosmos", []string{a}, "another", "someone")
	require.NoError(t, err)
	require.Equal(t, BalanceHoldResult{Listed: 1}, set)
	var h BalanceHold
	require.NoError(t, sc.db.Where("chain = ? AND address = ?", segChain, a).Take(&h).Error)
	require.Equal(t, holdReason, h.Reason)
	require.Equal(t, holdSetBy, h.SetBy)
	require.False(t, h.SetAt.IsZero())
	require.NoError(t, sc.run())
	require.Equal(t, before, sc.versionsOf(a))

	set, err = sc.s.ReleaseBalanceDays(segChain, "cosmos", []string{a})
	require.NoError(t, err)
	require.Equal(t, BalanceHoldResult{Listed: 1, Changed: 1}, set)
	require.Empty(t, sc.held(a), "the change waits its turn again")
	require.NoError(t, sc.run())
	sc.settled(a, b)
}

// A hold set while the account's walk runs still stops the store.
func TestStaleStoreChecksPermanentHoldPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	run, err := sc.s.staleRun(segChain, sc.node, everything)
	require.NoError(t, err)
	var batch []staleWalk
	for _, m := range sc.queued() {
		w, err := run.walk(t.Context(), m, new(atomic.Int64), make(chan struct{}), t.Logf)
		require.NoError(t, err)
		batch = append(batch, w)
	}
	before := sc.versionsOf(a)
	_, err = sc.s.HoldBalanceDays(segChain, "cosmos", []string{a}, holdReason, holdSetBy)
	require.NoError(t, err)
	n, err := run.store(batch)
	require.NoError(t, err)
	require.Equal(t, 1, n.held)
	require.Equal(t, 1, n.rebuilt)
	require.Equal(t, before, sc.versionsOf(a))
	require.Equal(t, staleHeldKept, sc.held(a))
	sc.rollupHolds()
}

// A list that cannot be taken whole sets nothing, and its error names lines,
// never accounts.
func TestHoldBalanceDaysRefusesPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	sc.build()
	a, unknown := sc.wallets[2], testAddress(t, 77)
	for why, c := range map[string]struct {
		list        []string
		reason, who string
	}{
		"listed address 2 is not an account":      {[]string{a, "nonsense"}, holdReason, holdSetBy},
		"listed address 2 is listed twice":        {[]string{a, a}, holdReason, holdSetBy},
		"1 of 2 listed addresses have stored day": {[]string{a, unknown}, holdReason, holdSetBy},
		"needs a reason and who set it":           {[]string{a}, " ", holdSetBy},
		"needs a reason and who set":              {[]string{a}, holdReason, ""},
		"no address":                              {nil, holdReason, holdSetBy},
	} {
		_, err := sc.s.HoldBalanceDays(segChain, "cosmos", c.list, c.reason, c.who)
		require.ErrorContains(t, err, why)
		require.NotContains(t, err.Error(), a)
		require.NotContains(t, err.Error(), unknown)
	}
	var n int64
	require.NoError(t, sc.db.Model(&BalanceHold{}).Count(&n).Error)
	require.Zero(t, n)
}

// The bounded fence of a wallet whose earlier days are not proven survives
// every new mark: no row of the wallet changes, before or after the fence.
func TestStaleKeepsSpanFencePostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	var end time.Time
	for _, r := range sc.stored(a) {
		if r.Day.After(sc.from) {
			end = r.Day.AddDate(0, 0, -1)
		}
	}
	require.False(t, end.IsZero(), "the fence needs a stored day after it")
	fence := func(write bool, before, after io.Writer, expect RebuildExpect) {
		_, err := sc.s.FenceBalanceSpanFor(segChain, "cosmos", nil, []string{a}, sc.from, end, write, before, after, io.Discard, io.Discard, expect)
		require.NoError(t, err)
	}
	var old, now bytes.Buffer
	fence(false, &old, &now, RebuildExpect{})
	sum := func(p []byte) string { h := sha256.Sum256(p); return hex.EncodeToString(h[:]) }
	fence(true, io.Discard, io.Discard, RebuildExpect{Before: sum(old.Bytes()), After: sum(withoutAnchors(now.Bytes()))})
	require.True(t, spanFenced(sc.stored(a)[0]))
	before := sc.versionsOf(a)

	sc.lateTransfer(186, a, b, 40)
	for i, opts := range []StaleOptions{DefaultStaleOptions, everything, DefaultStaleOptions} {
		sc.s.SetStaleOptions(opts)
		require.NoError(t, sc.run())
		require.Equal(t, before, sc.versionsOf(a), "run %d rewrote a fenced account", i)
		require.Equal(t, staleHeldFenced, sc.held(a))
		sc.lateTransfer(int64(187+i), a, b, 0)
	}
	sc.rollupHolds()
}

// A stored day is walked back from the block the walk began at, so a row
// placed later at any block up to that one can change it. The first index of
// a block is no such change.
func TestStaleMarksLateRowsUpToTheWalkPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a, b := testAddress(t, 90), testAddress(t, 91)
	sc.build()
	stored := func(col string, v any) {
		require.NoError(t, sc.db.Model(&BalanceBuild{}).Where("chain = ?", segChain).UpdateColumn(col, v).Error)
	}
	marks := func(h int64) (n int) {
		sc.lateTransfer(h, a, b, 0)
		require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
		for _, q := range sc.queued() {
			if q.Address == a || q.Address == b {
				n++
			}
		}
		require.NoError(t, sc.db.Exec("DELETE FROM tax_balance_stale").Error)
		return n
	}
	// Block 230 is the last at this time.
	at := time.Date(2025, 3, 6, 10, 45, 0, 0, time.UTC)
	stored("updated_at", at)
	require.Equal(t, 2, marks(219))
	require.Equal(t, 2, marks(220))
	require.Equal(t, 2, marks(230))
	require.Zero(t, marks(231))

	require.NoError(t, sc.db.Exec("INSERT INTO report_evidence_log (xid, block_id, logged_at) SELECT pg_current_xact_id(), id, time_stamp + interval '10 seconds' FROM blocks WHERE height = 230").Error)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	require.Empty(t, sc.queued(), "the block's own first index")

	// A build or append that stopped part way has stored days walked back
	// from any block since.
	day := correctionDay(6)
	for _, col := range []string{"building_to", "appending_to"} {
		stored(col, day)
		require.Equal(t, 2, marks(245), col)
		stored(col, nil)
	}
	require.Zero(t, marks(245))
}

// Rows written inside a savepoint carry an id of their own, which no
// snapshot lists while the transaction is open.
func TestStaleSeesSavepointRowsPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	for _, m := range []any{&IndexHole{}, &IndexHoleAddress{}, &IndexHoleClearance{}, &TxInclusion{}, &FailedTxFee{}} {
		require.NoError(t, h.db.AutoMigrate(m))
	}
	payer := testAddress(t, 91)
	h.exec("UPDATE addresses SET address = ? WHERE id = 1", payer)
	h.exec("CREATE TABLE other_writes (n bigint)")
	var snap string
	tx := h.other.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, tx.Exec("SELECT pg_current_xact_id()").Error)
	require.NoError(t, tx.Transaction(func(sub *gorm.DB) error {
		return sub.Exec("INSERT INTO tax_failed_tx_fees (tx_id, charged) VALUES (2, '1uatom')").Error
	}))
	h.exec("INSERT INTO other_writes VALUES (1)")
	require.NoError(t, h.db.Raw("SELECT pg_current_snapshot()::text").Scan(&snap).Error)
	require.NoError(t, tx.Commit().Error)
	found, err := h.server.staleChanges(apiMainnet, "cosmos", []int64{1}, snap, staleSpan{floor: 100, settled: 300, ceil: 300})
	require.NoError(t, err)
	require.True(t, found.accounts[payer])
}

// secondConn is a session of its own on the test database.
func secondConn(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open(os.Getenv("COSMOS_TAX_TEST_DSN")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	return db
}

// While a supply backfill reads the stored days, changed history waits
// instead of voiding it; the backfill holds the lock until it is done.
func TestStaleWaitsForSupplyBackfillPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	before := sc.versions()
	sc.lateTransfer(186, a, b, 40)
	other := secondConn(t)
	require.NoError(t, other.Exec("SELECT pg_advisory_lock(?, hashtext(?))", supplyBackfillLock, segChain).Error)
	require.NoError(t, sc.run())
	require.True(t, sc.said("wait for the supply backfill"))
	require.Equal(t, before, sc.versions())
	require.Len(t, sc.queued(), 2)
	_, err := sc.s.rebuildBalanceDays(segChain, "cosmos", sc.node, []string{a}, time.Time{}, 1, true, io.Discard, io.Discard, io.Discard, RebuildExpect{}, t.Logf)
	require.ErrorIs(t, err, errStaleBackfill)
	require.Equal(t, before, sc.versions())
	require.NoError(t, other.Exec("SELECT pg_advisory_unlock_all()").Error)

	free := func() (ok bool) {
		require.NoError(t, other.Raw("SELECT pg_try_advisory_xact_lock_shared(?, hashtext(?))", supplyBackfillLock, segChain).Scan(&ok).Error)
		return ok
	}
	var during []bool
	_, err = sc.s.BackfillSupplyRollup(segChain, 1000, true, func(string, ...any) { during = append(during, free()) })
	require.NoError(t, err)
	require.NotEmpty(t, during)
	require.NotContains(t, during, true)
	require.True(t, free())

	require.NoError(t, sc.run())
	sc.settled(a, b)
}

// A dry run counts what the next run would do by reason and writes nothing.
func TestStaleDryRunPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	held, fenced, deferred, first := sc.wallets[2], sc.wallets[5], sc.wallets[3], testAddress(t, 90)
	other := testAddress(t, 40)
	sc.build()
	_, err := sc.s.HoldBalanceDays(segChain, "cosmos", []string{held}, holdReason, holdSetBy)
	require.NoError(t, err)
	require.NoError(t, sc.db.Model(&BalanceDay{}).Where("address = ? AND day = ?", fenced, sc.stored(fenced)[0].Day).Updates(map[string]any{"status": balanceIncompleteS, "reason": spanFenceReason(correctionDay(4))}).Error)
	require.NoError(t, sc.db.Exec("INSERT INTO tax_balance_deferred VALUES (?, ?, 1, now())", segChain, deferred).Error)
	for i, a := range []string{held, fenced, deferred, first} {
		sc.lateTransfer(int64(186+i), a, other, 0)
	}
	failed := sc.wallets[0]
	require.NoError(t, sc.db.Create(&BalanceStale{Chain: segChain, Address: failed, MarkedAt: time.Now().UTC(), Tries: 3, Held: staleHeldFailed}).Error)
	tables := func() (out string) {
		require.NoError(t, sc.db.Raw("SELECT coalesce((SELECT string_agg(q::text, ';' ORDER BY address) FROM tax_balance_stale q), '') || (SELECT c::text FROM tax_balance_stale_cursors c)").Scan(&out).Error)
		return out
	}
	was, days := tables(), sc.versions()
	require.NoError(t, sc.db.Exec("SET default_transaction_read_only = on").Error)
	plan, err := sc.s.StaleDryRun(segChain, "cosmos", DefaultStaleOptions)
	require.NoError(t, err)
	require.NoError(t, sc.db.Exec("SET default_transaction_read_only = off").Error)
	require.Equal(t, 1, plan.Queued)
	require.Equal(t, 5, plan.Found)
	require.Equal(t, 6, plan.Total())
	require.Equal(t, 2, plan.Rebuild, "the new account and the other side of the transfers")
	require.Equal(t, 2, plan.First)
	require.Equal(t, map[string]int{staleHeldKept: 1, staleHeldFenced: 1, staleHeldDeferred: 1, staleHeldFailed: 1}, plan.Held)
	require.Equal(t, was, tables())
	require.Equal(t, days, sc.versions())

	plan, err = sc.s.StaleDryRun(segChain, "cosmos", StaleOptions{Budget: -1, Rows: 0})
	require.NoError(t, err)
	require.Equal(t, 2, plan.Held[staleHeldBusy])
	require.Zero(t, plan.Rebuild)

	// Before the first run there is no point to read changes from.
	require.NoError(t, sc.db.Exec("DELETE FROM tax_balance_stale_cursors").Error)
	plan, err = sc.s.StaleDryRun(segChain, "cosmos", DefaultStaleOptions)
	require.NoError(t, err)
	require.True(t, plan.NoStart)
	require.NoError(t, sc.db.Exec("DROP TABLE tax_balance_stale, tax_balance_stale_cursors, tax_balance_holds").Error)
	plan, err = sc.s.StaleDryRun(segChain, "cosmos", DefaultStaleOptions)
	require.NoError(t, err)
	require.True(t, plan.NoStart)
	require.Zero(t, plan.Total())
}

// An index hole that is gone, or that no longer names an account, queues the
// accounts it named, in the transaction that drops it.
func TestQueueStaleAddressesPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	_, err := sc.s.HoldBalanceDays(segChain, "cosmos", []string{a}, holdReason, holdSetBy)
	require.NoError(t, err)
	require.NoError(t, sc.db.Create(&BalanceStale{Chain: segChain, Address: b, MarkedAt: correctionDay(1), Tries: 2, Held: staleHeldWorse}).Error)
	require.NoError(t, sc.db.Transaction(func(tx *gorm.DB) error { return queueStale(tx, segChain, []string{a, b}, time.Now()) }))
	require.Equal(t, staleHeldKept, sc.held(a))
	require.Empty(t, sc.held(b))

	require.NoError(t, sc.db.Exec("DELETE FROM tax_balance_stale").Error)
	unnamed := func() (n int64) {
		require.NoError(t, sc.db.Raw("SELECT unnamed FROM tax_balance_stale_cursors").Scan(&n).Error)
		return n
	}
	known := indexHoleChange{Before: IndexHole{Chain: segChain, Height: 190, AddressesKnown: true}, BeforeAddresses: []IndexHoleAddress{{Address: a}, {Address: b}}}
	stays := known
	stays.After, stays.AfterAddresses = &IndexHole{}, known.BeforeAddresses[1:]
	require.NoError(t, queueDroppedHole(sc.db, stays))
	require.Equal(t, staleHeldKept, sc.held(a))
	require.Len(t, sc.queued(), 1)
	require.NoError(t, queueDroppedHole(sc.db, known))
	require.Len(t, sc.queued(), 2)
	require.Zero(t, unnamed())
	require.NoError(t, queueDroppedHole(sc.db, indexHoleChange{Before: IndexHole{Chain: segChain, Height: 191}}))
	require.EqualValues(t, 1, unnamed())
	require.NoError(t, sc.db.Exec("DROP TABLE tax_balance_stale, tax_balance_stale_cursors, tax_balance_holds").Error)
	require.NoError(t, sc.db.Transaction(func(tx *gorm.DB) error { return queueStale(tx, segChain, []string{a, b}, time.Now()) }), "no queue yet")
}

// Days before the span that a backward build is still storing are not
// compared, and a change among them is not lost.
func TestStaleWaitsForBackwardBuildPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	before := sc.versions()
	require.NoError(t, sc.db.Create(&BalanceBackBuild{Chain: segChain, FromDay: correctionDay(1), ToDay: correctionDay(1)}).Error)
	sc.lateTransfer(140, a, b, 0)
	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.run())
	require.True(t, sc.said("wait for the unfinished build"))
	require.Equal(t, before, sc.versions())
	require.Empty(t, sc.held(a))
	require.Empty(t, sc.held(b))
	require.NoError(t, sc.db.Exec("DELETE FROM tax_balance_backbuilds").Error)
	require.NoError(t, sc.run())
	sc.settled(a, b)
}

// An account whose store fails is counted on its own and does not keep the
// others of its batch from being stored.
func TestStaleStoresAroundFailingAccountPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.db.Exec("CREATE FUNCTION pg_temp.refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused for %', OLD.address; END $$").Error)
	require.NoError(t, sc.db.Exec("CREATE TRIGGER refuse BEFORE UPDATE OR DELETE ON tax_balance_days FOR EACH ROW WHEN (OLD.address = '"+a+"') EXECUTE FUNCTION pg_temp.refuse()").Error)
	before := sc.versionsOf(a)
	for i := 1; i <= staleTries; i++ {
		require.NoError(t, sc.run())
		q := sc.queued()
		require.Len(t, q, 1)
		require.Equal(t, a, q[0].Address)
		require.Equal(t, i, q[0].Tries)
		require.True(t, sameDays(sc.walked(b), sc.stored(b)))
		require.NotContains(t, strings.Join(sc.log, "\n"), a)
	}
	require.Equal(t, staleHeldFailed, sc.held(a))
	require.Equal(t, before, sc.versionsOf(a))
	sc.rollupHolds()
}

// A journal that was switched off and on again between two runs reads as
// sound at both, so its definition is compared too.
func TestStaleCountsChangedJournalPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	sc.build()
	trust := staleJournalTrust
	staleJournalTrust = func(db *gorm.DB) (evidenceTrust, error) {
		tr, err := trust(db)
		tr.Meta = "another definition"
		return tr, err
	}
	require.NoError(t, sc.run())
	require.True(t, sc.said("WARNING: 1 index changes"))
	require.NoError(t, sc.s.StaleBaseline(segChain, t.Logf))
	require.NoError(t, sc.run())
	require.False(t, sc.said("WARNING"))
}

// A transaction included twice moves the day of the copy that took effect,
// also when the block its row is dated at lies outside the stored days.
func TestStaleMarksEffectiveInclusionPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a, b := testAddress(t, 90), testAddress(t, 91)
	sc.build()
	sc.lateTransfer(140, a, b, 0)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	require.Empty(t, sc.queued(), "below the stored days")
	sc.lateTransfer(141, a, b, 0)
	require.NoError(t, sc.db.Exec("INSERT INTO tax_tx_inclusions (tx_id, chain, height, tx_index, hash, block_id, code, effective, recorded_at) SELECT x.id, ?, h.height, 0, 'INC', h.height, 0, h.effective, now() FROM (SELECT max(id) AS id FROM txes WHERE block_id = 141) x, (VALUES (141, false), (186, true)) h(height, effective)", segChain).Error)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	require.Len(t, sc.queued(), 2)
}

// A list the size of an upgrade's payouts is held in one call and costs a run
// no walk: each queued account is looked up by key.
func TestHoldLongListPostgres(t *testing.T) {
	sc, a, b := movedScenario(t)
	const n = 12000
	list := make([]string, n)
	days := make([]BalanceDay, n)
	for i := range list {
		sum := sha256.Sum256([]byte{byte(i), byte(i >> 8), 'h'})
		addr, err := bech32.ConvertAndEncode("cosmos", sum[:20])
		require.NoError(t, err)
		list[i] = addr
		days[i] = BalanceDay{Chain: segChain, Address: addr, Day: sc.from, Height: 171, AnchorHeight: 250, Holdings: `{"liquid":{"uatom":"3"}}`}
	}
	require.NoError(t, sc.db.CreateInBatches(days, 1000).Error)
	before := sc.versionsOf(list[0])
	took := func(what string, f func()) {
		start := time.Now()
		f()
		t.Logf("%s: %s", what, time.Since(start).Round(time.Millisecond))
	}
	took("hold", func() {
		set, err := sc.s.HoldBalanceDays(segChain, "cosmos", append(list[:n:n], a), holdReason, holdSetBy)
		require.NoError(t, err)
		require.Equal(t, BalanceHoldResult{Listed: n + 1, Changed: n + 1}, set)
	})
	sc.lateTransfer(186, a, b, 40)
	took("queue all", func() {
		require.NoError(t, sc.db.Transaction(func(tx *gorm.DB) error { return queueStale(tx, segChain, list, time.Now()) }))
	})
	sc.s.SetStaleOptions(everything)
	took("run", func() { require.NoError(t, sc.run()) })
	require.True(t, sc.said("1 of 1 queued addresses walked, 1 rebuilt"), "only the account that is not held")
	var kept int64
	require.NoError(t, sc.db.Model(&BalanceStale{}).Where("held = ?", staleHeldKept).Count(&kept).Error)
	require.EqualValues(t, n+1, kept)
	require.Equal(t, before, sc.versionsOf(list[0]))
	took("release", func() {
		set, err := sc.s.ReleaseBalanceDays(segChain, "cosmos", list)
		require.NoError(t, err)
		require.Equal(t, BalanceHoldResult{Listed: n, Changed: n}, set)
	})
}
