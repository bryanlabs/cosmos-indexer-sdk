package taxapi

import (
	"context"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

const fxSource = "ECB euro foreign exchange reference rates"
const fxURL = "https://www.ecb.europa.eu/stats/eurofxref/eurofxref-hist.xml"
const fxMaxCarryDays = 7
const fxConvention = "USD remains authoritative. CCY per USD = CCY per EUR / USD per EUR at the last common ECB fixing on or before the UTC day. Weekends and holidays carry that fixing for at most seven calendar days; older fixings are unavailable. Flows sum daily converted values; balances and positions translate at their snapshot date, including USD basis (not local-regime tax basis). Conversions use values before presentation rounding; totals sum unrounded conversions, then round to cents."

// FXCurrencies includes the ECB reference currencies, EUR as the base and
// USD as a no-op. Historical-only codes work over their published history.
var FXCurrencies = []string{"USD", "EUR", "CHF", "GBP", "JPY", "CAD", "AUD", "NZD", "SEK", "NOK", "DKK", "PLN", "CZK", "HUF", "RON", "ISK", "TRY", "ILS", "INR", "SGD", "HKD", "KRW", "CNY", "BRL", "MXN", "ZAR", "THB", "MYR", "PHP", "IDR", "BGN", "CYP", "EEK", "HRK", "LTL", "LVL", "MTL", "ROL", "RUB", "SIT", "SKK", "TRL"}

var errFXMissing = errors.New("no ECB fixing on or before the requested UTC day for this currency")

type FXPoint struct {
	Date           string `json:"date"`
	Rate           string `json:"fx_rate"`
	FixingDate     string `json:"fixing_date"`
	CurrencyPerEUR string `json:"currency_per_eur"`
	USDPerEUR      string `json:"usd_per_eur"`
	Source         string `json:"source"`
	SourceURL      string `json:"source_url"`
	Fallback       bool   `json:"fallback"`
	Found          bool   `json:"found"`
}

func (p FXPoint) value(usd decimal.Decimal) decimal.Decimal {
	rate, _ := decimal.NewFromString(p.Rate)
	return usd.Mul(rate)
}

type fxFixing struct {
	day   string
	rates map[string]decimal.Decimal
}

// FXOracle caches the ECB archive and the selected fixing per UTC day and
// currency in memory, just as Oracle caches daily USD prices. Settled days
// survive refreshes; recent days are reselected after each six-hour refresh.
// Failed refreshes never replace a good archive or manufacture a zero rate.
type FXOracle struct {
	mu      sync.Mutex
	client  *http.Client
	url     string
	fixings []fxFixing
	points  map[string]FXPoint
	loaded  time.Time
	tried   time.Time
	loadErr error
}

func NewFXOracle() *FXOracle {
	return &FXOracle{client: &http.Client{Timeout: 20 * time.Second}, url: fxURL}
}

var defaultFX = NewFXOracle()

func parseFX(r io.Reader) ([]fxFixing, error) {
	dec := xml.NewDecoder(io.LimitReader(r, 32<<20))
	var out []fxFixing
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "Cube" {
			continue
		}
		day := ""
		for _, a := range start.Attr {
			if a.Name.Local == "time" {
				day = a.Value
			}
		}
		if day == "" {
			continue
		}
		if _, err := time.Parse(apiDateLayout, day); err != nil {
			return nil, fmt.Errorf("invalid ECB date")
		}
		var cube struct {
			Rates []struct {
				Currency string `xml:"currency,attr"`
				Rate     string `xml:"rate,attr"`
			} `xml:"Cube"`
		}
		if err := dec.DecodeElement(&cube, &start); err != nil {
			return nil, err
		}
		f := fxFixing{day: day, rates: map[string]decimal.Decimal{"EUR": decimal.NewFromInt(1)}}
		for _, r := range cube.Rates {
			v, err := decimal.NewFromString(r.Rate)
			if err != nil || !v.IsPositive() {
				return nil, fmt.Errorf("invalid ECB rate")
			}
			if _, exists := f.rates[r.Currency]; exists {
				return nil, fmt.Errorf("duplicate ECB currency")
			}
			f.rates[r.Currency] = v
		}
		if _, ok := f.rates["USD"]; !ok {
			return nil, fmt.Errorf("ECB fixing has no USD rate")
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty ECB archive")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].day < out[j].day })
	for i := 1; i < len(out); i++ {
		if out[i].day == out[i-1].day {
			return nil, fmt.Errorf("duplicate ECB fixing")
		}
	}
	return out, nil
}

func selectFX(fixings []fxFixing, currency, day string) (FXPoint, error) {
	p := FXPoint{Date: day, Source: fxSource, SourceURL: fxURL}
	if currency == "USD" {
		p.Rate = "1"
		p.Source = "identity (USD)"
		p.SourceURL = ""
		p.Found = true
		return p, nil
	}
	i := sort.Search(len(fixings), func(i int) bool { return fixings[i].day > day }) - 1
	for ; i >= 0; i-- {
		f := fixings[i]
		usd, uok := f.rates["USD"]
		ccy, cok := f.rates[currency]
		if !uok || !cok {
			continue
		}
		requested, _ := time.Parse(apiDateLayout, day)
		published, _ := time.Parse(apiDateLayout, f.day)
		if requested.Sub(published) > fxMaxCarryDays*24*time.Hour {
			return p, fmt.Errorf("%w (last fixing is more than seven calendar days old)", errFXMissing)
		}
		p.Rate = ccy.DivRound(usd, 32).String()
		p.FixingDate = f.day
		p.CurrencyPerEUR = ccy.String()
		p.USDPerEUR = usd.String()
		p.Fallback = f.day != day
		p.Found = true
		return p, nil
	}
	return p, errFXMissing
}

func (o *FXOracle) Rate(ctx context.Context, currency, day string) (FXPoint, error) {
	if _, err := time.Parse(apiDateLayout, day); err != nil {
		return FXPoint{}, fmt.Errorf("FX day must be YYYY-MM-DD")
	}
	if currency == "USD" {
		return selectFX(nil, currency, day)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if p, ok := o.points[currency+"|"+day]; ok && priceSettled(day, day, now) && priceSettled(day, day, o.loaded) {
		return p, nil
	}
	if o.loaded.IsZero() || now.Sub(o.loaded) >= 6*time.Hour {
		// Immutable historical selections need no fresh network read, even
		// when that particular day was never requested before an outage.
		if len(o.fixings) > 0 && priceSettled(day, day, o.loaded) {
			return o.cachedRate(currency, day)
		}
		if !o.tried.IsZero() && now.Sub(o.tried) < priceMissTTL && o.loadErr != nil {
			return FXPoint{}, o.loadErr
		}
		o.tried = now
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.url, nil)
		if err == nil {
			var resp *http.Response
			resp, err = o.client.Do(req)
			if err == nil {
				if resp.StatusCode != http.StatusOK {
					err = fmt.Errorf("ECB HTTP %d", resp.StatusCode)
				} else {
					var fs []fxFixing
					fs, err = parseFX(resp.Body)
					if err == nil {
						settled := map[string]FXPoint{}
						for key, p := range o.points {
							if priceSettled(p.Date, p.Date, o.loaded) {
								settled[key] = p
							}
						}
						o.fixings = fs
						o.loaded = now
						o.points = settled
					}
				}
				resp.Body.Close()
			}
		}
		// A caller cancelling its request must not poison the shared retry
		// cache for every subsequent report.
		if ctx.Err() != nil {
			o.tried = time.Time{}
			return FXPoint{}, ctx.Err()
		}
		o.loadErr = err
		if err != nil {
			return FXPoint{}, fmt.Errorf("ECB rates unavailable: %w", err)
		}
	}
	return o.cachedRate(currency, day)
}

// cachedRate is called while mu is held.
func (o *FXOracle) cachedRate(currency, day string) (FXPoint, error) {
	key := currency + "|" + day
	if p, ok := o.points[key]; ok {
		return p, nil
	}
	p, err := selectFX(o.fixings, currency, day)
	if err == nil {
		if o.points == nil {
			o.points = map[string]FXPoint{}
		}
		o.points[key] = p
	}
	return p, err
}

type reportingFX struct {
	currency string
	oracle   *FXOracle
	ctx      context.Context
	points   map[string]FXPoint
}

func (s *Server) reportingFX(w http.ResponseWriter, r *http.Request) (*reportingFX, bool) {
	c := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("reporting_currency")))
	if c == "" {
		c = "USD"
	}
	valid := false
	for _, v := range FXCurrencies {
		if c == v {
			valid = true
			break
		}
	}
	if !valid {
		http.Error(w, "unsupported reporting_currency; supported: "+strings.Join(FXCurrencies, ","), http.StatusBadRequest)
		return nil, false
	}
	o := s.fx
	if o == nil {
		o = defaultFX
	}
	return &reportingFX{currency: c, oracle: o, ctx: r.Context(), points: map[string]FXPoint{}}, true
}
func (f *reportingFX) enabled() bool  { return f.currency != "USD" }
func (f *reportingFX) suffix() string { return strings.ToLower(f.currency) }
func (f *reportingFX) at(day string) (FXPoint, error) {
	if p, ok := f.points[day]; ok {
		return p, nil
	}
	p, err := f.oracle.Rate(f.ctx, f.currency, day)
	if err == nil {
		f.points[day] = p
	}
	return p, err
}
func writeFXError(w http.ResponseWriter, err error) {
	status := http.StatusServiceUnavailable
	if errors.Is(err, errFXMissing) {
		status = http.StatusUnprocessableEntity
	}
	http.Error(w, "reporting currency conversion unavailable: "+err.Error(), status)
}
func (f *reportingFX) metadata(m map[string]any) {
	if !f.enabled() {
		return
	}
	m["reporting_currency"] = f.currency
	m["fx_convention"] = fxConvention
	points := make([]FXPoint, 0, len(f.points))
	for _, p := range f.points {
		points = append(points, p)
	}
	sort.Slice(points, func(i, j int) bool { return points[i].Date < points[j].Date })
	m["fx_rates"] = points
}

func (s *Server) handleFXSeries(w http.ResponseWriter, r *http.Request) {
	f, ok := s.reportingFX(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	end := dateParam(q.Get(apiEnd), nowUTC())
	start := dateParam(q.Get(apiStart), end.AddDate(0, 0, -90))
	for _, k := range []string{apiStart, apiEnd} {
		if v := q.Get(k); v != "" {
			if _, err := time.Parse(apiDateLayout, v); err != nil {
				http.Error(w, "start/end must be YYYY-MM-DD", 400)
				return
			}
		}
	}
	if end.Before(start) || end.Sub(start) > maxPriceSeriesRange {
		http.Error(w, "range must be ordered and at most 730 days", 400)
		return
	}
	points := []FXPoint{}
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		p, err := f.at(d.UTC().Format(apiDateLayout))
		if err != nil && !errors.Is(err, errFXMissing) {
			writeFXError(w, err)
			return
		}
		points = append(points, p)
	}
	if q.Get(apiFormat) == apiCSV {
		w.Header().Set(apiContentType, apiCSVContentType)
		w.Header().Set(apiContentDisposition, "attachment; filename=fx-series.csv")
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"date", "reporting_currency", "fx_rate", "fixing_date", "currency_per_eur", "usd_per_eur", "source", "source_url", "fallback", "found", "methodology_version"})
		for _, p := range points {
			_ = cw.Write([]string{p.Date, f.currency, p.Rate, p.FixingDate, p.CurrencyPerEUR, p.USDPerEUR, p.Source, p.SourceURL, boolStr(p.Fallback), boolStr(p.Found), MethodologyVersion})
		}
		cw.Flush()
		return
	}
	w.Header().Set(apiContentType, apiJSONContentType)
	writeJSON(w, map[string]any{"reporting_currency": f.currency, "base_currency": "USD", "rate_units": f.currency + " per USD", "methodology_version": MethodologyVersion, "fx_convention": fxConvention, "points": points})
}
