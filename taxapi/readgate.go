package taxapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
)

// DefaultReportReadRows is how many event and fee rows the reports, forms and
// exports of one process hold in memory together. It is what the largest
// single report may hold (DefaultReportRowCap times reportRowsPerCap), which
// was measured to fit the API pod.
const DefaultReportReadRows = DefaultReportRowCap * reportRowsPerCap

const (
	// historyRowsFor is how long a wallet's row count is reused.
	historyRowsFor = 10 * time.Minute
	// historyRowsKept bounds the remembered counts.
	historyRowsKept = 10000
	// readGateWait is how long a read waits for its turn. It is under the
	// website's own limits, so the wait ends with an answer that says why.
	readGateWait = 150 * time.Second
)

// errReadsBusy answers a read whose turn did not come.
var errReadsBusy = errors.New("the tax service is busy with other large reports; retry in a minute")

// readGate lets the heavy history reads of a process in by the rows they
// hold: reads that fit together run together, the others wait in order. A
// wallet of up to reportSmallRows never waits. Its zero value is ready to use.
type readGate struct {
	once  sync.Once
	limit int64
	rows  *semaphore.Weighted

	mu     sync.Mutex
	counts map[string]historyRowCount

	waiting, running, held, refused atomic.Int64
}

type historyRowCount struct {
	rows int64
	at   time.Time
}

// SetReportReadRows sets how many rows the heavy reads hold together. It must
// be called before the server serves; zero or less keeps
// DefaultReportReadRows.
func (s *Server) SetReportReadRows(n int64) { s.reads.limit = n }

func (g *readGate) budget() int64 {
	g.once.Do(func() {
		if g.limit <= 0 {
			g.limit = DefaultReportReadRows
		}
		g.rows = semaphore.NewWeighted(g.limit)
	})
	return g.limit
}

// enter waits for room for rows more and returns what gives it back. A read
// larger than the whole budget runs alone.
func (g *readGate) enter(ctx context.Context, rows int64) (func(), error) {
	if rows <= reportSmallRows {
		return func() {}, nil
	}
	rows = min(rows, g.budget())
	g.waiting.Add(1)
	err := g.rows.Acquire(ctx, rows)
	g.waiting.Add(-1)
	if err != nil {
		return nil, err
	}
	g.running.Add(1)
	g.held.Add(rows)
	return func() {
		g.running.Add(-1)
		g.held.Add(-rows)
		g.rows.Release(rows)
	}, nil
}

// rowsOf is a wallet's row count, counted at most once per historyRowsFor.
func (g *readGate) rowsOf(addr string, count func(string) (int64, error)) (int64, error) {
	g.mu.Lock()
	known, ok := g.counts[addr]
	g.mu.Unlock()
	if ok && time.Since(known.at) < historyRowsFor {
		return known.rows, nil
	}
	n, err := count(addr)
	if err != nil {
		return 0, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.counts == nil || len(g.counts) >= historyRowsKept {
		g.counts = map[string]historyRowCount{}
	}
	g.counts[addr] = historyRowCount{rows: n, at: time.Now()}
	return n, nil
}

// gated holds a handler that reads whole wallet histories until there is room
// for the wallets it names.
func (s *Server) gated(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := s.historyRows(requestWallets(r))
		if err != nil {
			writeTaxError(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), readGateWait)
		leave, err := s.reads.enter(ctx, rows)
		cancel()
		if err != nil {
			s.reads.refused.Add(1)
			writeTaxError(w, errReadsBusy)
			return
		}
		defer leave()
		next(w, r)
	}
}

// requestWallets is every wallet a request names, once each.
func requestWallets(r *http.Request) []string {
	q := r.URL.Query()
	var all []string
	for _, name := range []string{apiAddresses, apiAddress, apiWallets} {
		all = append(all, splitNonEmpty(strings.Join(q[name], ","), ",")...)
	}
	return normalizedWalletScope(all)
}

func (g *readGate) write(w io.Writer) {
	writeGauge(w, "tax_heavy_reads_running", "Large wallet history reads running.", g.running.Load())
	writeGauge(w, "tax_heavy_reads_waiting", "Large wallet history reads waiting for room.", g.waiting.Load())
	writeGauge(w, "tax_heavy_read_rows", "Event and fee rows of the running large reads.", g.held.Load())
	fmt.Fprintf(w, "# HELP tax_heavy_reads_refused_total Large reads whose turn did not come in time, or whose caller left while waiting.\n# TYPE tax_heavy_reads_refused_total counter\ntax_heavy_reads_refused_total %d\n", g.refused.Load())
}
