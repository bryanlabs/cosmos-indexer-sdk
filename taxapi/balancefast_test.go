package taxapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestDecodeHoldingsFastMatchesJSON(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	random := func() ledgerHoldings {
		h := ledgerHoldings{Liquid: map[string]*big.Int{}, Delegations: map[string]*big.Int{}, DelegationError: map[string]*big.Int{}}
		for i := 0; i < 200; i++ {
			n := new(big.Int).Lsh(big.NewInt(rng.Int63()), uint(rng.Intn(90)))
			h.Liquid[fmt.Sprintf("cosmosvaloper1v%03d/%d", rng.Intn(50), rng.Intn(9000))] = n
		}
		h.Liquid["transfer/channel-0/uatom"] = big.NewInt(0)
		h.Delegations["cosmosvaloper1a"] = big.NewInt(123)
		h.DelegationError["cosmosvaloper1a"] = big.NewInt(2)
		return h
	}
	canonical, err := encodeHoldings(random())
	require.NoError(t, err)
	texts := []string{
		canonical,
		`{}`,
		`{"liquid":{}}`,
		`{"liquid":{"uatom":"1500","ibc/AB":"7"},"unbonding":{"v":"-3"}}`,
		`{"liquid":{"uatom":"+15"}}`,
		`{"liquid":{"uatom":"1.5"}}`,
		`{"liquid":{"uatom":15}}`,
		`{"liquid":{"uatom":null}}`,
		`{"liquid":null}`,
		`{"liquid": {"uatom": "1500"}}`,
		`{"liquid": {"uatom": "1500", "ibc/AB": "7"}, "delegations": {"cosmosvaloper1x": "1208925819614629174706176"}, "unbonding": {}}`,
		" {\n\t\"liquid\" :\r{ \"uatom\" : \"1\" } } ",
		`{"liquid": {"uatom": "1"}, }`,
		`{"liquid": {"uatom": "1", }}`,
		`{"liquid": {"uatom" "1"}}`,
		`{"liquid": {"uatom": " 1"}}`,
		`{"Liquid":{"uatom":"1500"}}`,
		`{"liquid":{"uatom":"1"},"liquid":{"ufoo":"2"}}`,
		`{"liquid":{"uatom":"1","uatom":"2"}}`,
		`{"liquid":{"uatom":"1"}}`,
		`{"liquid":{"ué":"1"}}`,
		`{"other":{"uatom":"1"}}`,
		`{"liquid":{"uatom":"1"}} `,
		`{"liquid":{"uatom":"1"}`,
		`{"liquid":{"uatom":"1"},}`,
		`{"liquid":{"uatom":"1",}}`,
		`{"liquid":{"uatom":""}}`,
		`{"liquid":{"":"1"}}`,
		`[]`,
		``,
	}
	fastHits := 0
	for _, text := range texts {
		want, wantErr := decodeHoldingsJSON(9, text)
		got, gotErr := decodeHoldings(9, text)
		if _, ok := decodeHoldingsFast(9, text); ok {
			fastHits++
		}
		if wantErr != nil {
			require.Error(t, gotErr, text)
			require.Equal(t, wantErr.Error(), gotErr.Error(), text)
			continue
		}
		require.NoError(t, gotErr, text)
		require.Equal(t, want, got, text)
	}
	require.Equal(t, 11, fastHits, "the fast path reads only plain stored text")
}

func TestWriteBalanceJSONMatchesEncoder(t *testing.T) {
	p := decimal.RequireFromString("12.3456789")
	v := decimal.RequireFromString("-0.01")
	lines := []BalanceLine{
		{Bucket: "liquid", Denom: "uatom", Symbol: "ATOM", AmountBase: "1500", Quantity: decimal.RequireFromString("0.0015"), PriceUSD: &p, ValueUSD: &v},
		{Bucket: "staked", Validator: "cosmosvaloper1x", Denom: "uatom", Symbol: "ATOM", AmountBase: "7", Quantity: decimal.New(7, -6), Approximate: true, MaxErrorBase: "2"},
		{Bucket: "liquid", Denom: "cosmosvaloper1y/42", Symbol: "cosmosvaloper1y/42", AmountBase: "1", Quantity: decimal.New(1, -6), PriceMissing: true, DecimalsAssumed: true},
		{Bucket: "liquid", Denom: "factory/a/<b>&c", Symbol: "say \"hi\"\\ \n\t   é 🙂", AmountBase: "0", Quantity: decimal.Zero, PriceMissing: true},
		{Bucket: "liquid", Denom: "bad\xffutf8", Symbol: "\x01\x7f", AmountBase: "-9", Quantity: decimal.New(-9, 3)},
	}
	s := &Server{native: DefaultNativeAsset}
	bt := time.Date(2026, 12, 19, 23, 59, 59, 0, time.UTC)
	bodies := []map[string]any{}
	for _, ls := range [][]BalanceLine{lines, {}, nil, lines[:1]} {
		hb := HistoricalBalance{Address: "cosmos1test", Date: "2026-12-19", Status: balanceExact, Height: 5, BlockTime: &bt, AnchorHeight: 6, Lines: ls, TotalUSD: decimal.RequireFromString("1.25"), UnpricedLines: 2}
		b := s.historicalBalanceJSON(hb)
		bodies = append(bodies, b)
		withChain := s.historicalBalanceJSON(hb)
		withChain["chain_id"] = "cosmoshub-4"
		withChain["reporting_currency"] = "USD"
		bodies = append(bodies, withChain)
	}
	bodies = append(bodies,
		map[string]any{"holdings": lines},
		map[string]any{"a": 1, "holdings": lines},
		map[string]any{"holdings": lines, "z": "<&>"},
		map[string]any{"holdings": []map[string]any{{"x": 1}}, "a": 2},
	)
	for i, body := range bodies {
		var got bytes.Buffer
		writeBalanceJSON(&got, body)
		require.Equal(t, string(writeJSONBytes(body)), got.String(), "body %d", i)
	}
}

// TestBalanceSeededMissesRenewAndRefresh covers the seeded price misses a
// stored balance day relies on: they are reused and renewed without asking
// the oracle, they never stand in for a found price, and they stop counting
// once the oracle's denom listing changes.
func TestBalanceSeededMissesRenewAndRefresh(t *testing.T) {
	day := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	date := day.Format(apiDateLayout)
	var prices, denomsCalls atomic.Int32
	var listNew atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/denoms":
			denomsCalls.Add(1)
			if listNew.Load() {
				fmt.Fprint(w, `{"denoms":{"uatom":{"symbol":"ATOM","decimals":6,"verified":true,"coingecko_id":"cosmos"},"unew":{"symbol":"NEW","decimals":6,"verified":true,"coingecko_id":"new"}}}`)
				return
			}
			fmt.Fprint(w, `{"denoms":{"uatom":{"symbol":"ATOM","decimals":6,"verified":true,"coingecko_id":"cosmos"}}}`)
		case bankListingPath:
			fmt.Fprint(w, `{"metadatas":[{"base":"uatom","symbol":"ATOM","denom_units":[{"exponent":6}]}],"pagination":{}}`)
		case "/price":
			prices.Add(1)
			switch r.URL.Query().Get(apiDenom) {
			case "uatom":
				fmt.Fprint(w, `{"found":true,"usd":5,"date":"2025-01-01","source":"fixture"}`)
			case "unew":
				fmt.Fprint(w, `{"found":true,"usd":3,"date":"2025-01-01","source":"fixture"}`)
			default:
				fmt.Fprint(w, `{"found":false}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := &Server{oracle: NewOracle(srv.URL, srv.URL), native: DefaultNativeAsset}
	h := ledgerHoldings{Liquid: map[string]*big.Int{apiUatom: big.NewInt(1000000), "unew": big.NewInt(2000000)}}
	for i := 0; i < 40; i++ {
		h.Liquid[fmt.Sprintf("cosmosvaloper1v/%d", i)] = big.NewInt(1)
	}
	fill := func() HistoricalBalance {
		var hb HistoricalBalance
		s.fillBalanceLinesWith(apiMainnet, s.oracle.Denoms(apiMainnet), &hb, h, day, false)
		require.Len(t, hb.Lines, 42)
		return hb
	}
	age := func(by time.Duration) {
		s.oracle.mu.Lock()
		for k, e := range s.oracle.prices {
			e.cached = e.cached.Add(-by)
			s.oracle.prices[k] = e
		}
		s.oracle.mu.Unlock()
	}
	first := fill()
	require.EqualValues(t, 1, prices.Load(), "only the listed denom asks the oracle")
	require.Equal(t, 41, first.UnpricedLines)

	// Reuse: a warm read asks nothing.
	require.Equal(t, first, fill())
	require.EqualValues(t, 1, prices.Load())

	// Renewal: past the miss TTL the unlisted denoms are proved missing again
	// by the same listing instead of 41 sequential oracle requests. The ATOM
	// price (a settled day) is kept.
	age(priceMissTTL + time.Second)
	require.Equal(t, first, fill())
	require.EqualValues(t, 1, prices.Load(), "seeded misses renew without oracle requests")

	// A seed never replaces a found price, and a found price is not renewed
	// by seeding.
	s.oracle.seedMissingPrice(apiMainnet, s.oracle.Denoms(apiMainnet), apiUatom, date, true)
	usd, _, found := s.oracle.PriceAtSource(apiMainnet, apiUatom, date)
	require.True(t, found)
	require.Equal(t, 5.0, usd)

	// Refresh on oracle change: once the listing names a new asset, its seeded
	// miss no longer counts and its price is asked for at once, inside the
	// miss TTL.
	listNew.Store(true)
	s.oracle.mu.Lock()
	s.oracle.at[apiMainnet] = time.Time{}
	s.oracle.mu.Unlock()
	before := denomsCalls.Load()
	got := fill()
	require.Equal(t, before+1, denomsCalls.Load(), "the denom listing was refreshed")
	require.EqualValues(t, 2, prices.Load(), "the newly listed denom was asked for once")
	require.Equal(t, 40, got.UnpricedLines)
	for _, l := range got.Lines {
		if l.Denom == "unew" {
			require.False(t, l.PriceMissing)
			require.Equal(t, "3", l.PriceUSD.String())
			require.Equal(t, "6", l.ValueUSD.String())
		}
	}

	// A seed made from a listing that is no longer current is not served.
	old := map[string]DenomMeta{apiUatom: {Symbol: "ATOM", Decimals: 6, Verified: true}}
	s.oracle.seedMissingPrice(apiMainnet, old, "uother", date, true)
	n := prices.Load()
	_, _, found = s.oracle.PriceAtSource(apiMainnet, "uother", date)
	require.False(t, found)
	require.Equal(t, n+1, prices.Load(), "a seed from a replaced listing is asked of the oracle")
}

// TestBalanceSeededMissesKeepPrices checks, for a fixed set of assets and
// days, that the price series a balance read uses hashes the same with seeded
// misses renewed and with every lookup sent to the oracle.
func TestBalanceSeededMissesKeepPrices(t *testing.T) {
	listed := map[string]float64{apiUatom: 5.25, "uosmo": 0.5, "ustars": 0.0125}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/denoms":
			fmt.Fprint(w, `{"denoms":{"uatom":{"symbol":"ATOM","decimals":6,"verified":true,"coingecko_id":"cosmos"},"uosmo":{"symbol":"OSMO","decimals":6,"verified":true,"coingecko_id":"osmosis"},"ustars":{"symbol":"STARS","decimals":6,"verified":true,"coingecko_id":"stargaze"}}}`)
		case bankListingPath:
			fmt.Fprint(w, `{"metadatas":[{"base":"uatom","symbol":"ATOM","denom_units":[{"exponent":6}]}],"pagination":{}}`)
		case "/price":
			q := r.URL.Query()
			usd, ok := listed[q.Get(apiDenom)]
			if !ok {
				fmt.Fprint(w, `{"found":false}`)
				return
			}
			d, _ := time.Parse(apiDateLayout, q.Get(apiDate))
			fmt.Fprintf(w, `{"found":true,"usd":%g,"date":%q,"source":"fixture"}`, usd*float64(1+d.YearDay()%7), q.Get(apiDate))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	h := ledgerHoldings{Liquid: map[string]*big.Int{}, Delegations: map[string]*big.Int{"cosmosvaloper1a": big.NewInt(42000000)}}
	for d := range listed {
		h.Liquid[d] = big.NewInt(3000000)
	}
	for i := 0; i < 30; i++ {
		h.Liquid[fmt.Sprintf("cosmosvaloper1v/%d", i)] = big.NewInt(int64(i + 1))
		h.Liquid[fmt.Sprintf("factory/x/t%d", i)] = big.NewInt(7)
	}
	recent := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	days := []time.Time{time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 6, 30, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), recent}
	series := func(hb HistoricalBalance) string {
		var b strings.Builder
		for _, l := range hb.Lines {
			price := "missing"
			if l.PriceUSD != nil {
				price = l.PriceUSD.String() + " " + l.ValueUSD.String() + "|fixture-priced"
			}
			fmt.Fprintf(&b, "%s|%s|%s|%s\n", hb.Date, l.Bucket, l.Denom, price)
		}
		return b.String()
	}
	hash := func(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }

	// Reference: every line priced through the oracle with no warming.
	ref := &Server{oracle: NewOracle(srv.URL, srv.URL), native: DefaultNativeAsset}
	var want strings.Builder
	for _, d := range days {
		hb := HistoricalBalance{Date: d.Format(apiDateLayout)}
		ref.fillBalanceLinesSequential(apiMainnet, ref.oracle.Denoms(apiMainnet), &hb, h, d, false)
		want.WriteString(series(hb))
	}
	// Warmed, warm again, and again after every cached entry aged past both TTLs.
	s := &Server{oracle: NewOracle(srv.URL, srv.URL), native: DefaultNativeAsset}
	for pass := 0; pass < 3; pass++ {
		if pass == 2 {
			s.oracle.mu.Lock()
			for k, e := range s.oracle.prices {
				e.cached = e.cached.Add(-priceUnsettledTTL - time.Minute)
				s.oracle.prices[k] = e
			}
			s.oracle.mu.Unlock()
		}
		var got strings.Builder
		for _, d := range days {
			hb := HistoricalBalance{Date: d.Format(apiDateLayout)}
			s.fillBalanceLinesWith(apiMainnet, s.oracle.Denoms(apiMainnet), &hb, h, d, false)
			got.WriteString(series(hb))
		}
		require.Equal(t, hash(want.String()), hash(got.String()), "pass %d", pass)
	}
	require.Equal(t, 4*len(days), strings.Count(want.String(), "|fixture-priced"), "each listed asset is priced on each day")
}

// BenchmarkBalanceWrite29112 compares encoding/json with writeBalanceJSON on
// a body of the heaviest stored day's size.
func BenchmarkBalanceWrite29112(b *testing.B) {
	p := decimal.RequireFromString("5.123456")
	h := HistoricalBalance{Status: balanceExact, Date: "2026-12-19"}
	for i := 0; i < 29112; i++ {
		l := BalanceLine{Bucket: "liquid", Denom: fmt.Sprintf("cosmosvaloper1abcdefghijklmnopqrstuvwxyz0123456789abcd/%d", i), AmountBase: "123456789", Quantity: decimal.New(123456789, -6), PriceMissing: true, DecimalsAssumed: true}
		l.Symbol = l.Denom
		if i%150 == 0 {
			v := l.Quantity.Mul(p).Round(2)
			l.PriceUSD, l.ValueUSD, l.PriceMissing, l.DecimalsAssumed = &p, &v, false, false
		}
		h.Lines = append(h.Lines, l)
	}
	s := &Server{native: DefaultNativeAsset}
	body := s.historicalBalanceJSON(h)
	var got bytes.Buffer
	writeBalanceJSON(&got, body)
	if !bytes.Equal(writeJSONBytes(body), got.Bytes()) {
		b.Fatal("bodies differ")
	}
	for _, kind := range []string{"encoding-json", "writeBalanceJSON"} {
		b.Run(kind, func(b *testing.B) {
			n := 0
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				if kind == "encoding-json" {
					writeJSON(rec, body)
				} else {
					writeBalanceJSON(rec, body)
				}
				n = rec.Body.Len()
			}
			b.ReportMetric(float64(n), "json-bytes")
		})
	}
	text, err := encodeHoldings(ledgerHoldings{Liquid: func() map[string]*big.Int {
		m := map[string]*big.Int{}
		for _, l := range h.Lines {
			m[l.Denom] = big.NewInt(123456789)
		}
		return m
	}()})
	if err != nil {
		b.Fatal(err)
	}
	for _, kind := range []string{"decode-json", "decode-fast"} {
		b.Run(kind, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				var err error
				if kind == "decode-json" {
					_, err = decodeHoldingsJSON(1, text)
				} else {
					_, err = decodeHoldings(1, text)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// writeJSONBytes is what writeJSON writes for body.
func writeJSONBytes(body map[string]any) []byte {
	rec := httptest.NewRecorder()
	writeJSON(rec, body)
	return rec.Body.Bytes()
}

// TestDecodeHoldingsFastReadsJSONB checks that holdings as Postgres returns
// them from a jsonb column take the fast path and decode as encoding/json
// reads them.
func TestDecodeHoldingsFastReadsJSONB(t *testing.T) {
	db := balanceDaysTestDB(t)
	h := ledgerHoldings{
		Liquid:          map[string]*big.Int{"uatom": big.NewInt(1500), "cosmosvaloper1abc/7": big.NewInt(3), "ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2": new(big.Int).Lsh(big.NewInt(1), 90)},
		Delegations:     map[string]*big.Int{"cosmosvaloper1x": big.NewInt(-4)},
		DelegationError: map[string]*big.Int{"cosmosvaloper1x": big.NewInt(1)},
	}
	text, err := encodeHoldings(h)
	require.NoError(t, err)
	require.NoError(t, db.Exec("INSERT INTO tax_balance_days (chain, address, day, height, status, holdings) VALUES ('c', 'a', '2025-01-01', 1, 'exact', ?::jsonb)", text).Error)
	var stored string
	require.NoError(t, db.Raw("SELECT holdings::text FROM tax_balance_days WHERE chain = 'c' AND address = 'a'").Scan(&stored).Error)
	require.NotEqual(t, text, stored, "jsonb returns its own spacing and key order")
	fast, ok := decodeHoldingsFast(1, stored)
	require.True(t, ok)
	want, err := decodeHoldingsJSON(1, stored)
	require.NoError(t, err)
	require.Equal(t, want, fast)
	again, err := encodeHoldings(fast)
	require.NoError(t, err)
	require.Equal(t, text, again)
}

func TestIBCBaseDenomEarlyReturnMatchesSplit(t *testing.T) {
	split := func(denom string) (string, bool) {
		parts := strings.Split(denom, "/")
		i := 0
		for i+1 < len(parts) && (parts[i] == apiTransfer || strings.HasPrefix(parts[i], "08-wasm-")) {
			i += 2
		}
		if i == 0 {
			return denom, false
		}
		return strings.Join(parts[i:], "/"), true
	}
	for _, d := range []string{"", "/", "uatom", "transfer", "transfer/", "transfer/channel-0", "transfer/channel-0/uosmo", "transfer/channel-0/transfer/channel-1/uosmo",
		"08-wasm-1369/channel-3/uatom", "08-wasm-", "08-wasm-/x", "cosmosvaloper1abc/42", "factory/osmo1x/token", "ibc/ABC", "Transfer/channel-0/u", "transferx/channel-0/u",
		"transfer/channel-0/08-wasm-2/channel-9/stuatom", "/transfer/channel-0/u", "transfer//u"} {
		wantBase, wantOK := split(d)
		gotBase, gotOK := ibcBaseDenom(d)
		require.Equal(t, wantBase, gotBase, d)
		require.Equal(t, wantOK, gotOK, d)
	}
}
