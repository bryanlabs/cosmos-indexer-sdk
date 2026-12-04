package taxapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/shopspring/decimal"
)

// The two errors that ended rebuild batches: a node read timing out while
// awaiting headers, and while reading the body.
func TestRebuildTransientNodeTimeouts(t *testing.T) {
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer stall.Close()
	ep, err := servicehttp.New(&http.Client{Timeout: 50 * time.Millisecond}, stall.URL)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	got := ep.GetJSON("/cosmos/staking/v1beta1/validators", nil, &out)
	if got == nil {
		t.Fatal("stalled read returned no error")
	}
	wrapped := fmt.Errorf("addr: %w", fmt.Errorf("validator rates at height 34166151: %w", got))
	if !rebuildTransient(wrapped) {
		t.Errorf("header timeout %v not transient", wrapped)
	}
	if !rebuildTransient(fmt.Errorf("x: %w", context.DeadlineExceeded)) {
		t.Error("context deadline not transient")
	}
	for code, want := range map[int]bool{503: true, 504: true, 429: true, 502: true, 400: false, 404: false, 500: false} {
		if got := rebuildTransient(fmt.Errorf("r: %w", &servicehttp.StatusError{Code: code})); got != want {
			t.Errorf("status %d transient=%t, want %t", code, got, want)
		}
	}
	refused := httptest.NewServer(http.NotFoundHandler())
	origin := refused.URL
	refused.Close()
	down, err := servicehttp.New(&http.Client{Timeout: time.Second}, origin)
	if err != nil {
		t.Fatal(err)
	}
	if err := down.GetJSON("/status", nil, &out); !rebuildTransient(err) {
		t.Errorf("refused connection %v not transient", err)
	}
	badPort, err := servicehttp.New(&http.Client{Timeout: time.Second}, "http://127.0.0.1:99999")
	if err != nil {
		t.Fatal(err)
	}
	if err := badPort.GetJSON("/status", nil, &out); err == nil || rebuildTransient(err) {
		t.Errorf("misconfigured endpoint %v counted as transient", err)
	}
	if !rebuildTransient(fmt.Errorf("a: %w", nodeBehind{tip: 99, floor: 101})) {
		t.Error("node behind the rebuild tip not transient")
	}
	for _, e := range []error{errors.New("names 9 event attribute rows, too many to rebuild"), ledgerInconsistent{"missing redemption"}, ledgerUnknown{"no rate"}} {
		if rebuildTransient(e) {
			t.Errorf("%v counted as transient", e)
		}
	}
}

// A node that restarted from older state may not anchor a wallet below the
// tip the rebuild already walked from.
func TestRebuildHoldsTip(t *testing.T) {
	var g rebuildStrict
	for _, h := range []int64{100, 101, 101} {
		if err := g.holdTip(h); err != nil {
			t.Fatalf("tip %d: %v", h, err)
		}
	}
	err := g.holdTip(99)
	var behind nodeBehind
	if !errors.As(err, &behind) || behind.floor != 101 {
		t.Fatalf("tip 99 after 101: %v", err)
	}
	if err := g.holdTip(102); err != nil || g.tipFloor.Load() != 102 {
		t.Fatalf("tip 102: %v floor %d", err, g.tipFloor.Load())
	}
}

// On a rebuild's reader a fee outcome the node failed to serve fails the walk
// so it is repeated; elsewhere the outcome stays unknown, as before.
func TestRebuildFailedFeeReadIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	rpc, err := servicehttp.New(http.DefaultClient, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	node := &ledgerNode{rpc: rpc}
	rows := []ledgerFeeRow{{TxID: 7, Hash: "AB", Height: 30000000}}
	s := &Server{readOnlyLedger: true}
	got, err := s.resolveFailedFees("cosmoshub", rows, node)
	if err != nil || len(got) != 0 {
		t.Fatalf("outside a rebuild: %v %v", got, err)
	}
	s.rebuildStrict = &rebuildStrict{}
	_, err = s.resolveFailedFees("cosmoshub", rows, node)
	if err == nil || !rebuildTransient(err) {
		t.Fatalf("rebuild reader: %v", err)
	}
}

// A read the walk went on without marks the walk as failed in transport; a
// clean or merely refused read does not.
func TestRebuildNodeNotesTransientReads(t *testing.T) {
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	rest, err := servicehttp.New(http.DefaultClient, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	base := &ledgerNode{rest: rest, rpc: rest}
	var out map[string]any
	status = http.StatusServiceUnavailable
	if err := base.at("/x", nil, 5, &out); err == nil {
		t.Fatal("503 read returned no error")
	}
	wn := *base
	wn.transient = new(atomic.Int64)
	for _, c := range []int{http.StatusOK, http.StatusBadRequest, http.StatusNotFound} {
		status = c
		_ = wn.at("/x", nil, 5, &out)
		_ = wn.rpcResult("block", 5, &out)
	}
	if n := wn.transient.Load(); n != 0 {
		t.Fatalf("clean and refused reads counted %d", n)
	}
	status = http.StatusGatewayTimeout
	_ = wn.at("/x", nil, 5, &out)
	_ = wn.rpcResult("block", 5, &out)
	if n := wn.transient.Load(); n != 2 {
		t.Fatalf("504 reads counted %d, want 2", n)
	}
	if !rebuildTransient(fmt.Errorf("a: %w", walkInterrupted{2})) {
		t.Error("interrupted walk not transient")
	}
}

// Archive reads that failed in transport, and HTTP/2 streams the peer reset,
// count as transient; other archive failures and protocol errors do not.
func TestRebuildTransientArchiveAndHTTP2(t *testing.T) {
	if !rebuildTransient(fmt.Errorf("d: %w", errArchiveUnreachable)) || !errors.Is(errArchiveUnreachable, errArchiveFailed) {
		t.Error("archive transport failure")
	}
	if !rebuildTransient(fmt.Errorf("r: %w", errArchiveUnconfirmed)) || errors.Is(errArchiveUnconfirmed, errArchiveLimited) || !errors.Is(errArchiveUnconfirmed, errArchiveFailed) {
		t.Error("absence left unconfirmed by pacing")
	}
	if !rebuildTransient(fmt.Errorf("r: %w", syscall.EHOSTUNREACH)) {
		t.Error("lost route not transient")
	}
	if !rebuildTransient(fmt.Errorf("r: %w", errArchiveLimited)) {
		t.Error("archive pacing refusal not transient")
	}
	if !rebuildTransient(fmt.Errorf("r: %w", &net.DNSError{Name: "n", Err: "server misbehaving", IsTemporary: true})) {
		t.Error("temporary DNS failure not transient")
	}
	if rebuildTransient(fmt.Errorf("r: %w", &net.DNSError{Name: "n", Err: "no such host", IsNotFound: true})) {
		t.Error("unknown host counted as transient")
	}
	for _, e := range []error{errArchiveFailed, errArchiveAbsent, errArchiveHeight, errArchiveCeiling} {
		if rebuildTransient(e) {
			t.Errorf("%v counted as transient", e)
		}
	}
	for m, want := range map[string]bool{
		"delegations: stream error: stream ID 1; INTERNAL_ERROR; received from peer": true,
		"stream error: stream ID 3; REFUSED_STREAM":                                  true,
		`http2: server sent GOAWAY and closed the connection; LastStreamID=1`:        true,
		"stream error: stream ID 1; PROTOCOL_ERROR":                                  false,
		"invalid character 'x' looking for beginning of value":                       false,
	} {
		if got := rebuildTransient(errors.New(m)); got != want {
			t.Errorf("%q transient=%t, want %t", m, got, want)
		}
	}
}

// A batch that already failed stops waiting to walk an address again.
func TestRebuildSleepStops(t *testing.T) {
	stop := make(chan struct{})
	close(stop)
	start := time.Now()
	if rebuildSleep(time.Hour, stop) || time.Since(start) > time.Second {
		t.Fatal("sleep did not stop")
	}
	if !rebuildSleep(time.Millisecond, make(chan struct{})) {
		t.Fatal("sleep without stop reported stopped")
	}
}

// One validator short of shares and another without a rate give the same
// answer on every walk, whatever order the map yields them in.
func TestWalkBackValidatorOrderFixed(t *testing.T) {
	in := absentInput(nil)
	in.Events = in.Events[:1]
	in.RateAt = nil
	v := ledgerTestVal2
	in.Anchor.Rates[v] = rate(999, 1000)
	in.Samples[v] = []rateSample{{40, rate(999, 1000)}}
	in.Anchor.Delegations[v] = bi(999)
	in.Anchor.Shares[v] = decimal.NewFromInt(1000)
	seen := map[int]bool{}
	for i := 0; i < 200; i++ {
		r, _ := walkBack(in, []int64{50, 20})
		seen[len(r)] = true
	}
	if len(seen) != 1 {
		t.Fatalf("identical walks answered %v heights", seen)
	}
}
