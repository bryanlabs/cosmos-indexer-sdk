package taxapi

import "testing"

func TestDelayedSettlementEvidence(t *testing.T) {
	// Distinct plausible rounded amounts are not interchangeable.
	p := []releasePayment{{91, bi(999)}, {90, bi(1000)}}
	claims := []*claim{{created: 10, maturity: 80, net: bi(1000)}, {created: 20, maturity: 80, net: bi(1000)}}
	if _, err := allocateReleases(claims, p); err == nil {
		t.Fatal("ambiguous payment accepted")
	}
	claims[0].maturity = 91
	if _, err := allocateReleases(claims, p); err == nil {
		t.Fatal("release before maturity")
	}
	// A partial cancellation lowers the settlement, not the older claim.
	in := rev77()
	in.Events[4].Attrs[1].Value = "899uatom"
	in.Anchor.Bank["uatom"] = bi(899)
	in.Events = append(in.Events, delayedRelease(in.Events[4], []string{ledgerTestVal}), ev(33, 65, phaseTx, "cancel_unbonding_delegation", "validator", ledgerTestVal, "delegator", ledgerTestAddr, "amount", "100uatom", "creation_height", "50"))
	for h, want := range map[int64]int64{49: 0, 60: 999, 70: 899, 89: 899, 90: 0} {
		m, _, err := checkedUnbondingAt(in, h)
		n := m[ledgerTestVal]
		if err != nil || n == nil && want != 0 || n != nil && n.Cmp(bi(want)) != 0 {
			t.Fatalf("wrong cancellation boundary at %d", h)
		}
	}
}
