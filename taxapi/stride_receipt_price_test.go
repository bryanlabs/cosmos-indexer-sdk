package taxapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// Stride liquid staking vouchers held on the Hub are stored under their
// ibc/HASH denom. The oracle prices each one by that exact voucher denom for
// the days its dated series covers (stCMDX 2023-12-20 to 2024-05-22, stSOMM
// 2024-01-12 to 2025-05-25, stSTARS 2023-04-25 to 2026-09-26) and has no row on
// the days the source never priced. A receipt must take the price on a priced
// day, stay price_missing on any other day, and agree with /price-series.
// Our Hub node answers 501 on denom_traces, so labels come from the oracle's
// exact voucher entry. A node that resolves traces is a separate change (it
// relabels vouchers by their base) and is not covered here.
func TestStrideVoucherReceiptsPricedByExactVoucherDay(t *testing.T) {
	type voucher struct {
		symbol, denom, trace, coingeckoID string
		priced                            map[string]float64
		missing                           []string
	}
	vouchers := []voucher{
		{"stCMDX", "ibc/E92E07E68705FAD13305EE9C73684B30A7B66A52F54C9890327E0A4C0F1D22E3", "transfer/channel-391/stucmdx", "stride-staked-comdex",
			map[string]float64{"2024-02-15": 0.063921, "2024-05-22": 0.02}, []string{"2024-02-13", "2024-05-23", "2025-01-15"}},
		{"stSOMM", "ibc/A4D99E716D91A579AC3A9684AAB7B5CB0A0861DD3DD942901D970EDB6787860E", "transfer/channel-391/stusomm", "stride-staked-sommelier",
			map[string]float64{"2024-02-15": 0.200644, "2025-01-15": 0.01507109}, []string{"2024-04-26", "2025-05-26"}},
		{"stSTARS", "ibc/715BD634CF4D914C3EE93B0F8A9D2514B743F6FE36BC80263D1BC5EE4B3C5D40", "transfer/channel-391/stustars", "stride-staked-stars",
			map[string]float64{"2024-02-15": 0.066353, "2025-01-15": 0.00875033}, []string{"2023-08-27", "2026-09-27"}},
	}
	byDenom := map[string]voucher{}
	for _, v := range vouchers {
		byDenom[v.denom] = v
	}

	oracle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(apiContentType, apiJSONContentType)
		q := r.URL.Query()
		if q.Get(apiChain) != apiMainnet {
			_ = json.NewEncoder(w).Encode(map[string]any{"found": false, "denoms": map[string]any{}})
			return
		}
		if r.URL.Path == "/denoms" {
			// The live /denoms entries for the vouchers (verified registry
			// assets with a CoinGecko id and a Stride base), plus ATOM.
			denoms := map[string]any{apiUatom: map[string]any{"symbol": apiSymbolATOM, "decimals": 6, "verified": true, "coingecko_id": "cosmos", "base": apiUatom}}
			for _, v := range vouchers {
				denoms[v.denom] = map[string]any{"symbol": v.symbol, "decimals": 6, "verified": true, "coingecko_id": v.coingeckoID, "base": v.trace[len("transfer/channel-391/"):], "ibc": true}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"denoms": denoms})
			return
		}
		// Only the exact voucher denom has a series, as in production:
		// the oracle has no rows under the Stride base denoms.
		usd, ok := byDenom[q.Get(apiDenom)].priced[q.Get(apiDate)]
		_ = json.NewEncoder(w).Encode(map[string]any{"usd": usd, "found": ok, "date": map[bool]string{true: q.Get(apiDate)}[ok]})
	}))
	defer oracle.Close()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(apiContentType, apiJSONContentType)
		// Our Hub node answers 501 on denom_traces (ibc-go v10).
		w.WriteHeader(http.StatusNotImplemented)
	}))
	defer node.Close()

	s := NewServer(nil, NewOracle(oracle.URL, node.URL), DefaultNativeAsset)
	meta := s.oracle.Denoms(apiMainnet)
	if len(meta) != len(vouchers)+1 {
		t.Fatalf("denoms snapshot not loaded: %+v", meta)
	}
	for _, v := range vouchers {
		for day, usd := range v.priced {
			at, _ := time.Parse(apiDateLayout, day)
			for _, cat := range []string{apiReward, apiCommission, "ibc_in", apiTransfer} {
				row := s.buildRow(apiMainnet, meta, at.Add(13*time.Hour), "tx", cat, "in", v.denom, "2500000", "a", "b")
				if row.PriceMissing || !row.PriceUSD.Equal(decimal.NewFromFloat(usd)) || !row.ValueUSD.Equal(decimal.NewFromFloat(usd).Mul(decimal.RequireFromString("2.5"))) {
					t.Fatalf("%s %s %s on a priced day: %+v", v.symbol, cat, day, row)
				}
				if row.Symbol != v.symbol || row.AssetIdentity != nil || row.Denom != v.denom {
					t.Fatalf("%s %s identity changed: %+v", v.symbol, day, row)
				}
			}
			if got := seriesPoint(t, s, v.denom, day); !got.Found || got.USD != usd {
				t.Fatalf("%s %s price-series disagrees with the receipt: %+v", v.symbol, day, got)
			}
		}
		for _, day := range v.missing {
			at, _ := time.Parse(apiDateLayout, day)
			row := s.buildRow(apiMainnet, meta, at.Add(13*time.Hour), "tx", apiReward, "in", v.denom, "2500000", "a", "b")
			if !row.PriceMissing || !row.PriceUSD.IsZero() || !row.ValueUSD.IsZero() {
				t.Fatalf("%s %s has no source price but was valued: %+v", v.symbol, day, row)
			}
			if got := seriesPoint(t, s, v.denom, day); got.Found {
				t.Fatalf("%s %s price-series published a price the receipt lacks: %+v", v.symbol, day, got)
			}
		}
	}
}

func seriesPoint(t *testing.T, s *Server, denom, day string) pricePoint {
	t.Helper()
	rec := httptest.NewRecorder()
	q := url.Values{apiChain: {"cosmoshub"}, apiDenom: {denom}, apiStart: {day}, apiEnd: {day}}
	s.handlePriceSeries(rec, httptest.NewRequest(http.MethodGet, "/price-series?"+q.Encode(), nil))
	var body struct {
		Points []pricePoint `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Points) != 1 {
		t.Fatalf("price-series %s %s: %d %s", denom, day, rec.Code, rec.Body.String())
	}
	return body.Points[0]
}
