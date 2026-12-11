package taxapi

import (
	"fmt"
	"sync"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// A saved stop decision about an address with no rows in the new days can
// still come out differently over the longer window, because some rules read
// other addresses' rows:
//
//   - the hot-wallet and deposit-sweep rules count which of an address's
//     senders pass everything they receive on to it, which reads each
//     sender's own rows;
//   - the deposit-address rule asks how its one receiver is classified,
//     which reads the receiver's rows and, through the rules above, its
//     senders' rows.
//
// flowStopDependencies says whether any of those other addresses has rows in
// the new days, so resume decides that address again.
type flowStopDependencies interface {
	// stopDependsOnActive is whether addr's decision over [from, prior)
	// may read rows of an address active names, other than addr itself.
	// active names the addresses with rows in [prior, asOf); set names
	// that set and the labels, so an answer is shared only between calls
	// that read the same ones.
	stopDependsOnActive(addr string, from, prior, asOf time.Time, active func(string) bool, set string) (bool, error)
}

// flowRecheckSlots is how many decisions resume may make at once.
type flowRecheckSlots interface {
	prefetchSlots() int
}

// staticLabel is whether addr's decision is its label from the run's start,
// which no row changes. Inferred exchange-like labels are made during runs
// and are not static. operator is whether that label names a validator's
// operator account, which the hot-wallet and deposit rules skip.
func (l *dbFlowLoader) staticLabel(addr string) (static, operator bool) {
	if l.state == nil || l.state.labels == nil {
		return false, false
	}
	lab, ok := l.state.labels[addr]
	return ok && lab.Kind != labelValidatorOperator, ok && lab.Kind == labelValidatorOperator
}

// stopDependsOnActive follows classify's rule order for an address with no
// rows in the new days. Every read it makes of addr, or of addr's one
// receiver when that receiver has none either, is the read classify made
// for the saved trace, so a rule those reads rule out stays ruled out over
// the longer window. It answers true only when a rule that can still decide
// reads rows of an address active names. The answer is the same for every
// validator in a run, so the run's shared reads keep it.
func (l *dbFlowLoader) stopDependsOnActive(addr string, from, prior, asOf time.Time, active func(string) bool, set string) (bool, error) {
	if l.s.flowShared == nil {
		return l.readStopDependsOnActive(addr, from, prior, active, set)
	}
	n, err := l.s.sharedCount(flowSharedKey{kind: flowSharedDepends, addr: addr, start: from, end: prior, until: asOf.UTC(), set: set}, func() (int64, error) {
		dep, err := l.readStopDependsOnActive(addr, from, prior, active, set)
		if dep {
			return 1, err
		}
		return 0, err
	})
	return n == 1, err
}

// readStopDependsOnActive reads each answer about an address's own rows
// through the loader's stop facts, so a resume from a state that kept them
// reads only whether a sender is active.
func (l *dbFlowLoader) readStopDependsOnActive(addr string, from, prior time.Time, active func(string) bool, set string) (bool, error) {
	if static, _ := l.staticLabel(addr); static || contractAddress(addr) {
		return false, nil
	}
	_, operator := l.staticLabel(addr)
	fixed, heavy, err := l.ownRules(addr, from, prior)
	if err != nil || fixed {
		return false, err
	}
	if heavy {
		// The deposit-sweep rule reads its senders' rows; the distributor
		// rule after it reads addr's own.
		return l.anySenderActiveOnce(addr, from, prior, active, set)
	}
	if operator {
		return false, nil
	}
	if dep, err := l.hotDependsOnActive(addr, from, prior, active, set); err != nil || dep {
		return dep, err
	}
	// The deposit-address rule: addr's one receiver and addr's own rows
	// decide everything but how that receiver is classified. The receiver
	// is asked first: the pass-through test only matters when it can.
	to, err := l.factReceiver(addr, from, prior)
	if err != nil || to == "" {
		return false, err
	}
	if !active(to) {
		// The receiver is classified without the deposit rule, and only a
		// hot-wallet answer makes addr a deposit address.
		if static, op := l.staticLabel(to); static || op || contractAddress(to) {
			return false, nil
		}
		fixed, heavy, err = l.ownRules(to, from, prior)
		if err != nil || fixed || heavy {
			return false, err
		}
		if dep, err := l.hotDependsOnActive(to, from, prior, active, set); err != nil || !dep {
			return false, err
		}
	}
	return l.factPass(addr, to, from, prior)
}

// ownRules reads the rules ahead of the hot-wallet rule that read only
// addr's own rows: fixed is whether the memo-deposit rule decides it, heavy
// whether it is over the busy cutoff.
func (l *dbFlowLoader) ownRules(addr string, from, prior time.Time) (fixed, heavy bool, err error) {
	n, err := l.factMemo(addr, from, prior, func() (int, error) {
		return flowRead(func() (int, error) { return l.s.memoDepositSenders(addr, prior) })
	})
	if err != nil || n >= flowMemoMinSenders {
		return err == nil, false, err
	}
	rows, err := l.rowsFact(addr, from, prior)
	if err != nil {
		return false, false, err
	}
	return false, rows > ledgerHeavyRows, nil
}

func (l *dbFlowLoader) rowsFact(addr string, from, prior time.Time) (int64, error) {
	return l.factRows(addr, from, prior, func() (int64, error) {
		return flowRead(func() (int64, error) { return l.s.walletRowsBefore(addr, ledgerHeavyRows, prior) })
	})
}

// hotDependsOnActive is whether the hot-wallet rule can still decide addr
// and reads an active sender's rows.
func (l *dbFlowLoader) hotDependsOnActive(addr string, from, prior time.Time, active func(string) bool, set string) (bool, error) {
	rows, err := l.rowsFact(addr, from, prior)
	if err != nil || rows < flowHotMinSenders {
		return false, err
	}
	n, err := l.factHotSenders(addr, from, prior)
	if err != nil || n < flowHotMinSenders {
		return false, err
	}
	staked, err := l.factStaked(addr, from, prior)
	if err != nil || staked {
		return false, err
	}
	return l.anySenderActiveOnce(addr, from, prior, active, set)
}

// anySenderActive is whether any wallet that sent addr the native coin in
// [start, end), as the sweep rule counts senders, is named by active.
func (s *Server) anySenderActive(addr string, start, end time.Time, active func(string) bool) (bool, error) {
	rows, err := s.db.Raw(`
SELECT DISTINCT from_addr FROM taxable_events
WHERE to_addr = @addr AND category || '' = @transfer AND denom = @denom AND from_addr <> '' AND from_addr <> @addr
	AND timestamp >= @start AND timestamp < @end AND coalesce(reward_trigger, '') <> @withdraw`,
		map[string]any{"addr": addr, "transfer": apiTransfer, "denom": s.native.Denom, "start": start, "end": end, "withdraw": tax.TriggerWithdrawAddress}).Rows()
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var from string
		if err := rows.Scan(&from); err != nil {
			return false, err
		}
		if active(from) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// flowRecheck is one saved decision resume may make again.
type flowRecheck struct {
	addr      string
	need      bool
	dependent bool
	now       flowStop
	err       error
}

// recheckStops decides again, at up to slots at once, every saved stop
// decision whose address is active or whose decision reads an active
// address's rows. It returns them in addrs' order; the caller compares.
func (t *flowTrace) recheckStops(addrs []string, asOf time.Time, active func(string) bool, prior time.Time) []flowRecheck {
	deps, _ := t.load.(flowStopDependencies)
	rowActive := active
	if t.rowActive != nil {
		rowActive = t.rowActive
	}
	slots := 1
	if s, ok := t.load.(flowRecheckSlots); ok && s.prefetchSlots() > 1 {
		slots = s.prefetchSlots()
	}
	out := make([]flowRecheck, len(addrs))
	one := func(i int) {
		defer t.meter.step()
		r := &out[i]
		r.addr = addrs[i]
		r.need = active(r.addr)
		if !r.need && deps != nil {
			if r.need, r.err = deps.stopDependsOnActive(r.addr, t.From, prior, asOf, rowActive, t.activeSet); r.err != nil {
				r.err = fmt.Errorf("commission resume dependencies: %w", r.err)
				return
			}
			r.dependent = r.need
		}
		if r.need {
			r.now, r.err = t.load.stop(r.addr, t.From, asOf)
		}
	}
	if slots == 1 {
		for i := range addrs {
			one(i)
		}
		return out
	}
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
	return out
}
