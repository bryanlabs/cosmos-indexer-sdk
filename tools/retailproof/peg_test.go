package main

import (
	"errors"
	"testing"
)

const elysUSDC = "ibc/27BCBC098A3AE31C80E18A3EA7A516F2530B7362F83D7992A4D7888DBB586D33"

func TestPegProof(t *testing.T) {
	elys := []ibcHop{{"transfer", "channel-1266"}, {"transfer", "channel-2"}}
	neutron := []ibcHop{{"transfer", "channel-569"}, {"transfer", "channel-2"}}
	traces := map[string][]ibcHop{
		elysUSDC:        elys,
		nobleUSDCDirect: {{"transfer", "channel-536"}},
		"ibc/FA33D22EED651DC2D251315AAE2E7C5BA924D308081EE9760AE653AA2F6661CB": neutron,
	}
	trace := func(d string) (string, []ibcHop, error) { return "uusdc", traces[d], nil }
	client := func(h ibcHop) (string, error) {
		return map[string]string{"channel-1266": "elys-1", "channel-536": "noble-1", "channel-569": "neutron-1"}[h.Channel], nil
	}
	at := func(usd float64, date string) func(string, string) (oracleAnswer, error) {
		return func(d, _ string) (oracleAnswer, error) {
			if d != nobleUSDCDirect {
				return oracleAnswer{}, nil
			}
			return oracleAnswer{USD: usd, Date: date, Found: true}, nil
		}
	}
	day := "2026-05-01"
	for _, d := range []string{elysUSDC, nobleUSDCDirect} {
		if err := pegProof(d, day, trace, client, at(0.9998, day)); err != nil {
			t.Errorf("%s: %v", d[:10], err)
		}
	}
	refuse := map[string]error{
		"off the peg":        pegProof(elysUSDC, day, trace, client, at(0.97, day)),
		"another day":        pegProof(elysUSDC, day, trace, client, at(1, "2026-04-30")),
		"no market price":    pegProof(elysUSDC, day, trace, client, func(string, string) (oracleAnswer, error) { return oracleAnswer{}, nil }),
		"another USDC":       pegProof("ibc/FA33D22EED651DC2D251315AAE2E7C5BA924D308081EE9760AE653AA2F6661CB", day, trace, client, at(1, day)),
		"another token":      pegProof(elysUSDC, day, func(string) (string, []ibcHop, error) { return "uelys", elys, nil }, client, at(1, day)),
		"wrong counterparty": pegProof(elysUSDC, day, trace, func(ibcHop) (string, error) { return "fake-1", nil }, at(1, day)),
		"node down":          pegProof(elysUSDC, day, func(string) (string, []ibcHop, error) { return "", nil, errors.New("down") }, client, at(1, day)),
	}
	for name, err := range refuse {
		if err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestPegOnlyForDollarRowsWithoutAPrice(t *testing.T) {
	yes := func(string, string) error { return nil }
	none := func(string, string) (oracleAnswer, error) { return oracleAnswer{}, nil }
	r := row("reward", "in", "1")
	r.UnitPrice = "1"
	if c := rewardPriceDay([]eventRow{r}, none, yes); c.Status != statusPass || c.Counts["dollar_peg_proven"] != 1 {
		t.Fatalf("proven dollar: %+v", c)
	}
	if c := rewardPriceDay([]eventRow{r}, none, noPeg); c.Status != statusFail || !hasReason(c, "ROW_PRICED_ORACLE_HAS_NONE") {
		t.Fatalf("unproven dollar must fail: %+v", c)
	}
	r.UnitPrice = "1.01"
	if c := rewardPriceDay([]eventRow{r}, none, yes); c.Status != statusFail {
		t.Fatalf("a price that is not a dollar must fail: %+v", c)
	}
	r.UnitPrice = "1"
	priced := func(_, day string) (oracleAnswer, error) {
		return oracleAnswer{USD: 0.9997, Date: day, Found: true}, nil
	}
	if c := rewardPriceDay([]eventRow{r}, priced, yes); c.Status != statusFail || !hasReason(c, "REWARD_PRICE_NOT_DAY_PRICE") {
		t.Fatalf("a dollar where the oracle has a price must fail: %+v", c)
	}
}
