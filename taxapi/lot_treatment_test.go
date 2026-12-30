package taxapi

import (
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// These tests pin the lot treatment the methodology page states: liquid
// staking shares, stATOM, coins whose cost nobody entered, and the lots each
// wallet carries across 2025-01-01.

func lotDay(day string) time.Time {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		panic(err)
	}
	return t.Add(12 * time.Hour)
}

// lotRow is one row of asset; price "" leaves it unpriced.
func lotRow(day, category, direction, asset string, qty, price string) Row {
	r := Row{Time: lotDay(day), Category: category, Direction: direction, Symbol: asset, Denom: asset, Amount: decimal.RequireFromString(qty), TxHash: day + category + direction + asset, PriceMissing: price == ""}
	if price != "" {
		r.PriceUSD = decimal.RequireFromString(price)
		r.ValueUSD = r.Amount.Mul(r.PriceUSD)
	}
	return r
}

type wantLine struct {
	desc, acquired, proceeds, basis, gain string
	long, basisUnknown, proceedsUnknown   bool
}

func requireLines(t *testing.T, want []wantLine, rows []Row) {
	t.Helper()
	got := []wantLine{}
	for _, l := range Build8949(rows) {
		p, b, g := l.printed()
		got = append(got, wantLine{l.Description, l.DateAcquired, p.StringFixed(2), b.StringFixed(2), g.StringFixed(2), l.LongTerm, l.BasisUnknown, l.ProceedsUnknown})
	}
	require.Equal(t, want, got)
}

func positionOn(t *testing.T, rows []Row, day, asset string) Position {
	t.Helper()
	for _, p := range BuildPositions(rows, lotDay(day), noPrice) {
		if p.Asset == asset {
			return p
		}
	}
	return Position{}
}

// lsmRow is a tokenize_shares or redeem_shares row as the reports hold it:
// the bonded ATOM, with the share denom as its asset.
func lsmRow(day string, category tax.Category, qty string) Row {
	r := lotRow(day, string(category), "in", apiSymbolATOM, qty, "9")
	r.Asset = lsmShareDenom
	return r
}

func TestTokenizedSharesKeepTheATOMLots(t *testing.T) {
	bought := lotRow("2023-02-01", apiReward, "in", apiSymbolATOM, "100", "12")
	rows := []Row{
		bought,
		lsmRow("2024-03-01", tax.CategoryTokenizeShares, "100"),
		lotRow("2024-03-01", apiReward, "in", apiSymbolATOM, "1", "11"),
		lsmRow("2025-02-01", tax.CategoryRedeemShares, "100"),
	}
	require.Empty(t, Build8949(rows), "neither conversion is a disposal")
	require.False(t, isIncomeRow(rows[1]))
	require.False(t, isIncomeRow(rows[3]))
	require.True(t, isIncomeRow(rows[2]), "a reward paid out by the conversion is income")
	for _, day := range []string{"2024-02-01", "2025-03-01"} {
		p := positionOn(t, rows, day, apiSymbolATOM)
		require.Equal(t, "2023-02-01", p.OldestLot)
		require.True(t, p.BasisUnknownQty.IsZero())
	}
	require.Equal(t, "1211", positionOn(t, rows, "2025-03-01", apiSymbolATOM).CostBasisUSD.String())
	requireLines(t, []wantLine{{"100 ATOM", "02/01/2023", "500.00", "1200.00", "-700.00", true, false, false}},
		append(rows, lotRow("2025-04-01", apiTransfer, apiOut, apiSymbolATOM, "100", "5")))
}

// The ATOM lots do not follow the share tokens out of the wallet: a sale of
// the shares is a line with neither cost nor proceeds, the ATOM lots stay
// open, and shares received and redeemed bring no ATOM lot. The methodology
// page says so.
func TestTokenizedSharesLeavingTheWalletCarryNoLots(t *testing.T) {
	sent := []Row{
		lotRow("2023-02-01", apiReward, "in", apiSymbolATOM, "100", "12"),
		lsmRow("2024-03-01", tax.CategoryTokenizeShares, "100"),
		lotRow("2025-02-01", apiTransfer, apiOut, lsmShareDenom, "100", ""),
	}
	requireLines(t, []wantLine{{"100 " + lsmShareDenom + basisUnknownNote + proceedsUnknownNote, apiVariousDates, "0.00", "0.00", "0.00", false, true, true}}, sent)
	require.Equal(t, "100", positionOn(t, sent, "2025-03-01", apiSymbolATOM).Quantity.String())

	received := []Row{
		lotRow("2024-03-01", apiTransfer, "in", lsmShareDenom, "100", ""),
		lsmRow("2024-04-01", tax.CategoryRedeemShares, "100"),
		lotRow("2025-04-01", apiTransfer, apiOut, apiSymbolATOM, "100", "5"),
	}
	requireLines(t, []wantLine{{"100 ATOM" + basisUnknownNote, apiVariousDates, "500.00", "0.00", "500.00", false, true, false}}, received)
	require.Equal(t, "100", positionOn(t, received, "2025-05-01", lsmShareDenom).BasisUnknownQty.String())
}

const stATOMTest = "stATOM"

func strideRoundTrip() []Row {
	return []Row{
		lotRow("2023-01-10", apiReward, "in", apiSymbolATOM, "100", "10"),
		lotRow("2024-02-01", flowIBCOut, apiOut, apiSymbolATOM, "100", "9"),
		lotRow("2024-02-01", "ibc_in", "in", stATOMTest, "80", "11.25"),
		lotRow("2025-03-01", flowIBCOut, apiOut, stATOMTest, "80", "7"),
		lotRow("2025-03-20", "ibc_in", "in", apiSymbolATOM, "110", "5"),
		lotRow("2025-06-01", apiTransfer, apiOut, apiSymbolATOM, "110", "6"),
	}
}

func TestStrideMintAndRedeemAreDisposalsAndUnknownReceipts(t *testing.T) {
	rows := strideRoundTrip()
	requireLines(t, []wantLine{
		{"100 ATOM", "01/10/2023", "900.00", "1000.00", "-100.00", true, false, false},
		{"80 stATOM" + basisUnknownNote, "02/01/2024", "560.00", "0.00", "560.00", true, true, false},
		{"110 ATOM" + basisUnknownNote, "03/20/2025", "660.00", "0.00", "660.00", false, true, false},
	}, rows)
	for _, r := range rows[1:] {
		require.False(t, isIncomeRow(r), "the rising stATOM rate is never booked as income")
	}

	// A cost on the receipt is used in full. Decisions set it on flagged and
	// review rows only; an ordinary receipt takes its cost in tax software.
	enter := func(r *Row, usd string) {
		v, at := decimal.RequireFromString(usd), r.Time
		r.ManualBasisUSD, r.ManualAcquiredDate = &v, &at
	}
	enter(&rows[2], "900")
	enter(&rows[4], "560")
	requireLines(t, []wantLine{
		{"100 ATOM", "01/10/2023", "900.00", "1000.00", "-100.00", true, false, false},
		{"80 stATOM (user-supplied basis)", "02/01/2024", "560.00", "900.00", "-340.00", true, false, false},
		{"110 ATOM (user-supplied basis)", "03/20/2025", "660.00", "560.00", "100.00", false, false, false},
	}, rows)
}

func TestStrideRowsTaggedAsDepositKeepTheATOMLots(t *testing.T) {
	for _, tag := range []string{TagProtocolDeposit, TagInternalTransfer} {
		rows := strideRoundTrip()
		for i := 1; i < 5; i++ {
			rows[i].UserTag = tag
		}
		require.Equal(t, Position{}, positionOn(t, rows, "2024-12-31", stATOMTest))
		require.Equal(t, "2023-01-10", positionOn(t, rows, "2024-12-31", apiSymbolATOM).OldestLot)
		// The ATOM earned while staked arrives with no lot of its own.
		requireLines(t, []wantLine{
			{"100 ATOM", "01/10/2023", "600.00", "1000.00", "-400.00", true, false, false},
			{"10 ATOM" + basisUnknownNote, apiVariousDates, "60.00", "0.00", "60.00", false, true, false},
		}, rows)
	}
}

// Coins whose cost nobody entered show the whole proceeds as gain, marked,
// in Form 8949, Schedule D and positions, whichever way they arrived.
func TestCoinsWithNoCostEntered(t *testing.T) {
	launch := Row{Time: time.Date(2019, 3, 13, 23, 0, 0, 0, time.UTC), Category: genesisAllocation, Direction: "in", Symbol: apiSymbolATOM, Denom: apiSymbolATOM, Amount: decimal.NewFromInt(10)}
	sale := func(day string) Row { return lotRow(day, apiTransfer, apiOut, apiSymbolATOM, "10", "4") }
	for _, tc := range []struct {
		name     string
		in       []Row
		sold     string
		acquired string
		long     bool
	}{
		{"genesis inside the first year", []Row{launch}, "2020-03-13", apiVariousDates, false},
		{"genesis after the first year", []Row{launch}, "2020-03-14", apiVariousDates, true},
		{"transfer, one year", []Row{lotRow("2019-06-01", apiTransfer, "in", apiSymbolATOM, "10", "6")}, "2020-06-01", "06/01/2019", false},
		{"transfer, over one year", []Row{lotRow("2019-06-01", apiTransfer, "in", apiSymbolATOM, "10", "6")}, "2020-06-02", "06/01/2019", true},
		{"ibc receipt", []Row{lotRow("2021-06-01", "ibc_in", "in", apiSymbolATOM, "10", "14")}, "2023-06-01", "06/01/2021", true},
		{"never seen arriving", nil, "2020-06-01", apiVariousDates, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := append(append([]Row{}, tc.in...), sale(tc.sold))
			requireLines(t, []wantLine{{"10 ATOM" + basisUnknownNote, tc.acquired, "40.00", "0.00", "40.00", tc.long, true, false}}, rows)
			form := Build8949(rows)
			d := BuildScheduleD(form)
			require.Equal(t, "40", d.NetGainLoss.String())
			require.Equal(t, tc.long, d.LongTermGainLoss.IsPositive())
			require.Equal(t, 1, CountUnknownBasis(form))
			if len(tc.in) > 0 {
				p := positionOn(t, rows, "2019-12-31", apiSymbolATOM)
				if tc.in[0].Time.Before(lotDay("2019-12-31")) {
					require.Equal(t, "10", p.BasisUnknownQty.String())
					require.True(t, p.CostBasisUSD.IsZero())
				}
			}
		})
	}
	// A cost of zero the person entered is a known cost, not a missing one.
	zero, date := decimal.Zero, time.Date(2017, 4, 6, 0, 0, 0, 0, time.UTC)
	entered := launch
	entered.ManualBasisUSD, entered.ManualAcquiredDate = &zero, &date
	requireLines(t, []wantLine{{"10 ATOM (user-supplied basis)", "04/06/2017", "40.00", "0.00", "40.00", true, false, false}}, []Row{entered, sale("2020-06-01")})
}

// Each wallet starts 2025 with the lots its own history left open at the end
// of 2024-12-31, and its first 2025 sales use those lots, oldest first, never
// a lot of another wallet of the report.
func TestWalletLotsCarryAcross2025(t *testing.T) {
	a := []Row{
		lotRow("2022-01-05", apiReward, "in", apiSymbolATOM, "5", "30"),
		lotRow("2023-01-05", apiReward, "in", apiSymbolATOM, "5", "10"),
		lotRow("2024-01-05", apiTransfer, apiOut, apiSymbolATOM, "7", "11"),
		lotRow("2024-12-31", apiReward, "in", apiSymbolATOM, "2", "6"),
		lotRow("2025-01-02", apiTransfer, apiOut, apiSymbolATOM, "4", "7"),
	}
	b := []Row{
		lotRow("2021-01-05", apiReward, "in", apiSymbolATOM, "9", "6"),
		lotRow("2025-01-03", apiTransfer, apiOut, apiSymbolATOM, "1", "7"),
	}
	p := positionOn(t, a, "2024-12-31", apiSymbolATOM)
	require.Equal(t, []any{"5", "42", 2, "2023-01-05"}, []any{p.Quantity.String(), p.CostBasisUSD.String(), p.Lots, p.OldestLot})

	wa, wb := genesisTestWallet(1), genesisTestWallet(2)
	for i := range a {
		a[i].wallet = wa
	}
	for i := range b {
		b[i].wallet = wb
	}
	joint := append(append([]Row{}, a...), b...)
	got := map[string][]string{}
	for _, l := range build8949(joint, true) {
		if l.DateSold[6:] == "2025" {
			got[l.Address] = append(got[l.Address], l.Description+" "+l.DateAcquired+" "+l.CostBasis.StringFixed(2))
		}
	}
	require.Equal(t, map[string][]string{
		wa: {"3 ATOM 01/05/2023 30.00", "1 ATOM 12/31/2024 6.00"},
		wb: {"1 ATOM 01/05/2021 6.00"},
	}, got)
	end := time.Date(2024, 12, 31, 23, 59, 59, 0, time.UTC)
	for w, want := range map[string]string{wa: "42", wb: "54"} {
		p := buildPositions(joint, end, noPrice, true, w)
		require.Len(t, p, 1)
		require.Equal(t, want, p[0].CostBasisUSD.String())
	}
}
