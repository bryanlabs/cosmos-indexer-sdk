package taxapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const bankListingPath = "/cosmos/bank/v1beta1/denoms_metadata"

func TestBankMetaBulkPaginationAndTTL(t *testing.T) {
	var pages, points atomic.Int32
	var revised atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != bankListingPath {
			points.Add(1)
			http.NotFound(w, r)
			return
		}
		pages.Add(1)
		require.Equal(t, "1000", r.URL.Query().Get(apiPaginationLimit))
		switch r.URL.Query().Get("pagination.key") {
		case "":
			symbol := "ONE"
			if revised.Load() {
				symbol = "NEW"
			}
			fmt.Fprintf(w, `{"metadatas":[{"base":"uone","symbol":%q,"denom_units":[{"exponent":6},{"exponent":9},{"exponent":0}]}],"pagination":{"next_key":"a+/="}}`, symbol)
		case "a+/=":
			fmt.Fprint(w, `{"metadatas":[{"base":"utwo","denom_units":[{"exponent":8}]},{"base":"uzero","symbol":"ZERO","denom_units":[{"exponent":0}]}],"pagination":{"next_key":null}}`)
		default:
			t.Error("incorrect pagination key")
		}
	}))
	defer srv.Close()
	o := NewOracle(apiTestUnusedOrigin, srv.URL)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, ok := o.BankMetaFallback("uone")
			require.True(t, ok)
			require.Equal(t, DenomMeta{Symbol: "ONE", Decimals: 9}, m)
		}()
	}
	wg.Wait()
	m, ok := o.BankMetaFallback("utwo")
	require.True(t, ok)
	require.Equal(t, DenomMeta{Symbol: "utwo", Decimals: 8}, m)
	require.EqualValues(t, 2, pages.Load())
	require.Zero(t, points.Load())
	_, ok = o.BankMetaFallback("uzero")
	require.False(t, ok)
	_, ok = o.BankMetaFallback("uzero")
	require.False(t, ok)
	require.EqualValues(t, 1, points.Load())
	revised.Store(true)
	o.mu.Lock()
	o.bankBulkNext = time.Now().Add(-time.Second)
	o.mu.Unlock()
	m, ok = o.BankMetaFallback("uone")
	require.True(t, ok)
	require.Equal(t, "NEW", m.Symbol)
	require.EqualValues(t, 4, pages.Load())
}

func TestBankMetaPointFallbackMissTTLAndCoalescing(t *testing.T) {
	for _, bulkFails := range []bool{false, true} {
		t.Run(fmt.Sprint(bulkFails), func(t *testing.T) {
			var pages, points atomic.Int32
			var registered atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == bankListingPath {
					pages.Add(1)
					if bulkFails {
						http.Error(w, "unavailable", 503)
					} else {
						fmt.Fprint(w, `{"metadatas":[],"pagination":{}}`)
					}
					return
				}
				points.Add(1)
				time.Sleep(time.Millisecond)
				if strings.HasSuffix(r.URL.Path, "/new") || registered.Load() {
					fmt.Fprint(w, `{"metadata":{"symbol":"POINT","denom_units":[{"exponent":12},{"exponent":3}]}}`)
				} else {
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			o := NewOracle(apiTestUnusedOrigin, srv.URL)
			var wg sync.WaitGroup
			for i := 0; i < 25; i++ {
				wg.Add(1)
				go func() { defer wg.Done(); _, ok := o.BankMetaFallback("unknown"); require.False(t, ok) }()
			}
			wg.Wait()
			require.EqualValues(t, 1, points.Load())
			require.EqualValues(t, 1, pages.Load())
			registered.Store(true)
			_, ok := o.BankMetaFallback("unknown")
			require.False(t, ok)
			o.mu.Lock()
			o.bankMiss["unknown"] = time.Now().Add(-bankMetaMissTTL - time.Second)
			o.mu.Unlock()
			m, ok := o.BankMetaFallback("unknown")
			require.True(t, ok)
			require.Equal(t, DenomMeta{Symbol: "POINT", Decimals: 12}, m)
			_, ok = o.BankMetaFallback("new")
			require.True(t, ok)
			require.EqualValues(t, 3, points.Load())
		})
	}
}

func TestBankMetaBulkFailureNeverPublishesPartialMap(t *testing.T) {
	for _, cycle := range []bool{false, true} {
		t.Run(fmt.Sprint(cycle), func(t *testing.T) {
			var pages atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != bankListingPath {
					http.NotFound(w, r)
					return
				}
				pages.Add(1)
				if r.URL.Query().Get("pagination.key") == "" || cycle {
					fmt.Fprint(w, `{"metadatas":[{"base":"partial","symbol":"BAD","denom_units":[{"exponent":6}]}],"pagination":{"next_key":"loop"}}`)
				} else {
					http.Error(w, "unavailable", 503)
				}
			}))
			defer srv.Close()
			o := NewOracle(apiTestUnusedOrigin, srv.URL)
			o.bankBulk = map[string]DenomMeta{"old": {Symbol: "OLD", Decimals: 8}}
			m, ok := o.BankMetaFallback("old")
			require.True(t, ok)
			require.Equal(t, "OLD", m.Symbol)
			_, ok = o.BankMetaFallback("partial")
			require.False(t, ok)
			require.EqualValues(t, 2, pages.Load())
			require.NotContains(t, o.bankBulk, "partial")
		})
	}
}

func TestPriceAtSourceConcurrentCoalescing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(10 * time.Millisecond)
		fmt.Fprint(w, `{"found":true,"usd":2.5,"date":"2025-01-01","source":"test-source"}`)
	}))
	defer srv.Close()
	o := NewOracle(srv.URL, "")
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, source, found := o.PriceAtSource(apiMainnet, "uone", "2025-01-01")
			require.True(t, found)
			require.Equal(t, 2.5, p)
			require.Equal(t, "test-source", source)
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, hits.Load())
}
