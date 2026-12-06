package taxapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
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
	got, outage, err := s.resolveFailedFees("cosmoshub", rows, node)
	if err != nil || len(got) != 0 {
		t.Fatalf("outside a rebuild: %v %v", got, err)
	}
	// Outside a rebuild the unanswered read is the node's outage, which the
	// fee reader turns into an outage rather than an unknown fee.
	if outage == nil || !nodeOutage(outage) {
		t.Fatalf("outside a rebuild the outage is returned: %v", outage)
	}
	s.rebuildStrict = &rebuildStrict{}
	_, _, err = s.resolveFailedFees("cosmoshub", rows, node)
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

// A walk that timed out while the process was stopped is walked again without
// spending one of the tries a failing node gets.
func TestRebuildWalkExcusesPausedFailures(t *testing.T) {
	slept := 0
	old := rebuildSleep
	rebuildSleep = func(time.Duration, <-chan struct{}) bool { slept++; return true }
	settle := rebuildFreezeSettle
	rebuildFreezeSettle = 0
	defer func() { rebuildSleep, rebuildFreezeSettle = old, settle }()
	timeout := &net.OpError{Op: "read", Err: context.DeadlineExceeded}
	quiet := func(string, ...any) {}

	frozen := new(atomic.Int64)
	walks := 0
	r, err := rebuildWalk(func() ([]BalanceDay, error) {
		walks++
		if walks <= 20 {
			frozen.Add(1)
			return nil, timeout
		}
		return []BalanceDay{{Day: time.Unix(0, 0)}}, nil
	}, frozen, make(chan struct{}), quiet)
	if err != nil || len(r) != 1 || walks != 21 || slept != 0 {
		t.Fatalf("paused failures: rows %d err %v walks %d sleeps %d", len(r), err, walks, slept)
	}

	// Without a pause a failing node still gets the bounded tries.
	walks, slept = 0, 0
	_, err = rebuildWalk(func() ([]BalanceDay, error) { walks++; return nil, timeout }, new(atomic.Int64), make(chan struct{}), quiet)
	if err == nil || walks != len(rebuildRetryDelays)+1 || slept != len(rebuildRetryDelays) {
		t.Fatalf("node failures: err %v walks %d sleeps %d", err, walks, slept)
	}

	// Pauses excuse a bounded number of walks, then the tries apply.
	walks, slept = 0, 0
	frozen = new(atomic.Int64)
	_, err = rebuildWalk(func() ([]BalanceDay, error) { walks++; frozen.Add(1); return nil, timeout }, frozen, make(chan struct{}), quiet)
	if err == nil || walks != rebuildFrozenRetries+len(rebuildRetryDelays)+1 {
		t.Fatalf("endless pauses: err %v walks %d", err, walks)
	}

	// A final error is never repeated, paused or not.
	walks = 0
	final := errors.New("names too many rows")
	frozen = new(atomic.Int64)
	if _, err = rebuildWalk(func() ([]BalanceDay, error) { walks++; frozen.Add(1); return nil, final }, frozen, make(chan struct{}), quiet); !errors.Is(err, final) || walks != 1 {
		t.Fatalf("final error: err %v walks %d", err, walks)
	}

	// A closed stop ends paused repeats.
	walks = 0
	stop := make(chan struct{})
	close(stop)
	frozen = new(atomic.Int64)
	if _, err = rebuildWalk(func() ([]BalanceDay, error) { walks++; frozen.Add(1); return nil, timeout }, frozen, stop, quiet); err == nil || walks != 1 {
		t.Fatalf("stopped: err %v walks %d", err, walks)
	}
}

// The freeze counter sees a stop of this process and nothing else.
func TestRebuildFreezesCountsStops(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a real SIGSTOP")
	}
	quit := make(chan struct{})
	defer close(quit)
	n := rebuildFreezes(quit)
	time.Sleep(2500 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatalf("counted %d freezes while running", n.Load())
	}
	pid := syscall.Getpid()
	// A helper resumes this process after it stopped itself.
	resume := fmt.Sprintf("sleep 7; kill -CONT %d", pid)
	cmd := exec.Command("sh", "-c", resume)
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Skip(err)
	}
	_ = cmd.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for n.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if n.Load() != 1 {
		t.Fatalf("counted %d freezes across one stop", n.Load())
	}
}

// A read that times out on a resume is excused even when it returns before
// the freeze tick lands.
func TestRebuildWalkWaitsForFreezeTick(t *testing.T) {
	old := rebuildSleep
	rebuildSleep = func(time.Duration, <-chan struct{}) bool { t.Fatal("a paused failure spent a try"); return true }
	settle := rebuildFreezeSettle
	rebuildFreezeSettle = 50 * time.Millisecond
	defer func() { rebuildSleep, rebuildFreezeSettle = old, settle }()
	frozen := new(atomic.Int64)
	walks := 0
	_, err := rebuildWalk(func() ([]BalanceDay, error) {
		walks++
		if walks == 1 {
			time.AfterFunc(10*time.Millisecond, func() { frozen.Add(1) })
			return nil, &net.OpError{Op: "read", Err: context.DeadlineExceeded}
		}
		return nil, nil
	}, frozen, make(chan struct{}), func(string, ...any) {})
	if err != nil || walks != 2 {
		t.Fatalf("err %v walks %d", err, walks)
	}
}

// A batch that ended stops a worker waiting to judge a failed walk.
func TestRebuildWalkSettleStops(t *testing.T) {
	settle := rebuildFreezeSettle
	rebuildFreezeSettle = time.Hour
	defer func() { rebuildFreezeSettle = settle }()
	stop := make(chan struct{})
	time.AfterFunc(20*time.Millisecond, func() { close(stop) })
	start := time.Now()
	walks := 0
	_, err := rebuildWalk(func() ([]BalanceDay, error) {
		walks++
		return nil, &net.OpError{Op: "read", Err: context.DeadlineExceeded}
	}, new(atomic.Int64), stop, func(string, ...any) { t.Error("logged a retry after stop") })
	if err == nil || walks != 1 || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v walks %d after %s", err, walks, time.Since(start))
	}
}
