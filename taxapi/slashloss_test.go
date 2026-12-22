package taxapi

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// Slash cases on a validator of 10^12 tokens at one token per share, slashed
// 0.01% (the Hub's downtime fraction) at height 1000 for an infraction at 998.

var slashTestBlock = time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)

// dec is n whole units as a LegacyDec.
func dec(n int64) *big.Int { return new(big.Int).Mul(bi(n), legacyDecOne) }

func slashTestFraction() *big.Int {
	f, err := parseLegacyDec("0.000100000000000000")
	if err != nil {
		panic(err)
	}
	return f
}

func slashTestCase(tokens int64, burned *big.Int, ds ...slashDelegation) slashCase {
	return slashCase{
		Height: 1000, Validator: "cosmosvaloper1v", BlockTime: slashTestBlock,
		Fraction: slashTestFraction(), Power: bi(tokens / 1_000_000), Burned: burned, Infraction: 998,
		Tokens: bi(tokens), Shares: dec(tokens), Delegations: ds,
	}
}

func slashLossFor(t *testing.T, out slashOutcome, addr string) slashLossOf {
	t.Helper()
	for _, l := range out.Losses {
		if l.Address == addr {
			return l
		}
	}
	t.Fatalf("no loss for %s", addr)
	return slashLossOf{}
}

func TestSlashLossSingle(t *testing.T) {
	c := slashTestCase(1_000_000_000_000, bi(100_000_000),
		slashDelegation{"a", dec(123_456_789)}, slashDelegation{"dust", dec(5_000)}, slashDelegation{"gone", new(big.Int)})
	out := c.compute()
	require.Equal(t, slashExact, out.Status, out.Reason)
	require.Equal(t, int64(998), out.Infraction)
	// 123,456,789 shown before; 123,456,789 x 0.9999 = 123,444,443.32 after,
	// shown truncated.
	l := slashLossFor(t, out, "a")
	require.Equal(t, "12346", l.Bonded.String())
	require.Zero(t, l.Unbonding.Sign())
	require.Zero(t, l.Redelegation.Sign())
	// 5,000 x 0.9999 = 4,999.5, shown as 4,999: the truncation loses a unit.
	require.Equal(t, "1", slashLossFor(t, out, "dust").Bonded.String())
	require.Len(t, out.Losses, 2, "a delegation with no shares has no loss")
}

// Two slashes in a row: the second reads the validator as the first left it,
// and the losses are each exactly the drop the chain shows.
func TestSlashLossTwoSlashes(t *testing.T) {
	shares := dec(123_456_789)
	first := slashTestCase(1_000_000_000_000, bi(100_000_000), slashDelegation{"a", shares})
	l1 := slashLossFor(t, first.compute(), "a").Bonded
	tokens := 1_000_000_000_000 - int64(100_000_000)
	second := slashTestCase(tokens, bi(99_990_000), slashDelegation{"a", shares})
	second.Shares = dec(1_000_000_000_000)
	second.Height, second.Infraction = 2000, 1998
	out := second.compute()
	require.Equal(t, slashExact, out.Status, out.Reason)
	l2 := slashLossFor(t, out, "a").Bonded
	shownStart := sharesShown(shares, bi(1_000_000_000_000), dec(1_000_000_000_000))
	shownEnd := sharesShown(shares, bi(tokens-99_990_000), dec(1_000_000_000_000))
	require.Equal(t, new(big.Int).Sub(shownStart, shownEnd).String(), new(big.Int).Add(l1, l2).String())
	require.Equal(t, "12346", l1.String())
	require.Equal(t, "12345", l2.String())
}

// An unbonding entry created after the infraction loses the fraction of its
// initial balance; one created before it, or mature and not on hold, loses
// nothing, and a mature one on hold is slashed. Bonded delegators lose by
// the tokens burned, which is the slash amount less what the entries gave.
func TestSlashLossUnbonding(t *testing.T) {
	later := slashTestBlock.Add(21 * 24 * time.Hour)
	earlier := slashTestBlock.Add(-time.Hour)
	c := slashTestCase(1_000_000_000_000, bi(100_000_000-5_000-300), slashDelegation{"a", dec(123_456_789)})
	c.Unbonding = []slashUnbondingEntry{
		{Address: "u", CreationHeight: 999, CompletionTime: later, InitialBalance: bi(50_000_000), Balance: bi(50_000_000)},
		{Address: "old", CreationHeight: 997, CompletionTime: later, InitialBalance: bi(50_000_000), Balance: bi(50_000_000)},
		{Address: "mature", CreationHeight: 999, CompletionTime: earlier, InitialBalance: bi(50_000_000), Balance: bi(50_000_000)},
		{Address: "held", CreationHeight: 999, CompletionTime: earlier, InitialBalance: bi(3_000_000), Balance: bi(100), OnHold: true},
	}
	out := c.compute()
	require.Equal(t, slashExact, out.Status, out.Reason)
	require.Equal(t, "5000", slashLossFor(t, out, "u").Unbonding.String())
	// The cut is 300 but only 100 is left to burn.
	require.Equal(t, "100", slashLossFor(t, out, "held").Unbonding.String())
	for _, l := range out.Losses {
		require.NotContains(t, []string{"old", "mature"}, l.Address)
	}
	burn := bi(100_000_000 - 5_000 - 300)
	want := new(big.Int).Sub(sharesShown(dec(123_456_789), c.Tokens, c.Shares), sharesShown(dec(123_456_789), new(big.Int).Sub(c.Tokens, burn), c.Shares))
	require.Equal(t, want.String(), slashLossFor(t, out, "a").Bonded.String())
}

// A redelegation started after the infraction loses the fraction of its
// destination shares, unbonded on the destination validator.
func TestSlashLossRedelegation(t *testing.T) {
	later := slashTestBlock.Add(21 * 24 * time.Hour)
	c := slashTestCase(1_000_000_000_000, bi(100_000_000-2_000))
	c.Redelegations = []slashRedelegationEntry{
		{Address: "r", Dst: "cosmosvaloper1d", CreationHeight: 999, CompletionTime: later, InitialBalance: bi(20_000_000), SharesDst: dec(20_000_000)},
		{Address: "before", Dst: "cosmosvaloper1d", CreationHeight: 900, CompletionTime: later, InitialBalance: bi(20_000_000), SharesDst: dec(20_000_000)},
	}
	c.Dst = map[string]*slashDst{"cosmosvaloper1d": {Tokens: bi(10_000_000_000), Shares: dec(10_000_000_000),
		Holders: map[string]*big.Int{"r": dec(20_000_000), "before": dec(20_000_000)}}}
	out := c.compute()
	require.Equal(t, slashExact, out.Status, out.Reason)
	require.Equal(t, "2000", slashLossFor(t, out, "r").Redelegation.String())
	require.Len(t, out.Losses, 1)
	require.Equal(t, dec(20_000_000).String(), c.Dst["cosmosvaloper1d"].Holders["r"].String(), "the input is not changed")

	// A destination delegation the holder already left is skipped, as the
	// chain skips it; a destination that was not read is incomplete.
	c.Dst["cosmosvaloper1d"].Holders["r"] = new(big.Int)
	require.Empty(t, c.compute().Losses)
	c.Dst = nil
	l := slashLossFor(t, c.compute(), "r")
	require.Equal(t, slashIncomplete, l.Status)
	require.Zero(t, l.total().Sign())
}

// A burned amount the formula does not give means the entry set read is not
// the one the chain slashed: every delegator gets an incomplete loss with no
// amount, never a guess.
func TestSlashLossBurnedMismatchIncomplete(t *testing.T) {
	c := slashTestCase(1_000_000_000_000, bi(99_999_999), slashDelegation{"a", dec(123_456_789)})
	out := c.compute()
	require.Equal(t, slashIncomplete, out.Status)
	l := slashLossFor(t, out, "a")
	require.Equal(t, slashIncomplete, l.Status)
	require.NotEmpty(t, l.Reason)
	require.Zero(t, l.total().Sign())

	// With no burned amount a downtime's formula stands; a double sign with
	// no infraction height cannot be settled.
	c.Burned = nil
	require.Equal(t, slashExact, c.compute().Status)
	c.Infraction = 0
	require.Equal(t, slashIncomplete, c.compute().Status)
}

// A double sign's infraction height is not indexed; the burned amount
// settles which entries it reached, or the case is incomplete.
func TestSlashLossDoubleSignInfraction(t *testing.T) {
	later := slashTestBlock.Add(21 * 24 * time.Hour)
	c := slashTestCase(1_000_000_000_000, bi(100_000_000-5_000), slashDelegation{"a", dec(1_000_000)})
	c.Infraction = 0
	c.Unbonding = []slashUnbondingEntry{{Address: "u", CreationHeight: 500, CompletionTime: later, InitialBalance: bi(50_000_000), Balance: bi(50_000_000)}}
	out := c.compute()
	require.Equal(t, slashExact, out.Status, out.Reason)
	require.Equal(t, int64(500), out.Infraction)
	require.Equal(t, "5000", slashLossFor(t, out, "u").Unbonding.String())

	c.Burned = bi(100_000_000)
	out = c.compute()
	require.Equal(t, slashExact, out.Status)
	require.Equal(t, int64(1000), out.Infraction, "the entry predates the infraction")

	c.Burned = bi(12_345)
	require.Equal(t, slashIncomplete, c.compute().Status)
}

// An LSM share record account's delegation is tokenized shares: the loss
// falls on its share token holders, whom the scan does not list, so the
// record gets an incomplete row and is counted; other delegators are exact.
func TestSlashLossTokenizedShares(t *testing.T) {
	c := slashTestCase(1_000_000_000_000, bi(100_000_000), slashDelegation{"record", dec(9_000_000)}, slashDelegation{"a", dec(1_000_000)})
	c.RecordAccount = func(addr string) bool { return addr == "record" }
	out := c.compute()
	require.Equal(t, slashExact, out.Status)
	require.Equal(t, 1, out.Records)
	require.Equal(t, slashIncomplete, slashLossFor(t, out, "record").Status)
	require.Zero(t, slashLossFor(t, out, "record").total().Sign())
	require.Equal(t, "100", slashLossFor(t, out, "a").Bonded.String())
}

// Two validators slashed in one block where one is a redelegation
// destination of the other cannot be ordered from the state before the
// block, so the scan leaves it incomplete.
func TestSlashSameBlockOverlap(t *testing.T) {
	c := slashTestCase(1_000_000_000_000, bi(100_000_000))
	c.Redelegations = []slashRedelegationEntry{{Address: "r", Dst: "cosmosvaloper1d", CreationHeight: 999, CompletionTime: slashTestBlock.Add(time.Hour), InitialBalance: bi(1), SharesDst: dec(1)}}
	why, err := sameBlockOverlap(nil, c, []string{"cosmosvaloper1d"})
	require.NoError(t, err)
	require.NotEmpty(t, why)
	why, err = sameBlockOverlap(nil, c, nil)
	require.NoError(t, err)
	require.Empty(t, why)
}

func TestLegacyDecArithmetic(t *testing.T) {
	for _, bad := range []string{"", "-1", "1.0000000000000000001", "1e5", ".5"} {
		_, err := parseLegacyDec(bad)
		require.Error(t, err, bad)
	}
	half, _ := parseLegacyDec("0.000000000000000000")
	require.Zero(t, half.Sign())
	// Half to even at 18 places.
	require.Equal(t, "2", chopPrecisionAndRound(new(big.Int).Add(new(big.Int).Mul(bi(2), legacyDecOne), new(big.Int).Rsh(legacyDecOne, 1))).String())
	require.Equal(t, "4", chopPrecisionAndRound(new(big.Int).Add(new(big.Int).Mul(bi(3), legacyDecOne), new(big.Int).Rsh(legacyDecOne, 1))).String())
}

// slashRow is a slash_loss row as the report reads one.
func slashRow(wallet string, at time.Time, amount string, price int64, component string) Row {
	a := decimal.RequireFromString(amount)
	return Row{
		Time: at, Direction: apiOut, Category: apiSlashLoss, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: a, PriceUSD: d(price),
		ValueUSD: a.Mul(d(price)), From: wallet, ValidatorAddress: "cosmosvaloper1v", TxHash: "", SubIndex: slashSubIndexBase + 1,
		Detail: slashDetailJSON(map[string]string{"source": "block_event", "phase": tax.BlockPhaseBegin, "event_type": "slash",
			"component": component, "slash_height": "1000", "slash_reason": "missing_signature", "status": slashExact}),
		wallet: wallet,
	}
}

func slashLotHistory() []Row {
	return []Row{
		ownReward(ownWalletA, lsDay(0), 10, 5, 1),
		ownReward(ownWalletA, lsDay(10), 10, 8, 2),
		slashRow(ownWalletA, lsDay(20), "0.0002", 6, slashComponentBonded),
		lsSale(ownWalletA, lsDay(30), 10, 9, 1),
	}
}

// The slashed units leave the wallet's lots by its lot method, as a
// disposal for no proceeds: FIFO takes the oldest lot, HIFO the dearest, and
// a later sale draws only on what is left.
func TestSlashLossLotsFIFOAndHIFO(t *testing.T) {
	fifo := build8949With(slashLotHistory(), true, lotSelection{})
	lsSame(t, "FIFO", lsLines(fifo), []string{
		"01/01/2025 0.0002 ATOM (slashed by the chain, no proceeds) 0.00 short unknown=false",
		"01/01/2025 9.9998 ATOM 50.00 short unknown=false",
		"01/11/2025 0.0002 ATOM 0.00 short unknown=false",
	})
	require.True(t, fifo[0].Proceeds.IsZero())
	require.Equal(t, "0.001", fifo[0].CostBasis.String())

	hifo := build8949With(slashLotHistory(), true, lsHIFO(lsDay(0)))
	lsSame(t, "HIFO", lsLines(hifo), []string{
		"01/11/2025 0.0002 ATOM (slashed by the chain, no proceeds) 0.00 short unknown=false",
		"01/11/2025 9.9998 ATOM 80.00 short unknown=false",
		"01/01/2025 0.0002 ATOM 0.00 short unknown=false",
	})
	require.Equal(t, "0.0016", hifo[0].CostBasis.String())

	// What is left open is exactly what the chain holds.
	for _, sel := range []lotSelection{{}, lsHIFO(lsDay(0))} {
		pos := positionsAsOfWith(slashLotHistory(), lsDay(40), true, sel).positions(ownWalletA, func(string) (decimal.Decimal, bool) { return d(9), true })
		require.Len(t, pos, 1)
		require.Equal(t, "9.9998", pos[0].Quantity.String())
	}
	// The same history without the slash keeps the slashed units open.
	var none []Row
	for _, r := range slashLotHistory() {
		if r.Category != apiSlashLoss {
			none = append(none, r)
		}
	}
	pos := positionsAsOfWith(none, lsDay(40), true, lotSelection{}).positions(ownWalletA, func(string) (decimal.Decimal, bool) { return d(9), true })
	require.Equal(t, "10", pos[0].Quantity.String())
}

// Lots are per wallet: a slash of one wallet never takes another's lots.
func TestSlashLossPerWallet(t *testing.T) {
	rows := []Row{
		ownReward(ownWalletB, lsDay(0), 10, 1, 1),
		ownReward(ownWalletA, lsDay(5), 10, 5, 2),
		slashRow(ownWalletA, lsDay(20), "1", 6, slashComponentBonded),
	}
	form := build8949With(rows, true, lotSelection{})
	require.Len(t, form, 1)
	require.Equal(t, ownWalletA, form[0].Address)
	require.Equal(t, "5", form[0].CostBasis.String())
}

// The slash lines add into Schedule D like any other line: a loss equal to
// basis, long or short term by the lot's holding period.
func TestSlashLossScheduleDTie(t *testing.T) {
	rows := []Row{
		ownReward(ownWalletA, lsDay(0), 3, 7, 1),
		ownReward(ownWalletA, lsDay(400), 3, 11, 2),
		slashRow(ownWalletA, lsDay(410), "4.123457", 6, slashComponentBonded),
	}
	form := build8949With(rows, true, lotSelection{})
	require.Len(t, form, 2)
	require.True(t, form[0].LongTerm)
	require.False(t, form[1].LongTerm)
	sd := BuildScheduleD(form)
	require.True(t, sd.LongTermProceeds.IsZero())
	require.True(t, sd.ShortTermProceeds.IsZero())
	require.Equal(t, "-21", sd.LongTermGainLoss.String())
	require.Equal(t, "-12.36", sd.ShortTermGainLoss.String())
	var printed decimal.Decimal
	for _, l := range form {
		_, _, g := l.printed()
		printed = printed.Add(g)
	}
	require.True(t, printed.Equal(sd.NetGainLoss))
	require.True(t, sd.NetGainLoss.Equal(sd.LongTermCostBasis.Add(sd.ShortTermCostBasis).Neg()))
}

// The journal books the slash as a loss debit against the staked (or
// unbonding) asset credit, balanced in USD and in the reporting currency.
func TestSlashLossJournalBalances(t *testing.T) {
	day := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	rows := []Row{
		ownReward(ownWalletA, day, 10, 5, 1),
		slashRow(ownWalletA, day.Add(time.Hour), "0.001234", 7, slashComponentBonded),
		slashRow(ownWalletA, day.Add(2*time.Hour), "0.000017", 7, slashComponentUnbonding),
	}
	lines := journalOf(t, rows)
	order, debit, credit := entryCents(t, lines)
	for _, id := range order {
		require.Equal(t, debit[id], credit[id], "entry %s", id)
	}
	var slash []JournalLine
	for _, l := range lines {
		if strings.Contains(l.Account, "Slash") || (l.Category == apiSlashLoss) {
			slash = append(slash, l)
		}
	}
	require.Len(t, slash, 4)
	require.Equal(t, acctSlashLosses, slash[0].Account)
	require.Equal(t, acctStakedAssets+": ATOM", slash[1].Account)
	require.Equal(t, acctUnbondingAssets+": ATOM", slash[3].Account)

	f := fxFixture(t, "CHF")
	recs, err := fxJournal(t, f, lines)
	require.NoError(t, err)
	idx := fxIndex(recs[0])
	footer := recs[len(recs)-1]
	require.Equal(t, footer[idx["debit_usd"]], footer[idx["credit_usd"]])
	require.Equal(t, footer[idx["debit_chf"]], footer[idx["credit_chf"]])
}

// A slash loss the scan could not settle is shown with its reason and
// counted as 0: no Form 8949 line, no journal entry, no import row, and it
// is counted in readiness.
func TestSlashLossIncompleteRow(t *testing.T) {
	r := slashRow(ownWalletA, lsDay(20), "0", 0, "")
	r.Detail = slashDetailJSON(map[string]string{"source": "block_event", "phase": tax.BlockPhaseBegin, "event_type": "slash",
		"component": "", "slash_height": "1000", "slash_reason": "missing_signature", "status": slashIncomplete, "slash_note": "the burned amount differs"})
	r.markSlashIncomplete("the burned amount differs")
	rows := []Row{ownReward(ownWalletA, lsDay(0), 10, 5, 1), r}
	require.Empty(t, build8949With(rows, true, lotSelection{}))
	for _, l := range journalOf(t, rows) {
		require.NotEqual(t, acctSlashLosses, l.Account)
	}
	require.False(t, r.taxImportable())
	require.Equal(t, 1, readinessForRows(rows).SlashLossIncomplete)
	require.Contains(t, r.description(), "slash loss not settled")
	var b strings.Builder
	require.NoError(t, WriteCSV(&b, apiKoinly, rows))
	require.NotContains(t, b.String(), "burned amount differs")
	b.Reset()
	require.NoError(t, WriteCSV(&b, apiGeneric, rows))
	require.Contains(t, b.String(), "burned amount differs")
}

// Tax software imports name a slash as a loss.
func TestSlashLossImportLabels(t *testing.T) {
	r := slashRow(ownWalletA, lsDay(20), "1", 6, slashComponentBonded)
	require.Equal(t, TagLost, r.label())
	require.Equal(t, TagLost, ctcType(r))
	require.True(t, r.taxImportable())
}
