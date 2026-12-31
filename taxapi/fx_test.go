package taxapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

const fxTestXML = `<?xml version="1.0"?><gesmes:Envelope xmlns:gesmes="http://www.gesmes.org/xml/2002-08-01" xmlns="http://www.ecb.int/vocabulary/2002-08-01/eurofxref"><Cube>
<Cube time="2026-05-21"><Cube currency="USD" rate="1.25"/><Cube currency="CHF" rate="1.125"/><Cube currency="GBP" rate="1.25"/></Cube>
<Cube time="2026-05-20"><Cube currency="USD" rate="1.25"/><Cube currency="CHF" rate="1"/><Cube currency="GBP" rate="0.75"/></Cube>
<Cube time="2025-12-24"><Cube currency="USD" rate="1.25"/><Cube currency="CHF" rate="1"/><Cube currency="GBP" rate="0.75"/></Cube>
</Cube></gesmes:Envelope>`

func fxFixtureOracle(t *testing.T) *FXOracle {
	t.Helper()
	fs, err := parseFX(strings.NewReader(fxTestXML))
	require.NoError(t, err)
	return &FXOracle{fixings: fs, loaded: time.Now(), points: map[string]FXPoint{}}
}
func fxFixture(t *testing.T, ccy string) *reportingFX {
	return &reportingFX{currency: ccy, oracle: fxFixtureOracle(t), ctx: context.Background(), points: map[string]FXPoint{}}
}
func fxIndex(header []string) map[string]int {
	m := map[string]int{}
	for i, k := range header {
		m[k] = i
	}
	return m
}

func TestFXSelection(t *testing.T) {
	fs, err := parseFX(strings.NewReader(fxTestXML))
	require.NoError(t, err)
	for _, tc := range []struct {
		ccy, day, rate, fixing string
		fallback               bool
	}{
		{"USD", "1990-01-01", "1", "", false},
		{"EUR", "2026-05-20", "0.8", "2026-05-20", false},
		{"CHF", "2026-05-20", "0.8", "2026-05-20", false},
		{"GBP", "2026-05-20", "0.6", "2026-05-20", false},
		{"CHF", "2026-05-23", "0.9", "2026-05-21", true},
		{"CHF", "2026-05-24", "0.9", "2026-05-21", true},
		{"EUR", "2025-12-25", "0.8", "2025-12-24", true},
		{"GBP", "2025-12-26", "0.6", "2025-12-24", true},
	} {
		p, err := selectFX(fs, tc.ccy, tc.day)
		require.NoError(t, err)
		require.Equal(t, tc.rate, p.Rate)
		require.Equal(t, tc.fixing, p.FixingDate)
		require.Equal(t, tc.fallback, p.Fallback)
		require.True(t, p.Found)
	}
	allowed, err := selectFX(fs, "CHF", "2026-05-28")
	require.NoError(t, err)
	require.Equal(t, "0.9", allowed.Rate)
	stale, err := selectFX(fs, "CHF", "2026-05-29")
	require.ErrorIs(t, err, errFXMissing)
	require.False(t, stale.Found)
	require.Empty(t, stale.Rate)
	p, err := selectFX(fs, "CHF", "1999-01-01")
	require.ErrorIs(t, err, errFXMissing)
	require.False(t, p.Found)
	require.Empty(t, p.Rate)
	// A currency absent at the newest fixing uses a common older fixing for
	// both legs, never a stale CCY/EUR divided by a newer USD/EUR.
	delete(fs[len(fs)-1].rates, "CHF")
	fs[len(fs)-1].rates["USD"] = decimal.NewFromInt(2)
	p, err = selectFX(fs, "CHF", "2026-05-21")
	require.NoError(t, err)
	require.Equal(t, "0.8", p.Rate)
	require.Equal(t, "2026-05-20", p.FixingDate)
	p, err = selectFX([]fxFixing{{day: "2026-05-20", rates: map[string]decimal.Decimal{"USD": decimal.NewFromInt(3), "EUR": decimal.NewFromInt(1)}}}, "EUR", "2026-05-20")
	require.NoError(t, err)
	require.Equal(t, "0.33333333333333333333333333333333", p.Rate)
}

func TestFXRejectMalformedArchive(t *testing.T) {
	for _, text := range []string{"", `<Cube time="bad"/>`, `<Cube time="2026-05-20"><Cube currency="USD" rate="0"/></Cube>`, `<Cube time="2026-05-20"><Cube currency="CHF" rate="1"/></Cube>`, `<Cube time="2026-05-20"><Cube currency="USD" rate="-1"/></Cube>`, `<Cube time="2026-05-20"><Cube currency="USD" rate="1"/><Cube currency="USD" rate="2"/></Cube>`, `<Cube time="2026-05-20"><Cube currency="USD" rate="1"/></Cube><Cube time="2026-05-20"><Cube currency="USD" rate="1"/></Cube>`, `<Cube time="2026-05-20">`} {
		_, err := parseFX(strings.NewReader(text))
		require.Error(t, err)
	}
}

func TestFXCacheAndRefresh(t *testing.T) {
	var calls atomic.Int32
	var broken atomic.Bool
	var recent atomic.Bool
	today := time.Now().UTC().Format(apiDateLayout)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if broken.Load() {
			http.Error(w, "unavailable", 503)
			return
		}
		data := fxTestXML
		if recent.Load() {
			data = strings.ReplaceAll(data, "2026-05-21", today)
		}
		_, _ = w.Write([]byte(data))
	}))
	defer server.Close()
	o := NewFXOracle()
	o.url = server.URL
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := o.Rate(context.Background(), "CHF", "2026-05-20")
			if err != nil || p.Rate != "0.8" {
				t.Error("concurrent cache lookup failed")
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, calls.Load())
	// A refresh error cannot replace known historical data with zero. Both
	// previously cached and unrequested settled dates remain reproducible.
	broken.Store(true)
	o.loaded = time.Now().Add(-7 * time.Hour)
	p, err := o.Rate(context.Background(), "CHF", "2026-05-21")
	require.NoError(t, err)
	require.Equal(t, "0.9", p.Rate)
	require.EqualValues(t, 1, calls.Load())
	_, err = o.Rate(context.Background(), "CHF", today)
	require.Error(t, err)
	_, err = o.Rate(context.Background(), "CHF", today)
	require.Error(t, err)
	require.EqualValues(t, 2, calls.Load())
	p, err = o.Rate(context.Background(), "CHF", "2026-05-20")
	require.NoError(t, err)
	require.Equal(t, "0.8", p.Rate)
	broken.Store(false)
	recent.Store(true)
	o.tried = time.Time{}
	_, err = o.Rate(context.Background(), "CHF", today)
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load())
	require.Empty(t, o.loadErr)
	// UTC days not yet settled are reselected from the refreshed archive.
	o.points["CHF|"+today] = FXPoint{Rate: "123"}
	o.loaded = time.Now().Add(-7 * time.Hour)
	p, err = o.Rate(context.Background(), "CHF", today)
	require.NoError(t, err)
	require.Equal(t, "0.9", p.Rate)
}

func TestFXSeriesAndValidation(t *testing.T) {
	s := &Server{fx: fxFixtureOracle(t), native: DefaultNativeAsset}
	for _, ccy := range []string{"USD", "EUR", "CHF", "GBP"} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/fx-series?start=2026-05-20&end=2026-05-24&reporting_currency="+ccy, nil))
		require.Equal(t, 200, rr.Code)
		require.Contains(t, rr.Header().Get(apiContentType), apiJSONContentType)
		var body struct {
			Currency string    `json:"reporting_currency"`
			Units    string    `json:"rate_units"`
			Points   []FXPoint `json:"points"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		require.Equal(t, ccy, body.Currency)
		require.Equal(t, ccy+" per USD", body.Units)
		require.Len(t, body.Points, 5)
		if ccy != "USD" {
			require.True(t, body.Points[4].Fallback)
			require.Equal(t, "2026-05-21", body.Points[4].FixingDate)
		}
		rr = httptest.NewRecorder()
		s.handleFXSeries(rr, httptest.NewRequest("GET", "/fx-series?start=2026-05-20&end=2026-05-20&format=csv&reporting_currency="+ccy, nil))
		records, err := fxReadCSV(rr.Body.String())
		require.NoError(t, err)
		require.Equal(t, []string{"date", "reporting_currency", "fx_rate", "fixing_date", "currency_per_eur", "usd_per_eur", "source", "source_url", "fallback", "found", "methodology_version"}, records[0])
		require.Equal(t, ccy, records[1][1])
	}
	for _, q := range []string{"start=invalid", "start=2026-02-30", "start=2026-05-22&end=2026-05-20", "start=2020-01-01&end=2026-01-01"} {
		rr := httptest.NewRecorder()
		s.handleFXSeries(rr, httptest.NewRequest("GET", "/fx-series?"+q, nil))
		require.Equal(t, 400, rr.Code)
	}
	rr := httptest.NewRecorder()
	s.handleFXSeries(rr, httptest.NewRequest("GET", "/fx-series?start=1990-01-01&end=1990-01-01&reporting_currency=CHF", nil))
	require.Equal(t, 200, rr.Code)
	require.Contains(t, rr.Body.String(), `"found":false`)
	for _, route := range []string{"/events", "/journal", "/positions", "/validator-statement", "/income", "/delegator-report", "/balance-statement", "/balance", "/fx-series"} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", route+"?reporting_currency=BTC", nil))
		require.Equal(t, 400, rr.Code)
		require.Contains(t, rr.Body.String(), "unsupported reporting_currency")
	}
	rr = httptest.NewRecorder()
	f, ok := s.reportingFX(rr, httptest.NewRequest("GET", "/?reporting_currency=%20chf%20", nil))
	require.True(t, ok)
	require.Equal(t, "CHF", f.currency)
	writeFXError(rr, errFXMissing)
	require.Equal(t, 422, rr.Code)
	rr = httptest.NewRecorder()
	writeFXError(rr, errors.New("offline"))
	require.Equal(t, 503, rr.Code)
}

// TestFXIncomeTotalsAddPrintedCells: each row converts its exact USD value
// and prints cents; TOTAL and SUBTOTAL add the printed cells in both columns,
// and the delegator report's reporting figure is the same sum.
func TestFXIncomeTotalsAddPrintedCells(t *testing.T) {
	var rows []Row
	f := fxFixture(t, "CHF")
	for i := 0; i < 30; i++ {
		day := "2026-05-20"
		if i%2 == 1 {
			day = "2026-05-21"
		}
		ts, _ := time.Parse(apiDateLayout, day)
		amount, price := decimal.RequireFromString("0.006"), decimal.NewFromInt(2)
		rows = append(rows, Row{Time: ts, Category: apiReward, Direction: "in", Amount: amount, PriceUSD: price, ValueUSD: amount.Mul(price), Symbol: "ATOM"})
	}
	// Exclusions and non-income movements never enter totals.
	rows = append(rows, Row{Time: rows[0].Time, Category: apiReward, Excluded: true, ValueUSD: decimal.NewFromInt(999)}, Row{Time: rows[0].Time, Category: apiDelegate, ValueUSD: decimal.NewFromInt(999)})
	records, err := f.incomeCSV(rows, "fixture", RecognitionPolicyDefault, func(string) string { return "undisclosed" })
	require.NoError(t, err)
	idx := fxIndex(records[0])
	require.Equal(t, idx["value_usd"]+1, idx["value_chf"])
	printedUSD, printedCHF := decimal.Zero, decimal.Zero
	for _, rec := range records[1:31] {
		printedUSD = printedUSD.Add(decimal.RequireFromString(rec[idx["value_usd"]]))
		printedCHF = printedCHF.Add(decimal.RequireFromString(rec[idx["value_chf"]]))
	}
	// 30 rows of 0.012 USD print 0.01 USD and 0.01 CHF each: the unrounded
	// sums (0.36 USD, 0.306 CHF) are not what a filer adding the rows gets.
	require.Equal(t, "0.30", printedUSD.StringFixed(2))
	require.Equal(t, "0.30", printedCHF.StringFixed(2))
	require.Equal(t, apiTotalLabel, records[31][idx["type"]])
	require.True(t, printedUSD.Equal(decimal.RequireFromString(records[31][idx["value_usd"]])))
	require.Equal(t, printedCHF.StringFixed(2), records[31][idx["value_chf"]])
	require.Equal(t, printedCHF.StringFixed(2), records[32][idx["value_chf"]])
	sum, err := f.rewardIncome(rows)
	require.NoError(t, err)
	require.Equal(t, printedCHF.StringFixed(2), sum.StringFixed(2))
}

func TestFXJournalRoundingAndFooter(t *testing.T) {
	f := fxFixture(t, "CHF")
	rows := []Row{
		{Time: time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC), Category: apiSwap, Direction: "in", TxHash: "fixture", Symbol: "A", ValueUSD: decimal.RequireFromString("0.03")},
		{Time: time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC), Category: apiSwap, Direction: "in", TxHash: "fixture", Symbol: "B", ValueUSD: decimal.RequireFromString("0.03")},
		{Time: time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC), Category: apiSwap, Direction: "out", TxHash: "fixture", Symbol: "C", ValueUSD: decimal.RequireFromString("0.06")},
	}
	lines := mustBuildJournal(t, rows, func(string) string { return "undisclosed" })
	var buf strings.Builder
	require.NoError(t, WriteJournalCSV(&buf, lines))
	recs, err := fxReadCSV(buf.String())
	require.NoError(t, err)
	specs := make([]fxCSVRow, len(lines)+1)
	for i, l := range lines {
		specs[i] = fxCSVRow{day: l.Date, exact: map[string]decimal.Decimal{"debit_usd": l.debitExact, "credit_usd": l.creditExact}}
		specs[len(lines)].sum = append(specs[len(lines)].sum, i)
	}
	recs, err = f.csv(recs, specs)
	require.NoError(t, err)
	require.NoError(t, f.allocateJournal(recs, lines))
	recs = mustBalanceFXJournal(t, recs, "chf")
	idx := fxIndex(recs[0])
	require.Equal(t, idx["debit_usd"]+1, idx["debit_chf"])
	require.Equal(t, idx["credit_usd"]+1, idx["credit_chf"])
	require.Len(t, recs, 6)
	require.Equal(t, "Reporting Currency Rounding", recs[4][idx["account"]])
	require.Empty(t, recs[4][idx["debit_usd"]])
	require.Empty(t, recs[4][idx["credit_usd"]])
	last := recs[len(recs)-1]
	require.Equal(t, last[idx["debit_chf"]], last[idx["credit_chf"]])
	require.Equal(t, last[idx["debit_usd"]], last[idx["credit_usd"]])
	require.Equal(t, "0.06", last[idx["debit_usd"]])
}

// Optional public-source interoperability check, never a database test.
func TestFXECBArchiveLive(t *testing.T) {
	if os.Getenv("TAX_FX_LIVE") != "1" {
		t.Skip("set TAX_FX_LIVE=1 to read the public ECB archive")
	}
	o := NewFXOracle()
	day := time.Now().UTC().Format(apiDateLayout)
	for _, ccy := range FXCurrencies {
		requestDay := day
		if ccy != "USD" && len(o.fixings) > 0 {
			for i := len(o.fixings) - 1; i >= 0; i-- {
				if _, ok := o.fixings[i].rates[ccy]; ok {
					requestDay = o.fixings[i].day
					break
				}
			}
		}
		p, err := o.Rate(context.Background(), ccy, requestDay)
		require.NoError(t, err, "ECB currency %s", ccy)
		require.True(t, p.Found)
		require.True(t, decimal.RequireFromString(p.Rate).IsPositive())
		if ccy != "USD" {
			require.LessOrEqual(t, p.FixingDate, day)
			require.Equal(t, fxURL, p.SourceURL)
		}
	}
	p, err := o.Rate(context.Background(), "EUR", "1999-01-04")
	require.NoError(t, err)
	require.Equal(t, "1999-01-04", p.FixingDate)
}

func TestFXEmptyReportTotals(t *testing.T) {
	f := fxFixture(t, "CHF")
	recs, err := f.incomeCSV(nil, "fixture", RecognitionPolicyDefault, func(string) string { return "undisclosed" })
	require.NoError(t, err)
	idx := fxIndex(recs[0])
	require.Equal(t, "0.00", recs[1][idx["value_chf"]])
	require.Empty(t, f.points)
	var buf strings.Builder
	require.NoError(t, WriteJournalCSV(&buf, nil))
	recs, err = fxReadCSV(buf.String())
	require.NoError(t, err)
	recs, err = f.csv(recs, []fxCSVRow{{sum: []int{}}})
	require.NoError(t, err)
	recs = mustBalanceFXJournal(t, recs, "chf")
	idx = fxIndex(recs[0])
	require.Equal(t, "0.00", recs[1][idx["debit_chf"]])
	require.Equal(t, "0.00", recs[1][idx["credit_chf"]])
}

func TestFXMethodology(t *testing.T) {
	rr := httptest.NewRecorder()
	(&Server{}).Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/methodology", nil))
	var m Methodology
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &m))
	require.Equal(t, "v48", m.Version)
	require.Equal(t, "2026-12-31", m.EffectiveDate)
	require.Contains(t, m.GenesisAllocations, "A sale on the first anniversary is still short-term.")
	for _, text := range []string{"ECB", fxURL, "Weekends and holidays", "USD remains authoritative", "32 decimal places", "not non-US capital-gains", "rounding"} {
		require.Contains(t, m.ReportingCurrency, text)
	}
}
