package taxapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Opt-in: supply a privately saved holdings JSON object and read-only oracle /
// node origins (loopback port-forwards work). No DB connection or writes. This
// prints counts, timings and sizes only, never identifiers or holdings.
type balanceReadOnlyTransport struct {
	base                      http.RoundTripper
	bulk, point, price, trace atomic.Int64
}

func (t *balanceReadOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		return nil, errors.New("speed proof permits only GET")
	}
	switch {
	case r.URL.Path == bankListingPath:
		t.bulk.Add(1)
	case strings.HasPrefix(r.URL.Path, bankListingPath+"/"):
		t.point.Add(1)
	case r.URL.Path == "/price":
		t.price.Add(1)
	case strings.Contains(r.URL.Path, "denom_traces/"):
		t.trace.Add(1)
	}
	return t.base.RoundTrip(r)
}

func TestBalanceStoredLiveReadOnlySpeed(t *testing.T) {
	file, oracle, node := os.Getenv("BALANCE_SPEED_HOLDINGS_FILE"), os.Getenv("BALANCE_SPEED_ORACLE"), os.Getenv("BALANCE_SPEED_NODE_REST")
	if file == "" || oracle == "" || node == "" {
		t.Skip("set BALANCE_SPEED_HOLDINGS_FILE, BALANCE_SPEED_ORACLE and BALANCE_SPEED_NODE_REST for read-only speed proof")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal("could not read private fixture")
	}
	h, err := decodeHoldings(0, string(raw))
	if err != nil {
		t.Fatal("could not decode private fixture")
	}
	day, err := time.Parse(apiDateLayout, def(os.Getenv("BALANCE_SPEED_DAY"), "2026-12-19"))
	if err != nil {
		t.Fatal("invalid proof date")
	}
	var reference []byte
	for _, kind := range []string{"sequential-cold", "concurrent-cold"} {
		o := NewOracle(oracle, node)
		counter := &balanceReadOnlyTransport{base: o.http.Transport}
		o.http.Transport = counter
		defer o.http.CloseIdleConnections()
		if kind == "sequential-cold" {
			o.bankBulkNext = time.Now().Add(time.Hour)
		}
		s := &Server{oracle: o, native: DefaultNativeAsset}
		start := time.Now()
		meta := o.Denoms(apiMainnet)
		if len(meta) == 0 {
			t.Fatal("oracle metadata unavailable")
		}
		var hb HistoricalBalance
		if kind == "sequential-cold" {
			s.fillBalanceLinesSequential(apiMainnet, meta, &hb, h, day, false)
		} else {
			s.fillBalanceLinesWith(apiMainnet, meta, &hb, h, day, false)
		}
		filled := time.Since(start)
		encoded, err := json.Marshal(s.historicalBalanceJSON(hb))
		if err != nil {
			t.Fatal("could not encode proof response")
		}
		elapsed := time.Since(start)
		if reference == nil {
			reference = encoded
		} else if !bytes.Equal(reference, encoded) {
			t.Fatal("response equality failed; private values withheld")
		}
		t.Logf("%s holdings=%d metadata_entries=%d fill=%s total=%s bytes=%d bulk_requests=%d point_requests=%d price_requests=%d trace_requests=%d", kind, len(hb.Lines), len(meta), filled, elapsed, len(encoded), counter.bulk.Load(), counter.point.Load(), counter.price.Load(), counter.trace.Load())
		if kind != "concurrent-cold" {
			continue
		}
		before := counter.bulk.Load() + counter.point.Load() + counter.price.Load() + counter.trace.Load()
		for i := 0; i < 3; i++ {
			start = time.Now()
			var warm HistoricalBalance
			s.fillBalanceLinesWith(apiMainnet, meta, &warm, h, day, false)
			got, err := json.Marshal(s.historicalBalanceJSON(warm))
			if err != nil || !bytes.Equal(reference, got) {
				t.Fatal("warm response equality failed; private values withheld")
			}
			t.Logf("warm iteration=%d holdings=%d total=%s bytes=%d", i+1, len(warm.Lines), time.Since(start), len(got))
		}
		after := counter.bulk.Load() + counter.point.Load() + counter.price.Load() + counter.trace.Load()
		t.Logf("warm additional_requests=%d", after-before)
	}
}
