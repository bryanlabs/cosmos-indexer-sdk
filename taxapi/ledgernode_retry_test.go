package taxapi

import (
	"net/http"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLedgerNodeRetryCarriesAnchorThroughANodeRestart(t *testing.T) {
	var bank atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/cosmos/bank/v1beta1/balances/"):
			if bank.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"balances":[{"denom":"uatom","amount":"5"}],"pagination":{}}`))
		case strings.HasPrefix(r.URL.Path, "/cosmos/staking/v1beta1/delegations/"):
			_, _ = w.Write([]byte(`{"delegation_responses":[],"pagination":{}}`))
		default:
			_, _ = w.Write([]byte(`{"unbonding_responses":[],"pagination":{}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("NODE_REST_API", srv.URL)
	t.Setenv("NODE_RPC_API", srv.URL)

	SetLedgerNodeRetry(0, nil)
	node, err := newLedgerNode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := node.anchor("cosmos1test", 10); err == nil || !strings.Contains(err.Error(), "status 503") {
		t.Fatalf("without retry: %v", err)
	}

	var logs atomic.Int32
	SetLedgerNodeRetry(10*time.Minute, func(string, ...any) { logs.Add(1) })
	defer SetLedgerNodeRetry(0, nil)
	bank.Store(0)
	node, err = newLedgerNode()
	if err != nil {
		t.Fatal(err)
	}
	a, err := node.anchor("cosmos1test", 10)
	if err != nil {
		t.Fatal(err)
	}
	if a.Bank["uatom"].Int64() != 5 || bank.Load() != 2 || logs.Load() != 1 {
		t.Fatalf("anchor %v bank reads %d retry logs %d", a.Bank, bank.Load(), logs.Load())
	}
}

// With retry on, a delegation read the node answers "invalid denom" still
// reaches the staking-store fallback, at once and with no retry.
func TestLedgerNodeRetryKeepsTheInvalidDenomAnswer(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":2,"message":"invalid denom: ","details":[]}`))
	}))
	defer srv.Close()
	t.Setenv("NODE_REST_API", srv.URL)
	t.Setenv("NODE_RPC_API", srv.URL)
	var logs atomic.Int32
	SetLedgerNodeRetry(10*time.Minute, func(string, ...any) { logs.Add(1) })
	defer SetLedgerNodeRetry(0, nil)
	node, err := newLedgerNode()
	if err != nil {
		t.Fatal(err)
	}
	var out struct{}
	err = node.at("/cosmos/staking/v1beta1/delegations/x", nil, 10, &out)
	if !lostBondDenom(err) || hits.Load() != 1 || logs.Load() != 0 {
		t.Fatalf("fallback answer %v after %d reads and %d retry logs", err, hits.Load(), logs.Load())
	}
}

// A height our node has pruned answers 500 "failed to load state" every
// time: with retry on it comes back at once, and it is not an outage.
func TestLedgerNodeRetryReturnsAPrunedHeightAtOnce(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":2,"message":"codespace sdk code 38: not found: failed to load state at height 19000000; no commit info found (latest height: 34165264)","details":[]}`))
	}))
	defer srv.Close()
	t.Setenv("NODE_REST_API", srv.URL)
	t.Setenv("NODE_RPC_API", srv.URL)
	var logs atomic.Int32
	SetLedgerNodeRetry(10*time.Minute, func(string, ...any) { logs.Add(1) })
	defer SetLedgerNodeRetry(0, nil)
	node, err := newLedgerNode()
	if err != nil {
		t.Fatal(err)
	}
	_, err = node.rateAt("cosmosvaloper1test", 19000000)
	if !nodeStateNotHeld(err) || hits.Load() != 1 || logs.Load() != 0 {
		t.Fatalf("pruned answer %v after %d reads and %d retry logs", err, hits.Load(), logs.Load())
	}
	if nodeOutage(err) || flowSourceUnavailable(err) {
		t.Fatalf("a pruned height counted as an outage: %v", err)
	}
	if !lostBondDenom(&servicehttp.StatusError{Code: 500, Message: "invalid denom: "}) || nodeOutage(&servicehttp.StatusError{Code: 500, Message: "invalid denom: "}) {
		t.Fatal("invalid denom is an answer")
	}
	if !nodeOutage(&servicehttp.StatusError{Code: 503}) || !flowSourceUnavailable(&servicehttp.StatusError{Code: 500, Message: "panic"}) {
		t.Fatal("other 5xx stay outages")
	}
	disk := &servicehttp.StatusError{Code: 500, Message: "failed to load state at height 150; failed to get commit info: input/output error"}
	if nodeStateNotHeld(disk) || !nodeOutage(disk) {
		t.Fatal("a storage failure while loading state is an outage, not a pruned height")
	}
}
