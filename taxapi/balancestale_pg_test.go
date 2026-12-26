package taxapi

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// staleScenario is a built span of 2025-03-02 to 2025-03-05 (blocks 148 to
// 219 move its days) with the change journal's tables in place.
type staleScenario struct {
	*segScenario
	t        *testing.T
	db       *gorm.DB
	from, to time.Time
	log      []string
}

func newStaleScenario(t *testing.T) *staleScenario {
	t.Helper()
	sc := &staleScenario{segScenario: newSegScenario(t), t: t, from: correctionDay(2), to: correctionDay(5)}
	sc.db = sc.s.db
	sc.s.SetSupplyRollup(true)
	for _, sql := range []string{
		"CREATE TEMP TABLE report_evidence_log (xid xid8 NOT NULL, block_id bigint, logged_at timestamptz NOT NULL DEFAULT clock_timestamp())",
		"CREATE UNIQUE INDEX ON report_evidence_log (xid, block_id) NULLS NOT DISTINCT",
		"CREATE TEMP TABLE report_evidence_link (xid xid8 NOT NULL, address text, logged_at timestamptz NOT NULL DEFAULT clock_timestamp())",
		"CREATE TEMP TABLE report_evidence_state (id boolean PRIMARY KEY DEFAULT true, install_xid xid8 NOT NULL, trusted boolean NOT NULL DEFAULT true)",
		"CREATE TEMP TABLE report_evidence_pruned (id boolean PRIMARY KEY DEFAULT true, below xid8 NOT NULL DEFAULT '0')",
		"INSERT INTO report_evidence_state (install_xid) VALUES (pg_current_xact_id())",
		"INSERT INTO report_evidence_pruned DEFAULT VALUES",
		"CREATE TEMP TABLE tax_fee_payer_moves (tx_id bigint, indexed_payer_id bigint, payer_id bigint)",
	} {
		require.NoError(t, sc.db.Exec(sql).Error, sql)
	}
	require.NoError(t, sc.db.AutoMigrate(&BalanceStale{}, &BalanceStaleCursor{}, &BalanceHold{}, &BalanceAppended{}))
	trust := staleJournalTrust
	t.Cleanup(func() { staleJournalTrust = trust })
	staleJournalTrust = func(*gorm.DB) (evidenceTrust, error) {
		return evidenceTrust{Installed: true, Trusted: true, Meta: apiTest, Triggers: len(evidenceTriggerNames()), ForeignKeys: len(evidenceForeignKeys)}, nil
	}
	return sc
}

// build stores the span's days of the scenario's wallets and more, and
// sets the point changes are followed from.
func (sc *staleScenario) build(more ...string) {
	sc.t.Helper()
	days, ends := spanDays(sc.t, sc.segScenario, sc.from, sc.to)
	for _, a := range append(append([]string(nil), sc.wallets...), more...) {
		_, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, a, days, ends, nil)
		require.NoError(sc.t, err)
	}
	b := BalanceBuild{Chain: segChain, FromDay: &sc.from, ToDay: &sc.to, UpdatedAt: sc.to.AddDate(0, 0, 1)}
	require.NoError(sc.t, sc.db.Create(&b).Error)
	_, err := sc.s.BackfillSupplyRollup(segChain, 1000, true, sc.t.Logf)
	require.NoError(sc.t, err)
	require.NoError(sc.t, sc.run())
}

func (sc *staleScenario) run() error {
	return sc.runThrough(sc.to)
}

func (sc *staleScenario) runThrough(day time.Time) error {
	sc.log = nil
	return sc.s.AppendBalanceDays(segChain, "cosmos", sc.node, day, 1, func(f string, a ...any) {
		line := fmt.Sprintf(f, a...)
		sc.log = append(sc.log, line)
		sc.t.Log(line)
	})
}

// late runs insert as one transaction of the indexer that names block h.
func (sc *staleScenario) late(h int64, insert func()) {
	sc.t.Helper()
	insert()
	require.NoError(sc.t, sc.db.Exec("INSERT INTO report_evidence_log (xid, block_id) VALUES (pg_current_xact_id(), ?)", h).Error)
}

// lateTransfer writes a transfer the node's balances already carry.
func (sc *staleScenario) lateTransfer(h int64, from, to string, amt int64) {
	coin := fmt.Sprintf("%duatom", amt)
	sc.late(h, func() {
		sc.f.msg(h, fxe("coin_spent", "spender", from, "amount", coin), fxe("coin_received", "receiver", to, "amount", coin))
	})
}

func (sc *staleScenario) stored(addr string) []BalanceDay {
	sc.t.Helper()
	var rows []BalanceDay
	require.NoError(sc.t, sc.db.Where("chain = ? AND address = ?", segChain, addr).Order("day").Find(&rows).Error)
	return rows
}

func (sc *staleScenario) walked(addr string) []BalanceDay {
	sc.t.Helper()
	days, ends := spanDays(sc.t, sc.segScenario, sc.from, sc.to)
	rows, err := sc.s.walletDayRows(segChain, sc.ids, sc.node, addr, days, ends)
	require.NoError(sc.t, err)
	return rows
}

func sameDays(want, got []BalanceDay) bool {
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if !want[i].Day.Equal(got[i].Day) || want[i].Status != got[i].Status || want[i].Reason != got[i].Reason || !sameJSON(want[i].Holdings, got[i].Holdings) {
			return false
		}
	}
	return true
}

// settled requires addrs' stored days to equal a full walk, the supply
// rollup to equal a sum of the stored days, and nothing left queued.
func (sc *staleScenario) settled(addrs ...string) {
	sc.t.Helper()
	for i, a := range addrs {
		require.True(sc.t, sameDays(sc.walked(a), sc.stored(a)), "stored days of address %d differ from its history", i)
	}
	sc.rollupHolds()
	require.Empty(sc.t, sc.queued())
}

func (sc *staleScenario) rollupHolds() {
	sc.t.Helper()
	var after []BalanceSupplyDay
	require.NoError(sc.t, sc.db.Where("chain = ?", segChain).Order("day").Find(&after).Error)
	require.NotEmpty(sc.t, after)
	require.NoError(sc.t, sc.db.Where("chain = ?", segChain).Delete(&BalanceSupplyDay{}).Error)
	_, err := sc.s.BackfillSupplyRollup(segChain, 1000, true, func(string, ...any) {})
	require.NoError(sc.t, err)
	for _, r := range after {
		again, ok, err := sc.s.SupplyRollupDay(segChain, r.Day)
		require.NoError(sc.t, err)
		require.True(sc.t, ok)
		sameRollup(sc.t, again, r)
	}
}

func (sc *staleScenario) queued() []BalanceStale {
	sc.t.Helper()
	var q []BalanceStale
	require.NoError(sc.t, sc.db.Where("chain = ?", segChain).Order("address").Find(&q).Error)
	return q
}

func (sc *staleScenario) versions() map[string]string {
	sc.t.Helper()
	var rows []struct{ K, V string }
	require.NoError(sc.t, sc.db.Raw("SELECT address || day AS k, xmin::text || ctid::text AS v FROM tax_balance_days").Scan(&rows).Error)
	out := map[string]string{}
	for _, r := range rows {
		out[r.K] = r.V
	}
	return out
}

func (sc *staleScenario) said(part string) bool {
	return strings.Contains(strings.Join(sc.log, "\n"), part)
}

// Gap 1: a transaction placed at a height whose day is already stored
// rebuilds the accounts it names, and rewrites no day it does not change.
func TestAppendRebuildsLateRowOfStoredDayPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a, b := sc.wallets[2], sc.wallets[5]
	sc.f.move(a, "uatom", -40)
	sc.f.move(b, "uatom", 40)
	sc.build()
	before := sc.versions()
	last := sc.stored(a)

	sc.lateTransfer(186, a, b, 40)
	require.False(t, sameDays(sc.walked(a), last), "the late row must change a stored day")
	require.NoError(t, sc.run())
	sc.settled(a, b)

	after, changed := sc.versions(), 0
	for k, v := range before {
		if after[k] == v {
			continue
		}
		changed++
		require.True(t, strings.HasPrefix(k, a) || strings.HasPrefix(k, b), "a day of an account the row does not name was rewritten")
		require.Less(t, k[len(k)-10:], "2025-03-05", "a day at or after the change was rewritten")
	}
	require.Positive(t, changed)

	// Nothing new: the next hour writes nothing.
	after = sc.versions()
	require.NoError(t, sc.run())
	require.Equal(t, after, sc.versions())
}

// Gap 1: a filled index hole reaches the accounts the hole named, also when
// the hole's own row is gone.
func TestAppendRebuildsClearedHolePostgres(t *testing.T) {
	sc := newStaleScenario(t)
	hidden := testAddress(t, 90)
	sc.f.move(hidden, "uatom", 10)
	require.NoError(t, sc.db.Exec("INSERT INTO tax_index_holes VALUES (?, 190, 1, true)", segChain).Error)
	require.NoError(t, sc.db.Exec("INSERT INTO tax_index_hole_addresses VALUES (?, 190, ?)", segChain, hidden).Error)
	sc.build(hidden)
	require.NotEmpty(t, sc.stored(hidden)[0].Status, "a hole that names the account leaves its earlier days unknown")

	require.NoError(t, sc.db.Exec("INSERT INTO tax_index_hole_clearances VALUES (?, 190, 1, 1, 1, now())", segChain).Error)
	require.NoError(t, sc.run())
	sc.settled(hidden)
	require.Empty(t, sc.stored(hidden)[0].Status)
}

// Gap 1: an address a correction took off a row is rebuilt too.
func TestAppendRebuildsAddressTakenOffRowPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	was, is, other := testAddress(t, 90), testAddress(t, 91), testAddress(t, 40)
	sc.f.move(is, "uatom", 25)
	sc.f.msg(180, fxe("coin_spent", "spender", other, "amount", "25uatom"), fxe("coin_received", "receiver", was, "amount", "25uatom"))
	sc.build(was, is)
	require.NoError(t, sc.db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec("UPDATE message_event_attributes SET value = ? WHERE value = ?", is, was).Error)
		require.NoError(t, tx.Exec("INSERT INTO report_evidence_log (xid, block_id) VALUES (pg_current_xact_id(), 180)").Error)
		return tx.Exec("INSERT INTO report_evidence_link (xid, address) VALUES (pg_current_xact_id(), ?), (pg_current_xact_id(), ?)", was, is).Error
	}))
	require.NoError(t, sc.run())
	sc.settled(was, is)
}

// Gap 2: an account first named by a row placed at an old height gets the
// whole span; one that never held anything in it gets no row.
func TestAppendStoresAccountFirstNamedLatePostgres(t *testing.T) {
	sc := newStaleScenario(t)
	holder, passer, other := testAddress(t, 90), testAddress(t, 91), testAddress(t, 40)
	sc.f.move(holder, "uatom", 70)
	sc.build()
	require.Empty(t, sc.stored(holder))

	sc.lateTransfer(160, other, holder, 70)
	sc.late(161, func() {
		sc.f.msg(161, fxe("coin_received", "receiver", passer, "amount", "5uatom"), fxe("coin_spent", "spender", passer, "amount", "5uatom"))
	})
	require.NoError(t, sc.run())
	sc.settled(holder, other)
	rows := sc.stored(holder)
	require.Len(t, rows, 2)
	require.True(t, rows[0].Day.Equal(sc.from))
	require.Empty(t, sc.stored(passer), "an account that held nothing at any day's end is not stored")
	require.True(t, sc.said("2 stored for the first time"))
}

// Gap 3: a corrected charge of a failed transaction, a granter recorded late
// and a moved payer each rebuild the accounts that paid.
func TestAppendRebuildsCorrectedFeesPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	payer, granter := testAddress(t, 90), testAddress(t, 91)
	sc.f.move(payer, "uatom", 1000)
	sc.f.move(granter, "uatom", 1000)
	sc.f.fee(190, payer, 30, true)
	sc.f.fee(165, payer, 7, false)
	sc.f.fee(170, payer, 9, false)
	sc.f.move(payer, "uatom", 30-12+7+9)
	sc.f.move(granter, "uatom", -7-9)
	sc.build(payer, granter)
	tx := func(h int64) (id int64) {
		require.NoError(t, sc.db.Raw("SELECT x.id FROM txes x JOIN fees f ON f.tx_id = x.id WHERE x.block_id = ? AND f.payer_address_id = ?", h, sc.f.addrID(payer)).Scan(&id).Error)
		return id
	}

	require.NoError(t, sc.db.Exec("UPDATE tax_failed_tx_fees SET charged = '12uatom' WHERE tx_id = ?", tx(190)).Error)
	require.NoError(t, sc.run())
	require.True(t, sc.said("1 of 1 queued addresses walked, 1 rebuilt"), "only the payer")
	sc.settled(payer)

	require.NoError(t, sc.db.Exec("INSERT INTO tax_fee_grants VALUES (?, ?)", tx(165), granter).Error)
	require.NoError(t, sc.run())
	sc.settled(payer, granter)

	require.NoError(t, sc.db.Exec("INSERT INTO tax_fee_payer_moves VALUES (?, ?, ?)", tx(170), sc.f.addrID(payer), sc.f.addrID(granter)).Error)
	require.NoError(t, sc.run())
	sc.settled(payer, granter)
}

// A run that also appends a day stores that day first and the late change
// after it, over the whole new span.
func TestAppendNewDayAndLateRowPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a, b := sc.wallets[2], sc.wallets[3]
	sc.f.move(a, "uatom", -40)
	sc.f.move(b, "uatom", 40)
	sc.build()
	for _, v := range sc.f.validators {
		for _, h := range []int{219, 243} {
			require.NoError(t, sc.db.Exec("INSERT INTO tax_validator_rates VALUES (?, ?, ?, ?, ?)", segChain, v.op, h, v.tokens, v.shares).Error)
		}
	}
	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.runThrough(correctionDay(6)))
	sc.to = correctionDay(6)
	require.True(t, sc.said("appended 2025-03-06"))
	sc.settled(a, b)
}

// A change above the last stored day belongs to the append, and one at or
// below the end of the first stored day moves no stored day.
func TestStaleMarksOnlyStoredHeightsPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a, b := testAddress(t, 90), testAddress(t, 91)
	sc.build()
	sc.lateTransfer(147, a, b, 1)
	sc.lateTransfer(220, a, b, 1)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	require.Empty(t, sc.queued())
	sc.lateTransfer(148, a, b, 1)
	sc.lateTransfer(219, a, b, 1)
	require.NoError(t, sc.s.markStale(segChain, "cosmos", t.Logf))
	require.Len(t, sc.queued(), 2)
}

// Out of budget, over the row limit, fenced, deferred: the days stay as they
// are, the account stays queued, and the reason is kept.
func TestStaleHoldsPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a, b := sc.wallets[2], sc.wallets[5]
	sc.f.move(a, "uatom", -40)
	sc.f.move(b, "uatom", 40)
	sc.build()
	before := sc.versions()
	sc.lateTransfer(186, a, b, 40)

	sc.s.SetStaleOptions(StaleOptions{Budget: 0, Rows: 20000})
	require.NoError(t, sc.run())
	require.Len(t, sc.queued(), 2)
	require.True(t, sc.said("wait for the next run"))

	sc.s.SetStaleOptions(StaleOptions{Budget: -1, Rows: 1})
	require.NoError(t, sc.run())
	for _, q := range sc.queued() {
		require.Equal(t, staleHeldBusy, q.Held)
	}
	require.NoError(t, sc.run())
	require.True(t, sc.said("2 addresses with changed history are held"))
	require.Equal(t, before, sc.versions())

	require.NoError(t, sc.db.Exec("INSERT INTO tax_balance_deferred VALUES (?, ?, 1, now())", segChain, a).Error)
	sc.s.SetStaleOptions(StaleOptions{Budget: -1, Rows: -1, Held: true})
	require.NoError(t, sc.run())
	q := sc.queued()
	require.Len(t, q, 1)
	require.Equal(t, a, q[0].Address)
	require.Equal(t, staleHeldDeferred, q[0].Held)

	require.NoError(t, sc.db.Exec("DELETE FROM tax_balance_deferred").Error)
	require.NoError(t, sc.run())
	sc.settled(a, b)
}

// A change that names no block is counted and kept in view until an
// operator sets a new start.
func TestStaleUnnamedChangesPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	sc.build()
	require.NoError(t, sc.db.Exec("INSERT INTO report_evidence_log (xid, block_id) VALUES (pg_current_xact_id(), NULL)").Error)
	// A bulk writer that names its block leaves no unnamed change.
	require.NoError(t, sc.db.Exec("INSERT INTO report_evidence_log (xid, block_id) VALUES (pg_current_xact_id(), NULL), (pg_current_xact_id(), 170)").Error)
	require.NoError(t, sc.run())
	require.True(t, sc.said("WARNING: 1 index changes"))
	require.NoError(t, sc.run())
	require.True(t, sc.said("WARNING: 1 index changes"))
	require.NoError(t, sc.s.StaleBaseline(segChain, t.Logf))
	require.NoError(t, sc.run())
	require.False(t, sc.said("WARNING"))
}

// A stretch the journal no longer shows is the run's error and keeps the
// cursor, so nothing is skipped in silence.
func TestStaleRefusesLostChangesPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	sc.build()
	cursor := func() (c BalanceStaleCursor) {
		require.NoError(t, sc.db.Where("chain = ?", segChain).Take(&c).Error)
		return c
	}
	kept := cursor()
	for sql, why := range map[string]string{
		"UPDATE report_evidence_pruned SET below = '4000000000'":             "trimmed",
		"UPDATE report_evidence_state SET install_xid = '4000000000'":        "installed after",
		"UPDATE tax_balance_stale_cursors SET snapshot = '9000:9999999999:'": "older than the last run",
	} {
		require.NoError(t, sc.db.Exec(sql).Error)
		err := sc.run()
		require.ErrorContains(t, err, why)
		require.True(t, staleUnread(err))
		require.True(t, kept.ReadAt.Equal(cursor().ReadAt))
		require.NoError(t, sc.db.Exec("UPDATE report_evidence_pruned SET below = '0'").Error)
		require.NoError(t, sc.db.Exec("UPDATE report_evidence_state SET install_xid = '3'").Error)
		require.NoError(t, sc.db.Exec("UPDATE tax_balance_stale_cursors SET snapshot = ?", kept.Snapshot).Error)
	}
	require.NoError(t, sc.run())
}

func TestStaleDiff(t *testing.T) {
	day := func(n int, holdings, status string) BalanceDay {
		return BalanceDay{Day: correctionDay(n), Holdings: holdings, Status: status}
	}
	one, two, none := `{"liquid":{"uatom":"41"}}`, `{"liquid":{"uatom":"42"}}`, `{}`
	for name, c := range map[string]struct {
		old, rows []BalanceDay
		put, drop int
		held      string
	}{
		"equal":                        {old: []BalanceDay{day(2, one, "")}, rows: []BalanceDay{day(2, one, "")}},
		"changed first day":            {old: []BalanceDay{day(2, one, ""), day(4, two, "")}, rows: []BalanceDay{day(2, two, "")}, put: 1, drop: 1},
		"never held":                   {rows: []BalanceDay{day(2, none, "")}},
		"first stored":                 {rows: []BalanceDay{day(2, none, ""), day(3, one, "")}, put: 2},
		"stored part way, same":        {old: []BalanceDay{day(4, one, "")}, rows: []BalanceDay{day(2, none, ""), day(4, one, "")}},
		"stored part way, held before": {old: []BalanceDay{day(4, one, "")}, rows: []BalanceDay{day(2, none, ""), day(3, one, "")}, put: 2, drop: 1},
		"stored part way, now later":   {old: []BalanceDay{day(4, one, "")}, rows: []BalanceDay{day(2, none, ""), day(5, one, "")}, put: 2},
		"exact to incomplete":          {old: []BalanceDay{day(2, one, "")}, rows: []BalanceDay{day(2, none, balanceIncompleteS), day(3, one, "")}, held: staleHeldWorse},
		"incomplete to exact":          {old: []BalanceDay{day(2, none, balanceIncompleteS), day(3, one, "")}, rows: []BalanceDay{day(2, one, "")}, put: 1, drop: 1},
		"pending reindex":              {old: []BalanceDay{day(2, none, balanceReindexPending)}, rows: []BalanceDay{day(2, one, "")}, held: staleHeldFenced},
	} {
		got, err := staleDiff(nil, c.old, c.rows, "")
		require.NoError(t, err, name)
		require.Equal(t, c.held, got.held, name)
		if c.held == "" {
			require.Len(t, got.put, c.put, name)
			require.Len(t, got.drop, c.drop, name)
		}
	}
}

// A walk of the whole span that cannot settle a day stored as exact is not
// stored: the unmatched slash in the span leaves this account's walk
// incomplete, while its last day was appended exact.
func TestStaleHoldsExactDayTurnedIncompletePostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a := sc.wallets[5]
	sc.build()
	for _, v := range sc.f.validators {
		for _, h := range []int{219, 243} {
			require.NoError(t, sc.db.Exec("INSERT INTO tax_validator_rates VALUES (?, ?, ?, ?, ?)", segChain, v.op, h, v.tokens, v.shares).Error)
		}
	}
	sc.lateTransfer(225, testAddress(t, 40), a, 0)
	require.NoError(t, sc.runThrough(correctionDay(6)))
	before := sc.stored(a)
	require.Empty(t, before[len(before)-1].Status)
	sc.lateTransfer(186, testAddress(t, 40), a, 40)
	require.NoError(t, sc.runThrough(correctionDay(6)))
	require.Equal(t, before, sc.stored(a))
	q := sc.queued()
	require.Len(t, q, 1)
	require.Equal(t, staleHeldWorse, q[0].Held)
	sc.rollupHolds()
}

// Against the journal's own triggers: an indexer's late event row and a
// payer moved on a fee row name their accounts, and a bulk session's change
// is counted when its writer names no block.
func TestStaleReadsRealJournalPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	for _, m := range []any{&IndexHole{}, &IndexHoleAddress{}, &IndexHoleClearance{}, &TxInclusion{}} {
		require.NoError(t, h.db.AutoMigrate(m))
	}
	read := func(snap string) staleFound {
		found, err := h.server.staleChanges(apiMainnet, "cosmos", []int64{1}, snap, staleSpan{floor: 100, settled: 300, ceil: 300})
		require.NoError(t, err)
		return found
	}
	payer, moved := testAddress(t, 91), testAddress(t, 92)
	h.exec("UPDATE addresses SET address = CASE id WHEN 1 THEN ? ELSE ? END", payer, moved)
	var snap string
	require.NoError(t, h.db.Raw("SELECT pg_current_snapshot()::text").Scan(&snap).Error)
	require.Empty(t, read(snap).accounts)

	late := testAddress(t, 90)
	h.exec("INSERT INTO message_event_attributes (message_event_id, value, index, message_event_attribute_key_id) VALUES (3, ?, 5, 1)", late)
	found := read(snap)
	require.Equal(t, 1, found.blocks)
	require.True(t, found.accounts[late])
	require.Zero(t, found.unnamed)
	snap = found.snapshot
	require.Empty(t, read(snap).accounts, "a change is read once")

	h.exec("UPDATE fees SET payer_address_id = 2 WHERE tx_id = 2")
	found = read(snap)
	require.True(t, found.accounts[payer], "the payer the fee was taken off")
	require.True(t, found.accounts[moved])
	snap = found.snapshot

	// Below the first stored day's end.
	h.exec("UPDATE fees SET amount = 1 WHERE tx_id = 1")
	require.Empty(t, read(snap).accounts)

	h.exec("SET report_evidence.bulk = on; UPDATE fees SET amount = 2 WHERE tx_id = 2; RESET report_evidence.bulk")
	found = read(snap)
	require.EqualValues(t, 1, found.unnamed)
	require.Empty(t, found.accounts)

	h.exec("UPDATE report_evidence_state SET trusted = false")
	_, err := h.server.staleChanges(apiMainnet, "cosmos", []int64{1}, snap, staleSpan{floor: 100, settled: 300, ceil: 300})
	require.True(t, staleUnread(err))
}
