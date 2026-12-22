package taxapi

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/shopspring/decimal"
)

// fxCSVRow identifies the valuation day, optional unrounded source amounts,
// and the input rows a footer sums. CSV text is only the presentation boundary.
type fxCSVRow struct {
	day   string
	exact map[string]decimal.Decimal
	sum   []int
}

var fxColumns = []string{"reporting_currency", "fx_rate", "fx_fixing_date", "fx_fallback", "fx_source"}

func (f *reportingFX) csvFields(day string) ([]string, error) {
	if day == "" {
		return []string{f.currency, "", "", "", ""}, nil
	}
	p, err := f.at(day)
	if err != nil {
		return nil, err
	}
	return []string{f.currency, p.Rate, p.FixingDate, boolStr(p.Fallback), p.Source}, nil
}
func (f *reportingFX) jsonFields(m map[string]any, day string) error {
	p, err := f.at(day)
	if err != nil {
		return err
	}
	m["fx_rate"] = p.Rate
	m["fx_fixing_date"] = p.FixingDate
	m["fx_fallback"] = p.Fallback
	m["fx_source"] = p.Source
	return nil
}
func fxAmount(v decimal.Decimal, name string) string {
	if strings.Contains(name, "price") || strings.Contains(name, "rate") {
		return v.String()
	}
	return v.StringFixed(2)
}

// csv inserts one reporting column immediately after each explicitly USD
// column. Original fields and their positions relative to each other survive.
// Each row converts its exact USD value and prints it rounded to cents; a
// summary row adds those printed cells, so the printed rows add up to it. A
// summary row with a day also prints that day's rate fields.
func (f *reportingFX) csv(records [][]string, specs []fxCSVRow) ([][]string, error) {
	if !f.enabled() {
		return records, nil
	}
	if len(records) == 0 || len(specs) != len(records)-1 {
		return nil, fmt.Errorf("FX CSV row count mismatch")
	}
	header := records[0]
	converted := make([]map[int]decimal.Decimal, len(specs))
	present := make([]map[int]bool, len(specs))
	usdCols := []int{}
	for j, k := range header {
		if strings.HasSuffix(k, "_usd") {
			usdCols = append(usdCols, j)
		}
	}
	outHeader := []string{}
	for _, k := range header {
		outHeader = append(outHeader, k)
		if strings.HasSuffix(k, "_usd") {
			outHeader = append(outHeader, strings.TrimSuffix(k, "usd")+f.suffix())
		}
	}
	outHeader = append(outHeader, fxColumns...)
	out := [][]string{outHeader}
	for i, spec := range specs {
		rec := records[i+1]
		if len(rec) != len(header) {
			return nil, fmt.Errorf("FX CSV column count mismatch")
		}
		converted[i] = map[int]decimal.Decimal{}
		present[i] = map[int]bool{}
		if spec.sum != nil {
			for _, j := range usdCols {
				// Unit prices are not additive, and an empty source cell stays empty.
				if rec[j] == "" || strings.Contains(header[j], "price") {
					continue
				}
				if _, err := decimal.NewFromString(rec[j]); err != nil {
					continue
				}
				present[i][j] = true
				for _, n := range spec.sum {
					if present[n][j] {
						converted[i][j] = converted[i][j].Add(converted[n][j].Round(2))
					}
				}
			}
		} else if spec.day != "" {
			p, err := f.at(spec.day)
			if err != nil {
				return nil, err
			}
			for _, j := range usdCols {
				v, err := decimal.NewFromString(rec[j])
				if err != nil {
					continue
				}
				if raw, ok := spec.exact[header[j]]; ok {
					v = raw
				}
				converted[i][j] = p.value(v)
				present[i][j] = true
			}
		}
		dst := []string{}
		for j, v := range rec {
			dst = append(dst, v)
			if strings.HasSuffix(header[j], "_usd") {
				v = ""
				if present[i][j] {
					v = fxAmount(converted[i][j], header[j])
				}
				dst = append(dst, v)
			}
		}
		fields, err := f.csvFields(spec.day)
		if err != nil {
			return nil, err
		}
		out = append(out, append(dst, fields...))
	}
	return out, nil
}

func balanceLineUSDExact(l BalanceLine) *decimal.Decimal {
	if l.valueExact != nil {
		return l.valueExact
	}
	return l.ValueUSD
}
func balanceUSDExact(b HistoricalBalance) decimal.Decimal {
	if len(b.Lines) == 0 {
		return b.TotalUSD
	}
	total := decimal.Zero
	for _, l := range b.Lines {
		if v := balanceLineUSDExact(l); v != nil {
			total = total.Add(*v)
		}
	}
	return total
}

// balanceReportingTotal adds each holding's reporting value as its line
// prints it, rounded to cents, so the lines add up to the printed total.
func balanceReportingTotal(p FXPoint, b HistoricalBalance) decimal.Decimal {
	if len(b.Lines) == 0 {
		return p.value(b.TotalUSD).Round(2)
	}
	total := decimal.Zero
	for _, l := range b.Lines {
		if v := balanceLineUSDExact(l); v != nil {
			total = total.Add(p.value(*v).Round(2))
		}
	}
	return total
}

func (f *reportingFX) balanceJSON(m map[string]any, b HistoricalBalance) error {
	if !f.enabled() {
		return nil
	}
	if b.Status != balanceExact && b.Status != balanceApproximate {
		m["total_"+f.suffix()] = nil
		return nil
	}
	p, err := f.at(b.Date)
	if err != nil {
		return err
	}
	if err := f.jsonUSD(m, b.Date); err != nil {
		return err
	}
	m["total_"+f.suffix()] = balanceReportingTotal(p, b).StringFixed(2)
	lines := make([]map[string]any, 0, len(b.Lines))
	for _, l := range b.Lines {
		line := jsonObject(l)
		exact := map[string]decimal.Decimal{}
		if v := balanceLineUSDExact(l); v != nil {
			exact["value_usd"] = *v
		}
		if err := f.jsonUSDExact(line, b.Date, exact); err != nil {
			return err
		}
		lines = append(lines, line)
	}
	m["holdings"] = lines
	return nil
}

func fxReadCSV(data string) ([][]string, error) {
	return csv.NewReader(strings.NewReader(data)).ReadAll()
}
func writeCSVRecords(w io.Writer, records [][]string) error {
	return csv.NewWriter(w).WriteAll(records)
}
func jsonObject(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	_ = dec.Decode(&m)
	return m
}
func (f *reportingFX) jsonUSD(m map[string]any, day string) error { return f.jsonUSDExact(m, day, nil) }
func (f *reportingFX) jsonUSDExact(m map[string]any, day string, exact map[string]decimal.Decimal) error {
	if !f.enabled() {
		return nil
	}
	p, err := f.at(day)
	if err != nil {
		return err
	}
	for k, v := range m {
		if !strings.HasSuffix(k, "_usd") {
			continue
		}
		name := strings.TrimSuffix(k, "usd") + f.suffix()
		if v == nil {
			m[name] = nil
			continue
		}
		d, err := decimal.NewFromString(fmt.Sprint(v))
		if err != nil {
			continue
		}
		if raw, ok := exact[k]; ok {
			d = raw
		}
		m[name] = fxAmount(p.value(d), k)
	}
	return f.jsonFields(m, day)
}

// eventsFX keeps the tax-software schema intact for USD requests. A requested
// reporting currency adds audit columns; these are not a tax-software import.
func (f *reportingFX) eventsCSV(format string, rows []Row, preview, own, order, unpaired bool) ([][]string, error) {
	var buf bytes.Buffer
	var err error
	kept := rows
	if preview {
		err = writePreviewCSV(&buf, format, rows, own, order, unpaired)
	} else {
		err = WriteCSV(&buf, format, rows)
		kept = nil
		for _, r := range rows {
			if format == apiGeneric || (!r.Excluded && r.taxImportable()) {
				kept = append(kept, r)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	recs, err := fxReadCSV(buf.String())
	if err != nil {
		return nil, err
	}
	if len(recs) != len(kept)+1 {
		return nil, fmt.Errorf("FX export row count mismatch")
	}
	specs := make([]fxCSVRow, len(kept))
	for i, r := range kept {
		specs[i] = fxCSVRow{day: r.Time.UTC().Format(apiDateLayout), exact: map[string]decimal.Decimal{"value_usd": r.ValueUSD}}
	}
	recs, err = f.csv(recs, specs)
	if err != nil {
		return nil, err
	}
	// Formats without named USD columns still get the canonical row value and
	// unit price beside their original reference-price/import fields.
	if format != apiGeneric {
		recs[0] = append(recs[0], "unit_price_"+f.suffix(), "value_"+f.suffix())
		for i, r := range kept {
			p, err := f.at(specs[i].day)
			if err != nil {
				return nil, err
			}
			price, value := "", ""
			if rowPriceText(r) != "" {
				price = p.value(r.PriceUSD).String()
			}
			if rowValueText(r) != "" {
				value = p.value(r.ValueUSD).StringFixed(2)
			}
			recs[i+1] = append(recs[i+1], price, value)
		}
	}
	return recs, nil
}

// rewardIncome translates each included withdrawal from its unrounded USD
// value, rounds it to cents as the income report prints the row, and adds
// those cents, so it equals the income report's reporting-currency TOTAL.
func (f *reportingFX) rewardIncome(rows []Row) (decimal.Decimal, error) {
	total := decimal.Zero
	if !f.enabled() {
		return total, nil
	}
	for _, r := range rows {
		if r.Excluded || (r.Category != apiReward && r.Category != apiCommission) {
			continue
		}
		p, err := f.at(r.Time.UTC().Format(apiDateLayout))
		if err != nil {
			return decimal.Zero, err
		}
		if !r.PriceMissing {
			total = total.Add(p.value(r.ValueUSD).Round(2))
		}
	}
	return total, nil
}

func (f *reportingFX) annotatedIncomeCSV(rows []Row, address, recognition string, jurisdiction JurisdictionFunc, withPack bool) ([][]string, error) {
	if !withPack && !hasReportLabels(rows) {
		return f.incomeCSV(rows, address, recognition, jurisdiction)
	}
	csvText := buildIncomeCSV(rows, address, recognition, jurisdiction)
	csvText, err := incomeCSVAnnotations(csvText, rows, withPack)
	if err != nil {
		return nil, err
	}
	recs, err := fxReadCSV(csvText)
	if err != nil {
		return nil, err
	}
	specs := make([]fxCSVRow, len(recs)-1)
	all := []int{}
	byJur := map[string][]int{}
	n := 0
	for _, r := range rows {
		if r.Excluded || !isIncomeRow(r) {
			continue
		}
		specs[n] = fxCSVRow{day: r.Time.UTC().Format(apiDateLayout), exact: map[string]decimal.Decimal{"value_usd": r.ValueUSD}}
		all = append(all, n)
		if r.Category == apiReward || r.Category == apiCommission {
			j := jurisdiction(r.ValidatorAddress)
			byJur[j] = append(byJur[j], n)
		}
		n++
	}
	for i := n; i < len(specs); i++ {
		switch recs[i+1][2] {
		case apiTotalLabel:
			specs[i].sum = all
		case "SUBTOTAL staking by validator jurisdiction":
			specs[i].sum = byJur[recs[i+1][12]]
		}
	}
	return f.csv(recs, specs)
}

func (f *reportingFX) incomeCSV(rows []Row, address, recognition string, jurisdiction JurisdictionFunc) ([][]string, error) {
	recs, err := fxReadCSV(buildIncomeCSV(rows, address, recognition, jurisdiction))
	if err != nil {
		return nil, err
	}
	specs := make([]fxCSVRow, len(recs)-1)
	all := []int{}
	byJur := map[string][]int{}
	n := 0
	for _, r := range rows {
		if r.Excluded || !isIncomeRow(r) {
			continue
		}
		specs[n] = fxCSVRow{day: r.Time.UTC().Format(apiDateLayout), exact: map[string]decimal.Decimal{"value_usd": r.ValueUSD}}
		all = append(all, n)
		if r.Category == apiReward || r.Category == apiCommission {
			j := jurisdiction(r.ValidatorAddress)
			byJur[j] = append(byJur[j], n)
		}
		n++
	}
	for i := n; i < len(specs); i++ {
		switch recs[i+1][2] {
		case apiTotalLabel:
			specs[i].sum = all
		case "SUBTOTAL staking by validator jurisdiction":
			specs[i].sum = byJur[recs[i+1][12]]
		}
	}
	return f.csv(recs, specs)
}
