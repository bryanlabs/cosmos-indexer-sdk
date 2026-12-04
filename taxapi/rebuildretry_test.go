package taxapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	for _, e := range []error{errors.New("names 9 event attribute rows, too many to rebuild"), ledgerInconsistent{"missing redemption"}, ledgerUnknown{"no rate"}} {
		if rebuildTransient(e) {
			t.Errorf("%v counted as transient", e)
		}
	}
}
