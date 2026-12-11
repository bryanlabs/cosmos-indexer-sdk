package taxapi

import (
	"sync"
	"time"
)

// A stop decision about an address reads, besides labels, a handful of
// answers about that address's own rows over the trace window: how many
// senders paid it with deposit-style memos, its ledger row count against
// the busy and hot-wallet cutoffs, how many wallets sent it the native coin,
// whether it ever staked, the one wallet it sent the native coin to and
// whether everything it received passed through to that wallet.
//
// flowStopFacts keeps those answers so a resume decides whether an address
// with no taxable rows in the new days depends on one that has without
// reading them again. Each answer reads only taxable rows naming the
// address (and the memos and blocks of those rows' transactions), so for an
// address with no taxable rows in [prior, asOf) the answer over
// [from, prior) is the answer over [from, asOf), and the saved facts move
// to the new window with the trace. The ledger row count is never saved: it
// counts every attribute naming the address, over its whole life while
// under the busy cutoff, so rows indexed after a trace can move it across
// the hot-wallet or busy cutoff without a taxable row. A run keeps it in
// memory and a resume reads it again. Facts a run did not read are read
// live, as before.
type flowStopFacts struct {
	Has        flowFactBits
	Memo       int
	Rows       int64
	HotSenders int
	Staked     bool
	Receiver   string
	// Pass is the deposit-address pass-through test for Receiver.
	Pass bool
}

type flowFactBits uint8

const (
	flowFactMemo flowFactBits = 1 << iota
	flowFactRows
	flowFactHotSenders
	flowFactStaked
	flowFactReceiver
	flowFactPass
)

// merge fills the answers f lacks from g.
func (f flowStopFacts) merge(g flowStopFacts) flowStopFacts {
	if f.Has&flowFactMemo == 0 && g.Has&flowFactMemo != 0 {
		f.Memo, f.Has = g.Memo, f.Has|flowFactMemo
	}
	if f.Has&flowFactRows == 0 && g.Has&flowFactRows != 0 {
		f.Rows, f.Has = g.Rows, f.Has|flowFactRows
	}
	if f.Has&flowFactHotSenders == 0 && g.Has&flowFactHotSenders != 0 {
		f.HotSenders, f.Has = g.HotSenders, f.Has|flowFactHotSenders
	}
	if f.Has&flowFactStaked == 0 && g.Has&flowFactStaked != 0 {
		f.Staked, f.Has = g.Staked, f.Has|flowFactStaked
	}
	if f.Has&flowFactReceiver == 0 && g.Has&flowFactReceiver != 0 {
		f.Receiver, f.Has = g.Receiver, f.Has|flowFactReceiver
		f.Has &^= flowFactPass
	}
	if f.Has&flowFactPass == 0 && g.Has&flowFactPass != 0 && g.Has&flowFactReceiver != 0 && f.Receiver == g.Receiver {
		f.Pass, f.Has = g.Pass, f.Has|flowFactPass
	}
	return f
}

// saved is f as a state keeps it: without the ledger row count.
func (f flowStopFacts) saved() flowStopFacts {
	f.Rows, f.Has = 0, f.Has&^flowFactRows
	return f
}

type flowFactKey struct {
	addr       string
	start, end int64
}

func newFlowFactKey(addr string, start, end time.Time) flowFactKey {
	return flowFactKey{addr: addr, start: start.UnixNano(), end: end.UnixNano()}
}

// flowFactBook is a loader's stop facts by address and window. A nil book
// keeps nothing, and every answer is read.
type flowFactBook struct {
	mu    sync.Mutex
	facts map[flowFactKey]flowStopFacts
	// senders memoizes, for one resume's active set, whether any sender of
	// an address over a window is active.
	senders map[string]bool
}

func newFlowFactBook() *flowFactBook {
	return &flowFactBook{facts: map[flowFactKey]flowStopFacts{}, senders: map[string]bool{}}
}

func (b *flowFactBook) get(k flowFactKey) flowStopFacts {
	if b == nil {
		return flowStopFacts{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.facts[k]
}

func (b *flowFactBook) note(k flowFactKey, f func(*flowStopFacts)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	cur := b.facts[k]
	f(&cur)
	b.facts[k] = cur
}

// seed adds saved facts for the window [start, end).
func (b *flowFactBook) seed(start, end time.Time, saved map[string]flowStopFacts) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for addr, f := range saved {
		f = f.saved()
		k := newFlowFactKey(addr, start, end)
		b.facts[k] = b.facts[k].merge(f)
	}
}

// over is a copy of the facts for [start, end), by address.
func (b *flowFactBook) over(start, end time.Time) map[string]flowStopFacts {
	out := map[string]flowStopFacts{}
	if b == nil {
		return out
	}
	s, e := start.UnixNano(), end.UnixNano()
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, f := range b.facts {
		if k.start == s && k.end == e && f.Has != 0 {
			out[k.addr] = f
		}
	}
	return out
}

// snapshot returns a function that puts the book back as it is now.
func (b *flowFactBook) snapshot() func() {
	if b == nil {
		return func() {}
	}
	b.mu.Lock()
	facts, senders := cloneMap(b.facts), cloneMap(b.senders)
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.facts, b.senders = facts, senders
	}
}

// flowFact reads one answer through the book: a kept answer is returned,
// otherwise read runs and its answer is kept.
func flowFact[T any](b *flowFactBook, addr string, start, end time.Time, bit flowFactBits, get func(flowStopFacts) T, set func(*flowStopFacts, T), read func() (T, error)) (T, error) {
	k := newFlowFactKey(addr, start, end)
	if f := b.get(k); f.Has&bit != 0 {
		return get(f), nil
	}
	v, err := read()
	if err != nil {
		return v, err
	}
	b.note(k, func(f *flowStopFacts) {
		set(f, v)
		f.Has |= bit
	})
	return v, nil
}

func (l *dbFlowLoader) factMemo(addr string, start, end time.Time, read func() (int, error)) (int, error) {
	return flowFact(l.facts, addr, start, end, flowFactMemo,
		func(f flowStopFacts) int { return f.Memo }, func(f *flowStopFacts, v int) { f.Memo = v }, read)
}

func (l *dbFlowLoader) factRows(addr string, start, end time.Time, read func() (int64, error)) (int64, error) {
	return flowFact(l.facts, addr, start, end, flowFactRows,
		func(f flowStopFacts) int64 { return f.Rows }, func(f *flowStopFacts, v int64) { f.Rows = v }, read)
}

func (l *dbFlowLoader) factHotSenders(addr string, start, end time.Time) (int, error) {
	return flowFact(l.facts, addr, start, end, flowFactHotSenders,
		func(f flowStopFacts) int { return f.HotSenders }, func(f *flowStopFacts, v int) { f.HotSenders = v },
		func() (int, error) {
			return flowRead(func() (int, error) { return l.s.hotSenders(addr, start, end, flowHotMinSenders) })
		})
}

func (l *dbFlowLoader) factStaked(addr string, start, end time.Time) (bool, error) {
	return flowFact(l.facts, addr, start, end, flowFactStaked,
		func(f flowStopFacts) bool { return f.Staked }, func(f *flowStopFacts, v bool) { f.Staked = v },
		func() (bool, error) { return flowRead(func() (bool, error) { return l.s.staked(addr, end) }) })
}

func (l *dbFlowLoader) factReceiver(addr string, start, end time.Time) (string, error) {
	return flowFact(l.facts, addr, start, end, flowFactReceiver,
		func(f flowStopFacts) string { return f.Receiver }, func(f *flowStopFacts, v string) { f.Receiver = v; f.Has &^= flowFactPass },
		func() (string, error) {
			return flowRead(func() (string, error) { return l.s.soleReceiver(addr, start, end) })
		})
}

// factPass is the pass-through test of addr to its receiver to.
func (l *dbFlowLoader) factPass(addr, to string, start, end time.Time) (bool, error) {
	k := newFlowFactKey(addr, start, end)
	if f := l.facts.get(k); f.Has&flowFactPass != 0 && f.Has&flowFactReceiver != 0 && f.Receiver == to {
		return f.Pass, nil
	}
	pass, err := flowRead(func() (bool, error) { return l.s.passesThrough(addr, to, start, end) })
	if err != nil {
		return false, err
	}
	l.facts.note(k, func(f *flowStopFacts) {
		if f.Has&flowFactReceiver != 0 && f.Receiver == to {
			f.Pass, f.Has = pass, f.Has|flowFactPass
		}
	})
	return pass, nil
}

// noteFacts keeps answers classify read through the prefetch.
func (l *dbFlowLoader) noteFacts(addr string, start, end time.Time, f func(*flowStopFacts)) {
	l.facts.note(newFlowFactKey(addr, start, end), f)
}

// anySenderActiveOnce is anySenderActive, asked once per address, window
// and active set.
func (l *dbFlowLoader) anySenderActiveOnce(addr string, start, end time.Time, active func(string) bool, set string) (bool, error) {
	read := func() (bool, error) {
		return flowRead(func() (bool, error) { return l.s.anySenderActive(addr, start, end, active) })
	}
	b := l.facts
	if b == nil || set == "" {
		return read()
	}
	key := flowTargetKey(addr, start, end) + "|" + set
	b.mu.Lock()
	v, ok := b.senders[key]
	b.mu.Unlock()
	if ok {
		return v, nil
	}
	v, err := read()
	if err != nil {
		return false, err
	}
	b.mu.Lock()
	b.senders[key] = v
	b.mu.Unlock()
	return v, nil
}

// flowFactLoader is a loader that keeps stop facts.
type flowFactLoader interface {
	factsOver(start, end time.Time) map[string]flowStopFacts
	seedFacts(start, end time.Time, saved map[string]flowStopFacts)
}

func (l *dbFlowLoader) factsOver(start, end time.Time) map[string]flowStopFacts {
	return l.facts.over(start, end)
}

func (l *dbFlowLoader) seedFacts(start, end time.Time, saved map[string]flowStopFacts) {
	l.facts.seed(start, end, saved)
}

// stopFacts is what the trace's state keeps: the facts of every address its
// stop decisions name, over [From, AsOf). After a resume from prior, the
// facts over [From, prior) of an address with no taxable rows in the new
// days move to the new window; facts read over the new window come first.
func (t *flowTrace) stopFacts() map[string]flowStopFacts {
	fl, ok := t.load.(flowFactLoader)
	if !ok {
		return nil
	}
	named := map[string]bool{}
	for a := range t.stops {
		named[a] = true
	}
	for a := range t.sources {
		named[a] = true
	}
	for _, p := range t.probes {
		named[p.Parent], named[p.Receiver] = true, true
	}
	out := map[string]flowStopFacts{}
	keep := func(facts map[string]flowStopFacts, quiet bool) {
		add := func(a string) {
			f, ok := facts[a]
			if !ok || (quiet && t.rowActive(a)) {
				return
			}
			out[a] = out[a].merge(f.saved())
		}
		for a := range named {
			add(a)
		}
		// A receiver's facts decide its senders' deposit rule.
		for a := range named {
			if f, ok := out[a]; ok && f.Has&flowFactReceiver != 0 && f.Receiver != "" {
				add(f.Receiver)
			}
		}
	}
	keep(fl.factsOver(t.From, t.AsOf), false)
	if !t.factsPrior.IsZero() && t.rowActive != nil {
		keep(fl.factsOver(t.From, t.factsPrior), true)
	}
	for a, f := range out {
		if f.Has == 0 {
			delete(out, a)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
