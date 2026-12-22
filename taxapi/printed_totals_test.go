package taxapi

import (
	"bytes"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// oneCentRows reproduces the OPS-894 W01 case: three rewards worth 0.334 USD
// each print 0.33, so the printed rows add to 0.99 while the unrounded sum
// (1.002) rounds to 1.00, one cent above what a filer adding the rows gets.
func oneCentRows() []Row {
	ts := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	rows := []Row{}
	for i := 0; i < 3; i++ {
		amount, price := decimal.RequireFromString("0.334"), decimal.NewFromInt(1)
		rows = append(rows, Row{Time: ts.Add(time.Duration(i) * time.Hour), Category: apiReward, Direction: "in", Amount: amount, PriceUSD: price, ValueUSD: amount.Mul(price), Symbol: "ATOM", Denom: "uatom", ValidatorAddress: "val"})
	}
	return rows
}

func TestIncomeTotalAddsPrintedRows(t *testing.T) {
	rows := oneCentRows()
	recs, err := fxReadCSV(buildIncomeCSV(rows, "fixture", RecognitionPolicyDefault, func(string) string { return "undisclosed" }))
	require.NoError(t, err)
	idx := fxIndex(recs[0])
	printed := decimal.Zero
	for _, rec := range recs[1:4] {
		require.Equal(t, "0.33", rec[idx["value_usd"]])
		printed = printed.Add(decimal.RequireFromString(rec[idx["value_usd"]]))
	}
	require.Equal(t, apiTotalLabel, recs[4][idx["type"]])
	require.Equal(t, "0.99", decimal.RequireFromString(recs[4][idx["value_usd"]]).StringFixed(2))
	require.True(t, printed.Equal(decimal.RequireFromString(recs[4][idx["value_usd"]])))
	require.Equal(t, "SUBTOTAL staking by validator jurisdiction", recs[5][idx["type"]])
	require.Equal(t, "0.99", decimal.RequireFromString(recs[5][idx["value_usd"]]).StringFixed(2))

	ubti, missing := sumUBTI(rows)
	require.Equal(t, 0, missing)
	require.Equal(t, "0.99", ubti.StringFixed(2))
}

// A user-valued row prints the user's exact figure, and the total adds that
// figure as printed rather than rounding it.
func TestIncomeTotalKeepsUserValuedFigure(t *testing.T) {
	rows := oneCentRows()
	v := decimal.RequireFromString("2.125")
	rows = append(rows, Row{Time: rows[0].Time, Category: apiReward, Direction: "in", Amount: decimal.NewFromInt(1), ValueUSD: v, PriceUserSupplied: true, Symbol: "ATOM", Denom: "uatom", ValidatorAddress: "val"})
	require.True(t, userValued(rows[3]))
	recs, err := fxReadCSV(buildIncomeCSV(rows, "fixture", RecognitionPolicyDefault, func(string) string { return "undisclosed" }))
	require.NoError(t, err)
	idx := fxIndex(recs[0])
	require.Equal(t, "3.115", recs[5][idx["value_usd"]])
}

func TestScheduleDAddsPrintedLines(t *testing.T) {
	lines := []Form8949Row{}
	for i := 0; i < 3; i++ {
		p, b := decimal.RequireFromString("1.004"), decimal.RequireFromString("0.335")
		lines = append(lines, Form8949Row{Description: "ATOM", Proceeds: p, CostBasis: b, GainLoss: p.Sub(b)})
	}
	var buf bytes.Buffer
	require.NoError(t, Write8949CSV(&buf, lines))
	recs, err := fxReadCSV(buf.String())
	require.NoError(t, err)
	sum := [3]decimal.Decimal{}
	for _, rec := range recs[1:] {
		// Printed 1.00 - 0.34 = 0.66, not the unrounded gain 0.669 printed as 0.67.
		require.Equal(t, []string{"1.00", "0.34", "0.66"}, rec[5:8])
		for j := range sum {
			sum[j] = sum[j].Add(decimal.RequireFromString(rec[5+j]))
		}
	}
	d := BuildScheduleD(lines)
	require.Equal(t, sum[0].StringFixed(2), d.ShortTermProceeds.StringFixed(2))
	require.Equal(t, sum[1].StringFixed(2), d.ShortTermCostBasis.StringFixed(2))
	require.Equal(t, sum[2].StringFixed(2), d.ShortTermGainLoss.StringFixed(2))
	require.Equal(t, "3.00", d.ShortTermProceeds.StringFixed(2))
	require.Equal(t, "1.98", d.NetGainLoss.StringFixed(2))
}

func TestValidatorStatementTotalAddsPrintedMonths(t *testing.T) {
	months := []ValidatorStatementMonth{}
	for _, m := range []string{"2026-01", "2026-02", "2026-03"} {
		months = append(months, ValidatorStatementMonth{Month: m, CommissionUSD: decimal.RequireFromString("0.334"), DelegatorRewardsUSD: decimal.RequireFromString("0.334"), commissionFX: decimal.RequireFromString("0.334"), rewardsFX: decimal.RequireFromString("0.334")})
	}
	total := statementTotals(months, PeriodCoverage{Complete: true}, "ATOM")
	require.Equal(t, "0.99", total.CommissionUSD.StringFixed(2))
	require.Equal(t, "0.99", total.DelegatorRewardsUSD.StringFixed(2))
	require.Equal(t, "0.99", total.commissionFX.StringFixed(2))
	require.Equal(t, "0.99", total.rewardsFX.StringFixed(2))
}

func TestBalanceReportingTotalAddsPrintedLines(t *testing.T) {
	f := fxFixture(t, "CHF")
	p, err := f.at("2026-05-20")
	require.NoError(t, err)
	b := HistoricalBalance{Date: "2026-05-20"}
	for i := 0; i < 3; i++ {
		v := decimal.RequireFromString("0.418")
		b.Lines = append(b.Lines, BalanceLine{valueExact: &v})
	}
	printed := decimal.Zero
	for _, l := range b.Lines {
		printed = printed.Add(p.value(*l.valueExact).Round(2))
	}
	require.True(t, printed.Equal(balanceReportingTotal(p, b)))
}
