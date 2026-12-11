package taxapi

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type meterLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *meterLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *meterLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// A metered resume names every phase it passed through, in order, and gives
// the same trace as an unmetered one.
func TestFlowResumeMeterPhases(t *testing.T) {
	l, group := randomFlowLedger(3, 300)
	end := flowTestStart.AddDate(0, 0, 80)
	full := newFlowTrace(flowTestValidator, flowTestStart, end, l)
	require.NoError(t, full.run(group))
	first := newFlowTrace(flowTestValidator, flowTestStart, flowTestStart.AddDate(0, 0, 45), l)
	first.keepOpen = true
	require.NoError(t, first.run(group))
	var buf bytes.Buffer
	_, err := first.writeState(&buf)
	require.NoError(t, err)
	got, err := readFlowState(&buf, l)
	require.NoError(t, err)
	log := &meterLog{}
	got.meter = newFlowResumeMeter(log.logf, 0)
	_, err = got.resume(end, group, everyAddress)
	require.NoError(t, err)
	got.meter.end("finished")
	got.meter.end("finished")
	require.Equal(t, flowTraceSummary(full), flowTraceSummary(got))
	lines := log.all()
	require.Len(t, lines, 1, "one summary line, once")
	want := []string{"recheck_stops", "distributors", "evidence", "openings", "new_slashes", "correction_receipts", "drain"}
	at := 0
	for _, phase := range want {
		i := strings.Index(lines[0][at:], phase+" ")
		require.GreaterOrEqual(t, i, 0, "phase %s missing or out of order in %q", phase, lines[0])
		at += i
	}
	require.True(t, strings.HasPrefix(lines[0], "commission resume finished in "), lines[0])
}

// The periodic line says the phase and how far through it the run is.
func TestFlowResumeMeterTicks(t *testing.T) {
	log := &meterLog{}
	m := newFlowResumeMeter(log.logf, 10*time.Millisecond)
	m.begin("openings", 5)
	m.step()
	m.step()
	require.Eventually(t, func() bool {
		for _, l := range log.all() {
			if strings.HasPrefix(l, "commission resume progress: openings 2 of 5, phase ") {
				return true
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)
	m.begin("drain", 0)
	m.set(1200)
	require.Eventually(t, func() bool {
		for _, l := range log.all() {
			if strings.HasPrefix(l, "commission resume progress: drain 1200, phase ") {
				return true
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)
	m.end("finished")
	lines := log.all()
	require.Regexp(t, `^commission resume finished in \d+s: openings \d+s, drain \d+s$`, lines[len(lines)-1])
	var nilMeter *flowResumeMeter
	nilMeter.begin("x", 1)
	nilMeter.step()
	nilMeter.set(1)
	nilMeter.end("finished")
	require.Nil(t, newFlowResumeMeter(nil, time.Second))
}
