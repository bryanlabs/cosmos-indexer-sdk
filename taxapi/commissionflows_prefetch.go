package taxapi

import (
	"container/heap"
	"sync"
	"sync/atomic"
	"time"
)

// flowPrefetcher is a loader that can start a wallet's index reads before the
// trace asks for them. The trace still asks for every read, in its own order,
// and gets the answer it would get without the hint: a hint only lets the
// database part of the read run early, beside the trace.
type flowPrefetcher interface {
	// prefetchSlots is how many wallets may be read ahead at once.
	prefetchSlots() int
	// prefetch starts reading addr as the trace would discover it: its stop
	// check (every rule's read for a trace from start to end) when
	// needStop, then, when follow, its holdings at the end of day and its
	// events from the next day to end. near is the queued transfer the hint
	// is for: the nearest hinted reads run first, and hinting an
	// outstanding wallet again only moves its read nearer.
	prefetch(addr string, start, day, end time.Time, follow, needStop bool, near flowAheadOrder)
	// release drops what was read ahead for addr and not asked for.
	release(addr string)
}

// flowAheadOrder is a queued event's place in the trace queue.
type flowAheadOrder struct {
	key flowKey
	seq int
}

func (o flowAheadOrder) before(p flowAheadOrder) bool {
	return flowQueueOrder(o.key, o.seq, p.key, p.seq)
}

// flowAheadCand is a queued transfer out to a wallet the trace may discover.
type flowAheadCand struct {
	key    flowKey
	seq    int
	wallet *flowWallet
	to     string
}

type flowAheadHeap []flowAheadCand

func (h flowAheadHeap) Len() int { return len(h) }
func (h flowAheadHeap) Less(i, j int) bool {
	return flowQueueOrder(h[i].key, h[i].seq, h[j].key, h[j].seq)
}
func (h flowAheadHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *flowAheadHeap) Push(x any)   { *h = append(*h, x.(flowAheadCand)) }
func (h *flowAheadHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

// flowQueueOrder is the trace queue's order: key, then queue sequence.
func flowQueueOrder(k1 flowKey, s1 int, k2 flowKey, s2 int) bool {
	if k1 == k2 {
		return s1 < s2
	}
	return k1.before(k2)
}

// flowAhead picks which wallets to read ahead. It only issues hints; what
// the trace applies and discovers is decided by the queue alone.
type flowAhead struct {
	checked bool
	pre     flowPrefetcher
	cands   flowAheadHeap
	// hinted is each outstanding hint, by wallet.
	hinted map[string]flowAheadHint
	// counts is what became of the transfers looked at, for diagnosis.
	counts map[string]int
	// steps counts calls to due since the last scan; fresh is set when a
	// transfer was offered since then.
	steps int
	fresh bool
	// want, near and keep are lookAhead's scratch space, reused between
	// scans; near is want's wallets in queue order.
	want map[string]flowAheadHint
	near []string
	keep []flowAheadCand
}

// flowAheadHint is an outstanding hint: the transfer it was made for and the
// read it asked for.
type flowAheadHint struct {
	cand     flowAheadCand
	day      time.Time
	follow   bool
	needStop bool
}

// flowAheadScan bounds how many queued transfers, per hinted wallet,
// lookAhead looks at in one step.
const flowAheadScan = 8

// flowAheadDepth is how many wallets lookAhead keeps hinted per slot. The
// slots read the nearest first; the deeper hints let a slot start the next
// read while the trace still waits on a slow one, instead of when the trace
// reaches the transfer.
const flowAheadDepth = 4

// due reports whether lookAhead should scan before this applied event. With
// s slots it scans every max(1, s/4) events, and at once after a newly
// loaded wallet offered transfers (so a near one is hinted in time): hints
// reach s wallets ahead, so moving them on every event only costs CPU on the
// trace's own thread. At four slots or fewer it scans every event. Hints
// decide only what is read early, never what is applied or read.
func (a *flowAhead) due() bool {
	if a.pre == nil {
		return false
	}
	a.steps++
	if !a.fresh && a.steps < max(1, a.pre.prefetchSlots()/4) {
		return false
	}
	a.steps, a.fresh = 0, false
	return true
}

func (a *flowAhead) count(what string) {
	if a.counts == nil {
		a.counts = map[string]int{}
	}
	a.counts[what]++
}

func (a *flowAhead) offer(load flowLoader, q flowQueued) {
	if !a.checked {
		a.checked = true
		if p, ok := load.(flowPrefetcher); ok && p.prefetchSlots() > 0 {
			a.pre, a.hinted = p, map[string]flowAheadHint{}
		}
	}
	e := q.event
	if a.pre == nil || e.Category != apiTransfer || e.Dir != apiOut || e.To == "" || e.From == e.To {
		return
	}
	a.count("offered")
	a.fresh = true
	heap.Push(&a.cands, flowAheadCand{key: q.key, seq: q.seq, wallet: q.wallet, to: e.To})
}

func (a *flowAhead) stop() {
	if a.pre == nil {
		return
	}
	for addr := range a.hinted {
		a.pre.release(addr)
	}
	a.hinted, a.cands = map[string]flowAheadHint{}, nil
}

// lookAhead runs before cur is applied. It keeps hints on the first wallets,
// in queue order, that a queued transfer out may discover: wallets the trace
// does not follow yet and has not stopped at. Each hint reads the wallet's
// stop check; the nearest slots hints whose sender holds coins of a
// commission month now also read its holdings and events. The sender test is
// only a guess at which transfer will discover a wallet; a wrong guess costs
// a read, never a result. A hint that a nearer transfer displaces, or whose
// read changes, is released.
func (t *flowTrace) lookAhead(cur flowQueued) {
	a := &t.ahead
	if a.pre == nil {
		return
	}
	slots := a.pre.prefetchSlots()
	depth := slots * flowAheadDepth
	if a.want == nil {
		a.want = make(map[string]flowAheadHint, depth)
	}
	want := a.want
	clear(want)
	keep := a.keep[:0]
	near := a.near[:0]
	looked := 0
	for len(want) < depth && looked < flowAheadScan*depth && a.cands.Len() > 0 {
		c := heap.Pop(&a.cands).(flowAheadCand)
		looked++
		if flowQueueOrder(c.key, c.seq, cur.key, cur.seq) {
			a.count("passed")
			continue
		}
		if c.key == cur.key && c.seq == cur.seq {
			// cur is applied next: its hint, if any, is about to be used.
			if h, ok := a.hinted[c.to]; ok && h.cand.key == c.key && h.cand.seq == c.seq {
				want[c.to] = h
				near = append(near, c.to)
			}
			continue
		}
		if _, traced := t.Wallets[c.to]; traced {
			a.count("traced")
			continue
		}
		stop, stopped := t.stops[c.to]
		if stopped && (stop.Class != "" || c.wallet.Hop >= t.hopLimit()) {
			a.count("stopped")
			continue
		}
		keep = append(keep, c)
		h := a.hintFor(t, c, len(near) < slots)
		if w, dup := want[c.to]; dup {
			if h.follow && !w.follow && h.day.Equal(w.day) && len(near) < slots {
				// A later transfer the same day from a sender that holds
				// commission needs the holdings and events the nearer one
				// did not.
				w.follow = true
				want[c.to] = w
			}
			continue
		}
		if !h.follow && !h.needStop {
			continue
		}
		want[c.to] = h
		near = append(near, c.to)
	}
	for _, c := range keep {
		heap.Push(&a.cands, c)
	}
	clear(keep)
	a.keep = keep[:0]
	for addr, h := range a.hinted {
		w, ok := want[addr]
		// h covers w when it asks for the same reads or more: a hint
		// that was near keeps its holdings and events.
		covers := ok && w.day.Equal(h.day) && (h.needStop || !w.needStop) && (h.follow || !w.follow)
		if covers && w.cand.key == h.cand.key && w.cand.seq == h.cand.seq {
			want[addr] = h
			continue
		}
		if covers {
			// A nearer transfer now leads to addr, but the read it needs
			// is the one already asked for: keep it, read as near as w.
			h.cand = w.cand
			a.hinted[addr] = h
			want[addr] = h
			a.pre.prefetch(addr, t.From, h.day, t.AsOf, h.follow, h.needStop, flowAheadOrder{w.cand.key, w.cand.seq})
			a.count("moved")
			continue
		}
		a.pre.release(addr)
		delete(a.hinted, addr)
		a.count("released")
	}
	for _, addr := range near {
		if _, ok := a.hinted[addr]; ok {
			continue
		}
		h := want[addr]
		a.pre.prefetch(addr, t.From, h.day, t.AsOf, h.follow, h.needStop, flowAheadOrder{h.cand.key, h.cand.seq})
		a.hinted[addr] = h
		a.count("hinted")
	}
	clear(near)
	a.near = near[:0]
}

// hintFor is the read a hint on c asks for. The stop check is read for any
// sender, since a sender often receives commission just before it pays on.
// Holdings and events, which can be large, only for the nearest hints
// (close) whose sender holds commission now.
func (a *flowAhead) hintFor(t *flowTrace, c flowAheadCand, close bool) flowAheadHint {
	_, stopped := t.stops[c.to]
	return flowAheadHint{cand: c, day: flowDay(c.key.Time).AddDate(0, 0, -1), follow: close && c.wallet.Hop < t.hopLimit() && c.wallet.holdsTagged(), needStop: !stopped}
}

// holdsTagged reports whether w holds liquid coins of a commission month
// under any rule.
func (w *flowWallet) holdsTagged() bool {
	for r := 0; r < flowRules; r++ {
		for _, x := range w.pools[r].liquid.parts {
			if x.Origin != flowOriginOther && x.Amount.IsPositive() {
				return true
			}
		}
	}
	return false
}

const (
	flowJobQueued = iota
	flowJobRunning
	flowJobDone
)

// flowPrefetchJob is one wallet read ahead. Only reads that succeeded are
// kept; anything that failed is read again inline, so errors surface exactly
// where and as they would without prefetch.
type flowPrefetchJob struct {
	addr     string
	start    time.Time
	day, end time.Time
	follow   bool
	needStop bool
	near     flowAheadOrder
	state    int
	dropped  atomic.Bool
	done     chan struct{}

	memo     int
	memoOK   bool
	rows     int64
	rowsOK   bool
	held     flowHoldingRead
	heldOK   bool
	events   []flowEvent
	reader   *Server
	eventsOK bool
	// warm names the archive requests sent ahead for this wallet alone,
	// under the prefetch lock.
	warm []string
}

// flowHoldingRead is the index part of a holdings read.
type flowHoldingRead struct {
	h      flowHoldings
	source CommissionFlowHoldingSource
}

// flowPrefetch reads wallets ahead for one trace with a fixed number of
// workers, each one database connection at a time.
type flowPrefetch struct {
	l       *dbFlowLoader
	slots   int
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []*flowPrefetchJob
	jobs    map[string]*flowPrefetchJob
	started bool
	closed  bool
	running sync.WaitGroup
}

func newFlowPrefetch(l *dbFlowLoader, slots int) *flowPrefetch {
	if slots < 1 {
		return nil
	}
	p := &flowPrefetch{l: l, slots: slots, jobs: map[string]*flowPrefetchJob{}}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (l *dbFlowLoader) prefetchSlots() int {
	if l.pre == nil {
		return 0
	}
	return l.pre.slots
}

func (l *dbFlowLoader) prefetch(addr string, start, day, end time.Time, follow, needStop bool, near flowAheadOrder) {
	p := l.pre
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	if j := p.jobs[addr]; j != nil {
		// The hint moved to another transfer: read it at that one's place.
		j.near = near
		return
	}
	if !p.started {
		p.started = true
		for i := 0; i < p.slots; i++ {
			p.running.Add(1)
			go p.work()
		}
	}
	j := &flowPrefetchJob{addr: addr, start: start, day: day, end: end, follow: follow, needStop: needStop, near: near, done: make(chan struct{})}
	p.jobs[addr] = j
	p.queue = append(p.queue, j)
	p.cond.Signal()
}

func (l *dbFlowLoader) release(addr string) {
	p := l.pre
	if p == nil {
		return
	}
	p.mu.Lock()
	var warm []string
	if j := p.jobs[addr]; j != nil {
		j.dropped.Store(true)
		delete(p.jobs, addr)
		p.unqueue(j)
		warm = j.warm
		l.waits.count(flowCountReadAheadReleased)
	}
	p.mu.Unlock()
	if l.archive != nil {
		l.archive.forget(warm)
	}
}

// closePrefetch stops the workers. A read already running finishes in the
// background and is discarded; with saved answers it is waited for, since
// what it reads is counted and kept for this trace.
func (l *dbFlowLoader) closePrefetch() {
	p := l.pre
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	for _, j := range p.jobs {
		j.dropped.Store(true)
	}
	p.jobs = map[string]*flowPrefetchJob{}
	p.queue = nil
	p.cond.Broadcast()
	p.mu.Unlock()
	if l.s.flowAnswers != nil {
		p.running.Wait()
	}
}

func (p *flowPrefetch) work() {
	defer p.running.Done()
	for {
		p.mu.Lock()
		for len(p.queue) == 0 && !p.closed {
			p.cond.Wait()
		}
		if p.closed {
			p.mu.Unlock()
			return
		}
		j := p.nearest()
		if j.dropped.Load() {
			p.mu.Unlock()
			close(j.done)
			continue
		}
		j.state = flowJobRunning
		p.mu.Unlock()
		p.read(j)
		p.mu.Lock()
		j.state = flowJobDone
		p.mu.Unlock()
		close(j.done)
	}
}

// unqueue takes a dropped job off the queue, so the workers never see it, and
// closes it. The caller holds p.mu.
func (p *flowPrefetch) unqueue(j *flowPrefetchJob) {
	if j.state != flowJobQueued {
		return
	}
	for i, q := range p.queue {
		if q == j {
			last := len(p.queue) - 1
			p.queue[i] = p.queue[last]
			p.queue[last] = nil
			p.queue = p.queue[:last]
			close(j.done)
			return
		}
	}
}

// nearest takes the queued job nearest the trace off the queue. The caller
// holds p.mu and the queue is not empty.
func (p *flowPrefetch) nearest() *flowPrefetchJob {
	at := 0
	for i, q := range p.queue {
		if q.near.before(p.queue[at].near) {
			at = i
		}
	}
	j := p.queue[at]
	last := len(p.queue) - 1
	p.queue[at] = p.queue[last]
	p.queue[last] = nil
	p.queue = p.queue[:last]
	return j
}

// read makes the same index reads stop, opening and events make, in the
// same order, stopping where the trace would stop.
func (p *flowPrefetch) read(j *flowPrefetchJob) {
	l := p.l
	if j.needStop {
		l.mu.Lock()
		lab, ok := l.labels[j.addr]
		l.mu.Unlock()
		if (ok && lab.Kind != labelValidatorOperator) || len(j.addr) > len("cosmos1")+38+1 {
			return
		}
		n, err := l.s.memoDepositSenders(j.addr, j.end)
		if err != nil {
			return
		}
		j.memo, j.memoOK = n, true
		if n >= flowMemoMinSenders || j.dropped.Load() {
			return
		}
		rows, err := l.s.walletRowsBefore(j.addr, ledgerHeavyRows, j.end)
		if err != nil {
			return
		}
		j.rows, j.rowsOK = rows, true
		if l.s.flowShared != nil && !l.warmStop(j, ok, rows) {
			return
		}
		if rows > ledgerHeavyRows {
			return
		}
	}
	if !j.follow || j.dropped.Load() {
		return
	}
	h, source, err := l.s.flowHoldingsAt(l.chain, j.addr, j.day, l.private)
	if err != nil {
		return
	}
	j.held, j.heldOK = flowHoldingRead{h: h, source: source}, true
	if j.dropped.Load() {
		return
	}
	if source.Kind == "" && l.archive != nil {
		// The index has no exact balance, so the trace will ask the archive
		// when it opens this wallet: send those requests now.
		keys := l.archive.warmHoldings(l.s, l.chain, j.addr, j.day)
		p.mu.Lock()
		j.warm = keys
		dropped := j.dropped.Load()
		p.mu.Unlock()
		if dropped {
			l.archive.forget(keys)
			return
		}
	}
	r := l.s.prefetchReader()
	events, err := r.flowEvents(l.chain, j.addr, j.day.AddDate(0, 0, 1), j.end)
	if err != nil {
		return
	}
	j.events, j.reader, j.eventsOK = events, r, true
}

// warmStop runs the rest of classify's reads for j's wallet ahead, in
// classify's order, through the shared history: the trace then asks for
// each one and is answered by the same query, already finished. It reports
// whether classify can end without a stop, so the wallet's holdings and
// events may be needed. Deposit-address reads are not shared and are left
// to the trace.
func (l *dbFlowLoader) warmStop(j *flowPrefetchJob, operator bool, rows int64) bool {
	if j.dropped.Load() {
		return false
	}
	if rows > ledgerHeavyRows {
		// busy: the sweep, then the distributor when it is no sweep.
		examined, deposits, err := l.s.sweepDepositSenders(j.addr, j.start, j.end)
		if err == nil && !sweepExchange(examined, deposits) && !j.dropped.Load() {
			l.warmFanout(j)
		}
		return false
	}
	if !operator && rows >= flowHotMinSenders {
		n, err := l.s.hotSenders(j.addr, j.start, j.end, flowHotMinSenders)
		if err != nil {
			return false
		}
		if n >= flowHotMinSenders && !j.dropped.Load() {
			examined, deposits, err := l.s.sweepDepositSenders(j.addr, j.start, j.end)
			if err != nil {
				return false
			}
			if sweepExchange(examined, deposits) {
				if j.dropped.Load() {
					return false
				}
				if staked, err := l.s.staked(j.addr, j.end); err != nil || !staked {
					return false
				}
			}
		}
	}
	if j.dropped.Load() {
		return false
	}
	return l.warmFanout(j)
}

// warmFanout reads the distributor rule's fan-out count for j's wallet and
// reports whether the rule passes it.
func (l *dbFlowLoader) warmFanout(j *flowPrefetchJob) bool {
	limit := l.fanoutLimit
	if limit <= 0 {
		limit = flowFanoutMaxReceivers
	}
	n, err := l.s.fanoutReceivers(j.addr, j.start, j.end, limit)
	return err == nil && n <= limit
}

// wait returns addr's finished job, or nil when there is none to use. A job
// not yet started is dropped, since reading inline is then no slower.
func (p *flowPrefetch) wait(addr string) *flowPrefetchJob {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	j := p.jobs[addr]
	if j == nil {
		p.mu.Unlock()
		return nil
	}
	if j.state == flowJobQueued {
		j.dropped.Store(true)
		delete(p.jobs, addr)
		p.unqueue(j)
		p.mu.Unlock()
		p.l.waits.count(flowCountReadAheadInline)
		return nil
	}
	p.mu.Unlock()
	began := time.Now()
	<-j.done
	p.l.waits.since(flowWaitReadAhead, began)
	p.l.waits.count(flowCountReadAheadUsed)
	return j
}

func (p *flowPrefetch) forget(addr string, j *flowPrefetchJob) {
	p.mu.Lock()
	if p.jobs[addr] == j {
		delete(p.jobs, addr)
	}
	p.mu.Unlock()
}

// prefetchReader is a database-only Server for reading one wallet's events
// ahead of the trace, like the read snapshot facade. Its receipt journals
// are its own, so a read the trace never asks for leaves no receipt; the
// trace merges them when it takes the events.
func (s *Server) prefetchReader() *Server {
	r := &Server{db: s.db, consensus: s.consensus, native: s.native, readOnlyLedger: s.readOnlyLedger, privateReadSnapshotTimeout: s.privateReadSnapshotTimeout, commissionPrivateProfile: s.commissionPrivateProfile, commissionSourceCorrections: s.commissionSourceCorrections, flowShared: s.flowShared, flowAnswers: s.flowAnswers, ledgerCovShared: s.ledgerCoverageMemory(), ledgerCovSince: s.ledgerCovSince, feeMovesOff: s.feeMovesOff, feeMovePreview: s.feeMovePreview, feeMovesSeen: s.feeMovesSeen}
	if s.privateProjectionReceipts != nil {
		r.privateProjectionReceipts = &commissionProjectionJournal{rows: map[string]CommissionPrivateProjectionReceipt{}}
	}
	if s.sourceCorrectionReceipts != nil {
		r.sourceCorrectionReceipts = newCorrectionJournal()
	}
	return r
}

func (s *Server) mergePrefetchReceipts(r *Server) {
	if s.privateProjectionReceipts != nil && r.privateProjectionReceipts != nil {
		s.privateProjectionReceipts.merge(r.privateProjectionReceipts)
	}
	if s.sourceCorrectionReceipts != nil && r.sourceCorrectionReceipts != nil {
		s.sourceCorrectionReceipts.merge(r.sourceCorrectionReceipts)
	}
}

// flowClosingReads reads the index part of every traced wallet's closing
// holdings ahead, with at most slots reads at once and at most window
// wallets past the one the closing loop is on. The loop takes them in its
// own order and makes any archive read itself, so receipts keep their order.
type flowClosingReads struct {
	results []chan *flowHoldingRead
	tokens  chan struct{}
	quit    chan struct{}
}

func (l *dbFlowLoader) closingReads(order []*flowWallet, day time.Time) *flowClosingReads {
	slots := l.prefetchSlots()
	if slots < 1 || len(order) == 0 {
		return nil
	}
	c := &flowClosingReads{results: make([]chan *flowHoldingRead, len(order)), tokens: make(chan struct{}, 4*slots), quit: make(chan struct{})}
	for i := range c.results {
		c.results[i] = make(chan *flowHoldingRead, 1)
	}
	sem := make(chan struct{}, slots)
	go func() {
		// Each batch of wallets is first read from the stored balance rows
		// at once; the wallets those do not answer are read one by one.
		var stored []*flowHoldingRead
		for i, w := range order {
			if i%flowClosingBatch == 0 {
				select {
				case <-c.quit:
					return
				default:
				}
				stored = l.storedClosings(order[i:min(i+flowClosingBatch, len(order))], day)
			}
			read := stored[i%flowClosingBatch]
			select {
			case c.tokens <- struct{}{}:
			case <-c.quit:
				return
			}
			if read != nil && (read.source.Kind != "" || l.archive == nil) {
				c.results[i] <- read
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-c.quit:
				return
			}
			go func(i int, addr string, read *flowHoldingRead) {
				defer func() { <-sem }()
				if read == nil {
					h, source, err := l.s.flowHoldingsAt(l.chain, addr, day, l.private)
					if err != nil {
						c.results[i] <- nil
						return
					}
					read = &flowHoldingRead{h: h, source: source}
				}
				if read.source.Kind == "" && l.archive != nil {
					l.archive.warmHoldings(l.s, l.chain, addr, day)
				}
				c.results[i] <- read
			}(i, w.Addr, read)
		}
	}()
	return c
}

// holdingsAt answers like the loader's holdingsAt for wallet i of the order.
func (c *flowClosingReads) holdingsAt(l *dbFlowLoader, i int, addr string, day time.Time) (flowHoldings, bool, error) {
	if c == nil {
		return l.holdingsAt(addr, day)
	}
	read := <-c.results[i]
	<-c.tokens
	return l.holdingsWith(addr, day, read)
}

func (c *flowClosingReads) close() {
	if c == nil {
		return
	}
	close(c.quit)
}

// closingHoldings reads order's holdings at day with the closing read-ahead,
// handing each to read in order.
func (l *dbFlowLoader) closingHoldings(order []*flowWallet, day time.Time, read func(i int, h flowHoldings, known bool) error) error {
	c := l.closingReads(order, day)
	defer c.close()
	for i, w := range order {
		h, known, err := c.holdingsAt(l, i, w.Addr, day)
		if err != nil {
			return err
		}
		if err := read(i, h, known); err != nil {
			return err
		}
	}
	return nil
}
