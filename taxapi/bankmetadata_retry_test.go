package taxapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBankMetaBulkRetryAfterFailureOverridesNegative(t *testing.T) {
	var available atomic.Bool
	var pages, points atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != bankListingPath {
			points.Add(1)
			http.NotFound(w, r)
			return
		}
		pages.Add(1)
		if !available.Load() {
			http.Error(w, "unavailable", 503)
			return
		}
		fmt.Fprint(w, `{"metadatas":[{"base":"new","symbol":"NEW","denom_units":[{"exponent":9}]}],"pagination":{}}`)
	}))
	defer srv.Close()
	o := NewOracle(apiTestUnusedOrigin, srv.URL)
	_, ok := o.BankMetaFallback("new")
	require.False(t, ok)
	available.Store(true)
	_, ok = o.BankMetaFallback("new")
	require.False(t, ok)
	require.EqualValues(t, 1, pages.Load())
	o.mu.Lock()
	require.WithinDuration(t, time.Now().Add(bankMetaMissTTL), o.bankBulkNext, time.Second)
	o.bankBulkNext = time.Now().Add(-time.Second)
	o.mu.Unlock()
	m, ok := o.BankMetaFallback("new")
	require.True(t, ok)
	require.Equal(t, DenomMeta{Symbol: "NEW", Decimals: 9}, m)
	require.EqualValues(t, 2, pages.Load())
	require.EqualValues(t, 1, points.Load())
}

func TestDenomTraceConcurrentCoalescing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(10 * time.Millisecond)
		fmt.Fprint(w, `{"denom_trace":{"path":"transfer/channel-1","base_denom":"ubase"}}`)
	}))
	defer srv.Close()
	o := NewOracle(apiTestUnusedOrigin, srv.URL)
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path, ok := o.DenomTrace("TEST")
			require.True(t, ok)
			require.Equal(t, "transfer/channel-1/ubase", path)
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, hits.Load())
}
