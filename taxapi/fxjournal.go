package taxapi

import (
	"fmt"

	"github.com/shopspring/decimal"
)

// allocateFXJournal allocates cents cumulatively per account and side. Each
// account's displayed reporting total then equals its unrounded conversions
// rounded once, including staking income's quantity * USD price * daily FX.
// Individual cells can differ by a cent from isolated rounding. The explicit
// reporting-only lines below balance any resulting multi-account entry.
func (f *reportingFX) allocateJournal(records [][]string, lines []JournalLine) error {
	index := map[string]int{}
	for i, k := range records[0] {
		index[k] = i
	}
	cumulative := map[string]decimal.Decimal{}
	for i, line := range lines {
		p, err := f.at(line.Date)
		if err != nil {
			return err
		}
		for _, side := range []struct {
			name, text string
			exact      decimal.Decimal
		}{
			{"debit", line.Debit, line.debitExact}, {"credit", line.Credit, line.creditExact},
		} {
			if side.text == "" {
				continue
			}
			key := line.Account + "|" + side.name
			before := cumulative[key]
			after := before.Add(p.value(side.exact))
			records[i+1][index[side.name+"_"+f.suffix()]] = after.Round(2).Sub(before.Round(2)).StringFixed(2)
			cumulative[key] = after
		}
	}
	return nil
}

// balanceFXJournal adds an explicitly labelled reporting-only rounding line
// when an entry's cent-allocated cells leave a reporting discrepancy. It
// changes no USD cell. The footer sums displayed journal cells in both units
// and says they balance only when both do. An entry whose USD cells do not
// balance, which BuildJournal already refuses, is an error here too.
func balanceFXJournal(records [][]string, ccy string) ([][]string, error) {
	header := records[0]
	index := map[string]int{}
	for i, k := range header {
		index[k] = i
	}
	debit, credit := index["debit_"+ccy], index["credit_"+ccy]
	totals := map[int]decimal.Decimal{index["debit_usd"]: decimal.Zero, index["credit_usd"]: decimal.Zero, debit: decimal.Zero, credit: decimal.Zero}
	result := [][]string{header}
	balance, usdBalance := decimal.Zero, decimal.Zero
	var previous []string
	var unbalanced error
	flush := func() {
		if !usdBalance.IsZero() && previous != nil && unbalanced == nil {
			unbalanced = fmt.Errorf("%w: entry %s is out by %s USD", errJournalUnbalanced, previous[index["entry_id"]], usdBalance.Abs().StringFixed(2))
		}
		if balance.IsZero() || previous == nil {
			return
		}
		rec := make([]string, len(header))
		for _, k := range []string{"date_utc", "tx_hash", "entry_id", "category", "chain_id", "methodology_version", "reporting_currency", "fx_rate", "fx_fixing_date", "fx_fallback", "fx_source"} {
			if j, ok := index[k]; ok {
				rec[j] = previous[j]
			}
		}
		rec[index["methodology_version"]] = MethodologyVersion
		rec[index["account"]] = "Reporting Currency Rounding"
		rec[index["memo"]] = "Presentation rounding only; no USD movement"
		j := credit
		if balance.IsNegative() {
			j = debit
		}
		rec[j] = balance.Abs().StringFixed(2)
		totals[j] = totals[j].Add(balance.Abs())
		result = append(result, rec)
	}
	for _, rec := range records[1 : len(records)-1] {
		if previous != nil && previous[index["entry_id"]] != rec[index["entry_id"]] {
			flush()
			balance, usdBalance = decimal.Zero, decimal.Zero
		}
		cells := map[string]decimal.Decimal{}
		for _, k := range []string{"debit_usd", "credit_usd", "debit_" + ccy, "credit_" + ccy} {
			j := index[k]
			v, err := journalCents(rec[j])
			if err != nil {
				return nil, fmt.Errorf("entry %s: %w", rec[index["entry_id"]], err)
			}
			totals[j] = totals[j].Add(v)
			cells[k] = v
		}
		balance = balance.Add(cells["debit_"+ccy]).Sub(cells["credit_"+ccy])
		usdBalance = usdBalance.Add(cells["debit_usd"]).Sub(cells["credit_usd"])
		previous = rec
		result = append(result, rec)
	}
	flush()
	if unbalanced != nil {
		return nil, unbalanced
	}
	footer := records[len(records)-1]
	for j, v := range totals {
		footer[j] = v.StringFixed(2)
	}
	footer[index["memo"]] = journalTrialBalance(totals[index["debit_usd"]].Equal(totals[index["credit_usd"]]) && totals[debit].Equal(totals[credit]))
	return append(result, footer), nil
}
