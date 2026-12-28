package main

import (
	"errors"
	"strings"
	"testing"
)

// No synthetic height-aware HTTP mock: the actual SDK contract is exercised
// separately in internal/slashsdk. Refusal must not even contact a node.
func TestValidatorSlashesRefusesPeriodEvidence(t *testing.T) {
	r := &runner{}
	for _, bounds := range [][2]int64{{1, 19649101}, {19649101, 19649101}, {0, 0}, {20, 10}} {
		got, err := r.validatorSlashes("synthetic-private-marker", bounds[0], bounds[1])
		if !errors.Is(err, errSlashHeightEvidenceUnavailable) || got != nil || r.req.Node != 0 {
			t.Fatal("unsafe slash height evidence was accepted or requested")
		}
		if strings.Contains(err.Error(), "synthetic-private-marker") {
			t.Fatal("refusal exposed caller data")
		}
	}
}

func TestSlashAttributionRefusesWithoutIOOrPromotion(t *testing.T) {
	for _, status := range []string{statusPass, statusFail, statusIncomplete} {
		r := &runner{native: "uatom"}
		c := checkResult{Name: "positions_vs_chain", Status: status, excess: [][3]string{{"uatom", "2", "1"}}}
		got := r.slashAttribution(&c, "synthetic-private-marker", holdings{}, nil, 19649101)
		if got != nil || r.req.Node != 0 || r.req.DB != 0 || !hasReason(c, "SLASH_HEIGHT_EVIDENCE_UNAVAILABLE") {
			t.Fatal("attribution did not refuse without IO")
		}
		if hasReason(c, "F3_SLASHED_PRINCIPAL_NOT_IN_LOTS") || c.Counts["slashes"] != 0 || c.Counts["f3"] != 0 {
			t.Fatal("refusal fabricated slash attribution")
		}
		o := classify(walletResult{Status: c.Status, Checks: []checkResult{c}})
		if o.Ties || o.FullBasis {
			t.Fatal("missing slash height evidence became a filing pass")
		}
	}
	for _, excess := range [][3]string{{"uatom", "1", "1"}, {"uatom", "1", "2"}, {"other", "2", "1"}} {
		r := &runner{native: "uatom"}
		c := checkResult{Status: statusPass, excess: [][3]string{excess}}
		r.slashAttribution(&c, "", holdings{}, nil, 0)
		if c.Status != statusPass || len(c.Reasons) != 0 {
			t.Fatal("unrelated result changed")
		}
	}
}
