package taxapi

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// flowResumeMeter logs, every interval while a saved trace is resumed and
// settled, which phase it is in and how far through that phase it is, so a
// slow phase can be told from a stuck one. When it stops it logs how long
// each phase took. It is telemetry: no wallet or validator address, never
// stored with a result. A nil meter does nothing.
type flowResumeMeter struct {
	logf    func(string, ...any)
	started time.Time
	done    atomic.Int64
	stop    chan struct{}
	wg      sync.WaitGroup

	mu      sync.Mutex
	phase   string
	total   int
	phaseAt time.Time
	took    []string
	stopped bool
}

func newFlowResumeMeter(logf func(string, ...any), every time.Duration) *flowResumeMeter {
	if logf == nil {
		return nil
	}
	m := &flowResumeMeter{logf: logf, started: time.Now(), stop: make(chan struct{})}
	m.phaseAt = m.started
	if every > 0 {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			tick := time.NewTicker(every)
			defer tick.Stop()
			for {
				select {
				case <-m.stop:
					return
				case <-tick.C:
					m.logf("%s", m.line())
				}
			}
		}()
	}
	return m
}

// begin ends the current phase and starts phase, whose work is total units
// (zero when it has no count).
func (m *flowResumeMeter) begin(phase string, total int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.endPhase(time.Now())
	m.phase, m.total, m.phaseAt = phase, total, time.Now()
	m.done.Store(0)
}

// step counts one unit of the current phase done; safe from any goroutine.
func (m *flowResumeMeter) step() {
	if m != nil {
		m.done.Add(1)
	}
}

// set records n units of the current phase done.
func (m *flowResumeMeter) set(n int) {
	if m != nil {
		m.done.Store(int64(n))
	}
}

func (m *flowResumeMeter) endPhase(now time.Time) {
	if m.phase != "" {
		m.took = append(m.took, fmt.Sprintf("%s %s", m.phase, now.Sub(m.phaseAt).Round(time.Second)))
	}
}

func (m *flowResumeMeter) line() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	count := fmt.Sprintf("%d", m.done.Load())
	if m.total > 0 {
		count = fmt.Sprintf("%d of %d", m.done.Load(), m.total)
	}
	return fmt.Sprintf("commission resume progress: %s %s, phase %s, resume %s", m.phase, count,
		now.Sub(m.phaseAt).Round(time.Second), now.Sub(m.started).Round(time.Second))
}

// end stops the meter and logs each phase's time; outcome says how it ended.
func (m *flowResumeMeter) end(outcome string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	now := time.Now()
	m.endPhase(now)
	took := strings.Join(m.took, ", ")
	m.mu.Unlock()
	close(m.stop)
	m.wg.Wait()
	m.logf("commission resume %s in %s: %s", outcome, now.Sub(m.started).Round(time.Second), took)
}
