package taxapi

import (
	"fmt"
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
// each channel again and refuses when its chain changed, and makes each label
// again over the window ending at the new as-of, since a label's evidence
// names its window.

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
	labelled := map[string]bool{}
	for _, l := range t.savedLabels {
		labelled[l.Label.Address] = true
	}
	// A receiver the deposit-address rule labelled is labelled again only
	// through its parent's stop decision, so the parent is decided again
	// and the receiver is labelled exactly when a full trace would.
	reprobe := map[string]bool{}
	for _, p := range t.probes {
		if labelled[p.Receiver] {
			reprobe[p.Parent] = true
		}
	}
	addrs := make([]string, 0, len(labelled)+len(reprobe))
	for a := range labelled {
		addrs = append(addrs, a)
	}
	for a := range reprobe {
		if !labelled[a] {
			addrs = append(addrs, a)
		}
	}
	sort.Strings(addrs)
	deps, _ := t.load.(flowStopDependencies)
	rowActive := active
	if t.rowActive != nil {
		rowActive = t.rowActive
	}
	errs := make([]error, len(addrs))
	// Each address is decided again the ways the full trace decided it: as
	// a stop and as a receiving wallet's distributor decision. A labelled
	// address or a labelled receiver's parent always is, so the label names
	// the new window; any other only when a rule could now decide
	// differently.
	one := func(i int) {
		a := addrs[i]
		if !labelled[a] && !reprobe[a] && !active(a) {
			need := false
			if deps != nil {
				var err error
				if need, err = deps.stopDependsOnActive(a, t.From, prior, asOf, rowActive, t.activeSet); err != nil {
					errs[i] = fmt.Errorf("commission resume dependencies: %w", err)
					return
				}
			}
			if !need {
				return
			}
		}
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
	}
	slots := 1
	if s, ok := t.load.(flowRecheckSlots); ok && s.prefetchSlots() > 1 {
		slots = s.prefetchSlots()
	}
	if slots == 1 {
		for i := range addrs {
			one(i)
		}
	} else {
		sem := make(chan struct{}, slots)
		var wg sync.WaitGroup
		for i := range addrs {
			sem <- struct{}{}
			wg.Add(1)
			go func(i int) {
				defer func() { <-sem; wg.Done() }()
				one(i)
			}(i)
		}
		wg.Wait()
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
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

func (l *dbFlowLoader) evidenceSnapshot() func() {
	l.mu.Lock()
	labels, wide, made, chans, targets, probes := cloneMap(l.labels), cloneMap(l.wide), cloneMap(l.made), cloneMap(l.chans), cloneMap(l.targets), cloneMap(l.probes)
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.labels = refill(l.labels, labels)
		l.wide = refill(l.wide, wide)
		l.made = refill(l.made, made)
		l.chans = refill(l.chans, chans)
		l.targets = refill(l.targets, targets)
		l.probes = refill(l.probes, probes)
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
