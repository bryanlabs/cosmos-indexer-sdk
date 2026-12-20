package taxapi

import (
	"fmt"
	"github.com/shopspring/decimal"
	"math/big"
	"time"
)

// Frozen pre-optimization fill from 55e61e6, for output and timing comparisons.
func (s *Server) fillBalanceLinesSequential(chain string, meta map[string]DenomMeta, hb *HistoricalBalance, h ledgerHoldings, day time.Time, amountsOnly bool) {
	for _, m := range []map[string]*big.Int{h.DelegationError, h.UnbondingError} {
		for _, v := range sortedKeys(m) {
			if m[v].Cmp(balanceMaxError) > 0 {
				hb.Status = balanceIncompleteS
				hb.Reason = fmt.Sprintf("the stake with %s can be rebuilt only to within %s base units, more than the %s a balance may be off by", v, m[v], balanceMaxError)
				return
			}
		}
	}
	hb.Status = balanceExact
	add := func(bucket, validator, denom string, amt, bound *big.Int) {
		approx := bound != nil && bound.Sign() > 0
		if amountsOnly {
			line := BalanceLine{Bucket: bucket, Validator: validator, Denom: denom, AmountBase: amt.String(), Approximate: approx}
			if approx {
				line.MaxErrorBase = bound.String()
				hb.Status = balanceApproximate
			}
			hb.Lines = append(hb.Lines, line)
			return
		}
		row := s.buildRow(chain, meta, day, "", "balance", "", denom, amt.String(), "", "")
		line := BalanceLine{
			Bucket: bucket, Validator: validator, Denom: denom, Symbol: row.exportSymbol(),
			AmountBase: amt.String(), Quantity: row.Amount, PriceMissing: row.PriceMissing,
			DecimalsAssumed: row.DecimalsAssumed, Approximate: approx,
		}
		if approx {
			line.MaxErrorBase = bound.String()
		}
		if !row.PriceMissing {
			p, v := row.PriceUSD, row.ValueUSD.Round(2)
			line.PriceUSD, line.ValueUSD = &p, &v
			exact := row.ValueUSD
			line.valueExact = &exact
			hb.TotalUSD = hb.TotalUSD.Add(v)
		} else {
			hb.UnpricedLines++
		}
		if approx {
			hb.Status = balanceApproximate
		}
		if denom == s.native.Denom {
			q := decimal.NewFromBigInt(amt, int32(-s.native.Decimals))
			switch bucket {
			case "liquid":
				hb.Liquid = hb.Liquid.Add(q)
			case "staked":
				hb.Staked = hb.Staked.Add(q)
			case "unbonding":
				hb.Unbonding = hb.Unbonding.Add(q)
			}
		}
		hb.Lines = append(hb.Lines, line)
	}
	for _, d := range sortedKeys(h.Liquid) {
		add("liquid", "", d, h.Liquid[d], nil)
	}
	for _, v := range sortedKeys(h.Delegations) {
		add("staked", v, s.native.Denom, h.Delegations[v], h.DelegationError[v])
	}
	for _, v := range sortedKeys(h.Unbonding) {
		add("unbonding", v, s.native.Denom, h.Unbonding[v], h.UnbondingError[v])
	}
}
