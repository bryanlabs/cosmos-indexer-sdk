package taxapi

import (
	"bytes"
	"compress/gzip"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// evidenceFlowLedger is a constructed ledger whose loader keeps evidence the
// way the database loader does: it resolves each IBC channel when a send
// crosses it, and its rules make labels whose evidence names the window. One
// is made per run, so nothing carries from one run to the next but the saved
// state.
type evidenceFlowLedger struct {
	*fakeFlowLedger
	chains   map[string]string
	hot      map[string]bool
	receiver map[string]string
	busy     map[string]bool
	// soleUntil ends a wallet's sole receiver: over a window ending after
	// it, the wallet pays others too.
	soleUntil map[string]time.Time

	mu      sync.Mutex
	labels  map[string]AddressLabel
	made    map[string]bool
	wide    map[string]AddressLabel
	chans   map[string]string
	targets map[string]flowStop
	probes  map[string]flowSavedProbe
	shared  bool
	// decided is every address this loader made a stop decision for.
	decided []string
	// receiverBlind leaves the receiver out of a parent's dependency
	// answer, as the database loader does for a parent that does not pass
	// through to it, though the parent still classified that receiver.
	receiverBlind bool
}

var _ flowEvidenceLoader = (*evidenceFlowLedger)(nil)

func (l *evidenceFlowLedger) fresh() *evidenceFlowLedger {
	return &evidenceFlowLedger{fakeFlowLedger: l.fakeFlowLedger, chains: l.chains, hot: l.hot, receiver: l.receiver, busy: l.busy, soleUntil: l.soleUntil, shared: l.shared, receiverBlind: l.receiverBlind,
		labels: map[string]AddressLabel{}, made: map[string]bool{}, wide: map[string]AddressLabel{}, chans: map[string]string{}, targets: map[string]flowStop{}, probes: map[string]flowSavedProbe{}}
}

func flowWindow(start, end time.Time) string {
	return fmt.Sprintf("from %s to %s", start.Format(apiDateLayout), end.Format(apiDateLayout))
}

func (l *evidenceFlowLedger) stop(addr string, start, end time.Time) (flowStop, error) {
	if s, ok := l.fakeFlowLedger.stops[addr]; ok {
		return s, nil
	}
	l.mu.Lock()
	l.decided = append(l.decided, addr)
	lab, ok := l.labels[addr]
	l.mu.Unlock()
	if ok {
		return labelStop(lab), nil
	}
	if l.hot[addr] {
		return l.hotLabel(addr, start, end), nil
	}
	if until, ok := l.soleUntil[addr]; ok && end.After(until) {
		return l.distributor(addr, start, end)
	}
	if to := l.receiver[addr]; to != "" {
		l.mu.Lock()
		l.probes[addr+"|"+flowTargetKey(to, start, end)] = flowSavedProbe{Parent: addr, Receiver: to}
		l.mu.Unlock()
		if _, err := l.target(to, start, end); err != nil {
			return flowStop{}, err
		}
	}
	return l.distributor(addr, start, end)
}

func (l *evidenceFlowLedger) hotLabel(addr string, start, end time.Time) flowStop {
	lab := AddressLabel{Chain: apiMainnet, Address: addr, Name: "hot wallet", Kind: labelExchangeLike, Source: flowHotHeuristic,
		Evidence: fmt.Sprintf("inferred; %d sender rows %s", l.senderRows(addr, start, end), flowWindow(start, end))}
	l.mu.Lock()
	l.labels[addr], l.made[addr] = lab, true
	l.mu.Unlock()
	return flowStop{Class: flowExchangeLike, Detail: flowHotHeuristic}
}

// senders is every wallet that sent addr a transfer in [start, end).
func (l *evidenceFlowLedger) senders(addr string, start, end time.Time) []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range l.rows[addr] {
		if e.Dir == "in" && e.From != "" && e.From != addr && !e.Key.Time.Before(start) && e.Key.Time.Before(end) && !seen[e.From] {
			seen[e.From] = true
			out = append(out, e.From)
		}
	}
	return out
}

// senderRows is how many rows addr's senders have in [start, end), so the
// hot-wallet label measures other wallets' rows, as the sweep count does.
func (l *evidenceFlowLedger) senderRows(addr string, start, end time.Time) int {
	n := 0
	for _, s := range l.senders(addr, start, end) {
		for _, e := range l.rows[s] {
			if !e.Key.Time.Before(start) && e.Key.Time.Before(end) {
				n++
			}
		}
	}
	return n
}

// stopDependsOnActive answers for this ledger's rules as the database
// loader answers for its own: whether addr's decision reads an active
// address other than addr.
func (l *evidenceFlowLedger) stopDependsOnActive(addr string, from, prior, _ time.Time, active func(string) bool, _ string) (bool, error) {
	if _, ok := l.fakeFlowLedger.stops[addr]; ok {
		return false, nil
	}
	if _, ok := l.soleUntil[addr]; ok {
		return true, nil
	}
	sendersActive := func(a string) bool {
		for _, s := range l.senders(a, from, prior) {
			if active(s) {
				return true
			}
		}
		return false
	}
	if l.hot[addr] {
		return sendersActive(addr), nil
	}
	if to := l.receiver[addr]; to != "" {
		if l.receiverBlind {
			return false, nil
		}
		return active(to) || l.hot[to] && sendersActive(to), nil
	}
	return false, nil
}

func (l *evidenceFlowLedger) keepSaved(lab flowSavedLabel) {
	if lab.Wide {
		l.keepWide(lab.Label)
		return
	}
	l.mu.Lock()
	l.labels[lab.Label.Address], l.made[lab.Label.Address] = lab.Label, true
	l.mu.Unlock()
}

func (l *evidenceFlowLedger) distributor(addr string, start, end time.Time) (flowStop, error) {
	s, err := l.fakeFlowLedger.distributor(addr, start, end)
	if s.Class != "" {
		l.keepWide(AddressLabel{Chain: apiMainnet, Address: addr, Name: "wide distributor", Kind: labelWideDistributor, Source: flowFanoutHeuristic, Evidence: "receivers " + flowWindow(start, end)})
	}
	return s, err
}

func (l *evidenceFlowLedger) keepWide(lab AddressLabel) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, seen := l.wide[lab.Address]; !seen {
		l.wide[lab.Address] = lab
	}
}

func (l *evidenceFlowLedger) target(addr string, start, end time.Time) (flowStop, error) {
	key := flowTargetKey(addr, start, end)
	l.mu.Lock()
	s, ok := l.targets[key]
	l.mu.Unlock()
	if ok {
		return s, nil
	}
	if l.hot[addr] {
		l.mu.Lock()
		lab, ok := l.labels[addr]
		l.mu.Unlock()
		if ok {
			s = labelStop(lab)
		} else {
			s = l.hotLabel(addr, start, end)
		}
	} else if l.busy[addr] {
		l.keepWide(AddressLabel{Chain: apiMainnet, Address: addr, Name: "busy wallet", Kind: labelBusyWallet, Source: flowBusyMeasured, Evidence: "senders " + flowWindow(start, end)})
		s = flowStop{Class: flowBusyWallet}
	}
	l.mu.Lock()
	l.targets[key] = s
	l.mu.Unlock()
	return s, nil
}

func (l *evidenceFlowLedger) ibcDestination(e flowEvent) string {
	if c := l.channelChain(detailValue(e.Detail, "packet_src_port"), detailValue(e.Detail, "packet_src_channel")); c != "" {
		return c
	}
	return "unknown channel"
}

func (l *evidenceFlowLedger) channelChain(port, channel string) string {
	if port == "" || channel == "" {
		return ""
	}
	v := l.chains[channel]
	if v == "" {
		v = channel
	}
	l.mu.Lock()
	l.chans[port+"/"+channel] = v
	l.mu.Unlock()
	return v
}

func (l *evidenceFlowLedger) madeLabels() []flowSavedLabel {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []flowSavedLabel
	for a := range l.made {
		out = append(out, flowSavedLabel{Label: l.labels[a]})
	}
	for _, lab := range l.wide {
		out = append(out, flowSavedLabel{Label: lab, Wide: true})
	}
	sort.Slice(out, func(i, j int) bool { return flowLabelKey(out[i]) < flowLabelKey(out[j]) })
	return out
}

func (l *evidenceFlowLedger) probesOver(start, end time.Time) []flowSavedProbe {
	suffix := "|" + start.Format(time.RFC3339) + "|" + end.Format(time.RFC3339)
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []flowSavedProbe
	for k, p := range l.probes {
		if strings.HasSuffix(k, suffix) {
			out = append(out, p)
		}
	}
	return out
}

func (l *evidenceFlowLedger) sharedEvidence() bool { return l.shared }

func (l *evidenceFlowLedger) evidenceSnapshot() func() {
	l.mu.Lock()
	labels, made, wide, chans, targets, probes := cloneMap(l.labels), cloneMap(l.made), cloneMap(l.wide), cloneMap(l.chans), cloneMap(l.targets), cloneMap(l.probes)
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.labels, l.made, l.wide, l.chans, l.targets = refill(l.labels, labels), refill(l.made, made), refill(l.wide, wide), refill(l.chans, chans), refill(l.targets, targets)
		l.probes = refill(l.probes, probes)
	}
}

// evidenceDocument is the evidence a stored version of tr keeps, as the
// database loader assembles it, in JSON.
func (l *evidenceFlowLedger) evidenceDocument(t *testing.T, tr *flowTrace) string {
	t.Helper()
	l.mu.Lock()
	ev := CommissionFlowEvidence{Channels: map[string]string{}}
	// The run's clock names when a label was made (evidenceLabel), so the
	// document leaves the loader's clock out.
	for _, lab := range l.labels {
		lab.CreatedAt = time.Time{}
		ev.Labels = append(ev.Labels, lab)
	}
	for _, lab := range l.wide {
		lab.CreatedAt = time.Time{}
		ev.Labels = append(ev.Labels, lab)
	}
	for k, v := range l.chans {
		ev.Channels[k] = v
	}
	l.mu.Unlock()
	sort.Slice(ev.Labels, func(i, j int) bool {
		if ev.Labels[i].Address != ev.Labels[j].Address {
			return ev.Labels[i].Address < ev.Labels[j].Address
		}
		return ev.Labels[i].Kind < ev.Labels[j].Kind
	})
	ev.Stops = commissionFlowStopEvidence(tr.Stops)
	day := tr.AsOf.AddDate(0, 0, -1)
	for _, w := range tr.order {
		ev.Wallets = append(ev.Wallets, commissionFlowWalletEvidence(w, flowHoldings{Liquid: decimal.Zero}, day))
	}
	b, err := json.MarshalIndent(ev, "", " ")
	require.NoError(t, err)
	return string(b)
}

// evidenceTestLedger is the staking ledger with every IBC send naming its
// channel, one followed wallet the hot-wallet rule stops, a wallet whose one
// receiver is a busy wallet, and a wide distributor.
func evidenceTestLedger(seed int64, days int) (*evidenceFlowLedger, []string) {
	f, group := stakingFlowLedger(seed, days)
	n := 0
	for a, rows := range f.rows {
		for i := range rows {
			if rows[i].Category == flowCatIBCOut {
				// Channel 0 is only crossed in the first 20 days, so a resume
				// past them never meets it again.
				ch := fmt.Sprintf("channel-%d", 1+n%3)
				if rows[i].Key.Time.Before(flowTestStart.AddDate(0, 0, 20)) {
					ch = "channel-0"
				}
				rows[i].Detail = fmt.Sprintf(`{"packet_src_port":"transfer","packet_src_channel":%q}`, ch)
				n++
			}
		}
		f.rows[a] = rows
	}
	// Each receiver sends over IBC in the first days too.
	for i, r := range group {
		k := flowAt(3+i, 7)
		ch := "channel-0"
		f.rows[r] = append(f.rows[r], flowEvent{Key: k, Category: flowCatIBCOut, Dir: apiOut, Amount: amt(1), From: r, Detail: fmt.Sprintf(`{"packet_src_port":"transfer","packet_src_channel":%q}`, ch)})
		sortFlowEvents(f.rows[r])
	}
	f.wide["cosmos1w5"] = true
	return &evidenceFlowLedger{fakeFlowLedger: f,
		chains:    map[string]string{"channel-0": "osmosis-1", "channel-1": "neutron-1", "channel-2": "noble-1"},
		hot:       map[string]bool{"cosmos1w6": true},
		receiver:  map[string]string{"cosmos1w2": "cosmos1sink", "cosmos1w4": "cosmos1plain"},
		busy:      map[string]bool{"cosmos1sink": true},
		soleUntil: map[string]time.Time{},
	}, group
}

func activeBetween(l *fakeFlowLedger, start, end time.Time) func(string) bool {
	active := map[string]bool{}
	for a, rows := range l.rows {
		for _, e := range rows {
			if !e.Key.Time.Before(start) && e.Key.Time.Before(end) {
				active[a] = true
			}
		}
	}
	return func(a string) bool { return active[a] }
}

// A resumed trace keeps the same evidence document as a full trace to the
// same as-of: the channels the saved days' sends crossed, and the labels the
// saved decisions made, named for the new window.
func TestFlowResumeEvidenceEqualsFullTrace(t *testing.T) {
	seen := map[string]int{}
	for seed := int64(1); seed <= 12; seed++ {
		base, group := evidenceTestLedger(seed, 60)
		end := flowTestStart.AddDate(0, 0, 60)
		fullLoad := base.fresh()
		full := newFlowTrace(flowTestValidator, flowTestStart, end, fullLoad)
		require.NoError(t, full.run(group))
		want := fullLoad.evidenceDocument(t, full)
		for _, k := range []string{`"transfer/channel-0": "osmosis-1"`, `"Kind": "busy_wallet"`, `"Kind": "wide_distributor"`, `"Kind": "exchange_like"`} {
			if strings.Contains(want, k) {
				seen[k]++
			}
		}
		for _, cutDay := range []int{10, 30, 59} {
			cut := flowTestStart.AddDate(0, 0, cutDay)
			for name, active := range map[string]func(string) bool{"every": everyAddress, "rows": activeBetween(base.fakeFlowLedger, cut, end)} {
				first := newFlowTrace(flowTestValidator, flowTestStart, cut, base.fresh())
				first.keepOpen = true
				require.NoError(t, first.run(group))
				var buf bytes.Buffer
				_, err := first.writeState(&buf)
				require.NoError(t, err)
				load := base.fresh()
				tr, err := readFlowState(&buf, load)
				require.NoError(t, err)
				tr.keepOpen = true
				_, err = tr.resume(end, group, active)
				require.NoError(t, err, "seed %d cut %d %s", seed, cutDay, name)
				require.Equal(t, flowTraceSummary(full), flowTraceSummary(tr), "seed %d cut %d %s", seed, cutDay, name)
				require.Equal(t, want, load.evidenceDocument(t, tr), "seed %d cut %d %s", seed, cutDay, name)

				// The resumed trace keeps its evidence for the next day too.
				buf.Reset()
				_, err = tr.writeState(&buf)
				require.NoError(t, err)
				again, err := readFlowState(&buf, base.fresh())
				require.NoError(t, err)
				require.Equal(t, full.channels, again.channelsFromSaved(), "seed %d cut %d %s", seed, cutDay, name)
			}
		}
	}
	// The ledgers cover a channel crossed only in the early days and every
	// kind of label a trace makes.
	require.Len(t, seen, 4, "%v", seen)
	require.Equal(t, 12, seen[`"transfer/channel-0": "osmosis-1"`])
}

// A resume decides again only the labelled wallets whose decision may
// change, and names every other label for the new window without deciding
// it. A hot wallet with no rows in the new days whose sender moved in them
// measures a different count over the longer window, and so does a hot
// receiver a quiet parent classified; both are made again. A hot wallet
// whose senders stayed quiet keeps its count with the window moved.
func TestFlowResumeRelabelsOnlyUnchangedDecisions(t *testing.T) {
	const hot, quiet, parent, hot2, feeder, feeder2 = "cosmos1hot", "cosmos1quiet", "cosmos1parent", "cosmos1hot2", "cosmos1feeder", "cosmos1feeder2"
	f := newFakeFlowLedger()
	f.commission(flowAt(0, 5), flowTestReceiver, 500)
	f.send(flowAt(1, 10), flowTestReceiver, hot, 100)
	f.send(flowAt(1, 11), flowTestReceiver, quiet, 50)
	f.send(flowAt(2, 10), flowTestReceiver, parent, 60)
	f.send(flowAt(3, 10), feeder, hot, 5)
	f.send(flowAt(3, 11), feeder2, hot2, 5)
	f.send(flowAt(3, 12), "cosmos1quietfeeder", quiet, 5)
	// The feeders move again after the cut; the hot wallets do not.
	f.send(flowAt(15, 10), feeder, "cosmos1elsewhere", 1)
	f.send(flowAt(15, 11), feeder2, "cosmos1elsewhere", 1)
	cut, end := flowTestStart.AddDate(0, 0, 10), flowTestStart.AddDate(0, 0, 20)
	for _, blind := range []bool{false, true} {
		base := &evidenceFlowLedger{fakeFlowLedger: f, chains: map[string]string{},
			hot:      map[string]bool{hot: true, quiet: true, hot2: true},
			receiver: map[string]string{parent: hot2}, busy: map[string]bool{}, soleUntil: map[string]time.Time{}, receiverBlind: blind}
		fullLoad := base.fresh()
		full := newFlowTrace(flowTestValidator, flowTestStart, end, fullLoad)
		require.NoError(t, full.run([]string{flowTestReceiver}))
		want := fullLoad.evidenceDocument(t, full)

		firstLoad := base.fresh()
		first := newFlowTrace(flowTestValidator, flowTestStart, cut, firstLoad)
		first.keepOpen = true
		require.NoError(t, first.run([]string{flowTestReceiver}))
		// The two hot wallets' counts change over the longer window; the
		// quiet one's does not.
		moved := func(a string) string {
			return strings.Replace(firstLoad.labels[a].Evidence, flowWindow(flowTestStart, cut), flowWindow(flowTestStart, end), 1)
		}
		require.NotEqual(t, fullLoad.labels[hot].Evidence, moved(hot))
		require.NotEqual(t, fullLoad.labels[hot2].Evidence, moved(hot2))
		require.Equal(t, fullLoad.labels[quiet].Evidence, moved(quiet))
		var buf bytes.Buffer
		_, err := first.writeState(&buf)
		require.NoError(t, err)
		load := base.fresh()
		tr, err := readFlowState(&buf, load)
		require.NoError(t, err)
		tr.keepOpen = true
		before := time.Now().UTC()
		_, err = tr.resume(end, []string{flowTestReceiver}, activeBetween(f, cut, end))
		require.NoError(t, err, "blind %v", blind)
		require.Equal(t, flowTraceSummary(full), flowTraceSummary(tr), "blind %v", blind)
		require.Equal(t, want, load.evidenceDocument(t, tr), "blind %v", blind)
		require.Contains(t, load.decided, hot)
		require.Contains(t, load.decided, parent, "a parent whose hot receiver changed is decided again")
		require.NotContains(t, load.decided, quiet, "a quiet hot wallet keeps its label without a decision")
		require.False(t, load.labels[quiet].CreatedAt.Before(before), "a kept label is made by this run")
	}
}

// A state from a build that kept every probe ever made decides each probing
// parent again once, since a saved probe may name a receiver the parent no
// longer classifies; the state it writes holds only current probes.
func TestFlowResumeDecidesParentsOfOlderProbes(t *testing.T) {
	const quiet, parent, hot2 = "cosmos1quiet", "cosmos1parent", "cosmos1hot2"
	f := newFakeFlowLedger()
	f.commission(flowAt(0, 5), flowTestReceiver, 500)
	f.send(flowAt(1, 11), flowTestReceiver, quiet, 50)
	f.send(flowAt(2, 10), flowTestReceiver, parent, 60)
	f.send(flowAt(3, 11), "cosmos1feeder2", hot2, 5)
	f.send(flowAt(15, 10), "cosmos1other", "cosmos1elsewhere", 1)
	cut, end := flowTestStart.AddDate(0, 0, 10), flowTestStart.AddDate(0, 0, 20)
	base := &evidenceFlowLedger{fakeFlowLedger: f, chains: map[string]string{},
		hot:      map[string]bool{quiet: true, hot2: true},
		receiver: map[string]string{parent: hot2}, busy: map[string]bool{}, soleUntil: map[string]time.Time{}}
	fullLoad := base.fresh()
	full := newFlowTrace(flowTestValidator, flowTestStart, end, fullLoad)
	require.NoError(t, full.run([]string{flowTestReceiver}))
	want := fullLoad.evidenceDocument(t, full)
	first := newFlowTrace(flowTestValidator, flowTestStart, cut, base.fresh())
	first.keepOpen = true
	require.NoError(t, first.run([]string{flowTestReceiver}))
	var buf bytes.Buffer
	_, err := first.writeState(&buf)
	require.NoError(t, err)
	for _, stale := range []bool{false, true} {
		load := base.fresh()
		tr, err := readFlowState(bytes.NewReader(buf.Bytes()), load)
		require.NoError(t, err)
		require.False(t, tr.probesStale, "a state this build writes has current probes")
		tr.probesStale = stale
		tr.keepOpen = true
		_, err = tr.resume(end, []string{flowTestReceiver}, activeBetween(f, cut, end))
		require.NoError(t, err)
		require.Equal(t, want, load.evidenceDocument(t, tr), "stale %v", stale)
		if stale {
			require.Contains(t, load.decided, parent)
		} else {
			require.NotContains(t, load.decided, parent)
		}
		require.NotContains(t, load.decided, quiet)
	}
}

func (t *flowTrace) channelsFromSaved() map[[2]string]bool {
	out := map[[2]string]bool{}
	for _, c := range t.savedChannels {
		out[[2]string{c.Port, c.Channel}] = true
	}
	return out
}

func TestFlowResumeEvidenceRefusals(t *testing.T) {
	base, group := evidenceTestLedger(4, 60)
	cut, end := flowTestStart.AddDate(0, 0, 40), flowTestStart.AddDate(0, 0, 60)
	first := newFlowTrace(flowTestValidator, flowTestStart, cut, base.fresh())
	first.keepOpen = true
	require.NoError(t, first.run(group))
	var buf bytes.Buffer
	_, err := first.writeState(&buf)
	require.NoError(t, err)
	resume := func() error {
		tr, err := readFlowState(bytes.NewReader(buf.Bytes()), base.fresh())
		require.NoError(t, err)
		_, err = tr.resume(end, group, everyAddress)
		return err
	}
	require.NoError(t, resume())

	// A channel the saved days crossed now resolves to another chain.
	base.chains["channel-0"] = "juno-1"
	err = resume()
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	require.Contains(t, err.Error(), "IBC channel's chain changed")
	base.chains["channel-0"] = "osmosis-1"

	// A receiver the saved trace labelled busy no longer is.
	delete(base.busy, "cosmos1sink")
	err = resume()
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	require.Contains(t, err.Error(), "label the saved trace made changed")
	base.busy["cosmos1sink"] = true
	require.NoError(t, resume())

	// The wallet that paid only the busy receiver before the cut pays others
	// after it, so a full trace never classifies that receiver and never
	// labels it. The resume must not keep the label.
	base.soleUntil["cosmos1w2"] = cut
	fullLoad := base.fresh()
	full := newFlowTrace(flowTestValidator, flowTestStart, end, fullLoad)
	require.NoError(t, full.run(group))
	require.NotContains(t, fullLoad.evidenceDocument(t, full), `"busy_wallet"`)
	err = resume()
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	require.Contains(t, err.Error(), "label the saved trace made changed")
	delete(base.soleUntil, "cosmos1w2")

	// Labels another trace shares cannot be told apart from this trace's.
	base.shared = true
	err = resume()
	require.True(t, errors.Is(err, errFlowResumeRefused), "%v", err)
	require.Contains(t, err.Error(), "shared with other traces")
	base.shared = false
	require.NoError(t, resume())
}

// A refused resume's double-sign reads go with its other evidence: the
// receipts it added and the slash windows it cached, so the full trace reads
// them again and keeps its own receipts.
func TestFlowRefusedResumeRestoresSlashEvidence(t *testing.T) {
	from, mid, prior := time.Unix(0, 0), time.Unix(50, 0), time.Unix(100, 0)
	before := []flowEvent{{}}
	l := &dbFlowLoader{mu: &sync.Mutex{}, slashReceipts: []FlowArchiveReceipt{{Address: flowSlashReceiptAddress, Height: 10}}, slashed: map[[2]time.Time][]flowEvent{{from, mid}: before}}
	shared := l.slashed
	restore := l.evidenceSnapshot()
	l.slashReceipts = append(l.slashReceipts, FlowArchiveReceipt{Address: flowSlashReceiptAddress, Height: 20})
	l.slashed[[2]time.Time{mid, prior}] = nil
	restore()
	require.Equal(t, []FlowArchiveReceipt{{Address: flowSlashReceiptAddress, Height: 10}}, l.slashReceipts)
	require.Equal(t, map[[2]time.Time][]flowEvent{{from, mid}: before}, l.slashed)
	require.Len(t, shared, 1)
}

// Each trace of a private run gets its own evidence maps and the run's label
// clock, so a label it makes carries the run's as-of, not the wall clock.
func TestPrivateProjectionTraceOwnsEvidence(t *testing.T) {
	since, at := time.Date(2026, 12, 11, 8, 30, 0, 0, time.UTC), time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	s := &Server{commissionSourceCorrections: &CommissionSourceCorrections{}}
	base := &dbFlowLoader{s: s, mu: &sync.Mutex{}, labels: map[string]AddressLabel{}, chans: map[string]string{}, private: true, labelsSince: since, labelsAt: at}
	require.True(t, base.sharedEvidence())
	_, l := s.privateProjectionTrace(base)
	require.False(t, l.sharedEvidence())
	require.Equal(t, since, l.labelsSince)
	require.Equal(t, at, l.labelsAt)
	l.keepMade(AddressLabel{Chain: apiMainnet, Address: "cosmos1made", Kind: labelExchangeLike, Source: flowHotHeuristic, CreatedAt: since.Add(time.Minute)})
	ev := l.evidence()
	require.Len(t, ev.Labels, 1)
	require.Equal(t, at, ev.Labels[0].CreatedAt)
	require.Empty(t, base.madeLabels())
}

// A state saved before v3 has no channels or labels; it is refused as a
// schema change, never read as a trace with none.
func TestFlowStateRefusesV2(t *testing.T) {
	base, group := evidenceTestLedger(5, 30)
	tr := newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, 20), base.fresh())
	tr.keepOpen = true
	require.NoError(t, tr.run(group))
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	enc := gob.NewEncoder(z)
	hdr := flowStateHeader{Schema: "commission-flow-trace-state-v2", Validator: tr.Validator, From: tr.From, AsOf: tr.AsOf, Group: tr.group, Fates: tr.openFates}
	require.NoError(t, enc.Encode(&hdr))
	require.NoError(t, z.Close())
	_, err := readFlowState(bytes.NewReader(buf.Bytes()), base.fresh())
	require.ErrorIs(t, err, errFlowStateSchema)

	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	st, err := newFlowStateStore(nil, apiMainnet, dir, "sha256:b", "rules", nil, time.Time{})
	require.NoError(t, err)
	st.history = func(flowHistoryMarks, time.Time, time.Time) (string, error) { return "", nil }
	tr.stateTag = flowStateTag{Build: "sha256:b", Rules: "rules"}
	tmp, _, err := st.stage(tr)
	require.NoError(t, err)
	require.NoError(t, st.commit(tr, tmp))
	path, _, err := st.latest(flowTestValidator, flowTestStart.AddDate(0, 0, 30))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))
	ev := CommissionFlowResumeEvidence{}
	got, err := st.resumeTrace(newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, 30), base.fresh()), group, &ev)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, "saved trace schema changed", ev.Refused)
	require.Empty(t, ev.PriorSHA256, "a refused schema leaves the trace to run in full")
}

// Archive receipts are listed in one order whatever order the reads
// finished in.
func TestArchiveReceiptsSorted(t *testing.T) {
	rs := []FlowArchiveReceipt{
		{Address: "b", Height: 2, Method: "block"}, {Address: "a", Height: 9, Method: "block"},
		{Address: "a", Height: 3, Method: "abci_query", QueryPath: "/q"}, {Address: "a", Height: 3, Method: "abci_query", QueryPath: "/p"},
		{Address: "a", Height: 3, Method: "block", Reused: true}, {Address: "a", Height: 3, Method: "block"},
	}
	want := []FlowArchiveReceipt{rs[3], rs[2], rs[5], rs[4], rs[1], rs[0]}
	for i := 0; i < 20; i++ {
		got := append([]FlowArchiveReceipt(nil), rs...)
		r := rand.New(rand.NewSource(int64(i)))
		r.Shuffle(len(got), func(a, b int) { got[a], got[b] = got[b], got[a] })
		sortArchiveReceipts(got)
		require.Equal(t, want, got)
	}
}

// Which wallet's read of a shared block was the fetch depends on timing; the
// evidence names it by order so the document does not.
func TestArchiveReuseCanonical(t *testing.T) {
	read := FlowArchiveReceipt{Height: 7, Method: "block", SHA256: "h"}
	at := func(addr string, reused bool) FlowArchiveReceipt {
		r := read
		r.Address, r.Reused = addr, reused
		return r
	}
	for _, c := range []struct{ in, want []FlowArchiveReceipt }{
		{[]FlowArchiveReceipt{at("b", false), at("a", true), at("c", true)}, []FlowArchiveReceipt{at("a", false), at("b", true), at("c", true)}},
		{[]FlowArchiveReceipt{at("c", false), at("a", true), at("b", false)}, []FlowArchiveReceipt{at("a", false), at("b", false), at("c", true)}},
	} {
		canonicalReuse(c.in)
		sortArchiveReceipts(c.in)
		require.Equal(t, c.want, c.in)
	}
}
