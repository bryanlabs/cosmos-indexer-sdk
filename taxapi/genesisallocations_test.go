package taxapi

import (
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// Generated accounts are synthetic fixtures, never user wallets.
func genesisTestWallet(n uint32) string {
	b := make([]byte, 20)
	binary.BigEndian.PutUint32(b[16:], n)
	addr, err := bech32.ConvertAndEncode("cosmos", b)
	if err != nil {
		panic(err)
	}
	return addr
}

func genesisTestDecisions(t *testing.T, address, fields string) AssetDecisions {
	t.Helper()
	data := fmt.Sprintf(`{"genesis:%s":%s}`, address, fields)
	d, err := ParseAssetDecisions(data)
	require.NoError(t, err)
	return d
}

func TestGenesisDecisionValidation(t *testing.T) {
	addr := genesisTestWallet(1)
	good := []string{
		`{"mode":"override","acquired_date":"2017-04-06","unit_value_usd":"0.10"}`,
		`{"mode":"override","acquired_date":"2019-03-13","cost_basis_usd":"12.50"}`,
		`{"mode":"override","acquired_date":"2018-01-01","cost_basis_usd":"0"}`,
	}
	for _, fields := range good {
		d := genesisTestDecisions(t, addr, fields)
		require.NoError(t, ValidateAssetDecisions(d))
		require.NoError(t, validateGenesisScope(d, []string{addr}))
		require.Error(t, validateGenesisScope(d, []string{genesisTestWallet(2)}))
		require.Error(t, validateGenesisScope(d, nil))
	}
	bad := []string{
		`{"mode":"exclude"}`,
		`{"mode":"override","acquired_date":"2017-04-06"}`,
		`{"mode":"override","cost_basis_usd":"0"}`,
		`{"mode":"override","acquired_date":"2019-03-14","cost_basis_usd":"0"}`,
		`{"mode":"override","acquired_date":"2019-02-30","cost_basis_usd":"0"}`,
		`{"mode":"override","acquired_date":"0000-01-01","cost_basis_usd":"0"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"-1"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"1e3"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"NaN"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0","unit_value_usd":"0.1"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0","quantity":"10"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0","value_usd":"10"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0","token":"ATOM"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0","classification":"income"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0","applied_from":"forged"}`,
		`{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0","preset":"public_fundraiser"}`,
	}
	for i, fields := range bad {
		_, err := ParseAssetDecisions(fmt.Sprintf(`{"genesis:%s":%s}`, addr, fields))
		require.Error(t, err, "invalid case %d", i)
	}
	_, err := ParseAssetDecisions(`{"genesis:invalid":` + good[0] + `}`)
	require.Error(t, err)
	upper := genesisTestDecisions(t, strings.ToUpper(addr), good[0])
	lower := genesisTestDecisions(t, addr, good[0])
	c1, err := CanonicalAssetDecisionsJSON(upper)
	require.NoError(t, err)
	c2, err := CanonicalAssetDecisionsJSON(lower)
	require.NoError(t, err)
	require.True(t, c1 == c2, "canonical cache keys must match")
	_, err = ParseAssetDecisions(fmt.Sprintf(`{"genesis:%s":%s,"genesis:%s":%s}`, addr, good[0], strings.ToUpper(addr), good[0]))
	require.Error(t, err)
	many := AssetDecisions{}
	for i := 0; i <= MaxAssetDecisions; i++ {
		many[DecisionKeyGenesisPrefix+genesisTestWallet(uint32(i))] = AssetDecision{Mode: AssetDecisionOverride, AcquiredDate: "2017-04-06", CostBasisUSD: "0"}
	}
	require.Error(t, ValidateAssetDecisions(many))
	tooLong := strings.Repeat("9", 39)
	_, err = ParseAssetDecisions(fmt.Sprintf(`{"genesis:%s":{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"%s"}}`, addr, tooLong))
	require.Error(t, err)
}

func TestGenesisHoldingPeriodUsesCalendarAnniversary(t *testing.T) {
	acquired, _ := time.Parse(apiDateLayout, "2019-03-13")
	sold, _ := time.Parse(apiDateLayout, "2020-03-13")
	require.False(t, holdingPeriodLongTerm(sold.Add(23*time.Hour), acquired), "anniversary is not long-term even across a leap year")
	require.True(t, holdingPeriodLongTerm(sold.AddDate(0, 0, 1), acquired))
	leapDay, _ := time.Parse(apiDateLayout, "2016-02-29")
	febLast, _ := time.Parse(apiDateLayout, "2017-02-28")
	require.False(t, holdingPeriodLongTerm(febLast, leapDay))
	require.True(t, holdingPeriodLongTerm(febLast.AddDate(0, 0, 1), leapDay))
	unknown := lot{date: acquired, genesis: true, dateUnknown: true, basisUnknown: true}
	require.False(t, lotLongTerm(sold, unknown))
	require.True(t, lotLongTerm(sold.AddDate(0, 0, 1), unknown), "launch is the latest possible acquisition date, so a later sale is provably long-term")
}

func TestGenesisSnapshotValidation(t *testing.T) {
	d := genesisTestDecisions(t, genesisTestWallet(1), `{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0"}`)
	require.Error(t, validateGenesisInput(reportInput{}, d))
	present := reportInput{GenesisAllocations: map[string]bool{DecisionKeyGenesisPrefix + genesisTestWallet(1): true}}
	require.NoError(t, validateGenesisInput(present, d))
	require.NoError(t, validateGenesisInput(reportInput{}, nil))
}

func TestGenesisQuantity(t *testing.T) {
	for _, parts := range [][]string{{"6000000", "3000000", "1000000"}, {"0", "10000000", "0"}, {"10000000", "0", "0"}} {
		got, err := genesisQuantity(parts...)
		require.NoError(t, err)
		require.True(t, got.Equal(decimal.NewFromInt(10000000)))
	}
	got, err := genesisQuantity("999999999999999999999999999999", "1", "0")
	require.NoError(t, err)
	require.Equal(t, "1000000000000000000000000000000", got.String())
	for _, part := range []string{"", "-1", "1.5", "1e6", "NaN", " 1"} {
		_, err := genesisQuantity(part, "0", "0")
		require.Error(t, err)
	}
}

func genesisTestRow(addr string) Row {
	r := Row{Time: time.Date(2019, 3, 13, 23, 0, 0, 0, time.UTC), Category: genesisAllocation, Direction: "in", Symbol: apiSymbolATOM, Denom: apiUatom, Amount: decimal.NewFromInt(10), To: addr, ChainID: hub1ChainID, wallet: addr,
		Detail: `{"basis":"unknown","source":"legacy.genesis_accounts","quantity_rule":"liquid+delegated+unbonding","treatment":"opening_lot"}`}
	markGenesisRow(&r)
	return r
}

func TestGenesisOwnTransferCarriesCostAndUnknownDate(t *testing.T) {
	a, b := genesisTestWallet(1), genesisTestWallet(2)
	for _, decided := range []bool{false, true} {
		var decisions AssetDecisions
		if decided {
			decisions = genesisTestDecisions(t, a, `{"mode":"override","acquired_date":"2017-04-06","unit_value_usd":"0.10"}`)
		}
		rows, err := ApplyAssetDecisions([]Row{genesisTestRow(a),
			ownLeg(a, a, b, "CARRY", ownDay1, 4, 5), ownLeg(b, a, b, "CARRY", ownDay1, 4, 5),
			ownSale(b, ownDay1.AddDate(0, 0, 1), 2, 5)}, decisions)
		require.NoError(t, err)
		rows = MarkOwnTransfers(rows, []string{a, b})
		require.True(t, rows[1].OwnTransfer && rows[2].OwnTransfer)
		require.Empty(t, form8949ForWallet(rows, a, true))
		form := form8949ForWallet(rows, b, true)
		require.Len(t, form, 1)
		require.Equal(t, !decided, form[0].BasisUnknown)
		positions := buildPositions(rows, ownDay1.AddDate(0, 0, 2), noPrice, true, b)
		require.Len(t, positions, 1)
		require.Equal(t, "2", positions[0].Quantity.String())
		if decided {
			require.Equal(t, "0.2", form[0].CostBasis.String())
			require.Equal(t, "04/06/2017", form[0].DateAcquired)
			require.True(t, form[0].LongTerm)
			require.Equal(t, "0.2", positions[0].CostBasisUSD.String())
		} else {
			require.Equal(t, apiVariousDates, form[0].DateAcquired)
			require.True(t, form[0].LongTerm, "launch proves at least a year held by 2025")
			require.Empty(t, positions[0].OldestLot)
			require.Equal(t, "2", positions[0].BasisUnknownQty.String())
		}
	}
}

func TestGenesisFIFOPositionsJournalAndExports(t *testing.T) {
	addr := genesisTestWallet(1)
	sale := Row{Time: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Category: apiTransfer, Direction: apiOut, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: decimal.NewFromInt(3), PriceUSD: decimal.NewFromInt(4), ValueUSD: decimal.NewFromInt(12), From: addr, ChainID: "cosmoshub-3", wallet: addr}
	cases := []struct {
		name, fields, basis, remaining, date string
		long, unknown                        bool
	}{
		{"undecided", "", "0", "0", apiVariousDates, false, true},
		{"fundraiser", `{"mode":"override","acquired_date":"2017-04-06","unit_value_usd":"0.10"}`, "0.3", "0.7", "04/06/2017", true, false},
		{"custom", `{"mode":"override","acquired_date":"2019-03-13","cost_basis_usd":"30"}`, "9", "21", "03/13/2019", false, false},
		{"zero", `{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"0"}`, "0", "0", "04/06/2017", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d AssetDecisions
			if tc.fields != "" {
				d = genesisTestDecisions(t, addr, tc.fields)
			}
			rows, err := ApplyAssetDecisions([]Row{genesisTestRow(addr), sale}, d)
			require.NoError(t, err)
			require.True(t, readinessForRows(rows).ExportReady)
			require.False(t, rows[0].isTaxable())
			require.False(t, isIncomeRow(rows[0]))
			require.True(t, rows[0].ValueUSD.IsZero())
			require.True(t, rows[0].PriceUSD.IsZero())
			form := Build8949(rows)
			require.Len(t, form, 1)
			require.Equal(t, tc.basis, form[0].CostBasis.String())
			require.Equal(t, tc.long, form[0].LongTerm)
			require.Equal(t, tc.unknown, form[0].BasisUnknown)
			require.Equal(t, tc.date, form[0].DateAcquired)
			require.Empty(t, Build8949(rows[:1]), "opening is never a disposal")
			p := BuildPositions(rows, sale.Time, noPrice)
			require.Len(t, p, 1)
			require.Equal(t, "7", p[0].Quantity.String())
			require.Equal(t, tc.remaining, p[0].CostBasisUSD.String())
			if tc.unknown {
				require.Equal(t, "7", p[0].BasisUnknownQty.String())
				require.Empty(t, p[0].OldestLot)
			} else {
				require.True(t, p[0].BasisUnknownQty.IsZero())
				require.NotEmpty(t, p[0].OldestLot)
			}
			journal := mustBuildJournal(t, rows[:1], nil)
			if tc.unknown {
				require.Len(t, journal, 1)
				require.Empty(t, journal[0].Debit)
				require.Contains(t, journal[0].Memo, "basis unknown")
			} else {
				require.Len(t, journal, 2)
				require.Equal(t, "Opening Equity: Genesis Allocation", journal[1].Account)
				require.Equal(t, journal[0].Debit, journal[1].Credit)
				require.Contains(t, journal[0].Memo, "acquired_date=")
			}
			for _, format := range []string{apiGeneric, apiSumm, apiCryptotaxcalculator, apiKoinly, apiCointracker, apiCoinledger, apiCryptio} {
				var buf bytes.Buffer
				require.NoError(t, WriteCSV(&buf, format, rows[:1]))
				records, err := csv.NewReader(&buf).ReadAll()
				require.NoError(t, err)
				if format == apiGeneric {
					require.Len(t, records, 2)
					require.Contains(t, records[1], genesisAllocation)
					require.Equal(t, "false", records[1][23])
				} else {
					require.Len(t, records, 1)
				}
			}
			var buf bytes.Buffer
			require.NoError(t, WritePreviewCSV(&buf, apiCryptotaxcalculator, rows[:1]))
			require.Contains(t, buf.String(), genesisAllocation)
			review := genesisReviews(rows)
			require.Len(t, review, 1)
			require.Equal(t, tc.unknown, review[0].Pending)
			groups := genesisGroups(rows)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Items, 1)
			if !tc.unknown {
				require.True(t, review[0].Decision.AppliedFrom == DecisionKeyGenesisPrefix+addr)
				var detail map[string]string
				require.NoError(t, json.Unmarshal([]byte(rows[0].Detail), &detail))
				require.Equal(t, rows[0].ManualBasisUSD.String(), detail["cost_basis_usd"])
				require.Empty(t, UnmatchedDecisionKeys(rows, d))
			}
		})
	}
}
