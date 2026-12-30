package taxapi

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// ledgerSegmentBlocks is how many blocks the segmented walk reads at a time.
const ledgerSegmentBlocks = 2000

// segWallet is one wallet's state in the segmented walk.
type segWallet struct {
	addr, operator string
	out            []walletDay
	usable         []int
	at             map[int64]bool
	lowest         int64
	unknownFees    int
	walker         *ledgerWalker
	held           map[int64]ledgerHoldings
	delegationsAt  func(int64) (map[string]*big.Int, error)
	// What rebuildHoldings reads from the whole window, gathered as the
	// segments pass: the validators touched and whether slashes are needed.
	touched map[string]bool
	needs   bool
	// unattributed is the block, newest first, whose staking records that
	// name no delegator could not be settled: no target below it is
	// answered, and no block below it is settled.
	unattributed int64
	// unclear holds the targets whose own day is refused, and why. The walk
	// goes on below them.
	unclear map[int64]string
	// walkErr is the first error of the walk. An error undoing an event
	// (undoErr) reaches the targets below its height errAt; an error at a
	// target reaches that target errAt and every one below.
	walkErr error
	undoErr bool
	errAt   int64
	// fatal is why the wallet cannot be built exactly here; nothing is
	// decided for it.
	fatal error
}

// segmentedHoldings gives each wallet what rebuildHoldings gives it, reading
// the window a segment of blocks at a time, highest first, instead of
// loading each wallet's whole history at once. The segments are read by
// block for all the wallets together, as blockReadQueries reads one wallet's
// window. Settlement is the exception: the top segment reads a complete
// address-based prefix for affected wallets once. Each segment's staking
// records that name no delegator are settled from chain state before the
// segment is walked, newest block first, as settleUnnamedStakes settles the
// whole window, and each wallet's walk keeps only its running holdings: a
// segment's events are undone and dropped before the next one is read.
//
// A wallet whose build here could differ from rebuildHoldings' (an archive
// read refused for its call budget or rate limit, since those reads come in
// another order here, or an event read outside its segment) is returned in
// the error map and nothing is decided for it.
func (s *Server) segmentedHoldings(chain string, ids []int64, node *ledgerNode, addrs []string, targets []heightTime, segment int64, logf func(string, ...any)) (map[string][]walletDay, int64, map[string]error, error) {
	if s.preview != nil {
		return nil, 0, nil, errors.New("segmented balance build: a repair preview is not segmented")
	}
	var result map[string][]walletDay
	var tip int64
	var failed map[string]error
	// Writable builds can discover unresolved failed fees. Resolve and
	// record those in the original short transactions, never under a
	// long snapshot or while holding its pool connections. Then start
	// from scratch once, leaving any still-missing outcomes unknown.
	var pending []feeWindow
	run := func() error {
		return s.withSegmentSnapshot(func(r *Server, readers segmentSnapshot) error {
			var err error
			var collect *[]feeWindow
			if !s.readOnlyLedger {
				collect = &pending
			}
			result, tip, failed, err = r.walkSnapshot(readers, collect, chain, ids, node, addrs, targets, segment, logf)
			return err
		})
	}
	err := run()
	if err == nil && len(pending) > 0 {
		for _, p := range pending {
			if _, _, err := s.ledgerFees(chain, ids, p.addr, p.lo, p.hi, node); err != nil {
				return nil, 0, nil, err
			}
		}
		err = run()
	}
	if err != nil {
		return nil, 0, nil, err
	}
	return result, tip, failed, nil
}

type feeWindow struct {
	addr   string
	lo, hi int64
}

func (s *Server) walkSnapshot(readers segmentSnapshot, collect *[]feeWindow, chain string, ids []int64, node *ledgerNode, addrs []string, targets []heightTime, segment int64, logf func(string, ...any)) (map[string][]walletDay, int64, map[string]error, error) {
	if segment <= 0 {
		segment = ledgerSegmentBlocks
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return nil, 0, nil, err
	}
	tip, err := s.ledgerTip(ids, node, scan.FeeGrantsTo)
	if err != nil {
		return nil, 0, nil, err
	}
	result := make(map[string][]walletDay, len(addrs))
	failed := map[string]error{}
	var wallets []*segWallet
	globalLowest := tip.Height
	targetSet := map[int64]bool{}
	for _, addr := range addrs {
		out, usable, lowest, err := s.ledgerTargets(chain, ids, addr, targets, scan, tip)
		if err != nil {
			return nil, 0, nil, err
		}
		result[addr] = out
		if len(usable) == 0 {
			continue
		}
		operator, _ := AccountOperator(addr)
		w := &segWallet{addr: addr, operator: operator, out: out, usable: usable, at: map[int64]bool{}, lowest: lowest, held: map[int64]ledgerHoldings{}}
		for _, i := range usable {
			w.at[targets[i].Height] = true
			targetSet[targets[i].Height] = true
		}
		wallets = append(wallets, w)
		globalLowest = min(globalLowest, lowest)
	}
	if len(wallets) == 0 {
		return result, tip.Height, failed, nil
	}
	// The early Hub readings (transfers before Gaia v6, staking rows before
	// v15) are applied by the eager walk-back only, so a window that needs
	// one is refused rather than walked without it.
	if chainParam(chain) == apiMainnet {
		if s.earlyHub.transfers && globalLowest+1 < hubCoinEventsFrom {
			return nil, 0, nil, fmt.Errorf("segmented balance build: the window reaches height %d, before Gaia v6 (block %d), and the transfer reading there is not segmented", globalLowest, hubCoinEventsFrom)
		}
		if s.earlyHub.unnamedStaking && globalLowest+1 < hubStakingDelegatorFrom {
			return nil, 0, nil, fmt.Errorf("segmented balance build: the window reaches height %d, before Gaia v15 (block %d), and the staking row reading there is not segmented", globalLowest, hubStakingDelegatorFrom)
		}
	}
	rates, err := node.validatorRates(tip.Height)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("validator rates at height %d: %w", tip.Height, err)
	}
	slashes, err := s.windowSlashes(ids, globalLowest, tip.Height, node, tip.Height)
	if err != nil {
		return nil, 0, nil, err
	}
	type sampleKey struct {
		validator string
		lo        int64
	}
	sampleCache := map[sampleKey][]rateSample{}
	feeNode := node
	if collect != nil && len(*collect) > 0 {
		// A writable caller has already attempted resolution. Require
		// recorded outcomes in the new snapshot, not an in-memory fallback.
		feeNode = nil
		collect = nil
	}
	paid := s.segmentFees(readers, chain, ids, wallets, tip.Height, feeNode, collect)
	if collect != nil && len(*collect) > 0 {
		return nil, 0, nil, nil
	}
	for i, w := range wallets {
		anchor, err := node.anchor(w.addr, tip.Height)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("anchor state at height %d: %w", tip.Height, err)
		}
		anchor.Time = tip.TimeStamp
		anchor.Rates = rates
		fees, unknown, err := paid[i].fees, paid[i].unknown, paid[i].err
		if err != nil {
			return nil, 0, nil, err
		}
		w.unknownFees = unknown
		w.touched = touchedValidators(anchor, nil)
		w.needs = needsSlashes(anchor, nil)
		lo := w.lowest
		fetch := func(v string) ([]rateSample, error) {
			k := sampleKey{v, lo}
			if got, ok := sampleCache[k]; ok {
				return got, nil
			}
			reader := <-readers
			var got map[string][]rateSample
			err := segmentScope(reader.db, func() error {
				var err error
				got, err = reader.rateSamples(chain, []string{v}, lo, tip.Height)
				return err
			})
			readers <- reader
			if err != nil {
				return nil, err
			}
			sampleCache[k] = got[v]
			return got[v], nil
		}
		// One archive budget for the wallet's settling and rate reads, as
		// rebuildHoldings has.
		var rateAt, stateAt func(string, int64) (validatorRate, error)
		var onAbsent func(string, int64, shareSpan, bool)
		if node != nil {
			budget := newArchiveBudget()
			stateAt = node.heldRateAt
			w.delegationsAt = func(h int64) (map[string]*big.Int, error) {
				d, err := node.delegationsAt(w.addr, h, budget)
				w.noteArchive(err)
				return d, err
			}
			rateAt = func(v string, h int64) (validatorRate, error) {
				r, err := node.rateAtHeight(v, h, budget)
				w.noteArchive(err)
				return r, err
			}
			if node.archive != nil {
				onAbsent = node.archive.noteAbsent
			}
		}
		in := ledgerInput{CoinEventsFrom: coinEventsFrom(chain), HoldsFrom: unbondHoldsFrom(chain), Address: w.addr, Operator: w.operator, BondDenom: s.native.Denom, Anchor: anchor, Fees: fees, Slashes: slashes.above(w.lowest), FetchSamples: fetch, RateAt: rateAt, StateAt: stateAt, OnAbsent: onAbsent, Absent: s.ledgerAbsent}
		in.RecordsNamedFrom = shareRecordsNamedFrom(chain)
		if w.walker, err = newLedgerWalker(in); err != nil {
			w.walkErr, w.errAt = err, tip.Height
		}
	}

	heights := make([]int64, 0, len(targetSet))
	for h := range targetSet {
		heights = append(heights, h)
	}
	sort.Slice(heights, func(i, j int) bool { return heights[i] > heights[j] })
	answer := func(h int64) {
		for _, w := range wallets {
			if !w.walking() || !w.at[h] {
				continue
			}
			if _, done := w.held[h]; done || w.unclear[h] != "" {
				continue
			}
			hold, err := w.walker.answer(h)
			var day ledgerDayUnknown
			if errors.As(err, &day) {
				if w.unclear == nil {
					w.unclear = map[int64]string{}
				}
				w.unclear[h] = day.msg
				continue
			}
			if err != nil {
				w.walkErr, w.errAt = err, h
				continue
			}
			w.held[h] = hold
		}
	}
	spans := segmentSpans(tip.Height, globalLowest, heights, segment)
	answer(tip.Height)
	started := time.Now()
	read := func(sp segSpan, ws []*segWallet) segRead {
		r := segRead{wallets: ws}
		if len(ws) > 0 {
			reader := <-readers
			defer func() { readers <- reader }()
			r.err = segmentScope(reader.db, func() error {
				var err error
				r.events, r.unmatched, err = reader.readSegment(ids, ws, sp.lo, sp.hi, tip.Height)
				return err
			})
		}
		return r
	}
	err = walkSegments(len(readers), spans, wallets, read, func(i int, sp segSpan, got segRead) {
		// A wallet is fed as before: while its lowest target is below the
		// segment and nothing has made it fatal. The read does not depend
		// on which other wallets it covered.
		for _, w := range got.wallets {
			if w.fatal == nil {
				w.feed(got.events[w.addr], got.unmatched[w.addr], sp.lo, sp.hi, s.native.Denom)
			}
		}
		answer(sp.lo)
		backProgress.Add(1)
		if n := i + 1; n%500 == 0 {
			logf("balance segments: %d of %d segments read, at height %d of %d to %d, %s", n, len(spans), sp.lo, globalLowest, tip.Height, time.Since(started).Round(time.Second))
		}
	})
	if err != nil {
		return nil, 0, nil, err
	}

	for _, w := range wallets {
		if w.fatal == nil {
			w.fatal = w.finish(targets, slashes)
		}
		if w.fatal != nil {
			failed[w.addr] = w.fatal
			delete(result, w.addr)
		}
	}
	return result, tip.Height, failed, nil
}

// segSpan is one segment (lo, hi] of the segmented walk.
type segSpan struct{ lo, hi int64 }

type segFees struct {
	fees    []ledgerFee
	unknown int
	err     error
}

// segmentFees reads each wallet's fees over its window, as many at once as
// segments are read: the heavy wallets have paid 1.4 million fees between
// them, and one after another their reads would delay the walk. The
// parallel reads are the index only (ledgerFees without the node). A wallet
// left with failed fees whose outcome is not recorded is read again on its
// own with the node, one wallet at a time as before, so the node is never
// asked for block results by two reads at once and a refusal it gives
// parallel callers cannot turn a known fee into an unknown one.
func (s *Server) segmentFees(readers segmentSnapshot, chain string, ids []int64, wallets []*segWallet, tip int64, node *ledgerNode, collect *[]feeWindow) []segFees {
	out := make([]segFees, len(wallets))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(len(readers), len(wallets)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				w := wallets[i]
				reader := <-readers
				out[i].fees, out[i].unknown, out[i].err = reader.ledgerFees(chain, ids, w.addr, w.lowest, tip, nil)
				readers <- reader
			}
		}()
	}
	for i := range wallets {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	for i, w := range wallets {
		if out[i].err == nil && out[i].unknown > 0 && node != nil {
			if collect != nil {
				*collect = append(*collect, feeWindow{w.addr, w.lowest, tip})
				continue
			}
			out[i].fees, out[i].unknown, out[i].err = s.ledgerFees(chain, ids, w.addr, w.lowest, tip, node)
		}
	}
	return out
}

// segmentSpans is the segmented walk's segments, highest first, from tip
// down to lowest: each at most segment blocks, and none holding a target
// height (heights, descending) inside it, so none straddles a wallet's
// lowest target either.
func segmentSpans(tip, lowest int64, heights []int64, segment int64) []segSpan {
	var out []segSpan
	next := 0
	for hi := tip; hi > lowest; {
		for next < len(heights) && heights[next] >= hi {
			next++
		}
		lo := max(hi-segment, lowest)
		if next < len(heights) && heights[next] > lo {
			lo = heights[next]
		}
		out = append(out, segSpan{lo, hi})
		hi = lo
	}
	return out
}

// segRead is segmentEvents' answer for one segment and the wallets it read.
type segRead struct {
	wallets           []*segWallet
	events, unmatched map[string][]ledgerEvent
	err               error
}

// SetSegmentReaders sets how many segments the segmented walk reads at once.
func (s *Server) SetSegmentReaders(n int) { s.segmentReaders = n }

// walkSegments hands visit each span in order with its read, read ahead by
// readSegments. A read made ahead covers the wallets live below the span
// when it was made; if it failed it is made again for the wallets still
// live, as one at a time the walk always read, and fails the walk only if
// that read fails. Once no wallet is left to feed below a span, none is
// below the spans after it either, so the reads ahead stop and the rest are
// visited with nothing read.
func walkSegments(readers int, spans []segSpan, wallets []*segWallet, read func(segSpan, []*segWallet) segRead, visit func(int, segSpan, segRead)) error {
	next, stop := readSegments(readers, spans, func(sp segSpan) segRead {
		return read(sp, liveBelow(wallets, sp.hi, false))
	})
	defer stop()
	reading := true
	for i, sp := range spans {
		if reading && len(liveBelow(wallets, sp.hi, true)) == 0 {
			stop()
			reading = false
		}
		if !reading {
			visit(i, sp, segRead{})
			continue
		}
		got := next(i)
		if got.err != nil {
			if got = read(sp, liveBelow(wallets, sp.hi, true)); got.err != nil {
				return got.err
			}
		}
		visit(i, sp, got)
	}
	return nil
}

// readSegments calls read for the spans, up to readers at once (the walk's
// read is segmentEvents, each on its own connection), no more than twice
// that many segments ahead of the walk. next(i) waits for span i's answer;
// the walk takes them in order. Each segment's read covers the wallets whose
// lowest target is below it; what it gives a wallet depends only on that wallet, so reading a
// segment early, or for a wallet that is fatal by the time it is fed,
// changes nothing the walk decides. stop ends the reads and waits for those
// under way; the walk calls it when it returns.
func readSegments(readers int, spans []segSpan, read func(segSpan) segRead) (next func(int) segRead, stop func()) {
	n := max(1, readers)
	ahead := 2 * n
	// Span i is read only once span i-ahead is taken, so its slot is free.
	slots := make([]chan segRead, ahead)
	for i := range slots {
		slots[i] = make(chan segRead, 1)
	}
	done := make(chan struct{})
	tokens := make(chan struct{}, ahead)
	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(jobs)
		for i := range spans {
			select {
			case tokens <- struct{}{}:
			case <-done:
				return
			}
			select {
			case jobs <- i:
			case <-done:
				return
			}
		}
	}()
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				select {
				case <-done:
					continue
				default:
				}
				slots[i%ahead] <- read(spans[i])
			}
		}()
	}
	var once sync.Once
	next = func(i int) segRead {
		r := <-slots[i%ahead]
		<-tokens
		return r
	}
	return next, func() {
		once.Do(func() {
			close(done)
			wg.Wait()
		})
	}
}

// liveBelow is the wallets whose lowest target is below hi, and with
// unfatal only those nothing has made fatal: the wallets a segment ending at
// hi is read for.
func liveBelow(wallets []*segWallet, hi int64, unfatal bool) []*segWallet {
	var out []*segWallet
	for _, w := range wallets {
		if w.lowest < hi && (!unfatal || w.fatal == nil) {
			out = append(out, w)
		}
	}
	return out
}

// noteArchive makes an archive read that the call budget or the rate limit
// refused fatal to the wallet: the eager walk makes its reads in another
// order and could have had that one answered.
func (w *segWallet) noteArchive(err error) {
	if w.fatal == nil && (errors.Is(err, errArchiveCeiling) || errors.Is(err, errArchiveLimited)) {
		w.fatal = fmt.Errorf("an archive read was refused (%w), so the build could differ from the eager walk", err)
	}
}

// walking says whether the wallet's walk goes on.
func (w *segWallet) walking() bool {
	return w.fatal == nil && w.walkErr == nil && w.unattributed == 0
}

// feed gives the wallet one segment (lo, hi]: the events ledgerStakeEvents
// gives it there, in its order, and the staking records it could not
// attribute. The records are settled first, newest block first; the events,
// with the records settled as the wallet's, are then walked down to lo. A
// wallet whose walk has ended still gathers what the refusals read.
func (w *segWallet) feed(events, unmatched []ledgerEvent, lo, hi int64, bondDenom string) {
	for _, set := range [][]ledgerEvent{events, unmatched} {
		for _, e := range set {
			if e.Height <= lo || e.Height > hi {
				w.fatal = fmt.Errorf("an event at height %d was read for the segment (%d, %d]", e.Height, lo, hi)
				return
			}
		}
	}
	if w.unattributed == 0 && len(unmatched) > 0 {
		owned, stop := settleUnnamedStakes(w.delegationsAt, w.addr, w.operator, bondDenom, events, unmatched)
		events = append(events, owned...)
		w.unattributed = stop
	}
	if w.fatal != nil {
		return
	}
	for _, e := range events {
		for _, a := range e.Attrs {
			if isOperatorValue(a.Value) {
				w.touched[a.Value] = true
			}
		}
		switch e.Type {
		case "delegate", "unbond", "redelegate", "cancel_unbonding_delegation", "tokenize_shares", "redeem_shares", "create_validator", ledgerRecordTokenize, ledgerRecordRedeem:
			w.needs = true
		}
	}
	if !w.walking() {
		// Every target the wallet keeps is at or above hi and answered:
		// the unattributed block is in this segment or above it.
		return
	}
	w.walker.add(events)
	if err := w.walker.undo(lo); err != nil {
		w.walkErr, w.undoErr, w.errAt = err, true, w.walker.failedAt
	}
}

// finish decides each usable target in the order rebuildHoldings does. An
// error it returns leaves the wallet undecided.
func (w *segWallet) finish(targets []heightTime, slashes slashWindow) error {
	usable := w.usable
	if w.unattributed > 0 {
		kept := usable[:0:0]
		for _, i := range usable {
			if targets[i].Height < w.unattributed {
				w.out[i].Status, w.out[i].Reason = balanceIncompleteS, unattributedReason(w.unattributed)
				continue
			}
			kept = append(kept, i)
		}
		if usable = kept; len(usable) == 0 {
			return nil
		}
	}
	refuse := func(reason string) error {
		for _, i := range usable {
			w.out[i].Status, w.out[i].Reason = balanceIncompleteS, reason
		}
		return nil
	}
	if w.unknownFees > 0 {
		return refuse(fmt.Sprintf("%d failed transactions this wallet paid for after this date have no recorded fee outcome yet", w.unknownFees))
	}
	if w.needs {
		if reason := slashes.refusal(w.lowest, w.touched); reason != "" {
			return refuse(reason)
		}
	}
	if w.walkErr != nil {
		// rebuildHoldings walks only down to the lowest target it keeps,
		// so an error below that never reaches it.
		reached := !w.undoErr && w.errAt >= w.unattributed
		for _, i := range usable {
			reached = reached || (w.undoErr && targets[i].Height < w.errAt)
		}
		if reached {
			var inc ledgerInconsistent
			if errors.As(w.walkErr, &inc) {
				return refuse("the indexed history does not reconcile with chain state: " + inc.msg)
			}
			var unk ledgerUnknown
			if !errors.As(w.walkErr, &unk) {
				return w.walkErr
			}
			// The days walked before the rebuild stopped are served.
			for _, i := range usable {
				if h, ok := w.held[targets[i].Height]; ok {
					w.out[i].Holdings = w.shown(h)
				} else if why := w.unclear[targets[i].Height]; why != "" {
					w.out[i].Status, w.out[i].Reason = balanceIncompleteS, why
				} else {
					w.out[i].Status, w.out[i].Reason = balanceIncompleteS, unk.msg
				}
			}
			return nil
		}
	}
	for _, i := range usable {
		if why := w.unclear[targets[i].Height]; why != "" {
			w.out[i].Status, w.out[i].Reason = balanceIncompleteS, why
			continue
		}
		h, ok := w.held[targets[i].Height]
		if !ok {
			return fmt.Errorf("target height %d was not reached", targets[i].Height)
		}
		w.out[i].Holdings = w.shown(h)
	}
	return nil
}

// shown is h as rebuildHoldings gives it: without stake that walk reads no
// slashes, so no unbonding entry carries a slash bound.
func (w *segWallet) shown(h ledgerHoldings) ledgerHoldings {
	if !w.needs {
		h.UnbondingError = map[string]*big.Int{}
	}
	return h
}

// segmentMessageQuery, segmentBlockQuery and segmentStakeQuery are
// blockReadQueries for every wallet at once: the same reads of the window's
// blocks, with the wallet match widened to @vals (the wallets and their
// operators) or @addrs (the wallets). segmentEvents then matches each event
// to each wallet as blockReadQueries matches it.
func segmentMessageQuery(rel string) string {
	return `
WITH ` + segmentEventReads(rel, "(t.type IN @types OR t.type = 'create_validator')") + `, hit AS MATERIALIZED (
  SELECT id FROM attrs GROUP BY id HAVING bool_or(value IN @vals)
)
SELECT ev.id AS event_id, ev.message_id, ev.height, ev.time_stamp, 1 AS phase, ev.type, k.key, x.value
FROM ev JOIN hit ON hit.id = ev.id
JOIN attrs x ON x.id = ev.id
JOIN message_event_attribute_keys k ON k.id = x.key_id
ORDER BY ev.height, ev.id, x.index`
}

// segmentEventReads are the ev and attrs steps of segmentMessageQuery and
// segmentStakeQuery: the message events of the given types of the window's
// transactions, then those events' attributes. They are the rows of the
// plain joins wtx-messages-message_events and ev-message_event_attributes,
// read by index one row at a time: each transaction's messages, each
// message's events and each event's attributes are lateral reads. The
// planner takes a transaction to have about 310 messages, a message about
// 1,700 events and an event about 7,900 attributes (its distinct counts on
// those columns are hundreds of times low), so with the plain joins it merged
// the whole message_events index, 690M rows, into every 2,000 block segment:
// 11 to 27 minutes a segment where these reads take about 3 seconds.
func segmentEventReads(rel, types string) string {
	return `wtx AS MATERIALIZED ` + windowTxs(rel) + `,
ev AS MATERIALIZED (
  SELECT me.id, me.message_id, me.index, w.height, w.time_stamp, t.type FROM wtx w
  CROSS JOIN LATERAL (SELECT m.id FROM messages m WHERE m.tx_id = w.tx_id OFFSET 0) m
  CROSS JOIN LATERAL (SELECT e.id, e.message_id, e.index, e.message_event_type_id FROM message_events e WHERE e.message_id = m.id OFFSET 0) me
  JOIN message_event_types t ON t.id = me.message_event_type_id
  WHERE ` + types + `
), attrs AS MATERIALIZED (
  SELECT ev.id, ev.type, a.index, a.key_id, a.value FROM ev
  CROSS JOIN LATERAL (SELECT x.index, x.message_event_attribute_key_id AS key_id, x.value FROM message_event_attributes x WHERE x.message_event_id = ev.id OFFSET 0) a
)`
}

func segmentBlockQuery() string {
	return `
WITH ev AS MATERIALIZED (
  SELECT be.id, be.lifecycle_position, b.height, b.time_stamp, t.type FROM blocks b
  JOIN block_events be ON be.block_id = b.id
  JOIN block_event_types t ON t.id = be.block_event_type_id
  WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi AND t.type IN @types
), attrs AS MATERIALIZED (
  SELECT ev.id, a.index, a.block_event_attribute_key_id AS key_id, a.value FROM ev
  JOIN block_event_attributes a ON a.block_event_id = ev.id
), hit AS MATERIALIZED (
  SELECT id FROM attrs GROUP BY id HAVING bool_or(value IN @addrs)
)
SELECT ev.id AS event_id, ev.height, ev.time_stamp, CASE WHEN ev.lifecycle_position = 0 THEN 0 ELSE 2 END AS phase, ev.type, k.key, x.value
FROM ev JOIN hit ON hit.id = ev.id
JOIN attrs x ON x.id = ev.id
JOIN block_event_attribute_keys k ON k.id = x.key_id
ORDER BY ev.height, ev.id, x.index`
}

func segmentStakeQuery(rel string) string {
	// cand0 is every (message, wallet) pair; cand keeps those whose message
	// has a staking event that names no delegator, as unnamedStakingEvent
	// does. Its test depends only on the message, so filtering after the
	// DISTINCT keeps the same pairs.
	return `
WITH ` + segmentEventReads(rel, "t.type IN ('withdraw_rewards', 'message')") + `, cand0 AS MATERIALIZED (
  SELECT DISTINCT ev.message_id, x.value AS addr FROM ev JOIN attrs x ON x.id = ev.id
  WHERE x.value IN @addrs
), cand AS MATERIALIZED (
  SELECT c0.message_id, c0.addr FROM cand0 c0 WHERE EXISTS (` + segmentUnnamedStakingEvent("c0.message_id") + `)
)
SELECT message_id, addr FROM cand c WHERE ` + strings.ReplaceAll(walletStakeMessage("c"), "@addr", "c.addr")
}

// segmentUnnamedStakingEvent is unnamedStakingEvent read by index: the
// message's events, then each one's attributes, one row at a time. With the
// plain joins the planner turned the delegator test into an anti join over
// every attribute row, 1.1 billion, for each segment. OFFSET 0 keeps each
// EXISTS a per-row test instead of a join.
func segmentUnnamedStakingEvent(msg string) string {
	return `SELECT 1 FROM (SELECT r.id, r.message_event_type_id FROM message_events r WHERE r.message_id = ` + msg + ` OFFSET 0) r
            JOIN message_event_types rt ON rt.id = r.message_event_type_id
            WHERE rt.type IN ('redelegate', 'delegate', 'unbond')
            AND NOT EXISTS (SELECT 1 FROM (SELECT ra.message_event_attribute_key_id FROM message_event_attributes ra WHERE ra.message_event_id = r.id OFFSET 0) ra
              JOIN message_event_attribute_keys rk ON rk.id = ra.message_event_attribute_key_id
              WHERE rk.key = 'delegator' OFFSET 0)
            OFFSET 0`
}

// segmentEvents reads the segment (lo, hi] for the wallets and gives each
// one what ledgerStakeEvents gives it there: its message events, its block
// events and the staking records attributeStakeRows gives it, in that
// order, and the staking records that may be its but could not be
// attributed.
func (s *Server) segmentEvents(ids []int64, wallets []*segWallet, lo, hi int64) (map[string][]ledgerEvent, map[string][]ledgerEvent, error) {
	var events, unmatched map[string][]ledgerEvent
	err := s.db.Transaction(func(tx *gorm.DB) error {
		r := s.walletReader(tx)
		r.settlementClock = s.settlementClock
		var err error
		events, unmatched, err = r.readSegment(ids, wallets, lo, hi, hi)
		return err
	})
	return events, unmatched, err
}

func (s *Server) readSegment(ids []int64, wallets []*segWallet, lo, hi, top int64) (map[string][]ledgerEvent, map[string][]ledgerEvent, error) {
	rel, rp := s.effectiveRel()
	var addrs, vals []string
	seen := map[string]bool{}
	for _, w := range wallets {
		addrs = append(addrs, w.addr)
		for _, v := range []string{w.addr, w.operator} {
			if !seen[v] {
				seen[v] = true
				vals = append(vals, v)
			}
		}
	}
	params := withParams(rp, map[string]any{qpIDs: ids, "lo": lo, "hi": hi, "addrs": addrs, "vals": vals})
	type stakeCand struct {
		MessageID uint64
		Addr      string
	}
	var msgRows, blockRows []ledgerAttrRow
	var cands []stakeCand
	var msgEvents []ledgerEvent
	var records map[string][]ledgerEvent
	tx := s.db
	err := segmentScope(tx, func() error {
		// Every read here is driven from the segment's blocks by id; a
		// sequential scan of an event table is never cheaper.
		if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
			return err
		}
		if err := tx.Raw(segmentMessageQuery(rel), withParams(params, map[string]any{"types": ledgerMessageTypes})).Scan(&msgRows).Error; err != nil {
			return fmt.Errorf("segment message events: %w", err)
		}
		var err error
		if msgEvents, err = committedEvents(tx, groupLedgerRows(msgRows)); err != nil {
			return err
		}
		if err := tx.Raw(segmentBlockQuery(), withParams(params, map[string]any{"types": ledgerBlockTypes})).Scan(&blockRows).Error; err != nil {
			return fmt.Errorf("segment block events: %w", err)
		}
		if err := tx.Raw(segmentStakeQuery(rel), params).Scan(&cands).Error; err != nil {
			return fmt.Errorf("segment redelegation messages: %w", err)
		}
		records, err = windowShareRecordEvents(tx, rel, rp, ids, addrs, lo, hi)
		return err
	})
	if err != nil {
		return nil, nil, err
	}

	events := map[string][]ledgerEvent{}
	for _, ev := range msgEvents {
		for _, w := range wallets {
			for _, a := range ev.Attrs {
				if a.Value == w.addr || (ev.Type == "create_validator" && a.Value == w.operator) {
					events[w.addr] = append(events[w.addr], ev)
					break
				}
			}
		}
	}
	for _, w := range wallets {
		if got := settleShareRewards(events[w.addr], w.addr, s.native.Denom); len(got) > 0 {
			events[w.addr] = got
		} else {
			delete(events, w.addr)
		}
	}
	blockEvents, err := delayedUnbonds(s.db, ids, groupLedgerRows(blockRows))
	if err != nil {
		return nil, nil, err
	}
	for _, ev := range blockEvents {
		for _, w := range wallets {
			for _, a := range ev.Attrs {
				if a.Value == w.addr {
					events[w.addr] = append(events[w.addr], ev)
					break
				}
			}
		}
	}
	// Every live wallet starts at the tip. ledgerWalker.add retains its
	// complete prefix, including evidence before the earliest target.
	// An absent marker there also rules out all earlier prefixes. Never
	// skip window-local pool pairing or height-specific attribution above.
	if hi == top {
		for _, w := range wallets {
			got, err := s.withSettlement(ids, w.addr, w.operator, hi, events[w.addr])
			if err != nil {
				return nil, nil, err
			}
			if len(got) > 0 {
				events[w.addr] = got
			}
		}
	}
	// In ledgerStakeEvents' order: message and block events, then the
	// record's own share record events, then the staking records.
	for w, got := range records {
		events[w] = append(events[w], got...)
	}
	msgs := map[string][]uint64{}
	for _, c := range cands {
		msgs[c.Addr] = append(msgs[c.Addr], c.MessageID)
	}
	unmatched := map[string][]ledgerEvent{}
	for _, w := range wallets {
		m := msgs[w.addr]
		if len(m) == 0 {
			continue
		}
		sort.Slice(m, func(i, j int) bool { return m[i] < m[j] })
		got, left, err := s.attributeStakeRows(m, rel, rp, w.addr)
		if err != nil {
			return nil, nil, err
		}
		events[w.addr] = append(events[w.addr], got...)
		unmatched[w.addr] = left
	}
	return events, unmatched, nil
}
