package taxapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestFXUSDDefaultCompatibilityPostgres(t *testing.T) {
	s, wallet, val := fxHTTPFixture(t)
	for _, path := range []string{"/events", "/income", "/journal", "/positions", "/delegator-report", "/balance-statement", "/balance", "/validator-statement"} {
		for _, format := range []string{apiCSV, "json"} {
			if path == "/events" {
				format = apiGeneric
			}
			q := url.Values{apiAddress: {wallet}, apiValidator: {val}, apiStart: {"2026-05-20"}, apiEnd: {"2026-05-22"}, apiDate: {"2026-05-20"}, "dates": {"2026-05-20"}, "api_key": {"fx-fixture-only"}, apiFormat: {format}}
			before := fxHTTPCall(t, s, path, q).Body.String()
			q.Set("reporting_currency", "USD")
			after := fxHTTPCall(t, s, path, q).Body.String()
			require.True(t, withoutStatementGeneratedAt(before) == withoutStatementGeneratedAt(after), "USD must preserve the default response on %s (%s)", path, format)
			require.NotContains(t, after, "fx_rate")
		}
	}
}

func TestFXExportVariants(t *testing.T) {
	day := time.Date(2026, 5, 20, 23, 30, 0, 0, time.FixedZone("fixture", -2*60*60))
	row := Row{Time: day, Category: apiReward, Direction: "in", Amount: decimal.RequireFromString("1.234567"), PriceUSD: decimal.NewFromInt(2), ValueUSD: decimal.RequireFromString("2.469134"), Symbol: "ATOM", Denom: apiUatom}
	for _, format := range []string{apiGeneric, apiKoinly, apiCryptotaxcalculator, apiSumm, apiCointracker} {
		f := fxFixture(t, "CHF")
		recs, err := f.eventsCSV(format, []Row{row}, false, false, false, false)
		require.NoError(t, err)
		require.Len(t, recs, 2)
		idx := fxIndex(recs[0])
		require.Equal(t, "0.9", recs[1][idx["fx_rate"]], "UTC day, not the event's local date")
		require.Equal(t, "2.22", recs[1][idx["value_chf"]])
		// Original importer columns retain USD; FX fields are audit additions.
		if format != apiGeneric {
			require.Equal(t, "1.8", recs[1][idx["unit_price_chf"]])
		}
	}
	for _, format := range []string{apiCryptotaxcalculator, apiSumm} {
		f := fxFixture(t, "EUR")
		recs, err := f.eventsCSV(format, []Row{row}, true, false, false, false)
		require.NoError(t, err)
		idx := fxIndex(recs[0])
		require.Equal(t, "1.98", recs[1][idx["value_eur"]])
	}
}

func TestFXPositionSourcesBeforeRounding(t *testing.T) {
	f := fxFixture(t, "CHF")
	row := Row{Time: time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC), Category: apiReward, Direction: "in", Symbol: "ATOM", Denom: apiUatom, Amount: decimal.RequireFromString("1.003"), PriceUSD: decimal.NewFromInt(2), ValueUSD: decimal.RequireFromString("2.006")}
	p, exact := positionsAsOf([]Row{row}, row.Time.Add(time.Hour), false).positionsExact("", func(string) (decimal.Decimal, bool) { return decimal.NewFromInt(2), true })
	require.Len(t, p, 1)
	m := jsonObject(p[0])
	require.Equal(t, "2.01", m["market_value_usd"])
	require.NoError(t, f.jsonUSDExact(m, "2026-05-20", exact[0]))
	require.Equal(t, "1.60", m["market_value_chf"])
	require.Equal(t, "1.60", m["cost_basis_chf"])
	require.Equal(t, "2.01", m["market_value_usd"])
}

func TestFXMissingBalanceValuesStayMissing(t *testing.T) {
	f := fxFixture(t, "GBP")
	b := HistoricalBalance{Date: "2026-05-20", Status: balanceIncompleteS}
	m := map[string]any{"total_usd": nil}
	require.NoError(t, f.balanceJSON(m, b))
	require.Nil(t, m["total_gbp"])
	require.Empty(t, f.points)
	b.Status = balanceExact
	b.Lines = []BalanceLine{{PriceMissing: true}}
	m = map[string]any{"total_usd": "0.00"}
	require.NoError(t, f.balanceJSON(m, b))
	lines := m["holdings"].([]map[string]any)
	require.Nil(t, lines[0]["price_gbp"])
	require.Nil(t, lines[0]["value_gbp"])
}

func TestFXCancellationDoesNotPoisonSharedCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(fxTestXML)) }))
	defer server.Close()
	o := NewFXOracle()
	o.url = server.URL
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := o.Rate(ctx, "CHF", "2026-05-20")
	require.ErrorIs(t, err, context.Canceled)
	p, err := o.Rate(context.Background(), "CHF", "2026-05-20")
	require.NoError(t, err)
	require.Equal(t, "0.8", p.Rate)
}

func TestFXUnavailableDoesNotWriteCSVPostgres(t *testing.T) {
	s, wallet, _ := fxHTTPFixture(t)
	offline := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "offline", 503) }))
	defer offline.Close()
	s.fx = NewFXOracle()
	s.fx.url = offline.URL
	for _, path := range []string{"/events", "/income", "/journal", "/positions", "/balance-statement"} {
		q := url.Values{apiAddress: {wallet}, apiStart: {"2026-05-20"}, apiEnd: {"2026-05-22"}, apiDate: {"2026-05-20"}, "dates": {"2026-05-20"}, apiFormat: {apiCSV}, "reporting_currency": {"CHF"}}
		if path == "/events" {
			q.Set(apiFormat, apiGeneric)
		}
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path+"?"+q.Encode(), nil))
		require.Equal(t, 503, rr.Code, "endpoint %s", path)
		require.False(t, strings.Contains(rr.Header().Get("Content-Type"), "text/csv"))
		require.Empty(t, rr.Header().Get("Content-Disposition"))
	}
}
