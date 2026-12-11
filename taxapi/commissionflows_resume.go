package taxapi

import (
	"compress/gzip"
	"container/heap"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

// A resumable trace is one validator's trace stopped at its as-of before
// settle. Resuming it to a later as-of gives what a full trace to that as-of
// gives, provided nothing the saved trace decided would now come out
// differently; when something would, resume refuses and the caller traces in
// full. It never rewrites what the saved trace decided.

// v3 keeps the trace's IBC channels, the labels its rules made and the
// deposit receivers it classified, which its evidence names. v4 adds the
// stop facts (flowStopFacts), which a resume needs for every quiet address
// and only a full trace reads for all of them, so an older state is refused
// and the trace runs in full.
const flowStateSchema = "commission-flow-trace-state-v4"

// errFlowStateSchema is a saved state written under another schema.
var errFlowStateSchema = errors.New("commission trace state schema mismatch")

// errFlowResumeRefused is resume's refusal: the saved trace no longer
// matches what a full trace to the new as-of would decide.
var errFlowResumeRefused = errors.New("commission resume refused")

func flowResumeRefusal(reason string) error {
	return fmt.Errorf("%w: %s", errFlowResumeRefused, reason)
}

// flowEventsDigest is the digest of a wallet's loaded events, in order.
func flowEventsDigest(events []flowEvent) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, e := range events {
		_ = enc.Encode(e)
	}
	return hex.EncodeToString(h.Sum(nil))
}

type flowStateHeader struct {
	Schema     string
	Validator  string
	From, AsOf time.Time
	MaxHops    int
	Group      []string
	Wallets    int
	Stops      map[string]flowStop
	Sources    map[string]flowStop
	Attempted  []string
	Fates      map[FlowFateKey]decimal.Decimal
	Commission map[string]decimal.Decimal
	StopSums   map[FlowStopKey]decimal.Decimal
	Unresolved []string
	Tag        flowStateTag
	// Marks is where the index stood when the saved run began, and Slashes
	// the digest of every slash in [From, AsOf) it applied.
	Marks   flowHistoryMarks
	Slashes string
	// Channels, Labels and Probes are the trace's evidence that a resume
	// does not read again: the IBC channels its sends crossed with the
	// chain each resolved to, the labels its rules made, and the wallets
	// whose stop decisions classified a receiver for the deposit-address
	// rule.
	Channels []flowSavedChannel
	Labels   []flowSavedLabel
	Probes   []flowSavedProbe
	// ProbesCurrent is whether Probes holds only the receivers each parent
	// classified over [From, AsOf). Earlier states also kept probes a
	// parent no longer made, so their parents are decided again once.
	ProbesCurrent bool
	// StopFacts are the stop rules' answers about each address the stop
	// decisions name, over [From, AsOf).
	StopFacts map[string]flowStopFacts
}

// flowStateTag names the build and the rule inputs a saved trace ran under.
// Only a trace under an accepted build and the same rule inputs resumes it.
type flowStateTag struct {
	Build string
	Rules string
}

type flowPoolsState struct {
	Liquid, Locked          []flowPart
	Staked, Unbonding, Bids map[string][]flowPart
}

type flowWalletState struct {
	Addr          string
	Hop           int
	Since         time.Time
	Known         bool
	OpeningSource CommissionFlowHoldingSource
	Pools         [flowRules]flowPoolsState
	Overdraw      [flowRules]decimal.Decimal
	Entries       []flowEntry
	EventsSHA256  string
	// OpeningSHA256 is the digest of the wallet's opening (flowOpeningDigest),
	// empty in a state written before openings were kept.
	OpeningSHA256 string
	// ClosingTotal is the wallet's holdings total at the trace's closing
	// read, empty when none was made.
	ClosingTotal string
}

func poolMapState(m map[string]*flowPool) map[string][]flowPart {
	out := make(map[string][]flowPart, len(m))
	for k, p := range m {
		out[k] = p.parts
	}
	return out
}

func poolMapRestore(m map[string][]flowPart, rule int) map[string]*flowPool {
	out := make(map[string]*flowPool, len(m))
	for k, parts := range m {
		out[k] = &flowPool{rule: rule, parts: parts}
	}
	return out
}

// writeState writes t, stopped before settle, as a gzipped gob stream: the
// header, then each wallet in discovery order. It returns the file's digest.
func (t *flowTrace) writeState(w io.Writer) (string, error) {
	if !t.keepOpen || t.openFates == nil || t.queue.Len() > 0 {
		return "", fmt.Errorf("commission trace state is only kept for a drained trace")
	}
	h := sha256.New()
	z := gzip.NewWriter(io.MultiWriter(w, h))
	enc := gob.NewEncoder(z)
	attempted := make([]string, 0, len(t.attempted))
	for a := range t.attempted {
		attempted = append(attempted, a)
	}
	sort.Strings(attempted)
	slashes, err := t.load.slashes(t.From, t.AsOf)
	if err != nil {
		return "", err
	}
	hdr := flowStateHeader{
		Schema: flowStateSchema, Validator: t.Validator, From: t.From, AsOf: t.AsOf, MaxHops: t.maxHops,
		Group: t.group, Wallets: len(t.order), Stops: t.stops, Sources: t.sources, Attempted: attempted,
		Fates: t.openFates, Commission: t.Commission, StopSums: t.Stops, Unresolved: t.Unresolved, Tag: t.stateTag,
		Marks: t.marks, Slashes: flowEventsDigest(slashes),
	}
	hdr.Channels, hdr.Labels, hdr.Probes = t.savedEvidence()
	hdr.ProbesCurrent = true
	hdr.StopFacts = t.stopFacts()
	if err := enc.Encode(&hdr); err != nil {
		return "", err
	}
	for _, w := range t.order {
		ws := flowWalletState{Addr: w.Addr, Hop: w.Hop, Since: w.Since, Known: w.Known, OpeningSource: w.OpeningSource, Overdraw: w.Overdraw, Entries: w.entries, EventsSHA256: w.eventsSHA, OpeningSHA256: w.openingSHA}
		if w.closingKnown {
			ws.ClosingTotal = w.closing.String()
		}
		for r := 0; r < flowRules; r++ {
			p := w.pools[r]
			ws.Pools[r] = flowPoolsState{Liquid: p.liquid.parts, Locked: p.locked.parts, Staked: poolMapState(p.staked), Unbonding: poolMapState(p.unbonding), Bids: poolMapState(p.bids)}
		}
		if err := enc.Encode(&ws); err != nil {
			return "", err
		}
	}
	if err := z.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// saveState writes the state to path through a temporary file, so a reader
// never sees a partial one.
func (t *flowTrace) saveState(path string) (string, error) {
	tmp, sum, err := t.stageState(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return sum, nil
}

// stageState writes the state to a synced temporary file in dir and returns
// its path and digest; the caller renames it into place or removes it.
func (t *flowTrace) stageState(dir string) (string, string, error) {
	tmp, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return "", "", err
	}
	sum, err := t.writeState(tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", "", err
	}
	return tmp.Name(), sum, nil
}

// readFlowState restores a saved trace, stopped at its as-of, onto load.
func readFlowState(r io.Reader, load flowLoader) (*flowTrace, error) {
	z, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	dec := gob.NewDecoder(z)
	var hdr flowStateHeader
	if err := dec.Decode(&hdr); err != nil {
		return nil, err
	}
	if hdr.Schema != flowStateSchema {
		return nil, errFlowStateSchema
	}
	if hdr.Validator == "" || !hdr.From.Before(hdr.AsOf) {
		return nil, fmt.Errorf("commission trace state window mismatch")
	}
	t := newFlowTrace(hdr.Validator, hdr.From, hdr.AsOf, load)
	t.maxHops, t.group, t.Unresolved, t.stateTag, t.marks, t.savedSlashes = hdr.MaxHops, hdr.Group, hdr.Unresolved, hdr.Tag, hdr.Marks, hdr.Slashes
	t.savedChannels, t.savedLabels, t.probes, t.probesStale = hdr.Channels, hdr.Labels, hdr.Probes, !hdr.ProbesCurrent
	t.savedFacts = hdr.StopFacts
	if hdr.Stops != nil {
		t.stops = hdr.Stops
	}
	if hdr.Sources != nil {
		t.sources = hdr.Sources
	}
	if hdr.Fates != nil {
		t.Fates = hdr.Fates
	}
	if hdr.Commission != nil {
		t.Commission = hdr.Commission
	}
	if hdr.StopSums != nil {
		t.Stops = hdr.StopSums
	}
	for _, a := range hdr.Attempted {
		t.attempted[a] = true
	}
	for i := 0; i < hdr.Wallets; i++ {
		var ws flowWalletState
		if err := dec.Decode(&ws); err != nil {
			return nil, fmt.Errorf("commission trace state truncated: %w", err)
		}
		w := &flowWallet{Addr: ws.Addr, Hop: ws.Hop, Since: ws.Since, Known: ws.Known, OpeningSource: ws.OpeningSource, Overdraw: ws.Overdraw, entries: ws.Entries, eventsSHA: ws.EventsSHA256, openingSHA: ws.OpeningSHA256}
		if ws.ClosingTotal != "" {
			if w.closing, err = decimal.NewFromString(ws.ClosingTotal); err != nil {
				return nil, fmt.Errorf("commission trace state closing total invalid")
			}
			w.closingKnown = true
		}
		for r := 0; r < flowRules; r++ {
			ps := ws.Pools[r]
			w.pools[r] = &flowPools{liquid: &flowPool{rule: r, parts: ps.Liquid}, locked: &flowPool{rule: r, parts: ps.Locked}, staked: poolMapRestore(ps.Staked, r), unbonding: poolMapRestore(ps.Unbonding, r), bids: poolMapRestore(ps.Bids, r)}
		}
		if _, dup := t.Wallets[w.Addr]; dup {
			return nil, fmt.Errorf("commission trace state repeats a wallet")
		}
		t.Wallets[w.Addr] = w
		t.order = append(t.order, w)
	}
	var extra flowWalletState
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("commission trace state has trailing data")
	}
	return t, nil
}

func loadFlowState(path string, load flowLoader) (*flowTrace, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	h := sha256.New()
	t, err := readFlowState(io.TeeReader(f, h), load)
	if err != nil {
		return nil, "", err
	}
	if _, err := io.Copy(h, f); err != nil {
		return nil, "", err
	}
	return t, hex.EncodeToString(h.Sum(nil)), nil
}

// flowResumeStats counts what a resume read.
type flowResumeStats struct {
	PriorAsOf     time.Time
	Wallets       int
	LoadedWallets int
	SlashedOnly   int
	Rechecked     int
	// DependentRechecked counts the rechecked decisions about an address
	// with no rows in the new days, made again because their rules read an
	// address that has some.
	DependentRechecked int
	// Moved counts wallets with no row named in the new days whose holdings
	// changed anyway, which were then loaded.
	Moved int
}

// flowClosingReader reads a wallet's closing holdings; the database loader
// implements it.
type flowClosingReader interface {
	closingHoldings(order []*flowWallet, day time.Time, read func(i int, h flowHoldings, known bool) error) error
}

// closeUntouched reads, at the day before asOf, every saved wallet with a
// known closing that active does not name, and returns those whose total
// moved. A loader that cannot read closings returns none.
func (t *flowTrace) closeUntouched(asOf time.Time, active func(string) bool) (map[string]bool, error) {
	moved := map[string]bool{}
	reader, ok := t.load.(flowClosingReader)
	if !ok {
		return moved, nil
	}
	var untouched []*flowWallet
	for _, w := range t.order {
		if w.closingKnown && !active(w.Addr) {
			untouched = append(untouched, w)
		}
	}
	t.meter.begin("untouched_closings", len(untouched))
	err := reader.closingHoldings(untouched, asOf.AddDate(0, 0, -1), func(i int, h flowHoldings, known bool) error {
		t.meter.step()
		w := untouched[i]
		if !known {
			return fmt.Errorf("commission closing requires exact archive state")
		}
		w.closed = &h
		if !h.total().Equal(w.closing) {
			moved[w.Addr] = true
		}
		return nil
	})
	return moved, err
}

// resume carries t, restored at its saved as-of, to asOf and settles it.
// active reports whether an address may have any row in the days between
// (a superset is safe, a miss is caught by the closing reads); group is the
// receiving wallets a full trace would start from now.
func (t *flowTrace) resume(asOf time.Time, group []string, active func(string) bool) (flowResumeStats, error) {
	prior := t.AsOf
	stats := flowResumeStats{PriorAsOf: prior, Wallets: len(t.order)}
	if !asOf.Equal(flowDay(asOf)) || !asOf.After(prior) {
		return stats, fmt.Errorf("commission resume as-of must be a later midnight UTC")
	}
	if len(group) != len(t.group) {
		return stats, flowResumeRefusal("receiving wallets changed")
	}
	for i := range group {
		if group[i] != t.group[i] {
			return stats, flowResumeRefusal("receiving wallets changed")
		}
	}
	t.AsOf = asOf
	// Every stop or distributor decision the saved trace made counts over
	// [From, as-of), so one about an address with rows in the new days, or
	// one whose rules read the rows of an address with rows in the new days,
	// is made again over the longer window. A different answer would change
	// the past, which a full trace must decide.
	// An index_gap or unresolved stop records what tracing the wallet
	// found after its rules made no stop, so the rules must still make none.
	addrs := sortedStopKeys(t.stops)
	t.meter.begin("recheck_stops", len(addrs))
	stopRechecked, sourceRechecked := map[string]bool{}, map[string]bool{}
	for _, r := range t.recheckStops(addrs, asOf, active, prior) {
		if r.err != nil {
			return stats, r.err
		}
		if !r.need {
			continue
		}
		stopRechecked[r.addr] = true
		stats.Rechecked++
		if r.dependent {
			stats.DependentRechecked++
		}
		want := t.stops[r.addr]
		if want.Class == flowIndexGap || want.Class == flowUnresolved {
			want = flowStop{}
		}
		if r.now != want {
			return stats, flowResumeRefusal("a stop decision changed over the longer window")
		}
	}
	t.meter.begin("distributors", len(t.sources))
	for _, addr := range sortedStopKeys(t.sources) {
		if !active(addr) {
			t.meter.step()
			continue
		}
		stats.Rechecked++
		sourceRechecked[addr] = true
		now, err := t.load.distributor(addr, t.From, asOf)
		if err != nil {
			return stats, err
		}
		if now != t.sources[addr] {
			return stats, flowResumeRefusal("a distributor decision changed over the longer window")
		}
		t.meter.step()
	}
	// The channels the saved days' sends crossed and the labels their
	// decisions made are the full trace's evidence too.
	t.meter.begin("evidence", 0)
	if err := t.resumeEvidence(prior, asOf, stopRechecked, sourceRechecked, active); err != nil {
		return stats, err
	}
	// A wallet's opening is read again the way a full trace reads it. The
	// index rebuilds it from stored balance days or walks it back from the
	// ledger tip, so a rewritten day or a row added after the saved as-of
	// can move it even when the wallet's own earlier events are unchanged.
	t.meter.begin("openings", len(t.order))
	if err := t.recheckOpenings(); err != nil {
		return stats, err
	}
	t.meter.begin("new_slashes", 0)
	slashes, err := t.load.slashes(prior, asOf)
	if err != nil {
		return stats, err
	}
	t.slashList = slashes
	// A wallet active names no row for in the new days is read at the new
	// as-of first. If its holdings moved, a row was missed, and it is
	// loaded like an active one.
	moved, err := t.closeUntouched(asOf, active)
	if err != nil {
		return stats, err
	}
	stats.Moved = len(moved)
	corrections, _ := t.load.(flowCorrectionReader)
	var unread []*flowWallet
	t.meter.begin("wallet_events", len(t.order))
	for _, w := range t.order {
		vals := map[string]bool{}
		for r := 0; r < flowRules; r++ {
			for v := range w.pools[r].staked {
				vals[v] = true
			}
			for v := range w.pools[r].unbonding {
				vals[v] = true
			}
		}
		for _, en := range w.entries {
			vals[en.Src] = true
		}
		var events []flowEvent
		loaded := false
		// A wallet a source correction names in its window is read again
		// too, so the correction is applied and receipted as a full trace
		// does it.
		corrected := corrections != nil && corrections.correctionWallet(w.Addr, w.Since, asOf)
		if active(w.Addr) || len(w.pools[0].bids) > 0 || len(w.pools[1].bids) > 0 || moved[w.Addr] || corrected {
			all, err := t.load.events(w.Addr, w.Since, asOf)
			if err != nil {
				if _, gap := flowIndexGapStop(err); gap {
					return stats, flowResumeRefusal("a traced wallet's history is now refused")
				}
				return stats, err
			}
			cut := sort.Search(len(all), func(i int) bool { return !all[i].Key.Time.Before(prior) })
			if flowEventsDigest(all[:cut]) != w.eventsSHA {
				return stats, flowResumeRefusal("a traced wallet's earlier events changed")
			}
			w.eventsSHA = flowEventsDigest(all)
			events = append(events, all[cut:]...)
			stats.LoadedWallets++
			loaded = true
		} else {
			unread = append(unread, w)
		}
		for _, e := range events {
			if e.Validator != "" {
				vals[e.Validator] = true
			}
			if e.SrcValidator != "" {
				vals[e.SrcValidator] = true
			}
		}
		slashed := false
		for _, sl := range slashes {
			if vals[sl.Validator] {
				events = append(events, sl)
				slashed = true
			}
		}
		if slashed {
			sort.SliceStable(events, func(i, j int) bool { return events[i].Key.before(events[j].Key) })
			if !loaded {
				stats.SlashedOnly++
			}
		}
		for _, e := range events {
			t.seq++
			q := flowQueued{key: e.Key, seq: t.seq, wallet: w, event: e}
			heap.Push(&t.queue, q)
			t.ahead.offer(t.load, q)
		}
		t.meter.step()
	}
	// A full trace reads every wallet's whole window and keeps a receipt
	// of the source corrections it checked for each. The wallets not read
	// again get the receipt that read would keep.
	t.meter.begin("correction_receipts", len(unread))
	if corrections != nil {
		if err := corrections.correctionReceipts(unread, asOf, t.meter.step); err != nil {
			return stats, err
		}
	}
	t.meter.begin("drain", 0)
	return stats, t.drain()
}

// flowOpeningDigest is the digest of an opening as the trace used it: whether
// it was known, where it was read and every amount.
func flowOpeningDigest(h flowHoldings, known bool) string {
	type amounts map[string]string
	d := struct {
		Known             bool
		Kind              string
		Height            int64
		Liquid            string
		Staked, Unbonding amounts
	}{Known: known, Kind: h.Source.Kind, Height: h.Source.Height, Staked: amounts{}, Unbonding: amounts{}}
	if known {
		d.Liquid = h.Liquid.String()
		for v, a := range h.Staked {
			d.Staked[v] = a.String()
		}
		for v, a := range h.Unbonding {
			d.Unbonding[v] = a.String()
		}
	}
	b, _ := json.Marshal(d)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// flowOpeningWorkers is a loader that can read several openings at once.
type flowOpeningWorkers interface {
	openingWorkers() int
}

// recheckOpenings reads every saved wallet's opening again and refuses when
// one differs from what the saved trace used.
func (t *flowTrace) recheckOpenings() error {
	workers := 1
	if p, ok := t.load.(flowOpeningWorkers); ok && p.openingWorkers() > 1 {
		workers = p.openingWorkers()
	}
	for _, w := range t.order {
		if w.openingSHA == "" {
			return flowResumeRefusal("saved trace has no opening digest")
		}
	}
	type result struct {
		same   bool
		source CommissionFlowHoldingSource
		err    error
	}
	results := make([]result, len(t.order))
	check := func(i int) {
		w := t.order[i]
		day := w.Since.AddDate(0, 0, -1)
		// Every opening, the archive's too, is read exactly as a full trace
		// reads it: a run without the archive, or one the index now answers
		// first, must not keep an opening a full trace would not get, and the
		// wallet's evidence cites this run's own archive receipts.
		h, known, err := t.load.opening(w.Addr, day)
		t.meter.step()
		results[i] = result{same: err == nil && flowOpeningDigest(h, known) == w.openingSHA, source: h.Source, err: err}
	}
	if workers == 1 {
		for i := range t.order {
			if check(i); results[i].err != nil || !results[i].same {
				break
			}
		}
	} else {
		next := make(chan int)
		var wg sync.WaitGroup
		for k := 0; k < workers; k++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range next {
					check(i)
				}
			}()
		}
		for i := range t.order {
			next <- i
		}
		close(next)
		wg.Wait()
	}
	for i := range t.order {
		if results[i].err != nil {
			if _, gap := flowIndexGapStop(results[i].err); gap {
				return flowResumeRefusal("a traced wallet's opening is now refused")
			}
			return results[i].err
		}
		if !results[i].same {
			return flowResumeRefusal("a traced wallet's opening changed")
		}
	}
	for i, w := range t.order {
		w.OpeningSource = results[i].source
	}
	return nil
}

func sortedStopKeys(m map[string]flowStop) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
