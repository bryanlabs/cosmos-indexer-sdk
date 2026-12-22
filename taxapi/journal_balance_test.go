package taxapi

import (
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// mustBuildJournal builds a journal that must balance.
func mustBuildJournal(t testing.TB, rows []Row, jurisdiction JurisdictionFunc) []JournalLine {
	t.Helper()
	lines, err := BuildJournal(rows, jurisdiction)
	require.NoError(t, err)
	return lines
}

func mustBalanceFXJournal(t testing.TB, records [][]string, ccy string) [][]string {
	t.Helper()
	out, err := balanceFXJournal(records, ccy)
	require.NoError(t, err)
	return out
}

// journalOf builds the journal of synthetic rows for a balance test.
func journalOf(t *testing.T, rows []Row) []JournalLine {
	t.Helper()
	return mustBuildJournal(t, rows, undisclosedAlways)
}

// journalCellCents reads a journal amount cell as integer cents. An empty
// cell is no amount; any other cell must carry exactly two decimals.
func journalCellCents(t *testing.T, cell string) int64 {
	t.Helper()
	if cell == "" {
		return 0
	}
	d, err := decimal.NewFromString(cell)
	require.NoError(t, err, cell)
	require.True(t, d.Shift(2).IsInteger(), "cell %q is not whole cents", cell)
	return d.Shift(2).IntPart()
}

// entryCents sums each entry's debit and credit cells in integer cents, in
// the order the entries first appear.
func entryCents(t *testing.T, lines []JournalLine) (order []string, debit, credit map[string]int64) {
	t.Helper()
	debit, credit = map[string]int64{}, map[string]int64{}
	for _, l := range lines {
		if _, seen := debit[l.EntryID]; !seen {
			order = append(order, l.EntryID)
			debit[l.EntryID] = 0
		}
		debit[l.EntryID] += journalCellCents(t, l.Debit)
		credit[l.EntryID] += journalCellCents(t, l.Credit)
	}
	return order, debit, credit
}

func requireEntriesBalance(t *testing.T, lines []JournalLine) {
	t.Helper()
	order, debit, credit := entryCents(t, lines)
	for _, id := range order {
		require.Equal(t, debit[id], credit[id], "entry %s debits and credits in cents", id)
	}
}

func swapLeg(dir, symbol, value string) Row {
	return Row{
		Time: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), Category: apiSwap, Direction: dir,
		TxHash: "SYNTHETICSWAP", Symbol: symbol, Amount: decimal.NewFromInt(1), PriceUSD: decimal.RequireFromString(value), ValueUSD: decimal.RequireFromString(value),
	}
}

// Every swap entry balances in integer cents. Legs keep their own rounding;
// the Swap Valuation Difference line closes what the rounded legs leave.
func TestJournalSwapBalancesInCents(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []string
		out  []string
		// plugDebit and plugCredit are the Swap Valuation Difference cells;
		// both empty means no difference line.
		plugDebit, plugCredit string
	}{
		{name: "one cent from rounding each leg", in: []string{"1.004"}, out: []string{"1.006"}, plugDebit: "0.01"},
		{name: "sub-cent legs", in: []string{"0.004"}, out: []string{"0.006"}, plugDebit: "0.01"},
		{name: "sub-cent legs whose exact difference has the other sign", in: []string{"0.004", "0.004", "0.004"}, out: []string{"0.006"}, plugDebit: "0.01"},
		{name: "multi-leg with an exact difference of zero", in: []string{"0.335", "0.335", "0.335"}, out: []string{"1.005"}, plugCredit: "0.01"},
		{name: "multi-leg both sides with an exact difference of zero", in: []string{"2.125", "3.333"}, out: []string{"1.114", "4.344"}, plugCredit: "0.01"},
		{name: "multi-leg whose rounded legs balance but exact legs do not", in: []string{"2.125", "3.333"}, out: []string{"1.115", "4.335"}},
		{name: "rounded legs already balance", in: []string{"1.004"}, out: []string{"1.001"}},
		{name: "exact legs balance", in: []string{"2.50"}, out: []string{"2.50"}},
		{name: "valuation difference plus rounding", in: []string{"10.004"}, out: []string{"9.006"}, plugCredit: "0.99"},
		{name: "valuation difference the other way plus rounding", in: []string{"9.006"}, out: []string{"10.004"}, plugDebit: "0.99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rows []Row
			want := map[string]string{}
			for i, v := range tc.in {
				rows = append(rows, swapLeg("in", string(rune('A'+i)), v))
				want[string(rune('A'+i))] = decimal.RequireFromString(v).StringFixed(2)
			}
			for i, v := range tc.out {
				rows = append(rows, swapLeg(apiOut, string(rune('P'+i)), v))
				want[string(rune('P'+i))] = decimal.RequireFromString(v).StringFixed(2)
			}
			lines := journalOf(t, rows)
			requireEntriesBalance(t, lines)
			var plugs []JournalLine
			legs := 0
			for _, l := range lines {
				if l.Account == acctSwapDifference {
					plugs = append(plugs, l)
					continue
				}
				// Each leg keeps its own rounding to cents.
				require.Equal(t, want[l.Asset], l.Debit+l.Credit, "leg %s", l.Asset)
				legs++
			}
			require.Equal(t, len(tc.in)+len(tc.out), legs)
			if tc.plugDebit == "" && tc.plugCredit == "" {
				require.Empty(t, plugs, "no difference line when the rounded legs balance")
				return
			}
			require.Len(t, plugs, 1)
			require.Equal(t, tc.plugDebit, plugs[0].Debit)
			require.Equal(t, tc.plugCredit, plugs[0].Credit)
		})
	}
}

// Limit-maker fills and stream exits are swaps whose paying leg comes from
// the protocol account. They take the same swap branch, so rounding each leg
// could leave them a cent out too.
func TestJournalProtocolFundedSwapsBalanceInCents(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, basis string
		in, out              string
		plugDebit            string
	}{
		{name: "limit maker fill", trigger: tax.TriggerLimitFill, basis: "maker_fill", in: "1.004", out: "1.006", plugDebit: "0.01"},
		{name: "stream exit", trigger: tax.TriggerStreamExit, basis: "remainder", in: "0.004", out: "0.006", plugDebit: "0.01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, out := swapLeg("in", "BOUGHT", tc.in), swapLeg(apiOut, "PAID", tc.out)
			in.RewardTrigger, out.RewardTrigger = tc.trigger, tc.trigger
			out.Detail = `{"lot_basis":"` + tc.basis + `"}`
			lines := journalOf(t, []Row{in, out})
			requireEntriesBalance(t, lines)
			require.Len(t, lines, 3)
			require.Equal(t, acctInProtocol+": PAID", lines[1].Account)
			require.Equal(t, decimal.RequireFromString(tc.out).StringFixed(2), lines[1].Credit)
			require.Equal(t, acctSwapDifference, lines[2].Account)
			require.Equal(t, tc.plugDebit, lines[2].Debit)
		})
	}
}

// Every other entry is two lines of the same row value (or no USD at all),
// so it balances whatever the sub-cent value. This pins that for each kind
// the builder books.
func TestJournalTwoLineEntriesBalanceInCents(t *testing.T) {
	at := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	row := func(category, dir, tag, trigger, value string) Row {
		r := Row{Time: at, Category: category, Direction: dir, UserTag: tag, RewardTrigger: trigger, TxHash: "SYNTHETIC" + category + tag + trigger, Symbol: "ATOM", Amount: decimal.RequireFromString("3")}
		if value == "" {
			r.PriceMissing = true
		} else {
			r.ValueUSD = decimal.RequireFromString(value)
			r.PriceUSD = r.ValueUSD.Div(r.Amount)
		}
		return r
	}
	basis := decimal.RequireFromString("0.305")
	genesis := row(genesisAllocation, "in", "", "", "")
	genesis.PriceMissing = false
	genesis.ManualBasisUSD = &basis
	rows := []Row{
		row(apiFee, apiOut, "", "", "0.005"),
		row(apiReward, "in", "", "", "1.0049"),
		row(apiCommission, "in", "", "", "2.0051"),
		row(TagIncome, "in", "", "", "0.125"),
		row(TagExpense, apiOut, "", tax.TriggerLimitFee, "0.335"),
		row(apiDelegate, apiOut, "", "", "7.775"),
		row("cancel_unbonding", "in", "", "", "7.775"),
		row("undelegate", apiOut, "", "", "7.775"),
		row("unbonding_complete", "in", "", "", "7.775"),
		row("tokenize_shares", apiOut, "", "", "4.445"),
		row("redeem_shares", "in", "", "", "4.445"),
		row("gov_deposit", apiOut, "", "", "0.015"),
		row("gov_deposit_refund", "in", "", "", "0.015"),
		row("gov_deposit_burn", apiOut, "", "", "0.015"),
		row(TagProtocolDeposit, apiOut, "", tax.TriggerStreamSubscribe, "5.555"),
		row("protocol_withdrawal", "in", "", "", "5.555"),
		row(apiNFTSale, "in", "", "", "9.995"),
		row(apiNFTMint, apiOut, "", "", "9.995"),
		row(apiTransfer, apiOut, "", "", "0.004"),
		row(apiTransfer, "in", "", "", "0.006"),
		row(apiTransfer, apiOut, TagInternalTransfer, "", "12.345"),
		row(apiTransfer, "in", TagInternalTransfer, "", "12.345"),
		row(apiTransfer, apiOut, "", tax.TriggerWithdrawAddress, "1.115"),
		row(apiTransfer, "in", TagAirdrop, "", "0.0049"),
		row(apiTransfer, apiOut, TagPayment, "", "3.335"),
		row(apiTransfer, apiOut, TagGift, "", "3.335"),
		row(apiTransfer, apiOut, TagLost, "", "3.335"),
		row(apiTransfer, apiOut, "", "", ""),
		row(apiTransfer, "in", TagSpam, "", "0.001"),
		row("nft_transfer", "in", "", "", ""),
		genesis,
	}
	lines := journalOf(t, rows)
	requireEntriesBalance(t, lines)
	byEntry := map[string][]JournalLine{}
	for _, l := range lines {
		byEntry[l.EntryID] = append(byEntry[l.EntryID], l)
	}
	require.Len(t, byEntry, len(rows))
	for id, entry := range byEntry {
		require.LessOrEqual(t, len(entry), 2, id)
		if len(entry) == 2 {
			require.Equal(t, entry[0].Debit+entry[0].Credit, entry[1].Debit+entry[1].Credit, "both lines of %s carry one rounded value", id)
		}
	}
}

// The difference line's exact value, read only by reporting-currency
// conversion, is unchanged where the old line already balanced and moves by
// the rounding cents where it did not.
func TestJournalSwapDifferenceExactValue(t *testing.T) {
	lines := journalOf(t, []Row{swapLeg("in", "A", "10.004"), swapLeg(apiOut, "B", "9.001")})
	require.Equal(t, "1.00", lines[2].Credit)
	require.Equal(t, "1.003", lines[2].creditExact.String())
	lines = journalOf(t, []Row{swapLeg("in", "A", "1.004"), swapLeg(apiOut, "B", "1.006")})
	require.Equal(t, "0.01", lines[2].Debit)
	require.Equal(t, "0.012", lines[2].debitExact.String())
}

// The CSV writer refuses an entry that does not balance before writing a
// byte, and the footer says debits equal credits only when they do.
func TestJournalCSVRefusesUnbalancedEntry(t *testing.T) {
	unbalanced := []JournalLine{
		{EntryID: "E-0", Account: acctDigitalAssets + ": A", Debit: "1.00"},
		{EntryID: "E-0", Account: acctDigitalAssets + ": B", Credit: "1.01"},
	}
	var buf strings.Builder
	err := WriteJournalCSV(&buf, unbalanced)
	require.True(t, errors.Is(err, errJournalUnbalanced), "%v", err)
	require.Contains(t, err.Error(), "entry E-0 is out by 0.01 USD")
	require.Empty(t, buf.String())

	// Two entries out by opposite cents sum to equal totals; each is still
	// refused, since a total that balances proves nothing per entry.
	offsetting := append(append([]JournalLine{}, unbalanced...),
		JournalLine{EntryID: "E-1", Account: acctDigitalAssets + ": A", Debit: "1.01"},
		JournalLine{EntryID: "E-1", Account: acctDigitalAssets + ": B", Credit: "1.00"})
	require.ErrorIs(t, WriteJournalCSV(&buf, offsetting), errJournalUnbalanced)
	require.Empty(t, buf.String())

	require.ErrorIs(t, WriteJournalCSV(&buf, []JournalLine{{EntryID: "E-2", Debit: "1.005"}, {EntryID: "E-2", Credit: "1.005"}}), errJournalUnbalanced, "sub-cent cells are refused")
	require.ErrorIs(t, WriteJournalCSV(&buf, []JournalLine{{EntryID: "E-3", Debit: "x"}, {EntryID: "E-3", Credit: "x"}}), errJournalUnbalanced, "unreadable cells are refused")
	require.Empty(t, buf.String())

	require.NoError(t, WriteJournalCSV(&buf, journalOf(t, []Row{swapLeg("in", "A", "1.004"), swapLeg(apiOut, "B", "1.006")})))
	recs, err := fxReadCSV(buf.String())
	require.NoError(t, err)
	idx := fxIndex(recs[0])
	footer := recs[len(recs)-1]
	require.Equal(t, apiTotalLabel, footer[idx["entry_id"]])
	require.Equal(t, "1.01", footer[idx["debit_usd"]])
	require.Equal(t, "1.01", footer[idx["credit_usd"]])
	require.Equal(t, "trial balance: debits equal credits", footer[idx["memo"]])
	require.Equal(t, "trial balance: debits do not equal credits", journalTrialBalance(false))
}

// The journal route answers an unbalanced entry with a server error, never
// a file.
func TestJournalUnbalancedIsServerError(t *testing.T) {
	err := checkJournalBalance([]JournalLine{{EntryID: "E-0", Debit: "1.00"}, {EntryID: "E-0", Credit: "1.01"}})
	rec := httptest.NewRecorder()
	writeTaxError(rec, err)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.NotContains(t, rec.Header().Get(apiContentDisposition), "attachment")
	require.Contains(t, rec.Body.String(), "does not balance")
}

// Thousands of random multi-leg swaps with sub-cent leg values, mixed with
// other entries, all balance in integer cents through the public builder.
// Against the previous difference line, computed here from the unrounded
// legs: legs never change, an entry that balanced before is unchanged (bar a
// 0.00 difference line, now left out), and only an entry that was out by a
// cent or more gets a different difference line.
func TestJournalRandomEntriesBalanceInCents(t *testing.T) {
	rng := rand.New(rand.NewSource(846))
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	value := func() decimal.Decimal {
		scale := int32(3 + rng.Intn(4))
		limit := []int64{10, 1000, 100000, 100000000}[rng.Intn(4)]
		return decimal.New(rng.Int63n(limit*pow10(scale)), -scale)
	}
	type swap struct {
		rows []Row
	}
	var rows []Row
	swaps := map[string]swap{}
	const n = 4000
	for i := 0; i < n; i++ {
		hash := fmt.Sprintf("PROPSWAP%06d", i)
		at := start.Add(time.Duration(i) * time.Minute)
		legs := 1 + rng.Intn(6)
		var sw swap
		for k := 0; k < legs; k++ {
			dir := "in"
			if rng.Intn(2) == 0 {
				dir = apiOut
			}
			v := value()
			leg := Row{Time: at, Category: apiSwap, Direction: dir, TxHash: hash, Symbol: fmt.Sprintf("T%d", k), Amount: decimal.NewFromInt(int64(k + 1)), ValueUSD: v, PriceUSD: v}
			if rng.Intn(10) == 0 {
				leg.PriceMissing, leg.ValueUSD, leg.PriceUSD = true, decimal.Zero, decimal.Zero
			}
			if dir == apiOut && rng.Intn(5) == 0 {
				leg.Detail = `{"lot_basis":"maker_fill"}`
			}
			sw.rows = append(sw.rows, leg)
		}
		// Most real swaps are near balanced: one leg is priced from the
		// others. Close half of them to within a cent either way.
		if rng.Intn(2) == 0 {
			var diff decimal.Decimal
			for _, leg := range sw.rows {
				if leg.Direction == apiOut {
					diff = diff.Sub(leg.ValueUSD)
				} else {
					diff = diff.Add(leg.ValueUSD)
				}
			}
			dir := apiOut
			if diff.IsNegative() {
				dir = "in"
			}
			v := diff.Abs().Add(decimal.New(rng.Int63n(20001)-10000, -6))
			if v.IsNegative() {
				v = decimal.Zero
			}
			sw.rows = append(sw.rows, Row{Time: at, Category: apiSwap, Direction: dir, TxHash: hash, Symbol: "CLOSE", Amount: decimal.NewFromInt(1), ValueUSD: v, PriceUSD: v})
		}
		swaps[hash] = sw
		rows = append(rows, sw.rows...)
		if rng.Intn(3) == 0 {
			cat := []string{apiFee, apiReward, apiCommission, apiTransfer, apiDelegate}[rng.Intn(5)]
			v := value()
			rows = append(rows, Row{Time: at.Add(time.Second), Category: cat, Direction: "in", TxHash: hash + "X", Symbol: "ATOM", Amount: decimal.NewFromInt(1), ValueUSD: v, PriceUSD: v})
		}
	}
	lines := journalOf(t, rows)
	requireEntriesBalance(t, lines)
	_, debit, _ := entryCents(t, lines)
	require.Greater(t, len(debit), n)

	byHash := map[string][]JournalLine{}
	for _, l := range lines {
		if l.Category == apiSwap {
			byHash[l.TxHash] = append(byHash[l.TxHash], l)
		}
	}
	unchanged, dropped, corrected := 0, 0, 0
	for hash, sw := range swaps {
		got := byHash[hash]
		var rounded, exact decimal.Decimal
		var gotPlug *JournalLine
		bySymbol := map[string]Row{}
		for _, leg := range sw.rows {
			bySymbol[leg.Symbol] = leg
		}
		legs := 0
		for i := range got {
			if got[i].Account == acctSwapDifference {
				require.Nil(t, gotPlug, "one difference line per swap")
				gotPlug = &got[i]
				continue
			}
			// Legs keep their own cells and exact values.
			leg := bySymbol[got[i].Asset]
			want, exactCell := "", got[i].creditExact
			if !leg.PriceMissing {
				want = leg.ValueUSD.StringFixed(2)
			}
			if leg.Direction == "in" {
				exactCell = got[i].debitExact
			}
			require.Equal(t, want, got[i].Debit+got[i].Credit, hash)
			require.True(t, exactCell.Equal(leg.ValueUSD), hash)
			legs++
		}
		require.Equal(t, len(sw.rows), legs)
		for _, leg := range sw.rows {
			if leg.PriceMissing {
				continue
			}
			v := leg.ValueUSD
			if leg.Direction == apiOut {
				v = v.Neg()
			}
			rounded, exact = rounded.Add(v.Round(2)), exact.Add(v)
		}
		// The previous difference line, from the unrounded legs.
		oldBalanced := rounded.Equal(exact.Round(2))
		switch {
		case !oldBalanced:
			// The old line left the entry out by a cent or more. The new one
			// closes the rounded legs, and is absent when they already balance.
			corrected++
			require.Equal(t, !rounded.IsZero(), gotPlug != nil, hash)
		case exact.IsZero():
			unchanged++
			require.Nil(t, gotPlug, hash)
		case exact.Round(2).IsZero():
			dropped++
			require.Nil(t, gotPlug, "%s: a 0.00 difference line is left out", hash)
		default:
			unchanged++
			require.NotNil(t, gotPlug, hash)
			if exact.IsPositive() {
				require.Equal(t, exact.StringFixed(2), gotPlug.Credit, hash)
				require.True(t, exact.Equal(gotPlug.creditExact), hash)
				require.Empty(t, gotPlug.Debit, hash)
			} else {
				require.Equal(t, exact.Abs().StringFixed(2), gotPlug.Debit, hash)
				require.True(t, exact.Abs().Equal(gotPlug.debitExact), hash)
				require.Empty(t, gotPlug.Credit, hash)
			}
		}
		if gotPlug != nil {
			cell := gotPlug.Credit
			if cell == "" {
				cell = "-" + gotPlug.Debit
			}
			require.Equal(t, rounded.StringFixed(2), decimal.RequireFromString(cell).StringFixed(2), "%s: the difference line closes the rounded legs", hash)
		}
	}
	require.Equal(t, n, unchanged+dropped+corrected)
	require.Positive(t, corrected)
	require.Positive(t, dropped)
	t.Logf("%d swaps: %d unchanged, %d lose a 0.00 difference line, %d were out of balance and now close", n, unchanged, dropped, corrected)

	var buf strings.Builder
	require.NoError(t, WriteJournalCSV(&buf, lines))
	recs, err := fxReadCSV(buf.String())
	require.NoError(t, err)
	idx := fxIndex(recs[0])
	footer := recs[len(recs)-1]
	require.Equal(t, footer[idx["debit_usd"]], footer[idx["credit_usd"]])
	require.Equal(t, "trial balance: debits equal credits", footer[idx["memo"]])
}

func pow10(n int32) int64 {
	p := int64(1)
	for ; n > 0; n-- {
		p *= 10
	}
	return p
}

// fxJournal runs journal lines through the reporting-currency path the
// /journal handler uses.
func fxJournal(t *testing.T, f *reportingFX, lines []JournalLine) ([][]string, error) {
	t.Helper()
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
	return balanceFXJournal(recs, f.suffix())
}

// Swap entries whose legs round apart now balance in USD, and the reporting
// rounding line still balances the reporting currency, entry by entry.
func TestFXJournalSwapRoundingBalancesBothCurrencies(t *testing.T) {
	f := fxFixture(t, "CHF")
	day := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewSource(761))
	var rows []Row
	for i := 0; i < 300; i++ {
		legs := 1 + rng.Intn(5)
		for k := 0; k < legs; k++ {
			dir := "in"
			if rng.Intn(2) == 0 {
				dir = apiOut
			}
			v := decimal.New(rng.Int63n(5000000), -int32(3+rng.Intn(3)))
			rows = append(rows, Row{Time: day.Add(time.Duration(i) * time.Second), Category: apiSwap, Direction: dir, TxHash: fmt.Sprintf("FXSWAP%04d", i), Symbol: fmt.Sprintf("T%d", k), Amount: decimal.NewFromInt(1), ValueUSD: v, PriceUSD: v})
		}
	}
	for _, v := range [][2]string{{"1.004", "1.006"}, {"0.004", "0.006"}, {"10.004", "9.006"}} {
		h := "FXCASE" + v[0]
		rows = append(rows,
			Row{Time: day, Category: apiSwap, Direction: "in", TxHash: h, Symbol: "A", Amount: decimal.NewFromInt(1), ValueUSD: decimal.RequireFromString(v[0])},
			Row{Time: day, Category: apiSwap, Direction: apiOut, TxHash: h, Symbol: "B", Amount: decimal.NewFromInt(1), ValueUSD: decimal.RequireFromString(v[1])})
	}
	recs, err := fxJournal(t, f, journalOf(t, rows))
	require.NoError(t, err)
	idx := fxIndex(recs[0])
	type sums struct{ usd, chf decimal.Decimal }
	entries := map[string]*sums{}
	rounding := 0
	for _, rec := range recs[1 : len(recs)-1] {
		e := entries[rec[idx["entry_id"]]]
		if e == nil {
			e = &sums{}
			entries[rec[idx["entry_id"]]] = e
		}
		cell := func(k string) decimal.Decimal {
			v, err := journalCents(rec[idx[k]])
			require.NoError(t, err)
			return v
		}
		e.usd = e.usd.Add(cell("debit_usd")).Sub(cell("credit_usd"))
		e.chf = e.chf.Add(cell("debit_chf")).Sub(cell("credit_chf"))
		if rec[idx["account"]] == "Reporting Currency Rounding" {
			rounding++
			require.Empty(t, rec[idx["debit_usd"]]+rec[idx["credit_usd"]], "no USD movement on a reporting rounding line")
		}
	}
	for id, e := range entries {
		require.True(t, e.usd.IsZero(), "entry %s USD out by %s", id, e.usd)
		require.True(t, e.chf.IsZero(), "entry %s CHF out by %s", id, e.chf)
	}
	require.Positive(t, rounding)
	footer := recs[len(recs)-1]
	require.Equal(t, footer[idx["debit_usd"]], footer[idx["credit_usd"]])
	require.Equal(t, footer[idx["debit_chf"]], footer[idx["credit_chf"]])
	require.Equal(t, "trial balance: debits equal credits", footer[idx["memo"]])
}

// The reporting-currency balancer refuses records whose USD cells do not
// balance, so a reporting-currency journal cannot carry one either.
func TestFXJournalRefusesUnbalancedUSD(t *testing.T) {
	f := fxFixture(t, "CHF")
	lines := journalOf(t, []Row{swapLeg("in", "A", "2.00"), swapLeg(apiOut, "B", "2.00")})
	for i := range lines {
		lines[i].Date = "2026-05-20"
	}
	recs, err := fxJournal(t, f, lines)
	require.NoError(t, err)
	idx := fxIndex(recs[0])
	recs = recs[:len(recs)-1]
	footer := make([]string, len(recs[0]))
	footer[idx["entry_id"]] = apiTotalLabel
	recs[1][idx["debit_usd"]] = "2.01"
	_, err = balanceFXJournal(append(recs, footer), "chf")
	require.ErrorIs(t, err, errJournalUnbalanced)
	require.Contains(t, err.Error(), "out by 0.01 USD")
}
