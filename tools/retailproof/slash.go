package main

import (
	"errors"
	"math/big"
)

// slashRecord is a height-bearing slash record, not a distribution query
// response. The latter omits the store-key height.
type slashRecord struct {
	Validator string `json:"validator"`
	Height    int64  `json:"height"`
	Fraction  string `json:"fraction"`
}

var errSlashHeightEvidenceUnavailable = errors.New("slash height evidence unavailable: distribution query may filter validator periods")

// validatorSlashes refuses height attribution through Query/ValidatorSlashes.
// SDK v0.47 filters ValidatorPeriod, not the requested block heights, and
// its response omits the key height. Empty results cannot prove no slashes;
// bisection can assign periods as fictitious heights. Even a height-filter
// fix alone does not make the old capped, unpaged bisection complete.
// Resume only with complete, height-bearing evidence from a verified path.
func (r *runner) validatorSlashes(_ string, _, _ int64) ([]slashRecord, error) {
	return nil, errSlashHeightEvidenceUnavailable
}

// slashAttribution cannot currently attribute native lots excess to a slash.
// Preserve the original mismatch and add an explicit evidence refusal, not F3
// or a zero-loss conclusion. No node or database call can repair this contract.
func (r *runner) slashAttribution(c *checkResult, _ string, _ holdings, _ []eventRow, _ int64) map[string]any {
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
	c.reason("SLASH_HEIGHT_EVIDENCE_UNAVAILABLE")
	if c.Status == statusPass {
		c.Status = statusIncomplete
	}
	return nil
}
