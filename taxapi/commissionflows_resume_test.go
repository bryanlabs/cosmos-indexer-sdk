package taxapi

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// stakingFlowLedger builds a ledger over days days: commission into two
// receivers, transfers among a pool of wallets and out to an exchange,
// delegations, unbondings that complete, redelegations, fees, IBC sends and
// slashes of both validators.
func stakingFlowLedger(seed int64, days int) (*fakeFlowLedger, []string) {
	rng := rand.New(rand.NewSource(seed))
	l := newFakeFlowLedger()
	receivers := []string{flowTestReceiver, "cosmos1receiver2"}
	wallets := []string{"cosmos1w0", "cosmos1w1", "cosmos1w2", "cosmos1w3", "cosmos1w4", "cosmos1w5", "cosmos1w6"}
	all := append(append([]string(nil), receivers...), wallets...)
	l.openings["cosmos1w3"] = flowHoldings{Liquid: amt(500), Staked: map[string]decimal.Decimal{flowTestOther: amt(300)}}
	vals := []string{flowTestValidator, flowTestOther}
	for d := 0; d < days; d++ {
		for _, r := range receivers {
			if rng.Intn(3) > 0 {
				l.commission(flowAt(d, 1+rng.Intn(5)), r, int64(50+rng.Intn(200)))
			}
		}
		for m := 10; m < 10+rng.Intn(12); m++ {
			from := all[rng.Intn(len(all))]
			k := flowAt(d, m*10)
			switch rng.Intn(9) {
			case 0, 1, 2:
				to := all[rng.Intn(len(all))]
				if to != from {
					l.send(k, from, to, int64(1+rng.Intn(80)))
				}
			case 3:
				l.send(k, from, flowTestExchange, int64(1+rng.Intn(60)))
			case 4:
				v := vals[rng.Intn(2)]
				l.rows[from] = append(l.rows[from], flowEvent{Key: k, Category: flowCatDelegate, Dir: apiOut, Amount: amt(int64(1 + rng.Intn(40))), From: from, Validator: v})
			case 5:
				v := vals[rng.Intn(2)]
				a := int64(1 + rng.Intn(20))
				l.rows[from] = append(l.rows[from], flowEvent{Key: k, Category: flowCatUndelegate, Dir: "in", Amount: amt(a), To: from, Validator: v})
				done := k
				done.Time, done.Height = done.Time.Add(21*24*time.Hour), done.Height+210000
				l.rows[from] = append(l.rows[from], flowEvent{Key: done, Category: flowCatUnbondingComplete, Dir: "in", Amount: amt(a), To: from, Validator: v})
			case 6:
				l.rows[from] = append(l.rows[from], flowEvent{Key: k, Category: flowCatRedelegate, Dir: apiOut, Amount: amt(int64(1 + rng.Intn(15))), From: from, SrcValidator: vals[0], Validator: vals[1]})
			case 7:
				l.rows[from] = append(l.rows[from], flowEvent{Key: k, Category: apiFee, Dir: apiOut, Amount: amt(1), From: from})
			case 8:
				l.rows[from] = append(l.rows[from], flowEvent{Key: k, Category: flowCatIBCOut, Dir: apiOut, Amount: amt(int64(1 + rng.Intn(30))), From: from})
			}
		}
		if rng.Intn(9) == 0 {
			l.slash(flowAt(d, 500), vals[rng.Intn(2)], "0.01")
		}
	}
	for a := range l.rows {
		sortFlowEvents(l.rows[a])
	}
	return l, receivers
}

func sortFlowEvents(ev []flowEvent) {
	sort.SliceStable(ev, func(i, j int) bool { return ev[i].Key.before(ev[j].Key) })
}

func everyAddress(string) bool { return true }

// flowTraceSummary is everything a trace's saved rows and evidence come from.
func flowTraceSummary(t *flowTrace) string {
	var b bytes.Buffer
	for k, v := range t.Fates {
		if !v.IsZero() {
			fmt.Fprintf(&b, "fate %v %s\n", k, v)
		}
	}
	for m, v := range t.Commission {
		fmt.Fprintf(&b, "commission %s %s\n", m, v)
	}
	for k, v := range t.Stops {
		fmt.Fprintf(&b, "stop %v %s\n", k, v)
	}
	for _, w := range t.order {
		fmt.Fprintf(&b, "wallet %s hop %d since %s simulated %s overdraw %s %s\n", w.Addr, w.Hop, w.Since.Format(time.DateOnly), w.simulated(), w.Overdraw[0], w.Overdraw[1])
	}
	lines := strings.Split(b.String(), "\n")
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// resumeAt traces to cut, keeps the state, restores it from bytes and
// resumes to end.
func resumeAt(t *testing.T, l *fakeFlowLedger, group []string, cut, end time.Time, active func(string) bool) (*flowTrace, error) {
	t.Helper()
	first := newFlowTrace(flowTestValidator, flowTestStart, cut, l)
	first.keepOpen = true
	require.NoError(t, first.run(group))
	var buf bytes.Buffer
	_, err := first.writeState(&buf)
	require.NoError(t, err)
	tr, err := readFlowState(&buf, l)
	require.NoError(t, err)
	if _, err := tr.resume(end, group, active); err != nil {
		return nil, err
	}
	return tr, nil
}

func TestFlowResumeEqualsFullTrace(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		l, group := stakingFlowLedger(seed, 70)
		end := flowTestStart.AddDate(0, 0, 70)
		full := newFlowTrace(flowTestValidator, flowTestStart, end, l)
		require.NoError(t, full.run(group))
		for _, cutDay := range []int{1, 23, 50, 69} {
			cut := flowTestStart.AddDate(0, 0, cutDay)
			got, err := resumeAt(t, l, group, cut, end, everyAddress)
			require.NoError(t, err, "seed %d cut %d", seed, cutDay)
			require.Equal(t, flowTraceSummary(full), flowTraceSummary(got), "seed %d cut %d", seed, cutDay)
		}
	}
	// The prefetch tests' ledger: many wallets, stops, shared keys, hop limits.
	for seed := int64(1); seed <= 6; seed++ {
		l, group := randomFlowLedger(seed, 300)
		end := flowTestStart.AddDate(0, 0, 80)
		full := newFlowTrace(flowTestValidator, flowTestStart, end, l)
		full.maxHops = 5
		require.NoError(t, full.run(group))
		for _, cutDay := range []int{10, 45, 79} {
			first := newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, cutDay), l)
			first.maxHops, first.keepOpen = 5, true
			require.NoError(t, first.run(group))
			var buf bytes.Buffer
			_, err := first.writeState(&buf)
			require.NoError(t, err)
			got, err := readFlowState(&buf, l)
			require.NoError(t, err)
			require.Equal(t, 5, got.maxHops)
			_, err = got.resume(end, group, everyAddress)
			require.NoError(t, err, "seed %d cut %d", seed, cutDay)
			require.Equal(t, flowTraceSummary(full), flowTraceSummary(got), "seed %d cut %d", seed, cutDay)
		}
	}
}

// Resuming one day at a time through every day gives the full trace too.
func TestFlowResumeDailyChain(t *testing.T) {
	l, group := stakingFlowLedger(7, 40)
	end := flowTestStart.AddDate(0, 0, 40)
	full := newFlowTrace(flowTestValidator, flowTestStart, end, l)
	require.NoError(t, full.run(group))
	tr := newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, 20), l)
	tr.keepOpen = true
	require.NoError(t, tr.run(group))
	for d := 21; d <= 40; d++ {
		var buf bytes.Buffer
		_, err := tr.writeState(&buf)
		require.NoError(t, err)
		tr, err = readFlowState(&buf, l)
		require.NoError(t, err)
		tr.keepOpen = true
		_, err = tr.resume(flowTestStart.AddDate(0, 0, d), group, everyAddress)
		require.NoError(t, err, "day %d", d)
	}
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(tr))
}

// Wallets with no rows in the new days are not read again, and the result is
// the same.
func TestFlowResumeReadsOnlyActiveWallets(t *testing.T) {
	l, group := stakingFlowLedger(11, 60)
	cut, end := flowTestStart.AddDate(0, 0, 59), flowTestStart.AddDate(0, 0, 60)
	full := newFlowTrace(flowTestValidator, flowTestStart, end, l)
	require.NoError(t, full.run(group))
	active := map[string]bool{}
	for a, rows := range l.rows {
		for _, e := range rows {
			if !e.Key.Time.Before(cut) && e.Key.Time.Before(end) {
				active[a] = true
			}
		}
	}
	l.loaded = nil
	got, err := resumeAt(t, l, group, cut, end, func(a string) bool { return active[a] })
	require.NoError(t, err)
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(got))
}

func TestFlowResumeRefusesChangedDecisions(t *testing.T) {
	l, group := stakingFlowLedger(3, 60)
	cut, end := flowTestStart.AddDate(0, 0, 50), flowTestStart.AddDate(0, 0, 60)

	// A wallet the trace followed now counts as a wide distributor.
	first := newFlowTrace(flowTestValidator, flowTestStart, cut, l)
	first.keepOpen = true
	require.NoError(t, first.run(group))
	var followed string
	var since time.Time
	for _, w := range first.order {
		if w.Hop > 0 {
			followed, since = w.Addr, w.Since
			break
		}
	}
	require.NotEmpty(t, followed)
	var buf bytes.Buffer
	_, err := first.writeState(&buf)
	require.NoError(t, err)
	l.wide[followed] = true
	tr, err := readFlowState(bytes.NewReader(buf.Bytes()), l)
	require.NoError(t, err)
	_, err = tr.resume(end, group, everyAddress)
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	delete(l.wide, followed)

	// An earlier event of a traced wallet changed.
	tr, err = readFlowState(bytes.NewReader(buf.Bytes()), l)
	require.NoError(t, err)
	rows := l.rows[followed]
	i := sort.Search(len(rows), func(i int) bool { return !rows[i].Key.Time.Before(since) })
	require.True(t, i < len(rows) && rows[i].Key.Time.Before(cut))
	saved := rows[i]
	rows[i].Amount = rows[i].Amount.Add(amt(1))
	_, err = tr.resume(end, group, everyAddress)
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	rows[i] = saved

	// A traced wallet's opening reads differently now (a rewritten balance
	// day, or a row after the saved as-of that moves its walk back), while
	// its own events are unchanged.
	tr, err = readFlowState(bytes.NewReader(buf.Bytes()), l)
	require.NoError(t, err)
	prevOpening, hadOpening := l.openings[followed]
	l.openings[followed] = flowHoldings{Liquid: prevOpening.Liquid.Add(amt(20)), Staked: prevOpening.Staked}
	_, err = tr.resume(end, group, everyAddress)
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	require.Contains(t, err.Error(), "opening changed")
	if hadOpening {
		l.openings[followed] = prevOpening
	} else {
		delete(l.openings, followed)
	}

	// A state written before openings were kept refuses.
	tr, err = readFlowState(bytes.NewReader(buf.Bytes()), l)
	require.NoError(t, err)
	tr.order[0].openingSHA = ""
	_, err = tr.resume(end, group, everyAddress)
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	require.Contains(t, err.Error(), "no opening digest")

	// The receiving wallets changed.
	tr, err = readFlowState(bytes.NewReader(buf.Bytes()), l)
	require.NoError(t, err)
	_, err = tr.resume(end, append([]string{"cosmos1newreceiver"}, group...), everyAddress)
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)

	// Unchanged, it resumes.
	tr, err = readFlowState(bytes.NewReader(buf.Bytes()), l)
	require.NoError(t, err)
	_, err = tr.resume(end, group, everyAddress)
	require.NoError(t, err)
}

// The opening digest covers whether the opening was known, its source and
// every amount, and not the map order.
func TestFlowOpeningDigest(t *testing.T) {
	base := flowHoldings{Source: CommissionFlowHoldingSource{Kind: "ledger_exact", Height: 10}, Liquid: amt(5), Staked: map[string]decimal.Decimal{"a": amt(1), "b": amt(2)}, Unbonding: map[string]decimal.Decimal{}}
	d := flowOpeningDigest(base, true)
	same := base
	same.Staked = map[string]decimal.Decimal{"b": amt(2), "a": amt(1)}
	same.Source.ReceiptHashes = []string{"r"}
	require.Equal(t, d, flowOpeningDigest(same, true))
	for name, h := range map[string]flowHoldings{
		"liquid":    {Source: base.Source, Liquid: amt(6), Staked: base.Staked},
		"staked":    {Source: base.Source, Liquid: amt(5), Staked: map[string]decimal.Decimal{"a": amt(1), "b": amt(3)}},
		"unbonding": {Source: base.Source, Liquid: amt(5), Staked: base.Staked, Unbonding: map[string]decimal.Decimal{"a": amt(1)}},
		"kind":      {Source: CommissionFlowHoldingSource{Kind: "archive_exact", Height: 10}, Liquid: amt(5), Staked: base.Staked},
		"height":    {Source: CommissionFlowHoldingSource{Kind: "ledger_exact", Height: 11}, Liquid: amt(5), Staked: base.Staked},
	} {
		require.NotEqual(t, d, flowOpeningDigest(h, true), name)
	}
	require.NotEqual(t, d, flowOpeningDigest(base, false))
}

// An opening the archive answered is read again in full; answered by the
// index now, the index's opening must match, and the wallet cites the
// receipt this run read.
type archiveOpeningLedger struct {
	*fakeFlowLedger
	mu      sync.Mutex
	index   map[string]flowHoldings
	reads   atomic.Int64
	receipt string
}

func (l *archiveOpeningLedger) opening(addr string, day time.Time) (flowHoldings, bool, error) {
	l.reads.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	if h, ok := l.index[addr]; ok {
		return h, true, nil
	}
	h, _, _ := l.fakeFlowLedger.opening(addr, day)
	h.Source = CommissionFlowHoldingSource{Kind: "archive_exact", Height: 1, ReceiptHashes: []string{l.receipt}}
	return h, true, nil
}

func (l *archiveOpeningLedger) openingWorkers() int { return 3 }

func TestFlowResumeArchiveOpenings(t *testing.T) {
	base, group := stakingFlowLedger(5, 40)
	l := &archiveOpeningLedger{fakeFlowLedger: base, index: map[string]flowHoldings{}, receipt: "first"}
	cut, end := flowTestStart.AddDate(0, 0, 30), flowTestStart.AddDate(0, 0, 40)
	full := newFlowTrace(flowTestValidator, flowTestStart, end, l)
	require.NoError(t, full.run(group))
	first := newFlowTrace(flowTestValidator, flowTestStart, cut, l)
	first.keepOpen = true
	require.NoError(t, first.run(group))
	var buf bytes.Buffer
	_, err := first.writeState(&buf)
	require.NoError(t, err)

	l.receipt = "second"
	tr, err := readFlowState(bytes.NewReader(buf.Bytes()), l)
	require.NoError(t, err)
	l.reads.Store(0)
	_, err = tr.resume(end, group, everyAddress)
	require.NoError(t, err)
	require.GreaterOrEqual(t, l.reads.Load(), int64(len(first.order)))
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(tr))
	for _, w := range tr.order {
		require.Equal(t, []string{"second"}, w.OpeningSource.ReceiptHashes, "cites this run's receipt")
	}

	// The index now answers one archive opening: a full trace would use it.
	w := first.order[len(first.order)-1].Addr
	h, _, _ := base.opening(w, cut)
	h.Source = CommissionFlowHoldingSource{Kind: "ledger_exact", Height: 1}
	l.mu.Lock()
	l.index[w] = h
	l.mu.Unlock()
	tr, err = readFlowState(bytes.NewReader(buf.Bytes()), l)
	require.NoError(t, err)
	_, err = tr.resume(end, group, everyAddress)
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	require.Contains(t, err.Error(), "opening changed")
}

func TestFlowStateRejectsTruncation(t *testing.T) {
	l, group := stakingFlowLedger(5, 20)
	tr := newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, 20), l)
	tr.keepOpen = true
	require.NoError(t, tr.run(group))
	var buf bytes.Buffer
	_, err := tr.writeState(&buf)
	require.NoError(t, err)
	_, err = readFlowState(bytes.NewReader(buf.Bytes()[:buf.Len()/2]), l)
	require.Error(t, err)

	// A trace that did not keep its open state cannot write one.
	plain := newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, 20), l)
	require.NoError(t, plain.run(group))
	_, err = plain.writeState(&bytes.Buffer{})
	require.Error(t, err)
}

// closingFlowLedger answers closing reads from a full trace's holdings.
type closingFlowLedger struct {
	*fakeFlowLedger
	closings map[string]decimal.Decimal
	reads    int
}

func (l *closingFlowLedger) closingHoldings(order []*flowWallet, _ time.Time, read func(int, flowHoldings, bool) error) error {
	for i, w := range order {
		l.reads++
		if err := read(i, flowHoldings{Liquid: l.closings[w.Addr]}, true); err != nil {
			return err
		}
	}
	return nil
}

// A wallet no row names in the new days but whose holdings moved is loaded
// anyway, so a missed row cannot drop its movements.
func TestFlowResumeLoadsMovedWallets(t *testing.T) {
	for seed := int64(1); seed <= 20; seed++ {
		base, group := stakingFlowLedger(seed, 60)
		cut, end := flowTestStart.AddDate(0, 0, 55), flowTestStart.AddDate(0, 0, 60)
		full := newFlowTrace(flowTestValidator, flowTestStart, end, base)
		require.NoError(t, full.run(group))
		l := &closingFlowLedger{fakeFlowLedger: base, closings: map[string]decimal.Decimal{}}
		first := newFlowTrace(flowTestValidator, flowTestStart, cut, l)
		first.keepOpen = true
		require.NoError(t, first.run(group))
		// The chain's holdings of a wallet with rows in the new days differ
		// from its closing at the cut; the fake has no balances, so it
		// shifts them by the row count.
		for _, w := range first.order {
			w.closing, w.closingKnown = w.simulated(), true
			moved := int64(0)
			for _, e := range base.rows[w.Addr] {
				if !e.Key.Time.Before(cut) && e.Key.Time.Before(end) {
					moved++
				}
			}
			l.closings[w.Addr] = w.closing.Add(decimal.NewFromInt(moved))
		}
		var buf bytes.Buffer
		_, err := first.writeState(&buf)
		require.NoError(t, err)
		tr, err := readFlowState(&buf, l)
		require.NoError(t, err)
		// Only the receiving wallets are named; every other wallet's rows
		// in the new days are found through its moved holdings.
		named := map[string]bool{}
		for _, g := range group {
			named[g] = true
		}
		stats, err := tr.resume(end, group, func(a string) bool { return named[a] })
		require.NoError(t, err)
		require.Positive(t, stats.Moved, "seed %d", seed)
		require.Equal(t, flowTraceSummary(full), flowTraceSummary(tr), "seed %d", seed)
	}
}
