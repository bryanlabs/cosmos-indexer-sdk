package main

import (
	"fmt"
	"math/big"
	"sort"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// slashRecord is one slash of a validator the wallet delegated to, found on
// our node. It stays in the private detail; the sanitized result has counts.
type slashRecord struct {
	Validator string `json:"validator"`
	Height    int64  `json:"height"`
	Fraction  string `json:"fraction"`
}

// slashCount is the number of slashes of val in [lo, hi] on our node.
func (r *runner) slashCount(val string, lo, hi int64) ([]string, error) {
	var body struct {
		Slashes []struct {
			Fraction string `json:"fraction"`
		} `json:"slashes"`
	}
	r.req.Node++
	p := fmt.Sprintf("/cosmos/distribution/v1beta1/validators/%s/slashes?starting_height=%d&ending_height=%d&pagination.limit=200", val, lo, hi)
	if err := r.getJSON(r.node, p, 0, &body); err != nil {
		return nil, err
	}
	out := make([]string, len(body.Slashes))
	for i, s := range body.Slashes {
		out[i] = s.Fraction
	}
	return out, nil
}

// validatorSlashes finds each slash of val in [lo, hi] and its height by
// bisection on the range filter.
func (r *runner) validatorSlashes(val string, lo, hi int64) ([]slashRecord, error) {
	all, err := r.slashCount(val, lo, hi)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	var out []slashRecord
	start := lo
	for k := range all {
		a, b := start, hi
		for a < b {
			m := a + (b-a)/2
			n, err := r.slashCount(val, start, m)
			if err != nil {
				return nil, err
			}
			if len(n) >= 1 {
				b = m
			} else {
				a = m + 1
			}
		}
		out = append(out, slashRecord{Validator: val, Height: a, Fraction: all[k]})
		start = a + 1
	}
	return out, nil
}

// firstActivity is the wallet's first indexed event height.
func (r *runner) firstActivity(addr string) (int64, error) {
	var h *int64
	err := r.readTx(func(tx *gorm.DB) error {
		r.req.DB++
		return tx.Raw(`SELECT least((SELECT min(block_height) FROM taxable_events WHERE from_addr = ?), (SELECT min(block_height) FROM taxable_events WHERE to_addr = ?))`, addr, addr).Scan(&h).Error
	})
	if err != nil || h == nil {
		return 0, fmt.Errorf("first activity unreadable")
	}
	return *h, nil
}

// slashAttribution marks a native lots excess that slashes of the wallet's
// validators after its first activity explain as class F3 (slashed principal
// not reflected in lots). It never turns the check into a pass.
func (r *runner) slashAttribution(c *checkResult, addr string, close holdings, rows []eventRow, closeH int64) map[string]any {
	var nat [2]*big.Int
	for _, e := range c.excess {
		if e[0] == r.native {
			nat[0], _ = new(big.Int).SetString(e[1], 10)
			nat[1], _ = new(big.Int).SetString(e[2], 10)
		}
	}
	if nat[0] == nil || nat[1] == nil || nat[0].Cmp(nat[1]) <= 0 {
		return nil
	}
	vals := map[string]bool{}
	for v := range close.Delegations {
		vals[v] = true
	}
	for _, e := range rows {
		if e.Validator != "" {
			switch e.Category {
			case "delegate", "redelegate", "undelegate", "reward", "cancel_unbonding":
				vals[e.Validator] = true
			}
		}
	}
	first, err := r.firstActivity(addr)
	if err != nil {
		c.reason("SLASH_LOOKUP_FAILED")
		return nil
	}
	names := make([]string, 0, len(vals))
	for v := range vals {
		names = append(names, v)
	}
	sort.Strings(names)
	// Slashes are searched from the chain's start: a delegation can predate
	// the wallet's first indexed event. Slashed principal shows as lots
	// held at one token per share against shares worth tokens/share on
	// chain, so the expected excess is the closing delegation times
	// (1/rate - 1) for each slashed validator.
	var recs []slashRecord
	before := 0
	expected := decimal.Zero
	for _, v := range names {
		s, err := r.validatorSlashes(v, 1, closeH)
		if err != nil {
			c.reason("SLASH_LOOKUP_FAILED")
			return nil
		}
		for _, x := range s {
			if x.Height < first {
				before++
			}
		}
		recs = append(recs, s...)
		if len(s) == 0 || close.Delegations[v] == nil {
			continue
		}
		rate, err := r.validatorRate(v, closeH)
		if err != nil || !rate.IsPositive() {
			c.reason("SLASH_LOOKUP_FAILED")
			return nil
		}
		d := decimal.NewFromBigInt(close.Delegations[v], 0)
		expected = expected.Add(d.Div(rate).Sub(d))
	}
	lots, chain := decimal.NewFromBigInt(nat[0], 0), decimal.NewFromBigInt(nat[1], 0)
	excessQ := lots.Sub(chain)
	pct := "chain zero"
	if chain.IsPositive() {
		pct = excessQ.Div(chain).Mul(decimal.NewFromInt(100)).StringFixed(6)
	}
	c.count("slashes", len(recs))
	c.count("slashes_before_first_indexed_event", before)
	explained := len(recs) > 0 && expected.IsPositive() &&
		excessQ.Sub(expected).Abs().LessThanOrEqual(expected.Mul(decimal.RequireFromString("0.01")).Add(decimal.NewFromInt(int64(2*len(names)))))
	switch {
	case explained:
		c.reason("F3_SLASHED_PRINCIPAL_NOT_IN_LOTS")
		c.count("f3", 1)
	case len(recs) > 0:
		c.reason("SLASH_EXCESS_UNEXPLAINED")
	}
	ratio := "no expected excess"
	if expected.IsPositive() {
		ratio = excessQ.Div(expected).StringFixed(6)
	}
	return map[string]any{"slashes": recs, "lot_excess_percent_of_chain": pct, "excess_over_expected": ratio, "first_activity_height": first, "close_height": closeH}
}

// validatorRate is tokens per share of val at height.
func (r *runner) validatorRate(val string, height int64) (decimal.Decimal, error) {
	var body struct {
		Validator struct {
			Tokens string `json:"tokens"`
			Shares string `json:"delegator_shares"`
		} `json:"validator"`
	}
	r.req.Node++
	if err := r.getJSON(r.node, "/cosmos/staking/v1beta1/validators/"+val, height, &body); err != nil {
		return decimal.Zero, err
	}
	t, err1 := decimal.NewFromString(body.Validator.Tokens)
	sh, err2 := decimal.NewFromString(body.Validator.Shares)
	if err1 != nil || err2 != nil || !sh.IsPositive() {
		return decimal.Zero, fmt.Errorf("validator unreadable")
	}
	return t.Div(sh), nil
}
