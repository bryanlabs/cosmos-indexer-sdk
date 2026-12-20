package taxapi

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBalanceWarmEquivalentToSequential(t *testing.T) {
	day := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	const hashed = "ibc/TESTBASE"
	const fake = "factory/issuer/imitation"
	var hits sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path + "|" + r.URL.Query().Get(apiDenom)
		v, _ := hits.LoadOrStore(key, &atomic.Int32{})
		v.(*atomic.Int32).Add(1)
		switch {
		case r.URL.Path == "/price":
			d := r.URL.Query().Get(apiDenom)
			if d == "uatom" || d == "uknown" || d == fake {
				fmt.Fprint(w, `{"found":true,"usd":2.5,"date":"2025-01-01","source":"fixture"}`)
			} else {
				fmt.Fprint(w, `{"found":false}`)
			}
		case r.URL.Path == bankListingPath:
			fmt.Fprintf(w, `{"metadatas":[{"base":%q,"symbol":"ATOM","denom_units":[{"exponent":6}]},{"base":"ubank","symbol":"BANK","denom_units":[{"exponent":9}]}],"pagination":{}}`, fake)
		case r.URL.Path == bankListingPath+"/"+fake:
			fmt.Fprint(w, `{"metadata":{"symbol":"ATOM","denom_units":[{"exponent":6}]}}`)
		case r.URL.Path == bankListingPath+"/ubank":
			fmt.Fprint(w, `{"metadata":{"symbol":"BANK","denom_units":[{"exponent":9}]}}`)
		case strings.HasSuffix(r.URL.Path, "/TESTBASE"):
			fmt.Fprint(w, `{"denom_trace":{"path":"transfer/channel-1","base_denom":"uknown"}}`)
		case strings.HasSuffix(r.URL.Path, "/"+strings.TrimPrefix(cosmosHubNobleDirectUSDCDenom, "ibc/")):
			fmt.Fprint(w, `{"denom_trace":{"path":"transfer/channel-536","base_denom":"uusdc"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	meta := map[string]DenomMeta{
		apiUatom: {Symbol: "ATOM", Decimals: 6, Verified: true, CoingeckoID: "cosmos"},
		"uknown": {Symbol: "KNOWN", Decimals: 8},
		"uusdc":  {Symbol: "USDC", Decimals: 6},
	}
	h := ledgerHoldings{
		Liquid:          map[string]*big.Int{},
		Delegations:     map[string]*big.Int{"validator": big.NewInt(1234567)},
		Unbonding:       map[string]*big.Int{"validator": big.NewInt(9876543)},
		DelegationError: map[string]*big.Int{"validator": big.NewInt(1)},
	}
	for _, d := range []string{apiUatom, "uknown", "ubank", "missing", fake, hashed, "transfer/channel-2/uknown", cosmosHubNobleDirectUSDCDenom, junoFactoryUatomVoucher} {
		h.Liquid[d] = big.NewInt(3456789)
	}
	old := &Server{oracle: NewOracle(srv.URL, srv.URL), native: DefaultNativeAsset}
	// Disable the new listing only on the reference client, retaining point semantics.
	old.oracle.bankBulkNext = time.Now().Add(time.Hour)
	var want HistoricalBalance
	old.fillBalanceLinesSequential(apiMainnet, meta, &want, h, day, false)
	fast := &Server{oracle: NewOracle(srv.URL, srv.URL), native: DefaultNativeAsset}
	var got HistoricalBalance
	fast.fillBalanceLinesWith(apiMainnet, meta, &got, h, day, false)
	require.Equal(t, want, got)
	before := map[string]int32{}
	hits.Range(func(k, v any) bool { before[k.(string)] = v.(*atomic.Int32).Load(); return true })
	var again HistoricalBalance
	fast.fillBalanceLinesWith(apiMainnet, meta, &again, h, day, false)
	require.Equal(t, want, again)
	hits.Range(func(k, v any) bool { require.Equal(t, before[k.(string)], v.(*atomic.Int32).Load()); return true })
	// Prewarming must preserve the price source and all downstream user overrides.
	var seqRows, warmRows []Row
	for _, d := range sortedKeys(h.Liquid) {
		seqRows = append(seqRows, old.buildRow(apiMainnet, meta, day, "", "balance", "", d, h.Liquid[d].String(), "", ""))
		warmRows = append(warmRows, fast.buildRow(apiMainnet, meta, day, "", "balance", "", d, h.Liquid[d].String(), "", ""))
	}
	require.Equal(t, seqRows, warmRows)
	decisions := AssetDecisions{"price:missing@2025-01-01": {Mode: AssetDecisionOverride, ValueUSD: "4.5"}}
	applyUserPrices(seqRows, decisions)
	applyUserPrices(warmRows, decisions)
	require.Equal(t, seqRows, warmRows)
	for _, row := range warmRows {
		if row.Denom == "uknown" {
			require.Equal(t, "fixture", row.PriceOracleSource)
		}
		if row.Denom == fake {
			require.True(t, row.PriceMissing)
			require.NotNil(t, row.AssetIdentity)
		}
		if row.Denom == cosmosHubNobleDirectUSDCDenom {
			require.False(t, row.PriceMissing)
			require.Equal(t, "1", row.PriceUSD.String())
		}
	}
}

func TestBalanceWarmSkipsUnknownTraceDustPointLookups(t *testing.T) {
	var bulk, point, price atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == bankListingPath:
			bulk.Add(1)
			fmt.Fprint(w, `{"metadatas":[{"base":"uatom","symbol":"ATOM","denom_units":[{"exponent":6}]}],"pagination":{}}`)
		case strings.HasPrefix(r.URL.Path, bankListingPath+"/"):
			point.Add(1)
			http.NotFound(w, r)
		case r.URL.Path == "/price":
			price.Add(1)
			fmt.Fprint(w, `{"found":true,"usd":2.5,"date":"2025-01-01","source":"fixture"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	meta := map[string]DenomMeta{apiUatom: {Symbol: "ATOM", Decimals: 6, Verified: true}}
	h := ledgerHoldings{Liquid: map[string]*big.Int{apiUatom: big.NewInt(1000000)}}
	for i := 0; i < 50; i++ {
		h.Liquid[fmt.Sprintf("transfer/channel-%d/unknown%02d", i, i)] = big.NewInt(1)
	}
	s := &Server{oracle: NewOracle(srv.URL, srv.URL), native: DefaultNativeAsset}
	var hb HistoricalBalance
	s.fillBalanceLinesWith(apiMainnet, meta, &hb, h, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), false)
	require.Len(t, hb.Lines, 51)
	require.EqualValues(t, 1, bulk.Load(), "one completed bank metadata listing")
	require.Zero(t, point.Load(), "no per-denom bank metadata request for unknown trace dust")
	require.EqualValues(t, 1, price.Load(), "only the known native denom asks the oracle price endpoint")
	for _, line := range hb.Lines {
		if line.Denom == apiUatom {
			require.False(t, line.PriceMissing)
			continue
		}
		require.True(t, line.PriceMissing)
		require.True(t, line.DecimalsAssumed)
	}
}

func TestBalanceWarmBoundedAcrossRequestsAndDeduplicated(t *testing.T) {
	var active, peak, hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		fmt.Fprint(w, `{"found":false}`)
	}))
	defer srv.Close()
	s := &Server{oracle: NewOracle(srv.URL, ""), native: DefaultNativeAsset}
	meta := map[string]DenomMeta{}
	h := ledgerHoldings{Liquid: map[string]*big.Int{}}
	// Every pair shares a resolved base, but exact voucher fallbacks remain distinct.
	for i := 0; i < 96; i++ {
		base := fmt.Sprintf("base%d", i)
		meta[base] = DenomMeta{Symbol: base, Decimals: 6}
		for j := 0; j < 2; j++ {
			h.Liquid[fmt.Sprintf("transfer/channel-%d/%s", j, base)] = big.NewInt(1)
		}
	}
	day := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var hb HistoricalBalance
			s.fillBalanceLinesWith(apiMainnet, meta, &hb, h, day, false)
			require.Len(t, hb.Lines, 192)
		}()
	}
	wg.Wait()
	require.Greater(t, peak.Load(), int32(1))
	require.LessOrEqual(t, peak.Load(), int32(balancePriceWarmConcurrency))
	require.EqualValues(t, 288, hits.Load())
}

func TestBalanceAmountsOnlyDoesNotWarm(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); http.NotFound(w, r) }))
	defer srv.Close()
	s := &Server{oracle: NewOracle(srv.URL, srv.URL), native: DefaultNativeAsset}
	h := ledgerHoldings{Liquid: map[string]*big.Int{"one": big.NewInt(1), "two": big.NewInt(2)}}
	var hb HistoricalBalance
	s.fillBalanceLinesWith(apiMainnet, nil, &hb, h, time.Now(), true)
	require.Len(t, hb.Lines, 2)
	require.Zero(t, hits.Load())
}

// These benchmarks include line filling plus the existing compact JSON encoder,
// but not DB reads, node/oracle latency or network response transfer time.
func BenchmarkBalanceStored29112(b *testing.B) {
	h := ledgerHoldings{Liquid: map[string]*big.Int{}}
	for i := 0; i < 29112; i++ {
		h.Liquid[fmt.Sprintf("unknown%05d", i)] = big.NewInt(1000000)
	}
	day := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case bankListingPath:
			fmt.Fprint(w, `{"metadatas":[],"pagination":{}}`)
		case "/price":
			fmt.Fprint(w, `{"found":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, kind := range []string{"sequential-cold", "concurrent-cold", "concurrent-warm"} {
		b.Run(kind, func(b *testing.B) {
			s := &Server{oracle: NewOracle(srv.URL, srv.URL), native: DefaultNativeAsset}
			if kind == "concurrent-warm" {
				var hb HistoricalBalance
				s.fillBalanceLinesWith(apiMainnet, nil, &hb, h, day, false)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if kind != "concurrent-warm" {
					s.oracle = NewOracle(srv.URL, srv.URL)
					if kind == "sequential-cold" {
						s.oracle.bankBulkNext = time.Now().Add(time.Hour)
					}
				}
				var hb HistoricalBalance
				if kind == "sequential-cold" {
					s.fillBalanceLinesSequential(apiMainnet, nil, &hb, h, day, false)
				} else {
					s.fillBalanceLinesWith(apiMainnet, nil, &hb, h, day, false)
				}
				if len(hb.Lines) != 29112 {
					b.Fatal("holding count changed")
				}
				if err := json.NewEncoder(io.Discard).Encode(s.historicalBalanceJSON(hb)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkBalanceJSON29112(b *testing.B) {
	h := HistoricalBalance{Status: balanceExact}
	for i := 0; i < 29112; i++ {
		h.Lines = append(h.Lines, BalanceLine{Bucket: "liquid", Denom: fmt.Sprintf("unknown%05d", i), Symbol: fmt.Sprintf("unknown%05d", i), AmountBase: "1000000", PriceMissing: true})
	}
	s := &Server{native: DefaultNativeAsset}
	body := s.historicalBalanceJSON(h)
	var plain bytes.Buffer
	_ = json.NewEncoder(&plain).Encode(body)
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write(plain.Bytes())
	_ = gz.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := json.NewEncoder(io.Discard).Encode(body); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(plain.Len()), "json-bytes")
	b.ReportMetric(float64(compressed.Len()), "gzip-bytes")
}
