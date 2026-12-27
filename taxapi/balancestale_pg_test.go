package taxapi

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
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
	mu       sync.Mutex
	log      []string
	// workers is how many accounts a run walks at once, one when unset.
	workers int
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
	return sc.s.AppendBalanceDays(segChain, "cosmos", sc.node, day, max(sc.workers, 1), sc.logf)
}

func (sc *staleScenario) logf(f string, a ...any) {
	line := fmt.Sprintf(f, a...)
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.log = append(sc.log, line)
	sc.t.Log(line)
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

// A receive the chain refused, indexed late beside a payment that happened,
// moves the stored days by the payment only, for an account walked whole and
// for a heavy one built a segment at a time.
func TestAppendLeavesOutLateRefusedReceivePostgres(t *testing.T) {
	for _, heavy := range []bool{false, true} {
		t.Run(fmt.Sprintf("heavy %t", heavy), func(t *testing.T) {
			sc := newStaleScenario(t)
			a, b := testAddress(t, 90), testAddress(t, 91)
			sc.f.move(a, "uatom", 100)
			sc.f.move(b, "uatom", 140)
			sc.build(a, b)
			if heavy {
				require.NoError(t, sc.db.Exec("INSERT INTO message_event_attributes (value) SELECT w FROM unnest(ARRAY[?, ?]) w, generate_series(1, ?)", a, b, ledgerHeavyRows+1).Error)
				sc.s.SetStaleOptions(everything)
			}
			first := func(addr string) int64 {
				day := sc.stored(addr)[0]
				require.Empty(t, day.Status, day.Reason)
				var h struct{ Liquid map[string]string }
				require.NoError(t, json.Unmarshal([]byte(day.Holdings), &h))
				n, err := strconv.ParseInt(h.Liquid["uatom"], 10, 64)
				require.NoError(t, err)
				return n
			}
			require.Equal(t, []int64{100, 140}, []int64{first(a), first(b)})

			sc.late(186, func() {
				sc.f.msg(186, receiveEvents(7, refusedReceive{from: a, to: b, amount: 7}, refusedForward2023)...)
			})
			require.NoError(t, sc.run())
			sc.settled(a, b)
			require.Equal(t, []int64{100, 140}, []int64{first(a), first(b)}, "the refused receive counted")

			sc.lateTransfer(186, a, b, 40)
			require.NoError(t, sc.run())
			sc.settled(a, b)
			require.Equal(t, []int64{140, 100}, []int64{first(a), first(b)})
		})
	}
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
	require.True(t, sc.said("2 held: 2 ("+staleHeldBusy+")"))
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

// A walk's rounding never reaches a figure stored without it: the stored
// figure stands where the walk agrees within its bound, and the account is
// held where it does not. Liquid balances and figures the walk has exact are
// taken as walked.
func TestStaleDiffKeepsExactFigures(t *testing.T) {
	stake := func(liquid, v, bound string) string {
		h := storedHoldings{Liquid: map[string]string{apiUatom: liquid}}
		if v != "" {
			h.Delegations = map[string]string{"v1": v}
		}
		if bound != "" {
			h.DelegationError = map[string]string{"v1": bound}
		}
		b, err := json.Marshal(h)
		require.NoError(t, err)
		return string(b)
	}
	day := func(n int, holdings string) BalanceDay {
		return BalanceDay{Day: correctionDay(n), Height: int64(n), AnchorHeight: 7, Holdings: holdings}
	}
	unbond := func(v, bound string) string {
		if bound == "" {
			return `{"unbonding":{"v1":"` + v + `"}}`
		}
		return `{"unbonding":{"v1":"` + v + `"},"unbonding_error":{"v1":"` + bound + `"}}`
	}
	for name, c := range map[string]struct {
		old, rows, put []BalanceDay
		drop           int
		held           string
	}{
		"bound only":               {old: []BalanceDay{day(2, stake("5", "100", ""))}, rows: []BalanceDay{day(2, stake("5", "100", "1"))}},
		"rounded within its bound": {old: []BalanceDay{day(2, stake("5", "100", ""))}, rows: []BalanceDay{day(2, stake("5", "99", "1"))}},
		"liquid moved, stake kept": {
			old: []BalanceDay{day(2, stake("5", "100", ""))}, rows: []BalanceDay{day(2, stake("6", "99", "1"))},
			put: []BalanceDay{day(2, stake("6", "100", ""))},
		},
		"moved on a later day only": {
			old: []BalanceDay{day(2, stake("5", "100", ""))}, rows: []BalanceDay{day(2, stake("5", "99", "1")), day(4, stake("6", "99", "1"))},
			put: []BalanceDay{day(4, stake("6", "100", ""))},
		},
		"stored stake changes inside a walked row": {
			old: []BalanceDay{day(2, stake("5", "100", "")), day(3, stake("5", "101", ""))}, rows: []BalanceDay{day(2, stake("6", "100", "1"))},
			put: []BalanceDay{day(2, stake("6", "100", "")), day(3, stake("6", "101", ""))},
		},
		"no stake stored, bound on nothing": {old: []BalanceDay{day(2, stake("5", "", ""))}, rows: []BalanceDay{day(2, stake("5", "", "1"))}},
		"contradicted":                      {old: []BalanceDay{day(2, stake("5", "100", ""))}, rows: []BalanceDay{day(2, stake("5", "150", "1"))}, held: staleHeldRounded},
		"stake found late, rounded":         {old: []BalanceDay{day(2, stake("5", "", ""))}, rows: []BalanceDay{day(2, stake("5", "150", "1"))}, held: staleHeldRounded},
		"exact change":                      {old: []BalanceDay{day(2, stake("5", "100", ""))}, rows: []BalanceDay{day(2, stake("5", "150", ""))}, put: []BalanceDay{day(2, stake("5", "150", ""))}},
		"wider bound":                       {old: []BalanceDay{day(2, stake("5", "100", "1"))}, rows: []BalanceDay{day(2, stake("5", "99", "2"))}},
		"bound stored, figure moved":        {old: []BalanceDay{day(2, stake("5", "100", "1"))}, rows: []BalanceDay{day(2, stake("5", "150", "2"))}, put: []BalanceDay{day(2, stake("5", "150", "2"))}},
		"bound gone":                        {old: []BalanceDay{day(2, stake("5", "100", "1"))}, rows: []BalanceDay{day(2, stake("5", "100", ""))}, put: []BalanceDay{day(2, stake("5", "100", ""))}},
		"unbonding within its bound":        {old: []BalanceDay{day(2, unbond("70", ""))}, rows: []BalanceDay{day(2, unbond("69", "1"))}},
		"unbonding contradicted":            {old: []BalanceDay{day(2, unbond("70", ""))}, rows: []BalanceDay{day(2, unbond("60", "1"))}, held: staleHeldRounded},
		"never stored":                      {rows: []BalanceDay{day(2, stake("5", "99", "1"))}, put: []BalanceDay{day(2, stake("5", "99", "1"))}},
	} {
		got, err := staleDiff(nil, c.old, c.rows, "")
		require.NoError(t, err, name)
		require.Equal(t, c.held, got.held, name)
		if c.held != "" {
			continue
		}
		require.True(t, sameDays(c.put, got.put), "%s: puts %v", name, got.put)
		require.Len(t, got.drop, c.drop, name)
	}
}

// unbondAfter undelegates from the validator whose shares are worth 0.95
// after the span was stored, so a new walk of the span rounds that stake.
func (sc *staleScenario) unbondAfter(addr string) string {
	sc.t.Helper()
	v := sc.f.validators[1].op
	done := time.Date(2025, 3, 20, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	sc.f.msg(240, fxe("unbond", "validator", v, "delegator", addr, "amount", "95uatom", "completion_time", done))
	sc.f.share(addr, v, decimal.NewFromInt(-100))
	sc.f.unbonding[addr] = append(sc.f.unbonding[addr], segFxUnbonding{v, 240, 95})
	return v
}

// The same against the real walk: a late transfer of an account that has
// undelegated since its days were stored corrects its liquid balance and
// leaves its stake exact, in the days and in the supply rollup.
func TestAppendKeepsExactStakePostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a, b := sc.wallets[3], testAddress(t, 90)
	sc.f.move(a, "uatom", -40)
	sc.f.move(b, "uatom", 40)
	sc.build(b)
	before := sc.stored(a)
	read := func(r BalanceDay) ledgerHoldings {
		h, err := decodeHoldings(r.Height, r.Holdings)
		require.NoError(t, err)
		return h
	}
	v := sc.unbondAfter(a)
	require.Positive(t, read(before[0]).Delegations[v].Sign())
	require.NotContains(t, read(before[0]).DelegationError, v, "the stake is stored exact")
	require.Contains(t, read(sc.walked(a)[0]).DelegationError, v, "the new walk rounds it")

	sc.lateTransfer(186, a, b, 40)
	require.NoError(t, sc.run())
	require.Empty(t, sc.queued())
	after := sc.stored(a)
	first, was := read(after[0]), read(before[0])
	require.Equal(t, was.Delegations, first.Delegations)
	require.Equal(t, was.DelegationError, first.DelegationError)
	require.NotEqual(t, was.Liquid, first.Liquid, "the late transfer is in")
	require.Equal(t, read(sc.walked(a)[0]).Liquid, first.Liquid)
	sc.rollupHolds()

	// Nothing but the rounding differs: nothing is written.
	kept := sc.versions()
	sc.lateTransfer(187, a, b, 0)
	require.NoError(t, sc.run())
	require.Equal(t, kept, sc.versions())
	require.Empty(t, sc.queued())
}

// A stake the walk contradicts by more than its rounding is left to a person
// when it is stored exact.
func TestAppendHoldsContradictedExactStakePostgres(t *testing.T) {
	sc := newStaleScenario(t)
	a := sc.wallets[3]
	sc.build()
	v := sc.unbondAfter(a)
	sc.late(186, func() {
		sc.f.msg(186, fxe("delegate", "validator", v, "delegator", a, "amount", "950uatom", "new_shares", "1000.000000000000000000"))
	})
	before := sc.versions()
	require.NoError(t, sc.run())
	require.Equal(t, before, sc.versions())
	require.Equal(t, staleHeldRounded, sc.held(a))
}

// The events an upgrade never emitted are rebuilt and loaded by their own
// tool, whose rows the journal does not show. A later row of that block
// queues the accounts it and the chain's own events name, not everyone the
// rebuilt events paid.
func TestStaleLeavesRebuiltEventsPostgres(t *testing.T) {
	sc := newStaleScenario(t)
	was := tax.ReconstructedBlocks
	t.Cleanup(func() { tax.ReconstructedBlocks = was })
	tax.ReconstructedBlocks = []tax.ReconstructedBlock{{ChainID: "provider-1", Height: 190, Emitted: 2}}
	begin, end, late := testAddress(t, 90), testAddress(t, 91), testAddress(t, 92)
	paid := []string{testAddress(t, 93), testAddress(t, 94), testAddress(t, 95)}
	sc.f.block(190, 0, fxe("coin_received", "receiver", begin, "amount", "1uatom"), fxe("coin_received", "receiver", begin, "amount", "1uatom"))
	sc.f.block(190, 2, fxe("coin_received", "receiver", end, "amount", "1uatom"))
	require.NoError(t, sc.db.Exec("UPDATE block_events SET index = r.n FROM (SELECT id, row_number() OVER (PARTITION BY lifecycle_position ORDER BY id) - 1 AS n FROM block_events WHERE block_id = 190) r WHERE r.id = block_events.id").Error)
	sc.build()

	load := func() {
		for i, p := range paid {
			sc.f.block(190, 0, fxe("coin_received", "receiver", p, "amount", "7uatom"))
			require.NoError(t, sc.db.Exec("UPDATE block_events SET index = ? WHERE id = (SELECT max(id) FROM block_events)", 2+8*i).Error)
		}
	}
	names := func() (out []string) {
		require.NoError(t, sc.db.Exec("DELETE FROM tax_balance_stale").Error)
		require.NoError(t, sc.s.markStale(segChain, "cosmos", func(f string, a ...any) { sc.log = append(sc.log, fmt.Sprintf(f, a...)) }))
		for _, q := range sc.queued() {
			out = append(out, q.Address)
		}
		return out
	}
	load()
	require.Empty(t, names(), "the loader's rows alone")
	sc.late(190, func() { sc.f.msg(190, fxe("coin_received", "receiver", late, "amount", "1uatom")) })
	require.ElementsMatch(t, []string{begin, end, late}, names())
	require.True(t, sc.said("1 of the changed blocks hold events rebuilt"))

	tax.ReconstructedBlocks[0].Height = 191
	sc.late(190, func() {})
	require.ElementsMatch(t, append(paid, begin, end, late), names(), "any other block is read whole")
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

	// The next runs leave it to a person.
	require.NoError(t, sc.runThrough(correctionDay(6)))
	require.False(t, sc.said("queued addresses walked"))
	require.True(t, sc.said("1 held: 1 ("+staleHeldWorse+")"))
	require.Equal(t, q, sc.queued())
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
