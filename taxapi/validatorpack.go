package taxapi

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The legacy delegator_rewards fields include self stake. This additive pack
// makes that subset explicit without changing those totals or reclassifying a
// reward as commission. Counts are distinct withdrawing delegators, not the
// validator's live delegation set.
type ValidatorPackMonth struct {
	Month                    string          `json:"month"`
	CommissionAmount         decimal.Decimal `json:"commission_amount"`
	CommissionUSD            string          `json:"commission_usd"`
	SelfStakeRewardsAmount   decimal.Decimal `json:"self_stake_rewards_amount"`
	SelfStakeRewardsUSD      string          `json:"self_stake_rewards_usd"`
	OperatorIncomeAmount     decimal.Decimal `json:"operator_income_amount"`
	OperatorIncomeUSD        string          `json:"operator_income_usd"`
	ExternalRewardsAmount    decimal.Decimal `json:"external_delegator_rewards_amount"`
	ExternalRewardsUSD       string          `json:"external_delegator_rewards_usd"`
	SelfStakeRewardEvents    int64           `json:"self_stake_reward_events"`
	ExternalUniqueDelegators int64           `json:"external_unique_delegators"`
}

type ValidatorPack struct {
	Months []ValidatorPackMonth `json:"months"`
	Total  ValidatorPackMonth   `json:"total"`
}

// Read only the operator's own reward history, in the statement's snapshot.
// Existing monthly summaries do not retain recipient amounts; their totals
// alone cannot distinguish self stake. No summary schema change is needed.
const statementSelfStakeScope = "to_addr = ? AND validator_address = ? AND category = 'reward' AND timestamp >= ? AND timestamp < ?"

func statementSelfStakeEstimate(tx *gorm.DB, val string, start, end time.Time) (int64, error) {
	account, err := OperatorAccount(val)
	if err != nil {
		return 0, err
	}
	var plan string
	if err := tx.Raw("EXPLAIN (FORMAT JSON) SELECT 1 FROM taxable_events WHERE "+statementSelfStakeScope, account, val, start, end).Row().Scan(&plan); err != nil {
		return 0, err
	}
	return planRows(plan)
}

func readStatementSelfStake(tx *gorm.DB, val string, start, end time.Time) ([]validatorDayAgg, error) {
	account, err := OperatorAccount(val)
	if err != nil {
		return nil, err
	}
	var days []validatorDayAgg
	err = tx.Raw(`SELECT date_trunc('day', timestamp) AS day, category, denom,
 SUM(amount::numeric)::text AS amount, COUNT(*) AS events
 FROM taxable_events WHERE `+statementSelfStakeScope+`
 GROUP BY 1, 2, 3 ORDER BY 1`, account, val, start, end).Scan(&days).Error
	return days, err
}

func (s *Server) validatorPack(chain string, months []ValidatorStatementMonth, total ValidatorStatementMonth, self []validatorDayAgg) ValidatorPack {
	amounts, dollars, counts := map[string]decimal.Decimal{}, map[string]decimal.Decimal{}, map[string]int64{}
	meta := s.oracle.Denoms(chain)
	for _, a := range self {
		month := a.Day.UTC().Format(apiMonthLayout)
		row := s.buildRow(chain, meta, a.Day, "", apiReward, "in", a.Denom, a.Amount, "", "")
		if a.Denom == s.native.Denom {
			amounts[month] = amounts[month].Add(row.Amount)
		}
		dollars[month] = dollars[month].Add(row.ValueUSD)
		counts[month] += a.Events
	}
	var amount, usd decimal.Decimal
	var events int64
	makeMonth := func(m ValidatorStatementMonth, a, u decimal.Decimal, n int64) ValidatorPackMonth {
		external := m.UniqueDelegators
		if n > 0 {
			external--
		}
		// Derived dollar cells come from the printed cents of their parts, so
		// each month's cells, and the months against the total, add up.
		c, u, d := m.CommissionUSD.Round(2), u.Round(2), m.DelegatorRewardsUSD.Round(2)
		return ValidatorPackMonth{Month: m.Month, CommissionAmount: m.CommissionAmount, CommissionUSD: c.StringFixed(2), SelfStakeRewardsAmount: a, SelfStakeRewardsUSD: u.StringFixed(2), OperatorIncomeAmount: m.CommissionAmount.Add(a), OperatorIncomeUSD: c.Add(u).StringFixed(2), ExternalRewardsAmount: m.DelegatorRewards.Sub(a), ExternalRewardsUSD: d.Sub(u).StringFixed(2), SelfStakeRewardEvents: n, ExternalUniqueDelegators: external}
	}
	pack := ValidatorPack{Months: make([]ValidatorPackMonth, 0, len(months))}
	for _, m := range months {
		a, u, n := amounts[m.Month], dollars[m.Month], counts[m.Month]
		pack.Months = append(pack.Months, makeMonth(m, a, u, n))
		amount, usd, events = amount.Add(a), usd.Add(u.Round(2)), events+n
	}
	pack.Total = makeMonth(total, amount, usd, events)
	return pack
}

func validatorPackFromQuery(q url.Values) (bool, error) {
	if len(q["validator_pack"]) > 1 {
		return false, assetReviewInputError{fmt.Errorf("validator_pack must be supplied once")}
	}
	switch q.Get("validator_pack") {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, assetReviewInputError{fmt.Errorf("validator_pack must be 0 or 1")}
	}
}

var validatorPackColumns = []string{"self_stake_rewards_amount", "self_stake_rewards_usd", "operator_income_amount", "operator_income_usd", "external_delegator_rewards_amount", "external_delegator_rewards_usd", "self_stake_reward_events", "external_unique_delegators"}

func (m ValidatorPackMonth) csvCells() []string {
	return []string{m.SelfStakeRewardsAmount.String(), m.SelfStakeRewardsUSD, m.OperatorIncomeAmount.String(), m.OperatorIncomeUSD, m.ExternalRewardsAmount.String(), m.ExternalRewardsUSD, fmt.Sprint(m.SelfStakeRewardEvents), fmt.Sprint(m.ExternalUniqueDelegators)}
}

// incomePackCSV keeps the original income columns and footers in place.
func incomePackCSV(input string, rows []Row) (string, error) {
	return incomeCSVAnnotations(input, rows, true)
}

func incomeCSVAnnotations(input string, rows []Row, withPack bool) (string, error) {
	records, err := csv.NewReader(strings.NewReader(input)).ReadAll()
	if err != nil || len(records) == 0 {
		return "", fmt.Errorf("income CSV unavailable")
	}
	withLabels := hasReportLabels(rows)
	if withPack {
		records[0] = append(records[0], "validator_income_kind")
	}
	if withLabels {
		records[0] = append(records[0], "from_label", "from_type", "to_label", "to_type")
	}
	i := 1
	for _, row := range rows {
		if row.Excluded || !isIncomeRow(row) {
			continue
		}
		if withPack {
			records[i] = append(records[i], validatorIncomeKind(row))
		}
		if withLabels {
			records[i] = append(records[i], labelCells(row.FromLabel, row.ToLabel)...)
		}
		i++
	}
	for ; i < len(records); i++ {
		if withPack {
			records[i] = append(records[i], "")
		}
		if withLabels {
			records[i] = append(records[i], "", "", "", "")
		}
	}
	var out bytes.Buffer
	err = csv.NewWriter(&out).WriteAll(records)
	return out.String(), err
}

func validatorIncomeKind(row Row) string {
	if row.Category == apiCommission {
		return "commission"
	}
	if row.Category != apiReward {
		return ""
	}
	account, err := OperatorAccount(row.ValidatorAddress)
	if err == nil && account == row.To {
		return "self_stake_reward"
	}
	return "delegator_reward"
}

type validatorIncomeSummary struct {
	PriceMissingEvents int64           `json:"price_missing_events"`
	Validator          string          `json:"validator"`
	Month              string          `json:"month"`
	CommissionAmount   decimal.Decimal `json:"commission_amount"`
	CommissionUSD      decimal.Decimal `json:"commission_usd"`
	SelfStakeAmount    decimal.Decimal `json:"self_stake_rewards_amount"`
	SelfStakeUSD       decimal.Decimal `json:"self_stake_rewards_usd"`
}

// Per-denom grouping avoids ever adding quantities of different assets.
func validatorIncomeSummaries(rows []Row) []map[string]any {
	type key struct{ validator, month, denom string }
	sums := map[key]*validatorIncomeSummary{}
	keys := []key{}
	for _, r := range rows {
		if r.Excluded || (r.Category != apiReward && r.Category != apiCommission) {
			continue
		}
		kind := validatorIncomeKind(r)
		if kind == "delegator_reward" {
			continue
		}
		k := key{r.ValidatorAddress, r.Time.UTC().Format(apiMonthLayout), r.Denom}
		if sums[k] == nil {
			sums[k] = &validatorIncomeSummary{Validator: k.validator, Month: k.month}
			keys = append(keys, k)
		}
		m := sums[k]
		if r.PriceMissing {
			m.PriceMissingEvents++
		}
		if kind == "commission" {
			m.CommissionAmount = m.CommissionAmount.Add(r.Amount)
			m.CommissionUSD = m.CommissionUSD.Add(r.ValueUSD)
		} else {
			m.SelfStakeAmount = m.SelfStakeAmount.Add(r.Amount)
			m.SelfStakeUSD = m.SelfStakeUSD.Add(r.ValueUSD)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.validator != b.validator {
			return a.validator < b.validator
		}
		if a.month != b.month {
			return a.month < b.month
		}
		return a.denom < b.denom
	})
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"denom": k.denom, "income": sums[k]})
	}
	return out
}
