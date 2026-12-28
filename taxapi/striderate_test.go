package taxapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

const (
	testStATOM     = "ibc/B05539B66B72E2739B986B86391E5D08F12B8D5D2C2A7F8F8CF9ADF674DFA231"
	testStOSMO     = "ibc/054892D6BB43AF8B93AAC28AA5FD7019D2C59A15DAFD6F45C1FA2BF9BDA22454"
	testStJUNO     = "ibc/88DCAA43A9CD099E1F9BBB80B9A90F64782EBA115A84B2CD8398757ADA4F4B40"
	testStEVMOS    = "ibc/B38AAA0F7A3EC4D7C8E12DFA33FF93205FE7A42738A4B0590E2FF15BC60A612B"
	testUnlistedSt = "ibc/0000000000000000000000000000000000000000000000000000000000000001"
)

func mustRate(t *testing.T, zone, day string) float64 {
	t.Helper()
	r, ok := strideRates.rate(zone, day)
	if !ok {
		t.Fatalf("no %s rate on %s in the table", zone, day)
	}
	return r.rate
}

// The checked-in table covers only the days its sources evidence: nothing is
// carried back before a zone's first evidenced day, the frozen rate runs to the
// end of 2026, glitch days are left out, and every rate rises within 1% noise.
func TestStrideRateTableEvidencedDays(t *testing.T) {
	first := map[string]string{
		"stATOM": "2026-01-01", "stOSMO": "2026-01-01", "stJUNO": "2026-01-01", "stINJ": "2026-01-01",
		"stCMDX": "2026-08-24", "stSOMM": "2026-08-24", "stLUNA": "2026-08-25",
		"stEVMOS": "2026-06-23", "stSTARS": "2026-06-23", "stUMEE": "2026-06-23",
	}
	if len(strideRates) != len(first) {
		t.Fatalf("zones %d, want %d", len(strideRates), len(first))
	}
	for zone, day := range first {
		days := strideRates[zone]
		if days[0].day != day {
			t.Fatalf("%s starts %s, want %s", zone, days[0].day, day)
		}
		last := days[len(days)-1]
		if last.day != "2026-12-31" || last.source != "stride-ica-oracle-frozen" {
			t.Fatalf("%s ends %+v", zone, last)
		}
		for i := 1; i < len(days); i++ {
			if days[i].rate < days[i-1].rate*0.99 {
				t.Fatalf("%s falls more than 1%% from %+v to %+v", zone, days[i-1], days[i])
			}
		}
	}
	for _, c := range []struct{ zone, day string }{
		{"stLUNA", "2026-08-24"}, {"stCMDX", "2026-08-23"}, {"stSOMM", "2026-01-01"},
		{"stEVMOS", "2026-06-22"}, {"stSTARS", "2026-06-22"}, {"stUMEE", "2026-01-17"},
		{"stATOM", "2026-01-17"}, {"stATOM", "2026-01-18"}, {"stATOM", "2026-02-11"},
		{"stOSMO", "2026-01-20"}, {"stJUNO", "2026-01-17"}, {"stJUNO", "2026-01-03"},
	} {
		if r, ok := strideRates.rate(c.zone, c.day); ok {
			t.Fatalf("%s %s has a rate %+v the evidence does not support", c.zone, c.day, r)
		}
	}
	if r := mustRate(t, "stOSMO", "2026-11-02"); r != mustRate(t, "stOSMO", "2026-10-13") {
		t.Fatalf("stOSMO frozen rate moved: %v", r)
	}
}

func TestParseStrideRatesRejectsBadTables(t *testing.T) {
	for _, text := range []string{
		"zone,day,rate\nstATOM,2026-01-01,1.7\n",
		"zone,day,rate,rate_source\nstATOM,2026-01-01,0.9,x\n",
		"zone,day,rate,rate_source\nstATOM,2026-01-01,abc,x\n",
		"zone,day,rate,rate_source\nstATOM,2026-01-01,1.7,x\nstATOM,2026-01-01,1.8,x\n",
	} {
		if _, err := parseStrideRates(text); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
}

func TestDecideStridePrice(t *testing.T) {
	junoRate := mustRate(t, "stJUNO", "2026-01-10")
	osmoRate := mustRate(t, "stOSMO", "2026-11-02")
	atomRate := mustRate(t, "stATOM", "2026-05-05")
	frozenAtom := mustRate(t, "stATOM", "2026-10-20")
	before := mustRate(t, "stATOM", "2026-01-15")
	after := mustRate(t, "stATOM", "2026-01-21")
	cases := []struct {
		name            string
		zone, day       string
		market          float64
		marketFound     bool
		under           float64
		underFound      bool
		want            strideOutcome
		wantUSD         float64
		wantFound       bool
		wantSource      string
		wantRejectedLog bool
	}{
		{"stJUNO January priced as JUNO", "stJUNO", "2026-01-10", 0.05, true, 0.05, true, strideMarketRejectedDerived, junoRate * 0.05, true, priceSourceStrideRedemption, true},
		{"stOSMO priced as OSMO once redemption is proven", "stOSMO", "2026-11-09", 0.12, true, 0.12, true, strideMarketRejectedDerived, osmoRate * 0.12, true, priceSourceStrideRedemption, true},
		{"stOSMO priced as OSMO before redemption is proven stays market", "stOSMO", "2026-11-02", 0.12, true, 0.12, true, strideMarketFlagged, 0.12, true, "coingecko", false},
		{"stOSMO on the freeze day is checked as before", "stOSMO", "2026-10-12", 0.12, true, 0.12, true, strideMarketRejectedDerived, mustRate(t, "stOSMO", "2026-10-12") * 0.12, true, priceSourceStrideRedemption, true},
		{"stATOM after the freeze stays market at any ratio", "stATOM", "2026-10-20", 2000 * frozenAtom * 4, true, 4, true, strideMarketFlagged, 2000 * frozenAtom * 4, true, "coingecko", false},
		{"stATOM after the freeze inside the band", "stATOM", "2026-10-20", 0.97 * frozenAtom * 4, true, 4, true, strideMarketKept, 0.97 * frozenAtom * 4, true, "coingecko", false},
		{"stATOM priced as ATOM the day before redemption is proven", "stATOM", "2026-11-10", 4, true, 4, true, strideMarketFlagged, 4, true, "coingecko", false},
		{"stATOM priced as ATOM from the proven day", "stATOM", "2026-11-11", 4, true, 4, true, strideMarketRejectedDerived, frozenAtom * 4, true, priceSourceStrideRedemption, true},
		{"a zone with no proven date stays market after the freeze", "stINJ", "2026-11-20", 20, true, 20, true, strideMarketFlagged, 20, true, "coingecko", false},
		{"no market before stOSMO redemption is proven stays unpriced", "stOSMO", "2026-11-02", 0, false, 0.12, true, strideUnprovenNoMarket, 0, false, "", false},
		{"no market once stOSMO redemption is proven is derived", "stOSMO", "2026-11-12", 0, false, 0.12, true, strideDerived, osmoRate * 0.12, true, priceSourceStrideRedemption, false},
		{"no market the day before stATOM redemption is proven stays unpriced", "stATOM", "2026-11-10", 0, false, 4, true, strideUnprovenNoMarket, 0, false, "", false},
		{"no market from the stATOM proven day is derived", "stATOM", "2026-11-11", 0, false, 4, true, strideDerived, frozenAtom * 4, true, priceSourceStrideRedemption, false},
		{"stEVMOS after the freeze, no market, stays unpriced", "stEVMOS", "2026-10-20", 0, false, 0.001, true, strideUnprovenNoMarket, 0, false, "", false},
		{"stEVMOS before the freeze, no market, is derived", "stEVMOS", "2026-09-20", 0, false, 0.001, true, strideDerived, mustRate(t, "stEVMOS", "2026-09-20") * 0.001, true, priceSourceStrideRedemption, false},
		{"no market on the freeze day is derived", "stEVMOS", "2026-10-12", 0, false, 0.001, true, strideDerived, mustRate(t, "stEVMOS", "2026-10-12") * 0.001, true, priceSourceStrideRedemption, false},
		{"2,000 times the value", "stATOM", "2026-05-05", 2000 * atomRate * 4, true, 4, true, strideMarketRejectedDerived, atomRate * 4, true, priceSourceStrideRedemption, true},
		{"usual discount kept", "stATOM", "2026-05-05", 0.98 * atomRate * 4, true, 4, true, strideMarketKept, 0.98 * atomRate * 4, true, "coingecko", false},
		{"band bottom kept", "stATOM", "2026-05-05", strideBandLow * atomRate * 4, true, 4, true, strideMarketKept, strideBandLow * atomRate * 4, true, "coingecko", false},
		{"band top kept", "stATOM", "2026-05-05", strideBandHigh * atomRate * 4, true, 4, true, strideMarketKept, strideBandHigh * atomRate * 4, true, "coingecko", false},
		{"just under the band, not a feed error, kept and flagged", "stATOM", "2026-05-05", 0.79 * atomRate * 4, true, 4, true, strideMarketFlagged, 0.79 * atomRate * 4, true, "coingecko", false},
		{"stATOM January at the ATOM price", "stATOM", "2026-01-10", 2.589, true, 2.590, true, strideMarketRejectedDerived, mustRate(t, "stATOM", "2026-01-10") * 2.590, true, priceSourceStrideRedemption, true},
		{"feed error band top", "stATOM", "2026-05-05", strideFeedErrorHigh * 4, true, 4, true, strideMarketRejectedDerived, atomRate * 4, true, priceSourceStrideRedemption, true},
		{"just past the feed error band top, flagged", "stATOM", "2026-05-05", 1.03 * 4, true, 4, true, strideMarketFlagged, 1.03 * 4, true, "coingecko", false},
		{"a tenth of the value", "stATOM", "2026-05-05", 0.099 * atomRate * 4, true, 4, true, strideMarketRejectedDerived, atomRate * 4, true, priceSourceStrideRedemption, true},
		{"stOSMO November discount after the freeze stays market", "stOSMO", "2026-11-13", 0.661 * osmoRate * 0.12, true, 0.12, true, strideMarketFlagged, 0.661 * osmoRate * 0.12, true, "coingecko", false},
		{"stJUNO August stays market", "stJUNO", "2026-08-15", 0.736 * mustRate(t, "stJUNO", "2026-08-15") * 0.04, true, 0.04, true, strideMarketFlagged, 0.736 * mustRate(t, "stJUNO", "2026-08-15") * 0.04, true, "coingecko", false},
		{"DefiLlama market price in the band is market", "stATOM", "2026-01-10", 0.987 * mustRate(t, "stATOM", "2026-01-10") * 2.590, true, 2.590, true, strideMarketKept, 0.987 * mustRate(t, "stATOM", "2026-01-10") * 2.590, true, "coingecko", false},
		{"no market, evidenced rate", "stSOMM", "2026-09-20", 0, false, 0.01, true, strideDerived, mustRate(t, "stSOMM", "2026-09-20") * 0.01, true, priceSourceStrideRedemption, false},
		{"no market, evidenced rate after the freeze, unproven", "stSOMM", "2026-11-05", 0, false, 0.01, true, strideUnprovenNoMarket, 0, false, "", false},
		{"no market, no evidenced rate", "stSOMM", "2026-05-01", 0, false, 0.01, true, strideNoRate, 0, false, "", false},
		{"no market, glitch day left out", "stATOM", "2026-01-17", 0, false, 4, true, strideNoRate, 0, false, "", false},
		{"no rate, market inside the rates around it", "stATOM", "2026-01-17", 1.75 * 4, true, 4, true, strideMarketKept, 1.75 * 4, true, "coingecko", false},
		{"no rate, market under the last rate, flagged", "stATOM", "2026-01-17", 0.79 * before * 4, true, 4, true, strideMarketFlagged, 0.79 * before * 4, true, "coingecko", false},
		{"no rate, market over the next rate, flagged", "stATOM", "2026-01-17", 1.11 * after * 4, true, 4, true, strideMarketFlagged, 1.11 * after * 4, true, "coingecko", false},
		{"no rate, market at the ATOM price", "stATOM", "2026-01-17", 4, true, 4, true, strideMarketRejectedMissing, 0, false, "", true},
		{"no rate, market over ten times the next rate", "stATOM", "2026-01-17", 11 * after * 4, true, 4, true, strideMarketRejectedMissing, 0, false, "", true},
		{"no rate before the first day, market near one", "stLUNA", "2026-05-01", 1.0 * 0.2, true, 0.2, true, strideMarketKept, 0.2, true, "coingecko", false},
		{"no rate before the first day, market at half, flagged", "stLUNA", "2026-05-01", 0.5 * 0.2, true, 0.2, true, strideMarketFlagged, 0.5 * 0.2, true, "coingecko", false},
		{"no rate before the first day, market at a twentieth", "stLUNA", "2026-05-01", 0.05 * 0.2, true, 0.2, true, strideMarketRejectedMissing, 0, false, "", true},
		{"no underlying price keeps the market", "stUMEE", "2026-11-05", 0.003, true, 0, false, strideUnchecked, 0.003, true, "coingecko", false},
		{"no underlying price, no market", "stCMDX", "2026-11-05", 0, false, 0, false, strideUnchecked, 0, false, "", false},
		{"rate but no underlying price stays unpriced", "stEVMOS", "2026-11-05", 0, false, 0, false, strideUnchecked, 0, false, "", false},
	}
	for _, c := range cases {
		source := ""
		if c.marketFound {
			source = "coingecko"
		}
		d := decideStridePrice(strideRates, c.zone, c.day, c.market, source, c.marketFound, c.under, c.underFound)
		if d.outcome != c.want || d.found != c.wantFound || d.source != c.wantSource || d.outcome.rejected() != c.wantRejectedLog {
			t.Fatalf("%s: %+v", c.name, d)
		}
		if c.wantFound && d.usd != c.wantUSD {
			t.Fatalf("%s: usd %v, want %v", c.name, d.usd, c.wantUSD)
		}
	}
}

// A zone past its last evidenced rate has nothing above to bound the market,
// so the market price stands as the oracle gives it.
func TestDecideStridePriceAfterTableEnds(t *testing.T) {
	table, err := parseStrideRates("zone,day,rate,rate_source\nstX,2026-03-01,1.2,x\n")
	if err != nil {
		t.Fatal(err)
	}
	d := decideStridePrice(table, "stX", "2026-03-02", 9, "coingecko", true, 1, true)
	if d.outcome != strideUnchecked || d.usd != 9 || !d.found {
		t.Fatalf("%+v", d)
	}
}

func TestStrideConfig(t *testing.T) {
	cases := []struct {
		env       string
		zone, day string
		want      bool
	}{
		{"", "stATOM", "2026-01-10", true},
		{"on", "stJUNO", "2026-12-31", true},
		{"", "stATOM", "2025-12-31", false},
		{"off", "stATOM", "2026-01-10", false},
		{"stATOM:2026-01", "stATOM", "2026-01-31", true},
		{"stATOM:2026-01", "stATOM", "2026-02-01", false},
		{"stATOM:2026-01", "stOSMO", "2026-01-10", false},
		{"stATOM:2026-01, stOSMO", "stOSMO", "2026-11-02", true},
		{"stATOM:2026-01", "stATOM", "2025-01-10", false},
	}
	for _, c := range cases {
		if got := parseStrideConfig(c.env).applies(c.zone, c.day); got != c.want {
			t.Fatalf("TAX_STRIDE_PRICES=%q %s %s: %v", c.env, c.zone, c.day, got)
		}
	}
}

func TestStrideVoucherZoneIsExact(t *testing.T) {
	if z, ok := strideVoucherZone(apiMainnet, testStATOM); !ok || z.name != "stATOM" || z.underlying != apiUatom {
		t.Fatalf("%+v %v", z, ok)
	}
	for _, c := range [][2]string{{apiMainnet, testUnlistedSt}, {apiMainnet, "stuatom"}, {"osmosis", testStATOM}} {
		if _, ok := strideVoucherZone(c[0], c[1]); ok {
			t.Fatalf("%v treated as a listed Stride voucher", c)
		}
	}
	if len(strideVouchers) != 19 {
		t.Fatalf("listed vouchers %d, want 19", len(strideVouchers))
	}
	for denom, z := range strideVouchers {
		if _, ok := strideRates[z.name]; !ok {
			t.Fatalf("%s zone %s has no rates", denom, z.name)
		}
	}
}

// strideTestOracle serves ATOM, OSMO and JUNO prices and stATOM, stOSMO,
// stJUNO and an unlisted stATOM-named voucher's market prices for fixed days.
// A day listed in sources is served with that stored source instead of coingecko.
func strideTestOracle(t *testing.T, prices map[string]map[string]float64, sources ...map[string]map[string]string) *httptest.Server {
	t.Helper()
	symbols := map[string][2]string{
		apiUatom:                              {apiSymbolATOM, apiUatom},
		testStATOM:                            {"stATOM", "stuatom"},
		testStOSMO:                            {"stOSMO", "stuosmo"},
		testStJUNO:                            {"stJUNO", "stujuno"},
		testUnlistedSt:                        {"stATOM", "stuatom"},
		strideVouchers[testStOSMO].underlying: {"OSMO", "uosmo"},
		strideVouchers[testStJUNO].underlying: {"JUNO", "ujuno"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(apiContentType, apiJSONContentType)
		q := r.URL.Query()
		if r.URL.Path == "/denoms" {
			denoms := map[string]any{}
			for d, s := range symbols {
				denoms[d] = map[string]any{"symbol": s[0], "decimals": 6, "verified": true, "coingecko_id": s[1], "base": s[1], "ibc": d != apiUatom}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"denoms": denoms})
			return
		}
		usd, ok := prices[q.Get(apiDenom)][q.Get(apiDate)]
		source := map[bool]string{true: "coingecko"}[ok]
		for _, m := range sources {
			if v, listed := m[q.Get(apiDenom)][q.Get(apiDate)]; listed && ok {
				source = v
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"usd": usd, "found": ok, "date": map[bool]string{true: q.Get(apiDate)}[ok], "source": source})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func strideTestNode(t *testing.T) *httptest.Server {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
	}))
	t.Cleanup(node.Close)
	return node
}

func strideRow(t *testing.T, s *Server, denom, day string) Row {
	t.Helper()
	at, _ := time.Parse(apiDateLayout, day)
	return s.buildRow(apiMainnet, s.oracle.Denoms(apiMainnet), at.Add(13*time.Hour), "tx", apiReward, "in", denom, "2000000", "a", "b")
}

// Report rows, positions and /price-series apply the Stride rule the same way,
// and every output names a derived or set-aside price.
func TestStrideRowsUseRedemptionValue(t *testing.T) {
	osmo := strideVouchers[testStOSMO].underlying
	juno := strideVouchers[testStJUNO].underlying
	prices := map[string]map[string]float64{
		apiUatom:   {"2026-01-10": 2, "2026-01-17": 2, "2026-01-18": 2, "2026-05-05": 2, "2026-11-20": 2, "2026-12-01": 2, "2025-06-01": 2},
		osmo:       {"2026-11-09": 0.12},
		juno:       {"2026-01-10": 0.05},
		testStOSMO: {"2026-11-09": 0.12},
		testStJUNO: {"2026-01-10": 0.05},
		testStATOM: {
			"2026-01-10": 2,
			"2026-01-17": 3.5,
			"2026-01-18": 2,
			"2026-05-05": 0.985 * mustRate(t, "stATOM", "2026-05-05") * 2,
			"2026-12-01": 2000 * mustRate(t, "stATOM", "2026-12-01") * 2,
			"2025-06-01": 2,
		},
	}
	s := NewServer(nil, NewOracle(strideTestOracle(t, prices).URL, strideTestNode(t).URL), DefaultNativeAsset)
	derived := []struct{ denom, zone, day string }{
		{testStATOM, "stATOM", "2026-01-10"},
		{testStATOM, "stATOM", "2026-11-20"},
		{testStATOM, "stATOM", "2026-12-01"},
		{testStOSMO, "stOSMO", "2026-11-09"},
		{testStJUNO, "stJUNO", "2026-01-10"},
	}
	for _, c := range derived {
		under := prices[strideVouchers[c.denom].underlying][c.day]
		want := decimal.NewFromFloat(mustRate(t, c.zone, c.day) * under)
		row := strideRow(t, s, c.denom, c.day)
		if row.PriceMissing || !row.PriceUSD.Equal(want) || row.PriceOracleSource != priceSourceStrideRedemption {
			t.Fatalf("%s %s: %+v, want %s", c.zone, c.day, row, want)
		}
		if priceSource(row) != priceSourceStrideRedemption || !strings.Contains(row.description(), strideRedemptionNote) {
			t.Fatalf("%s %s not labelled: %s %s", c.zone, c.day, priceSource(row), row.description())
		}
		_, marketFound := prices[c.denom][c.day]
		if row.PriceMarketRejected != marketFound {
			t.Fatalf("%s %s market rejected %v, market found %v", c.zone, c.day, row.PriceMarketRejected, marketFound)
		}
		lines := mustBuildJournal(t, []Row{row}, nil)
		if len(lines) == 0 || !strings.Contains(lines[0].Memo, "["+strideRedemptionNote+"]") {
			t.Fatalf("%s %s journal memo: %+v", c.zone, c.day, lines)
		}
		if got := seriesPoint(t, s, c.denom, c.day); !got.Found || !decimal.NewFromFloat(got.USD).Equal(want) {
			t.Fatalf("%s %s price-series %+v, want %s", c.zone, c.day, got, want)
		}
		if p, ok := s.positionPrice(apiMainnet, c.day)(c.denom); !ok || !p.Equal(want) {
			t.Fatalf("%s %s position price %s %v, want %s", c.zone, c.day, p, ok, want)
		}
	}

	kept := strideRow(t, s, testStATOM, "2026-05-05")
	if !kept.PriceUSD.Equal(decimal.NewFromFloat(prices[testStATOM]["2026-05-05"])) || kept.PriceMarketRejected || priceSource(kept) != priceSourceReference {
		t.Fatalf("in-band market price not kept: %+v", kept)
	}
	glitchKept := strideRow(t, s, testStATOM, "2026-01-17")
	if !glitchKept.PriceUSD.Equal(decimal.NewFromFloat(3.5)) || glitchKept.PriceMarketRejected {
		t.Fatalf("market inside the rates around a day without one not kept: %+v", glitchKept)
	}

	held := strideRow(t, s, testStATOM, "2026-01-18")
	if !held.PriceMissing || !held.PriceUSD.IsZero() || !held.PriceMarketRejected || priceSource(held) != "missing" {
		t.Fatalf("implausible market on a day without a rate not held: %+v", held)
	}
	if d := held.description(); !strings.Contains(d, strideRejectedNote) || !strings.Contains(d, "(price missing)") {
		t.Fatalf("held row description: %s", d)
	}
	if got := seriesPoint(t, s, testStATOM, "2026-01-18"); got.Found {
		t.Fatalf("price-series published a held price: %+v", got)
	}

	old := strideRow(t, s, testStATOM, "2025-06-01")
	if !old.PriceUSD.Equal(decimal.NewFromInt(2)) || old.PriceOracleSource != "coingecko" {
		t.Fatalf("a 2025 price changed: %+v", old)
	}

	rec := httptest.NewRecorder()
	writeStrideMetrics(rec)
	for _, want := range []string{
		`tax_stride_price_days_total{zone="stATOM",outcome="market_rejected_derived"}`,
		`tax_stride_price_days_total{zone="stATOM",outcome="market_rejected_missing"}`,
		`tax_stride_price_days_total{zone="stATOM",outcome="derived"}`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("metrics lack %s:\n%s", want, rec.Body.String())
		}
	}
}

// Rows the Stride rule does not cover are byte-identical with it on and off:
// ATOM, an unlisted voucher with a Stride base, and a listed voucher before 2026.
func TestStrideRuleLeavesOtherPricesUnchanged(t *testing.T) {
	prices := map[string]map[string]float64{
		apiUatom:       {"2026-01-10": 2, "2025-06-01": 2},
		testUnlistedSt: {"2026-01-10": 2},
		testStATOM:     {"2025-06-01": 2},
	}
	srv := strideTestOracle(t, prices)
	node := strideTestNode(t)
	on := NewServer(nil, NewOracle(srv.URL, node.URL), DefaultNativeAsset)
	offOracle := NewOracle(srv.URL, node.URL)
	offOracle.stride = parseStrideConfig("off")
	off := NewServer(nil, offOracle, DefaultNativeAsset)
	for _, c := range []struct{ denom, day string }{
		{apiUatom, "2026-01-10"}, {testUnlistedSt, "2026-01-10"}, {testUnlistedSt, "2026-03-01"},
		{testStATOM, "2025-06-01"}, {testStATOM, "2025-06-02"},
	} {
		a, b := strideRow(t, on, c.denom, c.day), strideRow(t, off, c.denom, c.day)
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if string(ja) != string(jb) || a.description() != b.description() || priceSource(a) != priceSource(b) {
			t.Fatalf("%s %s differs with the Stride rule on:\n%s\n%s", c.denom, c.day, ja, jb)
		}
		if strings.Contains(string(ja), "PriceMarketRejected") {
			t.Fatalf("%s %s carries the Stride field: %s", c.denom, c.day, ja)
		}
	}
	if row := strideRow(t, on, testUnlistedSt, "2026-01-10"); !row.PriceUSD.Equal(decimal.NewFromInt(2)) {
		t.Fatalf("unlisted voucher repriced: %+v", row)
	}
}

// An oracle row stored with the stride-redemption-rate source (a data
// correction) is served and labelled as a Stride redemption price, with the
// rule on or off.
func TestStoredStrideRedemptionRowsAreLabelled(t *testing.T) {
	juno := strideVouchers[testStJUNO].underlying
	corrected := mustRate(t, "stJUNO", "2026-01-10") * 0.05
	prices := map[string]map[string]float64{
		juno:       {"2026-01-10": 0.05},
		testStJUNO: {"2026-01-10": corrected},
	}
	sources := map[string]map[string]string{testStJUNO: {"2026-01-10": priceSourceStrideRedemption}}
	srv := strideTestOracle(t, prices, sources)
	node := strideTestNode(t)
	for _, mode := range []string{"on", "off"} {
		o := NewOracle(srv.URL, node.URL)
		o.stride = parseStrideConfig(mode)
		row := strideRow(t, NewServer(nil, o, DefaultNativeAsset), testStJUNO, "2026-01-10")
		if row.PriceMissing || !row.PriceUSD.Equal(decimal.NewFromFloat(corrected)) || row.PriceMarketRejected {
			t.Fatalf("%s: stored correction not served: %+v", mode, row)
		}
		if row.PriceOracleSource != priceSourceStrideRedemption || priceSource(row) != priceSourceStrideRedemption {
			t.Fatalf("%s: stored correction source %q, %q", mode, row.PriceOracleSource, priceSource(row))
		}
		if !strings.Contains(row.description(), strideRedemptionNote) {
			t.Fatalf("%s: description %s", mode, row.description())
		}
		lines := mustBuildJournal(t, []Row{row}, nil)
		if len(lines) == 0 || !strings.Contains(lines[0].Memo, "["+strideRedemptionNote+"]") {
			t.Fatalf("%s: journal memo %+v", mode, lines)
		}
	}
}

// A market price outside the band that is not a feed error, or on a day
// whose redemption is unproven, keeps its value and is flagged in the row,
// its description, the journal and the metric; stored DefiLlama and Osmosis
// DEX prices in the band are served as market prices, and a stored
// stride-redemption-rate row keeps that label.
func TestStrideFlaggedAndStoredSourceRows(t *testing.T) {
	osmo := strideVouchers[testStOSMO].underlying
	discount := 0.661 * mustRate(t, "stOSMO", "2026-11-13") * 0.12
	dex := 0.97 * mustRate(t, "stATOM", "2026-01-10") * 2.59
	archive := 0.987 * mustRate(t, "stATOM", "2026-01-12") * 2.6
	redemption := mustRate(t, "stOSMO", "2026-11-12") * 0.12
	prices := map[string]map[string]float64{
		apiUatom:   {"2026-01-10": 2.59, "2026-01-12": 2.6},
		osmo:       {"2026-11-02": 0.12, "2026-11-12": 0.12, "2026-11-13": 0.12},
		testStOSMO: {"2026-11-02": 0.12, "2026-11-12": redemption, "2026-11-13": discount},
		testStATOM: {"2026-01-10": dex, "2026-01-12": archive},
	}
	sources := map[string]map[string]string{
		testStATOM: {"2026-01-10": "osmosis-dex-daily-open", "2026-01-12": "defillama-coingecko-daily"},
		testStOSMO: {"2026-11-12": priceSourceStrideRedemption},
	}
	s := NewServer(nil, NewOracle(strideTestOracle(t, prices, sources).URL, strideTestNode(t).URL), DefaultNativeAsset)

	for _, c := range []struct {
		name, denom, day string
		usd              float64
		oracleSource     string
		source           string
		flagged          bool
		note             string
	}{
		{"post-freeze discount", testStOSMO, "2026-11-13", discount, "coingecko", priceSourceReference, true, strideFlaggedNote},
		{"stOSMO at the OSMO price before redemption is proven", testStOSMO, "2026-11-02", 0.12, "coingecko", priceSourceReference, true, strideFlaggedNote},
		{"stored redemption row", testStOSMO, "2026-11-12", redemption, priceSourceStrideRedemption, priceSourceStrideRedemption, false, strideRedemptionNote},
		{"stored Osmosis DEX open", testStATOM, "2026-01-10", dex, "osmosis-dex-daily-open", priceSourceOsmosisDEX, false, ""},
		{"stored DefiLlama archive", testStATOM, "2026-01-12", archive, "defillama-coingecko-daily", priceSourceReference, false, ""},
	} {
		row := strideRow(t, s, c.denom, c.day)
		if row.PriceMissing || !row.PriceUSD.Equal(decimal.NewFromFloat(c.usd)) || row.PriceOracleSource != c.oracleSource ||
			priceSource(row) != c.source || row.PriceMarketFlagged != c.flagged || row.PriceMarketRejected {
			t.Fatalf("%s: %s %s %+v", c.name, priceSource(row), row.PriceUSD, row)
		}
		desc := row.description()
		if c.note != "" && !strings.Contains(desc, c.note) {
			t.Fatalf("%s: description %q lacks %q", c.name, desc, c.note)
		}
		if c.note == "" && (strings.Contains(desc, strideRedemptionNote) || strings.Contains(desc, strideFlaggedNote)) {
			t.Fatalf("%s: market row described as %q", c.name, desc)
		}
		if c.flagged {
			lines := mustBuildJournal(t, []Row{row}, nil)
			if len(lines) == 0 || !strings.Contains(lines[0].Memo, "[market price outside the Stride redemption band, kept]") {
				t.Fatalf("%s journal memo: %+v", c.name, lines)
			}
		}
	}
	rec := httptest.NewRecorder()
	writeStrideMetrics(rec)
	if want := `tax_stride_price_days_total{zone="stOSMO",outcome="market_flagged"}`; !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("metrics lack %s:\n%s", want, rec.Body.String())
	}
}

// A day after the rate freeze, before the zone's redemption is proven, with no
// market price stays unpriced and says why in the row, the journal and the
// metric; the derived value is not used.
func TestStrideUnprovenNoMarketRowsUnpriced(t *testing.T) {
	evmos := strideVouchers[testStEVMOS].underlying
	prices := map[string]map[string]float64{evmos: {"2026-10-20": 0.001, "2026-09-20": 0.001}}
	s := NewServer(nil, NewOracle(strideTestOracle(t, prices).URL, strideTestNode(t).URL), DefaultNativeAsset)

	row := strideRow(t, s, testStEVMOS, "2026-10-20")
	if !row.PriceMissing || !row.PriceRedemptionUnproven || row.PriceMarketRejected || row.PriceMarketFlagged || priceSource(row) != "missing" {
		t.Fatalf("unproven day not unpriced: %+v", row)
	}
	if !strings.Contains(row.description(), strideUnprovenNote) {
		t.Fatalf("unproven row description: %s", row.description())
	}
	if p, ok := s.positionPrice(apiMainnet, "2026-10-20")(testStEVMOS); ok {
		t.Fatalf("unproven day position price %s", p)
	}
	if got := seriesPoint(t, s, testStEVMOS, "2026-10-20"); got.Found {
		t.Fatalf("unproven day price-series %+v", got)
	}
	rec := httptest.NewRecorder()
	writeStrideMetrics(rec)
	if want := `tax_stride_price_days_total{zone="stEVMOS",outcome="unproven_no_market"}`; !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("metrics lack %s:\n%s", want, rec.Body.String())
	}

	before := strideRow(t, s, testStEVMOS, "2026-09-20")
	if want := decimal.NewFromFloat(mustRate(t, "stEVMOS", "2026-09-20") * 0.001); before.PriceMissing || !before.PriceUSD.Equal(want) ||
		before.PriceRedemptionUnproven || priceSource(before) != priceSourceStrideRedemption {
		t.Fatalf("pre-freeze stEVMOS day not derived: %+v", before)
	}
}
