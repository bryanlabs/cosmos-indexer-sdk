package taxapi

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

const (
	// Constructed wallets have few rows, so the index multiplies its counts to
	// reach the rules' cutoffs: five senders make a hot wallet and four memo
	// senders a deposit-style address.
	answerRowScale    = 40
	answerSenderScale = 40
	answerSweepScale  = 10
	answerMemoScale   = 25

	answerMemoDetail = "memo"
)

// answerSlash is one slash scan of the constructed index.
type answerSlash struct {
	at     flowKey
	val    string
	digest string
	open   bool
	losers []string
}

// answerIndex is a constructed index: every answer is worked out from the
// rows it holds, so a changed row changes each answer a real index would.
type answerIndex struct {
	mu       sync.Mutex
	rows     map[string][]flowEvent
	openings map[string]flowHoldings
	slashes  []answerSlash
	// rewritten are stored balance rows that say something else than the
	// wallet's own rows.
	rewritten map[string]flowHoldings
	// stamps are the writes so far: when each new row is dated, by write.
	stamps []time.Time
	calls  map[string]int
	// refunds are the wallets with a refund in the new days.
	refunds map[string]bool
	// busy is how many rows make a busy wallet.
	busy int
	// during runs after each read, for a write made while a run goes on.
	during func(kind, addr string)
}

func newAnswerIndex() *answerIndex {
	return &answerIndex{rows: map[string][]flowEvent{}, openings: map[string]flowHoldings{}, rewritten: map[string]flowHoldings{}, calls: map[string]int{}, busy: 100}
}

func (x *answerIndex) clone() *answerIndex {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := newAnswerIndex()
	out.busy = x.busy
	for a, rows := range x.rows {
		out.rows[a] = append([]flowEvent(nil), rows...)
	}
	for a, h := range x.openings {
		out.openings[a] = h
	}
	for a, h := range x.rewritten {
		out.rewritten[a] = h
	}
	out.slashes = append(out.slashes, x.slashes...)
	out.stamps = append(out.stamps, x.stamps...)
	return out
}

func (x *answerIndex) put(addr string, e flowEvent) {
	x.rows[addr] = append(x.rows[addr], e)
	sortFlowEvents(x.rows[addr])
	x.stamps = append(x.stamps, e.Key.Time)
}

func (x *answerIndex) send(k flowKey, from, to string, v int64) { x.sendMemo(k, from, to, v, "") }

func (x *answerIndex) sendMemo(k flowKey, from, to string, v int64, memo string) {
	x.put(from, flowEvent{Key: k, Category: apiTransfer, Dir: apiOut, Amount: amt(v), From: from, To: to, Detail: memo})
	x.put(to, flowEvent{Key: k, Category: apiTransfer, Dir: "in", Amount: amt(v), From: from, To: to, Detail: memo})
}

func (x *answerIndex) commission(k flowKey, to string, v int64) {
	x.put(to, flowEvent{Key: k, Category: apiCommission, Dir: "in", Amount: amt(v), To: to, Validator: flowTestValidator})
}

func (x *answerIndex) delegate(k flowKey, from, val string, v int64) {
	x.put(from, flowEvent{Key: k, Category: flowCatDelegate, Dir: apiOut, Amount: amt(v), From: from, Validator: val})
}

// load takes another test ledger's rows and slashes.
func (x *answerIndex) load(l *fakeFlowLedger) {
	for a, rows := range l.rows {
		for _, e := range rows {
			x.put(a, e)
		}
	}
	for a, h := range l.openings {
		x.openings[a] = h
	}
	for i, e := range l.slashed {
		x.slashes = append(x.slashes, answerSlash{at: e.Key, val: e.Validator, digest: fmt.Sprintf("s%d", i)})
	}
}

// before keeps only what is dated before end.
func (x *answerIndex) before(end time.Time) *answerIndex {
	out := x.clone()
	out.stamps = nil
	for a, rows := range out.rows {
		var keep []flowEvent
		for _, e := range rows {
			if e.Key.Time.Before(end) {
				keep = append(keep, e)
				out.stamps = append(out.stamps, e.Key.Time)
			}
		}
		out.rows[a] = keep
	}
	var slashes []answerSlash
	for _, s := range out.slashes {
		if s.at.Time.Before(end) {
			slashes = append(slashes, s)
		}
	}
	out.slashes = slashes
	return out
}

// after is x as the next state of the index old, whose writes come first.
func (x *answerIndex) after(old *answerIndex) *answerIndex {
	x.stamps = append([]time.Time(nil), old.stamps...)
	for a, rows := range x.rows {
		have := map[string]int{}
		for _, e := range old.rows[a] {
			have[fmt.Sprintf("%+v", e)]++
		}
		for _, e := range rows {
			if k := fmt.Sprintf("%+v", e); have[k] > 0 {
				have[k]--
			} else {
				x.stamps = append(x.stamps, e.Key.Time)
			}
		}
	}
	return x
}

func (x *answerIndex) in(addr string, start, end time.Time) []flowEvent {
	var out []flowEvent
	for _, e := range x.rows[addr] {
		if !e.Key.Time.Before(start) && e.Key.Time.Before(end) {
			out = append(out, e)
		}
	}
	return out
}

func (x *answerIndex) called(kind, addr string) func() {
	x.mu.Lock()
	x.calls[kind]++
	return func() {
		f := x.during
		x.mu.Unlock()
		if f != nil {
			f(kind, addr)
		}
	}
}

func (x *answerIndex) memo(addr string, end time.Time) (int, error) {
	defer x.called("memo", addr)()
	from := map[string]bool{}
	for _, e := range x.in(addr, time.Time{}, end) {
		if e.Dir == "in" && e.Detail == answerMemoDetail {
			from[e.From] = true
		}
	}
	// The real count stops at the number the rule needs.
	return min(flowMemoMinSenders, len(from)*answerMemoScale), nil
}

func (x *answerIndex) scaled(n int) int64 {
	if n > x.busy {
		return int64(ledgerHeavyRows) + int64(n)
	}
	return int64(n * answerRowScale)
}

func (x *answerIndex) rowCount(addr string, limit int, end time.Time) (int64, error) {
	defer x.called("rows", addr)()
	// The real count is not dated until it passes the limit.
	if n := x.scaled(len(x.rows[addr])); n <= int64(limit) {
		return n, nil
	}
	return min(int64(limit)+1, x.scaled(len(x.in(addr, time.Time{}, end)))), nil
}

func (x *answerIndex) rowsBefore(addr string, limit int, end time.Time) (int64, error) {
	defer x.called("rows", addr)()
	return min(int64(limit)+1, x.scaled(len(x.in(addr, time.Time{}, end)))), nil
}

func (x *answerIndex) senders(addr string, start, end time.Time) map[string]bool {
	from := map[string]bool{}
	for _, e := range x.in(addr, start, end) {
		if e.Category == apiTransfer && e.Dir == "in" {
			from[e.From] = true
		}
	}
	return from
}

func (x *answerIndex) hotSenders(addr string, start, end time.Time, limit int) (int, error) {
	defer x.called("senders", addr)()
	return min(limit, len(x.senders(addr, start, end))*answerSenderScale), nil
}

func (x *answerIndex) fanout(addr string, start, end time.Time, limit int) (int, error) {
	defer x.called("fanout", addr)()
	to := map[string]bool{}
	for _, e := range x.in(addr, start, end) {
		if e.Category == apiTransfer && e.Dir == apiOut {
			to[e.To] = true
		}
	}
	return min(limit+1, len(to)), nil
}

func (x *answerIndex) staked(addr string, end time.Time) (bool, error) {
	defer x.called("staked", addr)()
	for _, e := range x.in(addr, time.Time{}, end) {
		if e.Category == flowCatDelegate || e.Category == flowCatUndelegate || e.Category == flowCatRedelegate {
			return true, nil
		}
	}
	return false, nil
}

func (x *answerIndex) receiver(addr string, start, end time.Time) (string, error) {
	defer x.called("receiver", addr)()
	to := ""
	for _, e := range x.in(addr, start, end) {
		if e.Dir != apiOut {
			continue
		}
		if e.Category != apiTransfer || (to != "" && to != e.To) {
			return "", nil
		}
		to = e.To
	}
	return to, nil
}

func (x *answerIndex) passes(addr, to string, start, end time.Time) bool {
	swept, received := decimal.Zero, decimal.Zero
	for _, e := range x.in(addr, time.Time{}, end) {
		switch {
		case e.Key.Time.Before(start):
			if e.Dir == "in" {
				return false
			}
		case e.Dir == "in":
			received = received.Add(e.Amount)
		case e.Category != apiTransfer || e.To != to:
			return false
		default:
			swept = swept.Add(e.Amount)
		}
	}
	return received.IsPositive() && !swept.GreaterThan(received) && !swept.LessThan(received.Mul(decimal.RequireFromString(flowDepositForwardMin)))
}

func (x *answerIndex) pass(addr, to string, start, end time.Time) (bool, error) {
	defer x.called("pass", addr)()
	return x.passes(addr, to, start, end), nil
}

func (x *answerIndex) sweep(addr string, start, end time.Time) (int, int, error) {
	defer x.called("sweep", addr)()
	from, deposits := x.senders(addr, start, end), 0
	for a := range from {
		if x.passes(a, addr, start, end) {
			deposits++
		}
	}
	return len(from) * answerSweepScale, deposits * answerSweepScale, nil
}

func (x *answerIndex) newDays(_ string, from, to time.Time) (*flowNewDays, error) {
	defer x.called("new_days", "")()
	return &flowNewDays{start: from, end: to, refunds: x.refunds}, nil
}

func (x *answerIndex) newEvents(_, addr string, n *flowNewDays) ([]flowEvent, bool, error) {
	if n.refunds[addr] {
		return nil, false, nil
	}
	defer x.called("new_events", addr)()
	return x.list(addr, n.start, n.end), true, nil
}

func (x *answerIndex) events(_, addr string, start, end time.Time) ([]flowEvent, error) {
	defer x.called("events", addr)()
	return x.list(addr, start, end), nil
}

func (x *answerIndex) list(addr string, start, end time.Time) []flowEvent {
	out := append([]flowEvent(nil), x.in(addr, start, end)...)
	for _, s := range x.slashes {
		for _, a := range s.losers {
			if a == addr && !s.at.Time.Before(start) && s.at.Time.Before(end) {
				status := slashExact
				if s.open {
					status = slashIncomplete
				}
				k := s.at
				k.Sub = slashSubIndexBase
				out = append(out, flowEvent{Key: k, Category: apiSlashLoss, Dir: apiOut, Amount: amt(1), From: addr, Validator: s.val, Detail: fmt.Sprintf(`{"status":%q}`, status)})
			}
		}
	}
	sortFlowEvents(out)
	return out
}

// held works out addr's holdings at the end of day from its rows. A slash
// takes a hundredth of what it then holds staked, and no row says so.
func (x *answerIndex) held(addr string, day time.Time) flowHoldings {
	start := x.openings[addr]
	h := flowHoldings{Liquid: start.Liquid, Staked: map[string]decimal.Decimal{}, Unbonding: map[string]decimal.Decimal{}}
	for v, a := range start.Staked {
		h.Staked[v] = a
	}
	all := x.in(addr, time.Time{}, day.AddDate(0, 0, 1))
	for _, s := range x.slashes {
		if s.at.Time.Before(day.AddDate(0, 0, 1)) {
			all = append(all, flowEvent{Key: s.at, Category: flowCatSlash, Validator: s.val})
		}
	}
	sortFlowEvents(all)
	for _, e := range all {
		switch e.Category {
		case flowCatSlash:
			h.Staked[e.Validator] = h.Staked[e.Validator].Mul(decimal.RequireFromString("0.99")).Floor()
		case flowCatDelegate:
			h.Liquid, h.Staked[e.Validator] = h.Liquid.Sub(e.Amount), h.Staked[e.Validator].Add(e.Amount)
		case flowCatUndelegate:
			h.Staked[e.Validator], h.Unbonding[e.Validator] = h.Staked[e.Validator].Sub(e.Amount), h.Unbonding[e.Validator].Add(e.Amount)
		case flowCatUnbondingComplete:
			h.Unbonding[e.Validator], h.Liquid = h.Unbonding[e.Validator].Sub(e.Amount), h.Liquid.Add(e.Amount)
		case flowCatRedelegate:
			h.Staked[e.SrcValidator], h.Staked[e.Validator] = h.Staked[e.SrcValidator].Sub(e.Amount), h.Staked[e.Validator].Add(e.Amount)
		default:
			if e.Dir == "in" {
				h.Liquid = h.Liquid.Add(e.Amount)
			} else {
				h.Liquid = h.Liquid.Sub(e.Amount)
			}
		}
	}
	clean := func(m map[string]decimal.Decimal) map[string]decimal.Decimal {
		for k, v := range m {
			if !v.IsPositive() {
				delete(m, k)
			}
		}
		if len(m) == 0 {
			return nil
		}
		return m
	}
	h.Liquid, h.Staked, h.Unbonding = decimal.Max(h.Liquid, decimal.Zero), clean(h.Staked), clean(h.Unbonding)
	return h
}

// storedRow is whether a stored balance row is in force for addr.
func answerStoredRow(addr string) bool {
	h := fnv.New32a()
	h.Write([]byte(addr))
	return h.Sum32()%2 == 0
}

func (x *answerIndex) balance(addr string, day time.Time) (flowHoldings, CommissionFlowHoldingSource) {
	h, ok := x.rewritten[addr]
	if !ok {
		h = x.held(addr, day)
	}
	source := CommissionFlowHoldingSource{Kind: "ledger_exact", Height: day.Unix() / 6}
	h.Source = CommissionFlowHoldingSource{}
	return h, source
}

func (x *answerIndex) holdings(_, addr string, day time.Time, _ bool) (flowHoldings, CommissionFlowHoldingSource, error) {
	defer x.called("holdings", addr)()
	h, source := x.balance(addr, day)
	return h, source, nil
}

func (x *answerIndex) stored(_ string, addrs []string, day time.Time, _ bool) ([]*flowHoldingRead, []string, error) {
	defer x.called("stored", "")()
	out, why := make([]*flowHoldingRead, len(addrs)), make([]string, len(addrs))
	for i, a := range addrs {
		if _, ok := x.rewritten[a]; !ok && !answerStoredRow(a) {
			why[i] = closingNoRow
			continue
		}
		h, source := x.balance(a, day)
		out[i] = &flowHoldingRead{h: h, source: source}
	}
	return out, why, nil
}

func (x *answerIndex) slashMarks(_ string, asOf time.Time) ([]flowSlashMark, error) {
	defer x.called("slashes", "")()
	var out []flowSlashMark
	for _, s := range x.slashes {
		if s.at.Time.Before(asOf) {
			out = append(out, flowSlashMark{Digest: s.digest, Time: s.at.Time, Open: s.open})
		}
	}
	return out, nil
}

func (x *answerIndex) slashLosers(_ string, from, to time.Time) (map[string]bool, error) {
	defer x.called("losers", "")()
	out := map[string]bool{}
	for _, s := range x.slashes {
		// An unsettled scan names no losses: a wallet's own rows decide
		// whether it is exposed.
		if !s.open && !s.at.Time.Before(from) && s.at.Time.Before(to) {
			for _, a := range s.losers {
				out[a] = true
			}
		}
	}
	return out, nil
}

func (x *answerIndex) openSlash(_, addr string, from, to time.Time) (bool, error) {
	defer x.called("open", addr)()
	for _, s := range x.slashes {
		if s.open && !s.at.Time.Before(from) && s.at.Time.Before(to) {
			for _, a := range s.losers {
				if a == addr {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// answerReads is the index as flowIndexReads: rows is a field there.
type answerReads struct{ *answerIndex }

func (r answerReads) rows(addr string, limit int, end time.Time) (int64, error) {
	return r.rowCount(addr, limit, end)
}

// late is whether a write after the first n is dated before end.
func (x *answerIndex) late(n int64, end time.Time) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, at := range x.stamps[n:] {
		if at.Before(end) {
			return true
		}
	}
	return false
}

// answerRun is one traced validator over the constructed index.
type answerRun struct {
	tr *flowTrace
	l  *dbFlowLoader
	a  *flowAnswers
}

type answerLab struct {
	t      *testing.T
	x      *answerIndex
	dir    string
	group  []string
	labels map[string]AddressLabel
	hops   int
	fanout int
	ahead  int
	verify bool
	build  string
	logs   []string
}

func newAnswerLab(t *testing.T, x *answerIndex, group ...string) *answerLab {
	dir := filepath.Join(t.TempDir(), "answers")
	require.NoError(t, os.Mkdir(dir, 0o700))
	return &answerLab{t: t, x: x, dir: dir, group: group, build: "sha256:b", fanout: 6, labels: map[string]AddressLabel{
		flowTestExchange: {Chain: apiMainnet, Address: flowTestExchange, Kind: labelExchange, Name: "Test Exchange"},
	}}
}

// answers makes one process's answers over the index as it stands.
func (b *answerLab) answers(asOf time.Time) *flowAnswers {
	st, err := newFlowStateStore(nil, apiMainnet, b.dir, b.build, "rules", []string{"sha256:a"}, time.Time{})
	require.NoError(b.t, err)
	b.x.mu.Lock()
	st.marks = flowHistoryMarks{TaxableID: int64(len(b.x.stamps)), FeeID: 1}
	b.x.mu.Unlock()
	// As flowHistoryChanged: a row written since the saved run began and
	// dated before its as-of.
	st.history = func(saved flowHistoryMarks, _, prior time.Time) (string, error) {
		if b.x.late(saved.TaxableID, prior) {
			return "rows before the saved as-of were added", nil
		}
		return "", nil
	}
	days, _ := os.ReadDir(b.dir)
	for _, d := range days {
		prior, err := time.Parse(time.DateOnly, d.Name())
		require.NoError(b.t, err)
		var active []string
		for addr, rows := range b.x.rows {
			if n := len(rows); n > 0 && !rows[n-1].Key.Time.Before(prior) {
				active = append(active, addr)
			}
		}
		everyAddressStore(st, prior, flowAnswerForever, active)
	}
	logf := func(f string, v ...any) { b.logs = append(b.logs, fmt.Sprintf(f, v...)) }
	a, err := newFlowAnswers(st, apiMainnet, b.dir, flowTestStart, asOf, logf)
	require.NoError(b.t, err)
	a.index = func(*Server) flowIndexReads { return answerReads{b.x} }
	a.since = func() (string, error) {
		if b.x.late(st.marks.TaxableID, asOf) {
			return "rows before the as-of changed during the run", nil
		}
		return "", nil
	}
	a.verify = b.verify
	require.NoError(b.t, a.open(nil, []string{flowTestValidator}))
	return a
}

func (b *answerLab) trace(a *flowAnswers) answerRun {
	b.t.Helper()
	asOf := a.asOf
	var slashes []flowEvent
	b.x.mu.Lock()
	for _, s := range b.x.slashes {
		if !s.at.Time.Before(flowTestStart) && s.at.Time.Before(asOf) {
			k := s.at
			k.Sub, k.Message = flowSlashSub, 0
			slashes = append(slashes, flowEvent{Key: k, Category: flowCatSlash, Dir: apiOut, Amount: amt(1), Validator: s.val, Fraction: decimal.RequireFromString("0.01")})
		}
	}
	b.x.mu.Unlock()
	l := &dbFlowLoader{
		s: &Server{native: DefaultNativeAsset, flowAnswers: a}, chain: apiMainnet, mu: &sync.Mutex{}, labels: cloneMap(b.labels), chans: map[string]string{},
		private: true, ownEvidence: true, facts: newFlowFactBook(), fanoutLimit: b.fanout, bonds: map[string][]flowEvent{},
		slashed: map[[2]time.Time][]flowEvent{{flowTestStart, asOf}: slashes}, waits: &flowWaits{}, maxHops: b.hops, prefetchN: b.ahead,
	}
	a.begin(l.s, flowTestValidator, 2)
	tr := newFlowTrace(flowTestValidator, flowTestStart, asOf, l)
	tr.maxHops = b.hops
	if b.ahead > 0 {
		l.pre = newFlowPrefetch(l, b.ahead)
	}
	err := tr.run(b.group)
	l.closePrefetch()
	a.end(flowTestValidator, err == nil)
	require.NoError(b.t, err)
	return answerRun{tr, l, a}
}

// run is one daily run, which saves its answers for the next.
func (b *answerLab) run(asOf time.Time) answerRun { return b.trace(b.answers(asOf)) }

// full traces the same index state with no saved answer and keeps nothing.
func (b *answerLab) full(asOf time.Time) answerRun {
	a := b.answers(asOf)
	a.off.Store(true)
	return b.trace(a)
}

func (b *answerLab) same(asOf time.Time, got answerRun) answerRun {
	b.t.Helper()
	full := b.full(asOf)
	require.Zero(b.t, len(full.a.reused))
	assertRewindControlOutput(b.t, full.tr, got.tr)
	require.Equal(b.t, flowTraceSummary(full.tr), flowTraceSummary(got.tr))
	require.Equal(b.t, answerLabels(full.l), answerLabels(got.l))
	require.Equal(b.t, full.l.probes, got.l.probes)
	return full
}

func answerLabels(l *dbFlowLoader) []string {
	var out []string
	for _, m := range []map[string]AddressLabel{l.labels, l.wide} {
		for _, v := range m {
			v.CreatedAt = time.Time{}
			out = append(out, fmt.Sprintf("%+v", v))
		}
	}
	sort.Strings(out)
	return out
}

func answerDay(d int) time.Time { return flowTestStart.AddDate(0, 0, d) }

// depositLedger is commission that reaches one candidate hot wallet through
// deposit addresses, each of which forwards everything it receives. The
// commission reaches the first on day 1.
func depositLedger(deposits int) *answerIndex {
	x := newAnswerIndex()
	for i := 0; i < deposits; i++ {
		d := fmt.Sprintf("cosmos1dep%d", i)
		x.commission(flowAt(1+i, 0), flowTestReceiver, 100)
		x.send(flowAt(1+i, 10), flowTestReceiver, d, 90)
		x.send(flowAt(1+i, 20), d, "cosmos1hot", 90)
	}
	x.send(flowAt(1+deposits, 0), "cosmos1hot", "cosmos1out", 50)
	for i := 0; i < 8; i++ {
		x.send(flowAt(2+deposits, i), "cosmos1quiet", fmt.Sprintf("cosmos1q%d", i%3), 1)
	}
	return x
}

func TestFlowAnswersNoChangeReadsOnlyTheNewDay(t *testing.T) {
	l, group := randomFlowLedger(3, 40)
	l.stops = nil
	x := newAnswerIndex()
	x.load(l)
	x = x.before(answerDay(60))
	x.busy = 10000
	b := newAnswerLab(t, x, group...)
	b.fanout = 1000
	first := b.run(answerDay(60))
	require.Empty(t, first.a.reused)
	b.same(answerDay(60), first)

	// One new day, naming only the receiver and one wallet.
	x.commission(flowAt(60, 1), group[0], 70)
	x.send(flowAt(60, 9), group[0], "cosmos1w0005", 30)
	x.calls = map[string]int{}
	second := b.run(answerDay(61))
	calls := cloneMap(x.calls)
	b.same(answerDay(61), second)
	require.Greater(t, len(second.tr.order), 10)
	require.Zero(t, calls["events"], "no wallet's whole history is read again")
	require.LessOrEqual(t, calls["new_events"], 2, "only the touched wallets are read, for the new day")
	require.Equal(t, 1, calls["new_days"])
	require.LessOrEqual(t, calls["fanout"], 2)
	require.LessOrEqual(t, calls["memo"], 2)
	require.Equal(t, len(second.tr.order), second.a.reused["events"])
	t.Logf("wallets %d, reads %v", len(second.tr.order), calls)
}

// The hot wallet rule needs five senders: the fifth deposit address arrives
// on the last day and turns every earlier deposit address, untouched since,
// into a stop from the first day on.
func TestFlowAnswersIndirectDependencyChangesEarlyStops(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	first := b.run(answerDay(30))
	require.Equal(t, flowStop{}, first.tr.stops["cosmos1dep0"])
	require.Contains(t, first.tr.Wallets, "cosmos1dep0")

	x.commission(flowAt(30, 0), flowTestReceiver, 100)
	x.send(flowAt(30, 10), flowTestReceiver, "cosmos1dep4", 90)
	x.send(flowAt(30, 20), "cosmos1dep4", "cosmos1hot", 90)
	second := b.run(answerDay(31))
	require.Equal(t, flowDepositHeuristic, second.tr.stops["cosmos1dep0"].Detail, "a stop on day 1 changed")
	require.NotContains(t, second.tr.Wallets, "cosmos1dep0")
	require.Equal(t, 1, second.a.reused["receiver"]/4, "the untouched deposit addresses' own answers are used again")
	b.same(answerDay(31), second)
}

// A deposit address that spends elsewhere on the last day stops being one,
// from the day the commission first reached it.
func TestFlowAnswersStopRemovedEarlyAndLate(t *testing.T) {
	for name, dep := range map[string]string{"early": "cosmos1dep0", "late": "cosmos1dep5"} {
		t.Run(name, func(t *testing.T) {
			x := depositLedger(6)
			b := newAnswerLab(t, x, flowTestReceiver)
			first := b.run(answerDay(30))
			require.Equal(t, flowDepositHeuristic, first.tr.stops[dep].Detail)
			x.send(flowAt(30, 1), "cosmos1quiet", dep, 7)
			x.send(flowAt(30, 2), dep, "cosmos1elsewhere", 7)
			second := b.run(answerDay(31))
			require.Equal(t, flowStop{}, second.tr.stops[dep])
			require.Contains(t, second.tr.Wallets, dep)
			require.NotContains(t, first.tr.Wallets, dep)
			b.same(answerDay(31), second)
		})
	}
}

// A new label stops a wallet an earlier run traced through, and a removed
// one lets it through again, without any index change.
func TestFlowAnswersLabelChange(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	b.labels["cosmos1dep1"] = AddressLabel{Chain: apiMainnet, Address: "cosmos1dep1", Kind: labelExchange, Name: "Late Label"}
	second := b.run(answerDay(31))
	require.Equal(t, "Late Label", second.tr.stops["cosmos1dep1"].Detail)
	require.Positive(t, second.a.reused["events"])
	b.same(answerDay(31), second)
	delete(b.labels, "cosmos1dep1")
	third := b.run(answerDay(32))
	require.Contains(t, third.tr.Wallets, "cosmos1dep1")
	b.same(answerDay(32), third)
}

// A wallet whose first row after the saved as-of is at the as-of itself is
// read again, and so is one with a row after this run's own as-of.
func TestFlowAnswersRowsAtAndAfterTheBoundary(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	x.send(flowAt(30, 0), "cosmos1dep0", flowTestExchange, 3)
	x.send(flowAt(40, 0), "cosmos1dep1", flowTestExchange, 3)
	second := b.run(answerDay(31))
	require.Zero(t, second.a.read["events"])
	require.Equal(t, 2, second.a.reused["events_new_days"])
	b.same(answerDay(31), second)
}

// A row written late but dated before the saved as-of refuses every saved
// answer, and the run is a full one.
func TestFlowAnswersBackfilledBlockIsReadInFull(t *testing.T) {
	x := depositLedger(6)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	x.send(flowAt(2, 500), "cosmos1dep0", flowTestExchange, 5)
	second := b.run(answerDay(31))
	require.Empty(t, second.a.reused)
	require.Equal(t, []string{"answers for 2025-01-31 are not used: rows before the saved as-of were added"}, second.a.refused)
	b.same(answerDay(31), second)
	// The next day reads from the run that saw the corrected history.
	third := b.run(answerDay(32))
	require.Positive(t, third.a.reused["events"])
	require.Zero(t, third.a.read["events"])
	b.same(answerDay(32), third)
}

// A wallet with an IBC refund in the new days is read in full: the refund
// may rewrite a send from before the saved as-of.
func TestFlowAnswersNewRefundIsReadInFull(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	x.send(flowAt(30, 1), "cosmos1dep0", flowTestExchange, 3)
	x.send(flowAt(30, 2), "cosmos1dep1", flowTestExchange, 3)
	x.refunds = map[string]bool{"cosmos1dep0": true}
	second := b.run(answerDay(31))
	require.Equal(t, 1, second.a.read["events"])
	require.Equal(t, 1, second.a.reused["events_new_days"])
	b.same(answerDay(31), second)
}

// A saved send whose refund came after the saved as-of is read again, for an
// idle wallet too: the refund may be gone.
func TestFlowAnswersRefundedSendIsReadInFull(t *testing.T) {
	for name, active := range map[string]bool{"idle": false, "active": true} {
		t.Run(name, func(t *testing.T) {
			x := depositLedger(4)
			sent := flowEvent{Key: flowAt(29, 1), Category: string(tax.CategoryProtocolDeposit), Dir: apiOut, Amount: amt(3), From: "cosmos1dep0", Trigger: ibcRefundedSend}
			x.put("cosmos1dep0", sent)
			b := newAnswerLab(t, x, flowTestReceiver)
			b.run(answerDay(30))
			if active {
				x.send(flowAt(30, 1), "cosmos1dep0", flowTestExchange, 3)
			}
			for i, e := range x.rows["cosmos1dep0"] {
				if e.Trigger == ibcRefundedSend {
					x.rows["cosmos1dep0"][i].Category, x.rows["cosmos1dep0"][i].Trigger = string(tax.CategoryIBCOut), ""
				}
			}
			second := b.run(answerDay(31))
			require.Equal(t, 1, second.a.read["events"])
			b.same(answerDay(31), second)
		})
	}
}

// The list kept for the next run is the whole one, new days included.
func TestFlowAnswersNewDaysAreKept(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	for d := 30; d < 34; d++ {
		x.commission(flowAt(d, 0), flowTestReceiver, 100)
		x.send(flowAt(d, 1), flowTestReceiver, "cosmos1dep0", int64(60+d))
		x.send(flowAt(d, 2), "cosmos1dep0", "cosmos1hot", int64(50+d))
		got := b.run(answerDay(d + 1))
		require.Zero(t, got.a.read["events"])
		require.Positive(t, got.a.reused["events_new_days"])
		b.same(answerDay(d+1), got)
	}
}

// A count already at the limit it is read to cannot be changed by new rows,
// so an active wallet's is used again. One below it is read, and so is one
// of a wallet the journal names.
func TestFlowAnswersSettledCounts(t *testing.T) {
	const addr = "cosmos1busy"
	for name, c := range map[string]struct {
		rec  flowAnswerRecord
		call func(a *flowAnswers) error
		kind string
		low  func(r *flowAnswerRecord)
	}{
		"rows": {flowAnswerRecord{Have: flowAnswerRows, Rows: 51, RowsLimit: 50}, func(a *flowAnswers) error {
			_, err := a.rows(nil, addr, 50, a.asOf)
			return err
		}, "rows", func(r *flowAnswerRecord) { r.Rows = 50 }},
		"senders": {flowAnswerRecord{Have: flowAnswerHot, Hot: 5, HotLimit: 5}, func(a *flowAnswers) error {
			_, err := a.hotSenders(nil, addr, a.from, a.asOf, 5)
			return err
		}, "senders", func(r *flowAnswerRecord) { r.Hot = 4 }},
		"fanout": {flowAnswerRecord{Have: flowAnswerFanout, Fanout: 7, FanoutLimit: 6}, func(a *flowAnswers) error {
			_, err := a.fanout(nil, addr, a.from, a.asOf, 6)
			return err
		}, "fanout", func(r *flowAnswerRecord) { r.Fanout = 6 }},
		"memo": {flowAnswerRecord{Have: flowAnswerMemo, Memo: flowMemoMinSenders}, func(a *flowAnswers) error {
			_, err := a.memo(nil, addr, a.asOf)
			return err
		}, "memo", func(r *flowAnswerRecord) { r.Memo = flowMemoMinSenders - 1 }},
		"staked": {flowAnswerRecord{Have: flowAnswerStaked, Staked: true}, func(a *flowAnswers) error {
			_, err := a.staked(nil, addr, a.asOf)
			return err
		}, "staked", func(r *flowAnswerRecord) { r.Staked = false }},
	} {
		t.Run(name, func(t *testing.T) {
			ask := func(rec flowAnswerRecord, written bool) *flowAnswers {
				b := newAnswerLab(t, newAnswerIndex(), flowTestReceiver)
				a := b.answers(answerDay(31))
				a.sources = []*flowAnswerSource{{
					h: flowAnswerHeader{AsOf: answerDay(30)}, recs: map[string]*flowAnswerRecord{addr: &rec},
					active: func(string) bool { return true }, written: map[string]bool{addr: written},
				}}
				require.NoError(t, c.call(a))
				return a
			}
			a := ask(c.rec, false)
			require.Equal(t, 1, a.reused[c.kind])
			require.Zero(t, a.read[c.kind])
			require.Equal(t, 1, ask(c.rec, true).read[c.kind], "the journal names the wallet")
			low := c.rec
			c.low(&low)
			require.Equal(t, 1, ask(low, false).read[c.kind], "new rows may change it")
		})
	}
}

// A change the journal saw names only its wallets, and only they are read.
func TestFlowAnswersJournalledWalletIsReadAgain(t *testing.T) {
	x := depositLedger(6)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	// An amount rewritten in place: no new row, so only the journal tells.
	rows := x.rows["cosmos1dep5"]
	for i := range rows {
		if rows[i].Dir == apiOut {
			rows[i].Amount = amt(10)
		}
	}
	a := b.answersJournalled(answerDay(31), "cosmos1dep5")
	second := b.trace(a)
	require.Positive(t, second.a.reused["pass"])
	require.Contains(t, second.tr.Wallets, "cosmos1dep5", "it no longer forwards what it receives")
	b.same(answerDay(31), second)
}

// answersJournalled is answers with a journal that names addrs.
func (b *answerLab) answersJournalled(asOf time.Time, addrs ...string) *flowAnswers {
	a := b.answers(asOf)
	written := map[string]bool{}
	for _, x := range addrs {
		written[x] = true
	}
	require.NotEmpty(b.t, a.sources)
	for _, r := range a.st.changed {
		r.active = written
	}
	sources := a.sources
	a.sources = nil
	for _, src := range sources {
		why, err := a.changed(answerReads{b.x}, src)
		require.NoError(b.t, err)
		require.Equal(b.t, "", why)
		a.sources = append(a.sources, src)
	}
	return a
}

func (b *answerLab) segments(day time.Time) []string {
	out, err := filepath.Glob(filepath.Join(b.dir, day.Format(time.DateOnly), "*"+flowAnswerSuffix))
	require.NoError(b.t, err)
	return out
}

func TestFlowAnswersMissingOrDamagedFiles(t *testing.T) {
	flip := func(at func(size int) int) func(*testing.T, *answerLab) {
		return func(t *testing.T, b *answerLab) {
			for _, p := range b.segments(answerDay(31)) {
				raw, err := os.ReadFile(p)
				require.NoError(t, err)
				raw[at(len(raw))] ^= 0x40
				require.NoError(t, os.WriteFile(p, raw, 0o600))
			}
		}
	}
	each := func(f func(string) error) func(*testing.T, *answerLab) {
		return func(t *testing.T, b *answerLab) {
			for _, p := range b.segments(answerDay(31)) {
				require.NoError(t, f(p))
			}
		}
	}
	for name, c := range map[string]struct {
		harm func(*testing.T, *answerLab)
		// older is whether the day before is used instead.
		older, damaged bool
	}{
		"missing":          {harm: each(os.Remove), older: true},
		"truncated":        {harm: each(func(p string) error { return os.Truncate(p, 200) }), older: true},
		"empty":            {harm: each(func(p string) error { return os.Truncate(p, 0) }), older: true},
		"damaged trailer":  {harm: flip(func(n int) int { return n - flowAnswerTrailer + 20 }), older: true},
		"damaged header":   {harm: flip(func(n int) int { return n - flowAnswerTrailer - 5 }), older: true},
		"damaged one list": {harm: flip(func(int) int { return 12 }), damaged: true},
	} {
		t.Run(name, func(t *testing.T) {
			x := depositLedger(6)
			b := newAnswerLab(t, x, flowTestReceiver)
			b.run(answerDay(30))
			x.send(flowAt(30, 3), "cosmos1quiet", flowTestReceiver, 4)
			b.run(answerDay(31))
			require.Len(t, b.segments(answerDay(31)), 1)
			c.harm(t, b)
			third := b.run(answerDay(32))
			ev := third.a.evidence()
			if c.older {
				require.Equal(t, []string{"2025-01-31"}, ev.Prior)
			} else {
				require.Equal(t, []string{"2025-02-01"}, ev.Prior)
			}
			if c.damaged {
				require.Equal(t, 1, third.a.reused["damaged"])
			}
			require.Positive(t, third.a.reused["memo"])
			b.same(answerDay(32), third)
		})
	}
	t.Run("damaged index", func(t *testing.T) {
		x := depositLedger(6)
		b := newAnswerLab(t, x, flowTestReceiver)
		b.run(answerDay(30))
		path := b.segments(answerDay(30))[0]
		f, _, tail, err := readFlowAnswerHeader(path)
		require.NoError(t, err)
		f.f.Close()
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		raw[tail.indexOff+3] ^= 1
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		second := b.run(answerDay(31))
		require.Empty(t, second.a.sources)
		require.Empty(t, second.a.reused)
		b.same(answerDay(31), second)
	})
}

func TestFlowAnswersOtherBuildOrRulesAreNotUsed(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.build = "sha256:a"
	b.run(answerDay(30))
	b.build = "sha256:b"
	second := b.run(answerDay(31))
	require.Positive(t, second.a.reused["events"], "an accepted build's answers are used")
	b.build = "sha256:c"
	a := b.answers(answerDay(32))
	require.Len(t, a.sources, 1, "only the accepted build's run is read")
	require.Equal(t, "sha256:a", a.sources[0].h.Build)
	a = b.answers(answerDay(32))
	a.st.tag.Rules = "others"
	runs, err := a.findRuns()
	require.NoError(t, err)
	require.Empty(t, runs)
}

// Slashes name no wallet in any row of their own, so each way one can change
// a saved answer is checked on its own.
func TestFlowAnswersSlashes(t *testing.T) {
	staked := func() (*answerIndex, *answerLab) {
		x := depositLedger(4)
		x.openings["cosmos1dep2"] = flowHoldings{Staked: map[string]decimal.Decimal{flowTestOther: amt(500)}}
		x.delegate(flowAt(5, 0), "cosmos1dep1", flowTestOther, 40)
		x.slashes = append(x.slashes, answerSlash{at: flowAt(6, 0), val: flowTestOther, digest: "one", losers: []string{"cosmos1dep1"}})
		return x, newAnswerLab(t, x, flowTestReceiver)
	}
	t.Run("in the new day", func(t *testing.T) {
		x, b := staked()
		b.run(answerDay(30))
		x.slashes = append(x.slashes, answerSlash{at: flowAt(30, 7), val: flowTestOther, digest: "two", losers: []string{"cosmos1dep1"}})
		second := b.run(answerDay(31))
		require.Equal(t, 1, second.a.read["events"])
		b.same(answerDay(31), second)
	})
	t.Run("an old one scanned late", func(t *testing.T) {
		x, b := staked()
		b.run(answerDay(30))
		x.slashes = append(x.slashes, answerSlash{at: flowAt(2, 0), val: flowTestOther, digest: "late", losers: []string{"cosmos1dep1", "cosmos1dep2"}})
		second := b.run(answerDay(31))
		require.Equal(t, 2, second.a.read["events"])
		b.same(answerDay(31), second)
	})
	t.Run("one scanned again", func(t *testing.T) {
		x, b := staked()
		b.run(answerDay(30))
		x.slashes[0].digest, x.slashes[0].losers = "again", []string{"cosmos1dep2"}
		second := b.run(answerDay(31))
		require.Empty(t, second.a.reused)
		b.same(answerDay(31), second)
	})
	t.Run("an unsettled one", func(t *testing.T) {
		x, b := staked()
		x.slashes[0].open = true
		b.run(answerDay(30))
		second := b.run(answerDay(31))
		require.Equal(t, 1, second.a.read["events"])
		b.same(answerDay(31), second)
		x.slashes = append(x.slashes, answerSlash{at: flowAt(31, 7), val: flowTestOther, digest: "open", open: true, losers: []string{"cosmos1dep3"}})
		third := b.run(answerDay(32))
		require.Equal(t, 2, third.a.read["events"])
		b.same(answerDay(32), third)
		// The same scan, and the wallet is no longer taken as exposed to it.
		x.slashes[0].losers = nil
		fourth := b.run(answerDay(33))
		b.same(answerDay(33), fourth)
	})
}

// A rebuilt opening is used again only for an untouched wallet whose later
// events name no validator.
func TestFlowAnswersSavedOpeningGuards(t *testing.T) {
	day := answerDay(3)
	source := func(staked, active bool) *flowAnswerSource {
		return &flowAnswerSource{
			recs: map[string]*flowAnswerRecord{"cosmos1a": {
				Addr:     "cosmos1a",
				Events:   []flowAnswerBlock{{Start: day.AddDate(0, 0, 1).Unix(), Staked: staked}},
				Openings: []flowAnswerOpening{{Day: day.Unix()}},
			}},
			active: func(string) bool { return active },
		}
	}
	saved := func(staked, active bool, day time.Time) *flowAnswerOpening {
		a := &flowAnswers{sources: []*flowAnswerSource{source(staked, active)}}
		return a.savedOpening("cosmos1a", day, false)
	}
	require.NotNil(t, saved(false, false, day))
	require.Nil(t, saved(true, false, day))
	require.Nil(t, saved(false, true, day))
	require.Nil(t, saved(false, false, answerDay(4)))
}

// A balance row rewritten since is what the trace opens with.
func TestFlowAnswersRewrittenStoredOpening(t *testing.T) {
	for _, addr := range []string{"cosmos1dep0", "cosmos1dep1", "cosmos1dep2", "cosmos1dep3"} {
		x := depositLedger(4)
		b := newAnswerLab(t, x, flowTestReceiver)
		first := b.run(answerDay(30))
		x.rewritten[addr] = flowHoldings{Liquid: amt(33)}
		second := b.run(answerDay(31))
		require.NotEqual(t, first.tr.Wallets[addr].openingSHA, second.tr.Wallets[addr].openingSHA)
		b.same(answerDay(31), second)
	}
}

// Ten hops from the receiver to the last wallet, with the change at the far
// end, in the middle and at the near end.
func TestFlowAnswersDepthTen(t *testing.T) {
	hop := func(i int) string { return fmt.Sprintf("cosmos1hop%02d", i) }
	for _, change := range []int{1, 5, 10} {
		t.Run(fmt.Sprintf("hop %d", change), func(t *testing.T) {
			x := newAnswerIndex()
			x.commission(flowAt(1, 0), flowTestReceiver, 1000)
			x.send(flowAt(1, 5), flowTestReceiver, hop(1), 900)
			for i := 1; i < 12; i++ {
				x.openings[hop(i)] = flowHoldings{Liquid: amt(int64(i))}
				x.send(flowAt(1+i, 0), hop(i), hop(i+1), int64(900-20*i))
			}
			b := newAnswerLab(t, x, flowTestReceiver)
			b.hops = 10
			first := b.run(answerDay(30))
			require.Equal(t, 10, first.tr.Wallets[hop(10)].Hop)
			require.NotContains(t, first.tr.Wallets, hop(11))
			x.send(flowAt(30, 0), hop(change), flowTestExchange, 5)
			second := b.run(answerDay(31))
			require.Zero(t, second.a.read["events"])
			require.Equal(t, 1, second.a.reused["events_new_days"])
			b.same(answerDay(31), second)
			// A short cut makes the last wallets reachable one hop sooner.
			x.send(flowAt(31, 0), flowTestReceiver, hop(change), 6)
			third := b.run(answerDay(32))
			b.same(answerDay(32), third)
		})
	}
}

// answerLedger is a random ledger with every kind of stop the rules infer,
// all of them turning on and off as days are added: hot wallets with deposit
// addresses, wide distributors, memo addresses, busy wallets and stake.
func answerLedger(seed int64, days int) (*answerIndex, []string) {
	rng := rand.New(rand.NewSource(seed))
	l, group := stakingFlowLedger(seed, days)
	x := newAnswerIndex()
	x.busy = 150
	x.load(l)
	for i := range x.slashes {
		for w := 0; w < 7; w++ {
			if rng.Intn(3) == 0 {
				x.slashes[i].losers = append(x.slashes[i].losers, fmt.Sprintf("cosmos1w%d", w))
			}
		}
	}
	hot := []string{"cosmos1hot0", "cosmos1hot1"}
	from := append([]string{"cosmos1w0", "cosmos1w1", "cosmos1w2"}, group...)
	for d := 0; d < days; d++ {
		for i, n := 0, rng.Intn(4); i < n; i++ {
			m := 600 + 10*i
			v := int64(20 + rng.Intn(60))
			dep := fmt.Sprintf("cosmos1dep%d", rng.Intn(14))
			x.send(flowAt(d, m), from[rng.Intn(len(from))], dep, v)
			to := hot[len(dep)%2]
			if rng.Intn(60) == 0 {
				to = from[rng.Intn(3)]
			}
			if rng.Intn(40) != 0 {
				x.send(flowAt(d, m+1), dep, to, v)
			}
		}
		switch rng.Intn(5) {
		case 0:
			x.send(flowAt(d, 700), hot[rng.Intn(2)], fmt.Sprintf("cosmos1out%d", rng.Intn(9)), int64(1+rng.Intn(90)))
		case 1:
			x.sendMemo(flowAt(d, 710), from[rng.Intn(len(from))], "cosmos1memo", 9, answerMemoDetail)
		case 2:
			x.send(flowAt(d, 720), "cosmos1memo", "cosmos1out1", 4)
		case 3:
			x.send(flowAt(d, 730), from[rng.Intn(3)], "cosmos1out2", 4)
		}
	}
	return x, group
}

// Random ledgers over many consecutive days: each day's run starts from the
// answers of the days before and equals a full trace of the same index. Some
// days an old row is corrected, a slash is scanned late, a balance row is
// rewritten, a label comes or goes, or a day is skipped or run twice.
func TestFlowAnswersRandomLedgersEqualFullTraces(t *testing.T) {
	seeds := 24
	if testing.Short() {
		seeds = 4
	}
	classes, changed, reusedAll, readAll := map[string]bool{}, 0, 0, 0
	for seed := int64(1); seed <= int64(seeds); seed++ {
		rng := rand.New(rand.NewSource(seed * 977))
		whole, group := answerLedger(seed, 50)
		day := 20
		b := newAnswerLab(t, whole.before(answerDay(day).Add(3*time.Hour)), group...)
		b.ahead, b.fanout = int(seed%3), 14
		b.hops = []int{0, 5, 10}[seed%3]
		prev := b.run(answerDay(day))
		for day < 46 {
			step := 1 + rng.Intn(5)/4
			if rng.Intn(9) == 0 {
				step = 0
			}
			day += step
			// Every change is made to the whole ledger, so it stays made.
			switch rng.Intn(12) {
			case 0:
				whole.send(flowAt(rng.Intn(15), 900+day), "cosmos1w1", fmt.Sprintf("cosmos1dep%d", rng.Intn(14)), 3)
			case 1:
				whole.slashes = append(whole.slashes, answerSlash{at: flowAt(rng.Intn(day), 40), val: flowTestOther, digest: fmt.Sprintf("late%d", day), losers: []string{"cosmos1w1", "cosmos1w4"}})
			case 2:
				whole.rewritten[fmt.Sprintf("cosmos1w%d", rng.Intn(7))] = flowHoldings{Liquid: amt(int64(rng.Intn(90)))}
			case 3:
				a := fmt.Sprintf("cosmos1dep%d", rng.Intn(14))
				if _, ok := b.labels[a]; ok {
					delete(b.labels, a)
				} else {
					b.labels[a] = AddressLabel{Chain: apiMainnet, Address: a, Kind: labelModule, Name: "m"}
				}
			case 4:
				if segs := b.segments(answerDay(day - 1)); len(segs) > 0 {
					raw, err := os.ReadFile(segs[0])
					require.NoError(t, err)
					raw[rng.Intn(len(raw))] ^= 4
					require.NoError(t, os.WriteFile(segs[0], raw, 0o600))
				}
			}
			// The index already holds the first hours of the day after.
			b.x = whole.before(answerDay(day).Add(3 * time.Hour)).after(b.x)
			got := b.run(answerDay(day))
			b.same(answerDay(day), got)
			for a, s := range got.tr.stops {
				classes[s.Class+" "+s.Detail] = true
				if p, ok := prev.tr.stops[a]; ok && p != s {
					changed++
				}
			}
			reusedAll += got.a.reused["events"]
			readAll += got.a.read["events"]
			prev = got
		}
	}
	t.Logf("stops changed between days %d, event lists reused %d, read %d, stops seen %d", changed, reusedAll, readAll, len(classes))
	for _, want := range []string{flowHotHeuristic, flowDepositHeuristic, flowMemoHeuristic, flowFanoutHeuristic} {
		found := false
		for c := range classes {
			found = found || strings.HasSuffix(c, want)
		}
		if seeds == 24 {
			require.True(t, found, "no ledger reached %s", want)
		}
	}
	require.Greater(t, changed, seeds)
	require.Positive(t, reusedAll)
}

// Two validators of one process share what either read, and a later run
// reads both of their files.
func TestFlowAnswersSecondTraceOfOneProcess(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	a := b.answers(answerDay(30))
	b.trace(a)
	before := x.calls["events"]
	again := b.trace(a)
	require.Equal(t, before, x.calls["events"])
	require.False(t, again.a.relied(), "what this process read itself is not an earlier run's answer")
	b.same(answerDay(30), again)
	require.Len(t, b.segments(answerDay(30)), 1, "nothing new was read, so nothing is written twice")
}

func TestFlowAnswersVerifyCatchesAWrongAnswer(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	b.verify = true
	b.same(answerDay(31), b.run(answerDay(31)))
	// Changed in place with nothing to say so, which no check can see.
	for i := range x.rows["cosmos1dep1"] {
		x.rows["cosmos1dep1"][i].Amount = amt(77)
	}
	a := b.answers(answerDay(32))
	a.begin(nil, flowTestValidator, 1)
	_, err := a.events(&Server{native: DefaultNativeAsset}, apiMainnet, "cosmos1dep1", answerDay(2), answerDay(32))
	require.ErrorIs(t, err, errFlowAnswerMismatch)
	require.ErrorIs(t, a.failed(), errFlowAnswerMismatch)
}

// A trace that used saved answers waits for the index to be checked again. A
// change made while it ran drops it, and it is traced again from the index.
func TestFlowAnswersSaveWaitsForTheIndex(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	var saved []string
	failing := errors.New("disk")
	var fail error
	queue := func(a *flowAnswers) *flowAnswerSave {
		return &flowAnswerSave{a: a, every: time.Hour, save: func(run CommissionFlowRun, _ []CommissionFlow, _ CommissionFlowEvidence) error {
			saved = append(saved, run.Validator)
			return fail
		}}
	}
	a := b.answers(answerDay(31))
	q := queue(a)
	b.trace(a)
	require.NoError(t, q.store(CommissionFlowRun{Validator: "v1"}, nil, CommissionFlowEvidence{}))
	require.Empty(t, saved)
	require.False(t, q.due())
	lost, err := q.flush()
	require.NoError(t, err)
	require.Empty(t, lost)
	require.Equal(t, []string{"v1"}, saved)

	// A row written under the run, dated before its as-of.
	saved = nil
	a = b.answers(answerDay(32))
	q = queue(a)
	stale := b.trace(a)
	require.NoError(t, q.store(CommissionFlowRun{Validator: "v1"}, nil, CommissionFlowEvidence{}))
	x.send(flowAt(3, 700), "cosmos1dep0", flowTestExchange, 5)
	_, err = q.flush()
	require.NoError(t, err)
	require.Empty(t, saved)
	require.Equal(t, []string{"v1"}, q.redo)
	again := b.trace(a)
	require.Empty(t, a.reused)
	require.NotEqual(t, flowTraceSummary(stale.tr), flowTraceSummary(again.tr))
	b.same(answerDay(32), again)
	require.NoError(t, q.store(CommissionFlowRun{Validator: "v1"}, nil, CommissionFlowEvidence{}))
	require.Equal(t, []string{"v1"}, saved)

	// A check or a store that fails names the validators it lost.
	a = b.answers(answerDay(32))
	a.used.Store(true)
	a.since = func() (string, error) { return "", failing }
	q = queue(a)
	require.NoError(t, q.store(CommissionFlowRun{Validator: "v2"}, nil, CommissionFlowEvidence{}))
	lost, err = q.flush()
	require.ErrorIs(t, err, failing)
	require.Equal(t, []string{"v2"}, lost)
}

// A dry run uses saved answers and writes none.
func TestFlowAnswersReadOnly(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	a := b.answers(answerDay(31))
	a.readOnly = true
	got := b.trace(a)
	require.Positive(t, got.a.reused["events"])
	require.NoDirExists(t, filepath.Join(b.dir, "2025-02-01"))
	b.same(answerDay(31), got)
}

// A trace that failed leaves no file.
func TestFlowAnswersFailedTraceSavesNothing(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	a := b.answers(answerDay(30))
	a.begin(nil, flowTestValidator, 1)
	_, err := a.events(&Server{native: DefaultNativeAsset}, apiMainnet, "cosmos1dep1", answerDay(2), answerDay(30))
	require.NoError(t, err)
	a.end(flowTestValidator, false)
	files, _ := filepath.Glob(filepath.Join(b.dir, "*", "*"))
	require.Empty(t, files)
	b.trace(a)
	require.Len(t, b.segments(answerDay(30)), 1)
	second := b.run(answerDay(31))
	require.Zero(t, second.a.read["events"])
	b.same(answerDay(31), second)
}

// fillAnswer sets every field of v to something other than its zero.
func fillAnswer(t *testing.T, v reflect.Value) {
	switch x := v.Addr().Interface().(type) {
	case *decimal.Decimal:
		*x = decimal.RequireFromString("123456789012345678901234567890.25")
		return
	case *time.Time:
		*x = time.Date(2024, 3, 21, 1, 2, 3, 456789000, time.UTC)
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("s-" + v.Type().String())
	case reflect.Int, reflect.Int64:
		v.SetInt(1 << 51)
	case reflect.Uint, reflect.Uint64:
		v.SetUint(7)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			fillAnswer(t, v.Field(i))
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		for i := 0; i < 2; i++ {
			fillAnswer(t, v.Index(i))
		}
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		e := reflect.New(v.Type().Elem()).Elem()
		fillAnswer(t, e)
		v.SetMapIndex(reflect.ValueOf("k"), e)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillAnswer(t, v.Elem())
	default:
		t.Fatalf("no value for %s", v.Type())
	}
}

// Every field of an event and of an opening survives a file, so a field added
// later fails here until the format knows it.
func TestFlowAnswerCodecKeepsEveryField(t *testing.T) {
	var e flowEvent
	fillAnswer(t, reflect.ValueOf(&e).Elem())
	plain := flowEvent{Key: flowAt(1, 1), Category: apiTransfer, Dir: "in", Amount: amt(5), From: "a", To: "b"}
	in := []flowEvent{e, plain, {}}
	in[2].Key.Time = flowTestStart
	raw := encodeFlowAnswerEvents("w", flowTestStart, in)
	out, err := decodeFlowAnswerEvents(raw, "w", flowTestStart)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%+v", in), fmt.Sprintf("%+v", out))
	for i := range in {
		require.True(t, in[i].Key.Time.Equal(out[i].Key.Time))
		require.Equal(t, in[i].Amount.Exponent(), out[i].Amount.Exponent())
	}
	_, err = decodeFlowAnswerEvents(raw, "other", flowTestStart)
	require.Error(t, err, "a list is for one wallet")
	_, err = decodeFlowAnswerEvents(raw, "w", flowTestStart.AddDate(0, 0, 1))
	require.Error(t, err, "and one window")
	for n := 0; n < len(raw); n++ {
		_, err := decodeFlowAnswerEvents(raw[:n], "w", flowTestStart)
		require.Error(t, err, "cut at %d", n)
	}

	var h flowHoldings
	var source CommissionFlowHoldingSource
	fillAnswer(t, reflect.ValueOf(&h).Elem())
	fillAnswer(t, reflect.ValueOf(&source).Elem())
	h.Source = CommissionFlowHoldingSource{}
	raw = encodeFlowAnswerHoldings(h, source)
	gotH, gotSource, err := decodeFlowAnswerHoldings(raw)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%+v", h), fmt.Sprintf("%+v", gotH))
	require.Equal(t, source, gotSource)
	require.True(t, bytes.Equal(raw, encodeFlowAnswerHoldings(gotH, gotSource)))
}

func TestFlowSlashesChanged(t *testing.T) {
	m := func(d string) flowSlashMark { return flowSlashMark{Digest: d} }
	missing, added := flowSlashesChanged([]flowSlashMark{m("a"), m("b")}, []flowSlashMark{m("b"), m("a"), m("c")})
	require.False(t, missing)
	require.Equal(t, []flowSlashMark{m("c")}, added)
	missing, _ = flowSlashesChanged([]flowSlashMark{m("a"), m("a")}, []flowSlashMark{m("a")})
	require.True(t, missing)
}

func TestFlowAnswersOptions(t *testing.T) {
	profile := &CommissionPrivateProfile{}
	for _, c := range []struct {
		name string
		o    CommissionFlowBuildOptions
		ok   bool
	}{
		{"answers", CommissionFlowBuildOptions{AnswersDir: "a", PrivateProfile: profile}, true},
		{"verified", CommissionFlowBuildOptions{AnswersDir: "a", AnswersVerify: true, PrivateProfile: profile}, true},
		{"kept dry run", CommissionFlowBuildOptions{AnswersDir: "a", PrivateProfile: profile, DryRunDir: "d", DryRunKeepState: true}, true},
		{"no profile", CommissionFlowBuildOptions{AnswersDir: "a"}, false},
		{"with a state directory", CommissionFlowBuildOptions{AnswersDir: "a", StateDir: "s", PrivateProfile: profile}, false},
		{"verify alone", CommissionFlowBuildOptions{AnswersVerify: true, PrivateProfile: profile}, false},
	} {
		err := c.o.validate()
		if c.ok {
			require.NotContains(t, fmt.Sprint(err), "answers", c.name)
		} else {
			require.ErrorContains(t, err, "answers", c.name)
		}
	}
}

// Two validators of one process share a wallet whose answer an earlier run
// saved. A row written under the run drops both traces, not only the first.
func TestFlowAnswersSecondValidatorWaitsToo(t *testing.T) {
	x := depositLedger(4)
	// Every opening is a stored row, so the second trace meets nothing of an
	// earlier run but what the first one took from it.
	for addr := range x.rows {
		x.rewritten[addr] = flowHoldings{}
	}
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	a := b.answers(answerDay(31))
	var saved []string
	resets := 0
	q := &flowAnswerSave{a: a, every: time.Hour, reset: func() { resets++ }, save: func(run CommissionFlowRun, _ []CommissionFlow, _ CommissionFlowEvidence) error {
		saved = append(saved, run.Validator)
		return nil
	}}
	first := b.trace(a)
	require.Positive(t, first.a.reused["events"])
	require.NoError(t, q.store(CommissionFlowRun{Validator: "v1"}, nil, CommissionFlowEvidence{}))
	x.send(flowAt(3, 700), "cosmos1dep0", flowTestExchange, 5)
	second := b.trace(a)
	require.NotEqual(t, flowTraceSummary(b.full(answerDay(31)).tr), flowTraceSummary(second.tr), "the second trace met the first one's saved answers")
	require.Empty(t, second.a.reused)
	require.NoError(t, q.store(CommissionFlowRun{Validator: "v2"}, nil, CommissionFlowEvidence{}))
	require.Empty(t, saved)
	_, err := q.flush()
	require.NoError(t, err)
	require.Empty(t, saved)
	require.Equal(t, []string{"v1", "v2"}, q.redo)
	require.Equal(t, 1, resets)
	b.same(answerDay(31), b.trace(a))
}

// What a trace left in the loader goes when the answers behind it are refused.
func TestFlowTraceMemoryIsForgotten(t *testing.T) {
	l := &dbFlowLoader{mu: &sync.Mutex{}, facts: newFlowFactBook(), labels: map[string]AddressLabel{"cosmos1given": {Kind: labelExchange}}}
	forget := l.traceMemory()
	l.facts.note(newFlowFactKey("cosmos1a", flowTestStart, answerDay(1)), func(f *flowStopFacts) { f.Has = flowFactMemo })
	l.labels["cosmos1found"] = AddressLabel{Kind: labelExchange}
	l.targets = map[string]flowStop{"cosmos1a": {}}
	l.slashed = map[[2]time.Time][]flowEvent{{flowTestStart, answerDay(1)}: nil}
	l.bonds = map[string][]flowEvent{}
	forget()
	require.Empty(t, l.facts.over(flowTestStart, answerDay(1)))
	require.Len(t, l.labels, 1)
	require.Contains(t, l.labels, "cosmos1given")
	require.Empty(t, l.targets)
	require.Empty(t, l.slashed)
	require.Nil(t, l.bonds)
}

// An opening that came from a stored balance row is not an answer once the
// row is gone: the day is rebuilt.
func TestFlowAnswersRemovedStoredOpening(t *testing.T) {
	tried := 0
	for _, addr := range []string{"cosmos1dep0", "cosmos1dep1", "cosmos1dep2", "cosmos1dep3"} {
		if answerStoredRow(addr) {
			continue
		}
		tried++
		x := depositLedger(4)
		b := newAnswerLab(t, x, flowTestReceiver)
		x.rewritten[addr] = flowHoldings{Liquid: amt(33)}
		first := b.run(answerDay(30))
		delete(x.rewritten, addr)
		second := b.run(answerDay(31))
		require.NotEqual(t, first.tr.Wallets[addr].openingSHA, second.tr.Wallets[addr].openingSHA)
		b.same(answerDay(31), second)
		// What was rebuilt is an answer for the next run.
		third := b.run(answerDay(32))
		require.Positive(t, third.a.reused["openings"])
		b.same(answerDay(32), third)
	}
	require.Positive(t, tried)
}

// Reading one wallet's block while another's is appended to the same file.
func TestFlowAnswerFileReadWhileWriting(t *testing.T) {
	w, err := newFlowAnswerWriter(filepath.Join(t.TempDir(), "day"))
	require.NoError(t, err)
	raw := encodeFlowAnswerEvents("cosmos1a", flowTestStart, []flowEvent{{Key: flowAt(1, 1), Amount: amt(5)}})
	block, err := w.add("cosmos1a", flowAnswerBlock{Start: flowTestStart.Unix()}, raw)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 200; i++ {
			if _, _, err := block.events("cosmos1a", flowTestStart); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for i := 0; i < 200; i++ {
		_, err := w.add("cosmos1b", flowAnswerBlock{Start: int64(i)}, raw)
		require.NoError(t, err)
	}
	require.NoError(t, <-done)
}

// A read-ahead the trace no longer wants is finished before the trace ends,
// so its reuse is not counted for the next one.
func TestFlowAnswersReadAheadEndsWithItsTrace(t *testing.T) {
	x := depositLedger(4)
	b := newAnswerLab(t, x, flowTestReceiver)
	b.run(answerDay(30))
	b.verify = true
	a := b.answers(answerDay(31))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	x.during = func(kind, addr string) {
		if kind == "events" && addr == "cosmos1dep0" {
			once.Do(func() { close(entered); <-release })
		}
	}
	l := &dbFlowLoader{s: &Server{native: DefaultNativeAsset, flowAnswers: a}, chain: apiMainnet, mu: &sync.Mutex{}, labels: map[string]AddressLabel{}, private: true, waits: &flowWaits{}, prefetchN: 2}
	a.begin(l.s, flowTestValidator, 1)
	l.pre = newFlowPrefetch(l, 2)
	l.prefetch("cosmos1dep0", flowTestStart, answerDay(1), answerDay(31), true, false, flowAheadOrder{})
	<-entered
	closed := make(chan struct{})
	go func() { l.closePrefetch(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("the trace ended with a read still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-closed
	a.end(flowTestValidator, true)
	a.begin(l.s, flowTestValidator, 1)
	require.Empty(t, a.reused)
}
