package taxapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func gateServer(limit int64, rows map[string]int64) *Server {
	s := &Server{}
	s.SetReportReadRows(limit)
	s.reads.counts = map[string]historyRowCount{}
	for addr, n := range rows {
		s.reads.counts[addr] = historyRowCount{rows: n, at: time.Now()}
	}
	return s
}

func TestReadGateLetsReadsInByRows(t *testing.T) {
	s := gateServer(100_000, nil)
	ctx := context.Background()
	first, err := s.reads.enter(ctx, 60_000)
	require.NoError(t, err)
	second, err := s.reads.enter(ctx, 40_000)
	require.NoError(t, err)

	entered := make(chan int, 3)
	leaves := make(chan func(), 3)
	for i, rows := range []int64{90_000, 10_000, 1_000_000} {
		go func() {
			leave, err := s.reads.enter(ctx, rows)
			if err == nil {
				entered <- i
				leaves <- leave
			}
		}()
		require.Eventually(t, func() bool { return s.reads.waiting.Load() == int64(i+1) }, time.Second, time.Millisecond)
	}
	small, err := s.reads.enter(ctx, reportSmallRows)
	require.NoError(t, err, "a small wallet never waits")
	small()

	second()
	select {
	case i := <-entered:
		t.Fatalf("read %d passed the one queued before it", i)
	case <-time.After(30 * time.Millisecond):
	}
	first()
	require.ElementsMatch(t, []int{0, 1}, []int{<-entered, <-entered})
	require.EqualValues(t, 100_000, s.reads.held.Load())
	(<-leaves)()
	(<-leaves)()
	require.Equal(t, 2, <-entered, "a read over the whole budget runs alone")
	(<-leaves)()
	require.Zero(t, s.reads.held.Load())
	require.Zero(t, s.reads.running.Load())
}

func TestGatedHandlerWaitsThenAnswers(t *testing.T) {
	s := gateServer(100_000, map[string]int64{"big": 80_000, "other": 80_000, "tiny": 10})
	hold := make(chan struct{})
	inside := make(chan string, 4)
	h := s.gated(func(w http.ResponseWriter, r *http.Request) {
		inside <- r.URL.RawQuery
		if r.URL.Query().Get(apiAddress) == "big" {
			<-hold
		}
		_, _ = w.Write([]byte("ok"))
	})
	call := func(ctx context.Context, query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(http.MethodGet, "/8949?"+query, nil).WithContext(ctx))
		return w
	}
	bg := context.Background()
	done := make(chan *httptest.ResponseRecorder, 2)
	go func() { done <- call(bg, "address=big") }()
	require.Equal(t, "address=big", <-inside)
	require.Equal(t, http.StatusOK, call(bg, "address=tiny").Code)
	<-inside

	gone, cancel := context.WithTimeout(bg, 20*time.Millisecond)
	defer cancel()
	busy := call(gone, "address=other&wallets=other,tiny")
	require.Equal(t, http.StatusServiceUnavailable, busy.Code)
	require.Contains(t, busy.Body.String(), errReadsBusy.Error())
	require.NotEmpty(t, busy.Header().Get("Retry-After"))

	go func() { done <- call(bg, "address=other") }()
	require.Eventually(t, func() bool { return s.reads.waiting.Load() == 1 }, time.Second, time.Millisecond)
	close(hold)
	require.Equal(t, http.StatusOK, (<-done).Code)
	require.Equal(t, http.StatusOK, (<-done).Code)

	var out bytes.Buffer
	s.writeReportMetrics(&out)
	require.Contains(t, out.String(), "tax_heavy_reads_refused_total 1\n")
	require.Contains(t, out.String(), "tax_heavy_reads_running 0\n")
	require.Contains(t, out.String(), `tax_report_builds_total{result="failed"}`)
}
