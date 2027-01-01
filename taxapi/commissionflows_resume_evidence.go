package taxapi

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// A trace's evidence names, besides its rows, the IBC channels its sends
// crossed and the labels its rules made (inferred exchange-like wallets,
// wide distributors, busy wallets). The loader resolves and makes them as
// the trace reads, so a resumed trace, which never reads the saved days
// again, would leave them out. The saved state keeps them: each channel with
// the chain it resolved to, each label with how it was made, and every
// wallet whose stop decision classified a receiver for the deposit-address
// rule. Resume resolves
// each channel again and refuses when its chain changed. A label's evidence
// names its window, so each label is named for the window ending at the new
// as-of: made again by deciding its wallet again when that decision may
// change, otherwise kept with its window moved.

// flowSavedChannel is one IBC channel a trace's sends crossed and the chain
// it resolved to.
type flowSavedChannel struct {
	Port, Channel, Chain string
}

// flowSavedLabel is a label a trace's rules made. Wide is whether the loader
// keeps it with the wide distributors and busy wallets.
type flowSavedLabel struct {
	Label AddressLabel
	Wide  bool
}

// flowSavedProbe is a wallet whose stop decision classified Receiver for the
// deposit-address rule. Receiver's label, if the probe made one, is made
// again only by deciding Parent's stop again, as a full trace does.
type flowSavedProbe struct {
	Parent, Receiver string
}

// flowEvidenceLoader is a loader that keeps a trace's channels and made
// labels for its evidence.
type flowEvidenceLoader interface {
	// channelChain is the chain across a channel, resolving it as a full
	// trace does and keeping it for the evidence.
	channelChain(port, channel string) string
	// madeLabels is every label the loader's rules made.
	madeLabels() []flowSavedLabel
	// probesOver is every wallet whose stop decision over [start, end)
	// classified a sole receiver for the deposit-address rule, with that
	// receiver.
	probesOver(start, end time.Time) []flowSavedProbe
	// sharedEvidence is whether other traces make labels into the same
	// maps, so the labels this trace made cannot be told apart.
	sharedEvidence() bool
	// keepSaved keeps a label the saved trace made, as the rule that made
	// it would, without deciding its wallet again.
	keepSaved(lab flowSavedLabel)
	// evidenceSnapshot copies what the loader keeps for the evidence and
	// returns a function that puts it back.
	evidenceSnapshot() func()
}

// noteChannel keeps the channel an IBC send crossed.
func (t *flowTrace) noteChannel(e flowEvent) {
	port, channel := detailValue(e.Detail, "packet_src_port"), detailValue(e.Detail, "packet_src_channel")
	if port == "" || channel == "" {
		return
	}
	if t.channels == nil {
		t.channels = map[[2]string]bool{}
	}
	t.channels[[2]string{port, channel}] = true
}

// savedEvidence is what the state keeps of t's evidence.
func (t *flowTrace) savedEvidence() ([]flowSavedChannel, []flowSavedLabel, []flowSavedProbe) {
	el, _ := t.load.(flowEvidenceLoader)
	chans := make([]flowSavedChannel, 0, len(t.channels))
	for k := range t.channels {
		c := flowSavedChannel{Port: k[0], Channel: k[1]}
		if el != nil {
			c.Chain = el.channelChain(k[0], k[1])
		}
		chans = append(chans, c)
	}
	sort.Slice(chans, func(i, j int) bool {
		if chans[i].Port != chans[j].Port {
			return chans[i].Port < chans[j].Port
		}
		return chans[i].Channel < chans[j].Channel
	})
	if el == nil {
		return chans, nil, nil
	}
	labels := el.madeLabels()
	probes := map[flowSavedProbe]bool{}
	for _, p := range t.probes {
		probes[p] = true
	}
	for _, p := range el.probesOver(t.From, t.AsOf) {
		probes[p] = true
	}
	out := make([]flowSavedProbe, 0, len(probes))
	for p := range probes {
		out = append(out, p)
	}
	sortFlowProbes(out)
	return chans, labels, out
}

func sortFlowProbes(ps []flowSavedProbe) {
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].Parent != ps[j].Parent {
			return ps[i].Parent < ps[j].Parent
		}
		return ps[i].Receiver < ps[j].Receiver
	})
}

func flowLabelKey(l flowSavedLabel) string {
	return fmt.Sprintf("%s|%t", l.Label.Address, l.Wide)
}

// resumeEvidence makes the saved trace's channels and labels again for the
// window ending at asOf. rechecked names the addresses resume already decided
// again over that window, by stop or by distributor.
func (t *flowTrace) resumeEvidence(prior, asOf time.Time, stopRechecked, sourceRechecked map[string]bool, active func(string) bool) error {
	el, ok := t.load.(flowEvidenceLoader)
	if !ok {
		return nil
	}
	if el.sharedEvidence() {
		return flowResumeRefusal("the trace's labels are shared with other traces")
	}
	for _, c := range t.savedChannels {
		if el.channelChain(c.Port, c.Channel) != c.Chain {
			return flowResumeRefusal("an IBC channel's chain changed")
		}
		if t.channels == nil {
			t.channels = map[[2]string]bool{}
		}
		t.channels[[2]string{c.Port, c.Channel}] = true
	}
	labelled := map[string][]flowSavedLabel{}
	for _, l := range t.savedLabels {
		labelled[l.Label.Address] = append(labelled[l.Label.Address], l)
	}
	parents := map[string][]string{}
	for _, p := range t.probes {
		parents[p.Receiver] = append(parents[p.Receiver], p.Parent)
	}
	seen := map[string]bool{}
	var addrs []string
	add := func(a string) {
		if !seen[a] {
			seen[a] = true
			addrs = append(addrs, a)
		}
	}
	for a := range labelled {
		add(a)
	}
	for _, p := range t.probes {
		add(p.Parent)
		add(p.Receiver)
	}
	sort.Strings(addrs)
	deps, _ := t.load.(flowStopDependencies)
	rowActive := active
	if t.rowActive != nil {
		rowActive = t.rowActive
	}
	slots := 1
	if s, ok := t.load.(flowRecheckSlots); ok && s.prefetchSlots() > 1 {
		slots = s.prefetchSlots()
	}
	// changed is whether an address's decision may come out differently over
	// the longer window: it has rows in the new days, a rule it went through
	// reads an address that has, or its labels cannot be named for the new
	// window without deciding it again. Any other decision, and the label
	// it made, is the saved one with its window moved to the new as-of.
	isParent := map[string]bool{}
	if t.probesStale {
		for _, p := range t.probes {
			isParent[p.Parent] = true
		}
	}
	changed := make([]bool, len(addrs))
	errs := make([]error, len(addrs))
	parallel(slots, len(addrs), func(i int) {
		a := addrs[i]
		if deps == nil || active(a) || isParent[a] {
			changed[i] = true
			return
		}
		for _, l := range labelled[a] {
			if _, ok := t.relabel(l, prior, asOf); !ok {
				changed[i] = true
				return
			}
		}
		dep, err := deps.stopDependsOnActive(a, t.From, prior, asOf, rowActive, t.activeSet)
		if err != nil {
			errs[i] = fmt.Errorf("commission resume dependencies: %w", err)
			return
		}
		changed[i] = dep
	})
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	isChanged := map[string]bool{}
	for i, a := range addrs {
		if changed[i] {
			isChanged[a] = true
		}
	}
	// A wallet is decided again when its decision may change, or when a
	// receiver it classified for the deposit-address rule may: that
	// receiver's label is made only through its parents' decisions, as a
	// full trace makes it.
	decide := map[string]bool{}
	for a := range isChanged {
		decide[a] = true
	}
	for _, p := range t.probes {
		if isChanged[p.Receiver] {
			decide[p.Parent] = true
		}
	}
	// A label whose wallet is not decided again is kept, named for the new
	// window, when a full trace still reaches the rule that made it: the
	// wallet's own decision is kept, or a parent that classified it is.
	// Kept before the decisions run, so a parent decided again reads it as
	// a full trace reads the label it already made.
	for a, labs := range labelled {
		if decide[a] {
			continue
		}
		_, stop := t.stops[a]
		_, source := t.sources[a]
		probed := false
		for _, p := range parents[a] {
			probed = probed || !decide[p]
		}
		for _, l := range labs {
			// A receiving wallet's distributor decision makes only its
			// wide distributor label; its stop decision, or a parent's
			// probe, any label.
			if !stop && !probed && !(source && l.Wide && l.Label.Kind == labelWideDistributor) {
				continue
			}
			kept, _ := t.relabel(l, prior, asOf)
			el.keepSaved(kept)
		}
	}
	redo := make([]string, 0, len(decide))
	for a := range decide {
		redo = append(redo, a)
	}
	sort.Strings(redo)
	errs = make([]error, len(redo))
	// Each address is decided again the ways the full trace decided it: as
	// a stop and as a receiving wallet's distributor decision. One stop
	// resume already decided again is not decided twice.
	parallel(slots, len(redo), func(i int) {
		a := redo[i]
		if saved, ok := t.stops[a]; ok && !stopRechecked[a] {
			now, err := t.load.stop(a, t.From, asOf)
			if err != nil {
				errs[i] = err
				return
			}
			if saved.Class == flowIndexGap || saved.Class == flowUnresolved {
				saved = flowStop{}
			}
			if now != saved {
				errs[i] = flowResumeRefusal("a stop decision changed over the longer window")
				return
			}
		}
		if saved, ok := t.sources[a]; ok && !sourceRechecked[a] {
			now, err := t.load.distributor(a, t.From, asOf)
			if err != nil {
				errs[i] = err
				return
			}
			if now != saved {
				errs[i] = flowResumeRefusal("a distributor decision changed over the longer window")
				return
			}
		}
	})
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	// A wallet decided again made its probes for the new window, which the
	// state keeps from the loader; its saved ones may name a receiver it no
	// longer classifies.
	kept := t.probes[:0]
	for _, p := range t.probes {
		if !decide[p.Parent] && !stopRechecked[p.Parent] {
			kept = append(kept, p)
		}
	}
	t.probes = kept
	now := map[string]flowSavedLabel{}
	for _, l := range el.madeLabels() {
		now[flowLabelKey(l)] = l
	}
	for _, l := range t.savedLabels {
		n, ok := now[flowLabelKey(l)]
		if !ok || n.Label.Kind != l.Label.Kind || n.Label.Source != l.Label.Source || n.Label.Name != l.Label.Name || n.Label.Chain != l.Label.Chain {
			return flowResumeRefusal("a label the saved trace made changed over the longer window")
		}
	}
	return nil
}

// flowLabelWindow is how a label's evidence names the window it was made
// over.
func flowLabelWindow(start, end time.Time) string {
	return fmt.Sprintf("from %s to %s", start.Format(apiDateLayout), end.Format(apiDateLayout))
}

// relabel is a saved label as its rule makes it over the window ending at
// asOf, when its decision is unchanged: the same measurements, the window
// moved. ok is false when the label does not name the saved window exactly
// once, so it cannot be moved without deciding it again. The memo-deposit
// rule's evidence names no window.
func (t *flowTrace) relabel(l flowSavedLabel, prior, asOf time.Time) (flowSavedLabel, bool) {
	l.Label.CreatedAt = nowUTC()
	if l.Label.Source == flowMemoHeuristic && !l.Wide {
		return l, true
	}
	old := flowLabelWindow(t.From, prior)
	if strings.Count(l.Label.Evidence, old) != 1 {
		return l, false
	}
	l.Label.Evidence = strings.Replace(l.Label.Evidence, old, flowLabelWindow(t.From, asOf), 1)
	return l, true
}

// parallel runs one(i) for each i below n, at most slots at once.
func parallel(slots, n int, one func(int)) {
	if slots <= 1 {
		for i := 0; i < n; i++ {
			one(i)
		}
		return
	}
	sem := make(chan struct{}, slots)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer func() { <-sem; wg.Done() }()
			one(i)
		}(i)
	}
	wg.Wait()
}

// keepSaved keeps a label the saved trace made, named for the new window,
// as the rule that made it keeps it.
func (l *dbFlowLoader) keepSaved(lab flowSavedLabel) {
	if !lab.Wide {
		l.keepMade(lab.Label)
		return
	}
	l.mu.Lock()
	if l.wide == nil {
		l.wide = map[string]AddressLabel{}
	}
	if _, seen := l.wide[lab.Label.Address]; !seen {
		l.wide[lab.Label.Address] = lab.Label
	}
	l.mu.Unlock()
}

// madeLabels is every label this loader's rules made, in address order.
func (l *dbFlowLoader) madeLabels() []flowSavedLabel {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]flowSavedLabel, 0, len(l.made)+len(l.wide))
	for a := range l.made {
		if lab, ok := l.labels[a]; ok {
			out = append(out, flowSavedLabel{Label: lab})
		}
	}
	for _, lab := range l.wide {
		out = append(out, flowSavedLabel{Label: lab, Wide: true})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Label.Address != out[j].Label.Address {
			return out[i].Label.Address < out[j].Label.Address
		}
		return !out[i].Wide && out[j].Wide
	})
	return out
}

// keepMade records a label one of this loader's rules made.
func (l *dbFlowLoader) keepMade(lab AddressLabel) {
	l.mu.Lock()
	l.labels[lab.Address] = lab
	if l.made == nil {
		l.made = map[string]bool{}
	}
	l.made[lab.Address] = true
	l.mu.Unlock()
}

func flowTargetKey(addr string, start, end time.Time) string {
	return addr + "|" + start.Format(time.RFC3339) + "|" + end.Format(time.RFC3339)
}

// keepProbe records that parent's stop decision over [start, end) classified
// to for the deposit-address rule.
func (l *dbFlowLoader) keepProbe(parent, to string, start, end time.Time) {
	l.mu.Lock()
	if l.probes == nil {
		l.probes = map[string]flowSavedProbe{}
	}
	l.probes[parent+"|"+flowTargetKey(to, start, end)] = flowSavedProbe{Parent: parent, Receiver: to}
	l.mu.Unlock()
}

func (l *dbFlowLoader) probesOver(start, end time.Time) []flowSavedProbe {
	suffix := "|" + start.Format(time.RFC3339) + "|" + end.Format(time.RFC3339)
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []flowSavedProbe
	for k, p := range l.probes {
		if strings.HasSuffix(k, suffix) {
			out = append(out, p)
		}
	}
	sortFlowProbes(out)
	return out
}

func (l *dbFlowLoader) sharedEvidence() bool { return !l.ownEvidence }

// traceMemory returns a function that forgets everything traces after it
// leave in the loader.
func (l *dbFlowLoader) traceMemory() func() {
	restore := l.evidenceSnapshot()
	return func() {
		restore()
		l.mu.Lock()
		l.bonds = nil
		l.mu.Unlock()
	}
}

func (l *dbFlowLoader) evidenceSnapshot() func() {
	l.mu.Lock()
	labels, wide, made, chans, targets, probes := cloneMap(l.labels), cloneMap(l.wide), cloneMap(l.made), cloneMap(l.chans), cloneMap(l.targets), cloneMap(l.probes)
	slashed, slashReceipts := cloneMap(l.slashed), slices.Clone(l.slashReceipts)
	l.mu.Unlock()
	facts := l.facts.snapshot()
	return func() {
		facts()
		l.mu.Lock()
		defer l.mu.Unlock()
		l.labels = refill(l.labels, labels)
		l.wide = refill(l.wide, wide)
		l.made = refill(l.made, made)
		l.chans = refill(l.chans, chans)
		l.targets = refill(l.targets, targets)
		l.probes = refill(l.probes, probes)
		l.slashed = refill(l.slashed, slashed)
		l.slashReceipts = slashReceipts
	}
}

func cloneMap[K comparable, V any](m map[K]V) map[K]V {
	if m == nil {
		return nil
	}
	out := make(map[K]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// refill puts saved back into m in place, since copies of a loader share
// its maps.
func refill[K comparable, V any](m, saved map[K]V) map[K]V {
	if m == nil {
		return cloneMap(saved)
	}
	for k := range m {
		delete(m, k)
	}
	for k, v := range saved {
		m[k] = v
	}
	return m
}

var _ flowEvidenceLoader = (*dbFlowLoader)(nil)
