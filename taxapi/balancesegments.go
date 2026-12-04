package taxapi

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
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
// window, so a wallet that names millions of event attributes is never
// loaded whole and its address index is never read. Each segment's staking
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
	for _, w := range wallets {
		anchor, err := node.anchor(w.addr, tip.Height)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("anchor state at height %d: %w", tip.Height, err)
		}
		anchor.Time = tip.TimeStamp
		anchor.Rates = rates
		fees, unknown, err := s.ledgerFees(chain, ids, w.addr, w.lowest, tip.Height, node)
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
			got, err := s.rateSamples(chain, []string{v}, lo, tip.Height)
			if err != nil {
				return nil, err
			}
			sampleCache[k] = got[v]
			return got[v], nil
		}
		// One archive budget for the wallet's settling and rate reads, as
		// rebuildHoldings has.
		var rateAt func(string, int64) (validatorRate, error)
		var onAbsent func(string, int64, shareSpan, bool)
		if node != nil {
			budget := newArchiveBudget()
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
		in := ledgerInput{Address: w.addr, Operator: w.operator, BondDenom: s.native.Denom, Anchor: anchor, Fees: fees, Slashes: slashes.above(w.lowest), FetchSamples: fetch, RateAt: rateAt, OnAbsent: onAbsent, Absent: s.ledgerAbsent}
		if chainParam(chain) == apiMainnet {
			in.RecordsNamedFrom = hubStakingDelegatorFrom
		}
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
			if _, done := w.held[h]; done {
				continue
			}
			hold, err := w.walker.answer(h)
			if err != nil {
				w.walkErr, w.errAt = err, h
				continue
			}
			w.held[h] = hold
		}
	}
	hi := tip.Height
	answer(hi)
	next := 0
	started, segments := time.Now(), 0
	for hi > globalLowest {
		for next < len(heights) && heights[next] >= hi {
			next++
		}
		// A segment never holds a target inside it, so it never straddles
		// a wallet's lowest target either.
		lo := max(hi-segment, globalLowest)
		if next < len(heights) && heights[next] > lo {
			lo = heights[next]
		}
		var active []*segWallet
		for _, w := range wallets {
			if w.lowest < hi && w.fatal == nil {
				active = append(active, w)
			}
		}
		if len(active) > 0 {
			events, unmatched, err := s.segmentEvents(ids, active, lo, hi)
			if err != nil {
				return nil, 0, nil, err
			}
			for _, w := range active {
				w.feed(events[w.addr], unmatched[w.addr], lo, hi, s.native.Denom)
			}
		}
		hi = lo
		answer(hi)
		if segments++; segments%500 == 0 {
			logf("balance segments: %d segments read, at height %d of %d to %d, %s", segments, hi, globalLowest, tip.Height, time.Since(started).Round(time.Second))
		}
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
				} else {
					w.out[i].Status, w.out[i].Reason = balanceIncompleteS, unk.msg
				}
			}
			return nil
		}
	}
	for _, i := range usable {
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
WITH ev AS MATERIALIZED (
  SELECT me.id, me.message_id, me.index, w.height, w.time_stamp, t.type FROM ` + windowTxs(rel) + ` w
  JOIN messages m ON m.tx_id = w.tx_id
  JOIN message_events me ON me.message_id = m.id
  JOIN message_event_types t ON t.id = me.message_event_type_id
  WHERE (t.type IN @types OR t.type = 'create_validator')
), attrs AS MATERIALIZED (
  SELECT ev.id, ev.type, a.index, a.message_event_attribute_key_id AS key_id, a.value FROM ev
  JOIN message_event_attributes a ON a.message_event_id = ev.id
), hit AS MATERIALIZED (
  SELECT id FROM attrs GROUP BY id HAVING bool_or(value IN @vals)
)
SELECT ev.id AS event_id, ev.message_id, ev.height, ev.time_stamp, 1 AS phase, ev.type, k.key, x.value
FROM ev JOIN hit ON hit.id = ev.id
JOIN attrs x ON x.id = ev.id
JOIN message_event_attribute_keys k ON k.id = x.key_id
ORDER BY ev.height, ev.id, x.index`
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
	return `
WITH ev AS MATERIALIZED (
  SELECT me.id, me.message_id, me.index, w.height, w.time_stamp, t.type FROM ` + windowTxs(rel) + ` w
  JOIN messages m ON m.tx_id = w.tx_id
  JOIN message_events me ON me.message_id = m.id
  JOIN message_event_types t ON t.id = me.message_event_type_id
  WHERE t.type IN ('withdraw_rewards', 'message')
), attrs AS MATERIALIZED (
  SELECT ev.id, ev.type, a.index, a.message_event_attribute_key_id AS key_id, a.value FROM ev
  JOIN message_event_attributes a ON a.message_event_id = ev.id
), cand AS MATERIALIZED (
  SELECT DISTINCT ev.message_id, x.value AS addr FROM ev JOIN attrs x ON x.id = ev.id
  WHERE x.value IN @addrs
  AND EXISTS (` + unnamedStakingEvent("ev.message_id") + `)
)
SELECT message_id, addr FROM cand c WHERE ` + strings.ReplaceAll(walletStakeMessage("c"), "@addr", "c.addr")
}

// segmentEvents reads the segment (lo, hi] for the wallets and gives each
// one what ledgerStakeEvents gives it there: its message events, its block
// events and the staking records attributeStakeRows gives it, in that
// order, and the staking records that may be its but could not be
// attributed.
func (s *Server) segmentEvents(ids []int64, wallets []*segWallet, lo, hi int64) (map[string][]ledgerEvent, map[string][]ledgerEvent, error) {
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
	var records map[string][]ledgerEvent
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// Every read here is driven from the segment's blocks by id; a
		// sequential scan of an event table is never cheaper.
		if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
			return err
		}
		if err := tx.Raw(segmentMessageQuery(rel), withParams(params, map[string]any{"types": ledgerMessageTypes})).Scan(&msgRows).Error; err != nil {
			return fmt.Errorf("segment message events: %w", err)
		}
		if err := tx.Raw(segmentBlockQuery(), withParams(params, map[string]any{"types": ledgerBlockTypes})).Scan(&blockRows).Error; err != nil {
			return fmt.Errorf("segment block events: %w", err)
		}
		if err := tx.Raw(segmentStakeQuery(rel), params).Scan(&cands).Error; err != nil {
			return fmt.Errorf("segment redelegation messages: %w", err)
		}
		var err error
		records, err = windowShareRecordEvents(tx, rel, rp, ids, addrs, lo, hi)
		return err
	})
	if err != nil {
		return nil, nil, err
	}

	events := map[string][]ledgerEvent{}
	for _, ev := range groupLedgerRows(msgRows) {
		for _, w := range wallets {
			for _, a := range ev.Attrs {
				if a.Value == w.addr || (ev.Type == "create_validator" && a.Value == w.operator) {
					events[w.addr] = append(events[w.addr], ev)
					break
				}
			}
		}
	}
	for _, ev := range groupLedgerRows(blockRows) {
		for _, w := range wallets {
			for _, a := range ev.Attrs {
				if a.Value == w.addr {
					events[w.addr] = append(events[w.addr], ev)
					break
				}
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
