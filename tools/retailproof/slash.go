package main

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"sort"

	"github.com/shopspring/decimal"
)

// slashRecord is one slash of a validator the wallet delegated to, found on
// our node. It stays in the private detail; the sanitized result has counts.
type slashRecord struct {
	Validator string `json:"validator"`
	Period    string `json:"validator_period"`
	Fraction  string `json:"fraction"`
}

// validatorSlashes is every slash of val in a node's state at height, or in its
// latest state for height 0. The query's starting_height and ending_height are
// compared with each slash's validator period, not its block height (cosmos-sdk
// x/distribution ValidatorSlashes), so they cannot select a block: the range is
// left wide open and a block is told apart by reading the state before it and
// after it.
func (r *runner) validatorSlashes(base, val string, height int64) ([]slashRecord, error) {
	var out []slashRecord
	next := ""
	for {
		var body struct {
			Slashes []struct {
				Period   string `json:"validator_period"`
				Fraction string `json:"fraction"`
			} `json:"slashes"`
			Page struct {
				NextKey string `json:"next_key"`
			} `json:"pagination"`
		}
		p := fmt.Sprintf("/cosmos/distribution/v1beta1/validators/%s/slashes?ending_height=%d&pagination.limit=100", url.PathEscape(val), int64(math.MaxInt64))
		if next != "" {
			p += "&pagination.key=" + url.QueryEscape(next)
		}
		r.req.Node++
		if err := r.getJSON(base, p, height, &body); err != nil {
			return nil, err
		}
		for _, s := range body.Slashes {
			out = append(out, slashRecord{Validator: val, Period: s.Period, Fraction: s.Fraction})
		}
		if next = body.Page.NextKey; next == "" {
			return out, nil
		}
	}
}

// slashedAt reports whether val was slashed in the block at height, from an
// archive node: its state after the block holds a slash its state before the
// block does not. Only the validator is named to the archive, never the wallet.
func (r *runner) slashedAt(val string, height int64) (bool, error) {
	if r.archive == "" {
		return false, errors.New("no archive node")
	}
	before, err := r.validatorSlashes(r.archive, val, height-1)
	if err != nil {
		return false, err
	}
	after, err := r.validatorSlashes(r.archive, val, height)
	if err != nil {
		return false, err
	}
	return len(after) > len(before), nil
}

// slashAttribution marks a native lots excess that slashes of the wallet's
// validators explain as class F3 (slashed principal
// not reflected in lots). It never turns the check into a pass.
func (r *runner) slashAttribution(c *checkResult, close holdings, rows []eventRow, closeH int64) map[string]any {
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
	names := make([]string, 0, len(vals))
	for v := range vals {
		names = append(names, v)
	}
	sort.Strings(names)
	// Every slash of this chain counts: a delegation can predate the wallet's
	// first indexed event. Slashed principal shows as lots
	// held at one token per share against shares worth tokens/share on
	// chain, so the expected excess is the closing delegation times
	// (1/rate - 1) for each slashed validator.
	var recs []slashRecord
	expected := decimal.Zero
	for _, v := range names {
		s, err := r.validatorSlashes(r.node, v, closeH)
		if err != nil {
			c.reason("SLASH_LOOKUP_FAILED")
			return nil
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
	return map[string]any{"slashes": recs, "lot_excess_percent_of_chain": pct, "excess_over_expected": ratio, "close_height": closeH}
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
