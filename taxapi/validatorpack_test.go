package taxapi

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidatorIncomeKindUsesDelegatorNotWithdrawAddress(t *testing.T) {
	operator := testValoper(t, 81)
	account, err := OperatorAccount(operator)
	require.NoError(t, err)
	other := testAddress(t, 82)
	for _, test := range []struct {
		row  Row
		kind string
	}{
		{Row{Category: apiCommission, ValidatorAddress: operator, To: account}, "commission"},
		{Row{Category: apiReward, ValidatorAddress: operator, To: account}, "self_stake_reward"},
		{Row{Category: apiReward, ValidatorAddress: operator, To: other, From: account}, "delegator_reward"},
		{Row{Category: apiReward, ValidatorAddress: testValoper(t, 83), To: account}, "delegator_reward"},
		{Row{Category: apiTransfer, ValidatorAddress: operator, To: account}, ""},
	} {
		require.Equal(t, test.kind, validatorIncomeKind(test.row))
	}
	rows := []Row{
		{Time: time.Now(), Category: apiCommission, ValidatorAddress: operator, To: account, Amount: d(3), ValueUSD: d(30), Denom: apiUatom},
		{Time: time.Now(), Category: apiReward, ValidatorAddress: operator, To: account, Amount: d(2), ValueUSD: d(20), Denom: apiUatom},
		{Time: time.Now(), Category: apiReward, ValidatorAddress: operator, To: other, Amount: d(9), ValueUSD: d(90), Denom: apiUatom},
	}
	original := buildIncomeCSV(rows, account, RecognitionPolicyDefault, undisclosedAlways)
	packed, err := incomePackCSV(original, rows)
	require.NoError(t, err)
	old, err := csv.NewReader(strings.NewReader(original)).ReadAll()
	require.NoError(t, err)
	records, err := csv.NewReader(strings.NewReader(packed)).ReadAll()
	require.NoError(t, err)
	for i, r := range records {
		require.Equal(t, old[i], r[:14])
	}
	require.Equal(t, "commission", records[1][14])
	require.Equal(t, "self_stake_reward", records[2][14])
	require.Equal(t, "delegator_reward", records[3][14])
	require.Len(t, validatorIncomeSummaries(rows), 1)
}

func TestValidatorPackStatementLiveAndSummaryPostgres(t *testing.T) {
	s := summaryPGServer(t)
	val := statementPGGold
	account, err := OperatorAccount(val)
	require.NoError(t, err)
	// Same operator, native and non-native self rewards, a second validator,
	// repeated recipient across months, and exact exclusive end boundaries.
	for _, stmt := range []struct{ denom, amount, date, validator string }{
		{apiUatom, "2000000", "2025-04-03", val},
		{apiUatom, "500000", "2025-04-04", val},
		{apiUatom, "1000000", "2025-05-01", val},
		{statementPGIBCDenom, "42", "2025-04-04", val},
		{apiUatom, "9000000", "2025-04-04", statementPGSmall},
	} {
		require.NoError(t, s.db.Exec("INSERT INTO taxable_events (category,denom,amount,to_addr,timestamp,validator_address) VALUES ('reward',?,?,?,?,?)", stmt.denom, stmt.amount, account, stmt.date, stmt.validator).Error)
	}
	start, end := summaryDay(2025, 4, 1), summaryDay(2025, 5, 1)
	live, err := s.readStatement(context.Background(), val, start, end, true)
	require.NoError(t, err)
	require.Len(t, live.SelfStake, 3)
	_, err = FillStatementSummary(context.Background(), s.db, false, summaryOpts(summaryDay(2025, 9, 15)))
	require.NoError(t, err)
	summary, err := s.readStatement(context.Background(), val, start, end, true)
	require.NoError(t, err)
	require.True(t, summary.Plan.Summary)
	require.Equal(t, live.SelfStake, summary.SelfStake)
	req := httptest.NewRequest("GET", statementPGPath+val+"&start=2025-04-01&end=2025-05-01", nil)
	rec := httptest.NewRecorder()
	s.handleValidatorStatement(rec, req)
	require.Equal(t, 200, rec.Code)
	var body struct {
		Pack   ValidatorPack             `json:"validator_pack"`
		Months []ValidatorStatementMonth `json:"months"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Pack.Months, 1)
	m := body.Pack.Months[0]
	require.Equal(t, "2.5", m.SelfStakeRewardsAmount.String())
	require.Equal(t, "25.00", m.SelfStakeRewardsUSD)
	require.Equal(t, "3", m.CommissionAmount.String())
	require.Equal(t, "5.5", m.OperatorIncomeAmount.String())
	require.Equal(t, "55.00", m.OperatorIncomeUSD)
	require.Equal(t, "1.25", m.ExternalRewardsAmount.String())
	require.Equal(t, int64(2), m.ExternalUniqueDelegators)
	require.Equal(t, int64(3), m.SelfStakeRewardEvents)
	require.Equal(t, "3.75", body.Months[0].DelegatorRewards.String(), "legacy total still includes self stake")
	require.Equal(t, m.SelfStakeRewardsAmount, body.Pack.Total.SelfStakeRewardsAmount)
	// CSV defaults remain the old 13 columns. Pack opts into appended columns.
	for _, pack := range []string{"0", "1"} {
		rec := httptest.NewRecorder()
		s.handleValidatorStatement(rec, httptest.NewRequest("GET", statementPGPath+val+"&start=2025-04-01&end=2025-05-01&format=csv&validator_pack="+pack, nil))
		require.Equal(t, 200, rec.Code)
		records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
		require.NoError(t, err)
		cols := 13
		if pack == "1" {
			cols += len(validatorPackColumns)
			require.Equal(t, "2.5", records[1][13])
		}
		for _, r := range records {
			require.Len(t, r, cols)
		}
	}
}
