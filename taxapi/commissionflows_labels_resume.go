package taxapi

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"
)

// A new commission validator adds one derived label, its operator account,
// to the labels every trace classifies with, so the labels digest a saved
// trace carries no longer matches. Refusing every resume for that would
// retrace all validators in full each time one begins earning commission.
// An operator label changes a decision in only two places: classify skips
// the hot-wallet and deposit-address rules for the account, and so a
// deposit address whose sole receiver is the account is no longer one. A
// saved trace whose decisions used neither is what a full trace with the
// new label decides, so it may resume. Any other label difference still
// refuses.

// flowLabelsAdded is the difference between a saved trace's labels and this
// run's: the operator accounts added, or why the difference refuses.
type flowLabelsAdded struct {
	operators map[string]bool
	reason    string
}

// labelsAdded compares the label set a saved trace's digest names with this
// run's. It is read once per digest.
func (st *flowStateStore) labelsAdded(saved string) (map[string]bool, string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.added == nil {
		st.added = map[string]*flowLabelsAdded{}
	}
	if r := st.added[saved]; r != nil {
		return r.operators, r.reason
	}
	r := &flowLabelsAdded{}
	st.added[saved] = r
	r.operators, r.reason = st.compareLabels(saved)
	return r.operators, r.reason
}

func (st *flowStateStore) compareLabels(saved string) (map[string]bool, string) {
	const changed = "labels changed"
	if st.labels == nil {
		return nil, changed
	}
	b, err := os.ReadFile(st.labelsPath(saved))
	if err != nil || privateSHA(b) != saved {
		return nil, changed
	}
	var list []flowLabelEntry
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, changed
	}
	before := make(map[string]flowLabelEntry, len(list))
	for _, e := range list {
		before[e.Address] = e
	}
	for a, e := range before {
		if now, ok := st.labels[a]; !ok || now != e {
			return nil, changed
		}
	}
	added := map[string]bool{}
	for a, e := range st.labels {
		if _, ok := before[a]; ok {
			continue
		}
		if e.Kind != labelValidatorOperator || e.Source != "derived:operator-account" {
			return nil, changed
		}
		added[a] = true
	}
	return added, ""
}

// flowSoleReceiverReader reads the one wallet addr sent the native coin to
// in [start, end), the receiver the deposit-address rule classifies.
type flowSoleReceiverReader interface {
	soleReceiver(addr string, start, end time.Time) (string, error)
}

func (l *dbFlowLoader) soleReceiver(addr string, start, end time.Time) (string, error) {
	return flowRead(func() (string, error) { return l.s.soleReceiver(addr, start, end) })
}

// operatorLabelsChangeTrace says why operator labels added since tr was kept
// would change a decision it made over [from, prior), or "" when none would.
func operatorLabelsChangeTrace(tr *flowTrace, load flowLoader, added map[string]bool, from, prior time.Time) (string, error) {
	if len(added) == 0 {
		return "", nil
	}
	// A label the saved trace made, or a receiver one of its wallets
	// classified for the deposit-address rule, came from rules an operator
	// label now skips.
	for _, l := range tr.savedLabels {
		if added[l.Label.Address] {
			return "a new operator label names a wallet the saved trace labelled", nil
		}
	}
	for _, p := range tr.probes {
		if added[p.Parent] || added[p.Receiver] {
			return "a new operator label names a wallet the saved trace's deposit rule read", nil
		}
	}
	reader, _ := load.(flowSoleReceiverReader)
	addrs := make([]string, 0, len(tr.stops))
	for a := range tr.stops {
		addrs = append(addrs, a)
	}
	sort.Strings(addrs)
	for _, a := range addrs {
		s := tr.stops[a]
		if s.Class != flowExchangeLike || (s.Detail != flowHotHeuristic && s.Detail != flowDepositHeuristic) {
			continue
		}
		if added[a] {
			return "a new operator label names a wallet the saved trace inferred exchange-like", nil
		}
		if s.Detail != flowDepositHeuristic {
			continue
		}
		if reader == nil {
			return "labels changed", nil
		}
		to, err := reader.soleReceiver(a, from, prior)
		if err != nil {
			return "", fmt.Errorf("commission resume deposit receiver: %w", err)
		}
		if added[to] {
			return "a new operator label names the receiver of a deposit address the saved trace inferred", nil
		}
	}
	return "", nil
}
