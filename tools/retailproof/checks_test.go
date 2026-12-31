package main

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

const testWallet = "cosmos1testwallet"

func b(n int64) *big.Int { return big.NewInt(n) }

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func atomDecimals(denom string) (int, bool) {
	switch denom {
	case "uatom":
		return 6, true
	case "ibc/X":
		return 6, true
	}
	return 0, false
}

func hold(liquid int64, delegated int64) holdings {
	h := holdings{Liquid: map[string]*big.Int{"uatom": b(liquid)}, Delegations: map[string]*big.Int{}, Unbonding: map[string]*big.Int{}}
	if delegated != 0 {
		h.Delegations["cosmosvaloper1a"] = b(delegated)
	}
	return h
}

func row(cat, dir, amount string) eventRow {
	return eventRow{Category: cat, Direction: dir, Denom: "uatom", Asset: "ATOM", Amount: d(amount), Taxable: true,
		Time: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), PriceSource: "reference", UnitPrice: "2", Value: "0"}
}

func noPeg(string, string) error { return errors.New("no peg") }

func hasReason(c checkResult, code string) bool {
	for _, r := range c.Reasons {
		if r == code {
			return true
		}
	}
	return false
}

func TestToBase(t *testing.T) {
	v, err := toBase(d("1.234567"), 6)
	if err != nil || v.Int64() != 1234567 {
		t.Fatalf("got %v %v", v, err)
	}
	if _, err := toBase(d("0.0000001"), 6); err == nil {
		t.Fatal("precision loss must be an error")
	}
}

func TestFlowSign(t *testing.T) {
	for _, tc := range []struct {
		cat, dir string
		sign     int
		known    bool
		lsm      bool
	}{
		{"reward", "in", 1, true, false},
		{"fee", "out", -1, true, false},
		{"delegate", "out", 0, true, false},
		{"gov_deposit_burn", "out", 0, true, false},
		{"tokenize_shares", "out", 0, true, true},
		{"transfer", "", 0, false, false},
		{"mystery", "in", 0, false, false},
	} {
		s, k, l := flowSign(tc.cat, tc.dir)
		if s != tc.sign || k != tc.known || l != tc.lsm {
			t.Errorf("%s/%s: got %d %v %v", tc.cat, tc.dir, s, k, l)
		}
	}
}

func TestParseCoins(t *testing.T) {
	m, err := parseCoins("12uatom,3ibc/ABC, 4uatom")
	if err != nil || m["uatom"].Int64() != 16 || m["ibc/ABC"].Int64() != 3 {
		t.Fatalf("got %v %v", m, err)
	}
	if _, err := parseCoins("uatom"); err == nil {
		t.Fatal("coin without amount must fail")
	}
	if m, err := parseCoins(""); err != nil || len(m) != 0 {
		t.Fatal("empty is no coins")
	}
}

func TestParseHoldings(t *testing.T) {
	h, err := parseHoldings([]byte(`{"liquid":{"uatom":12345678901234567890},"delegations":{"v":5},"unbonding":{}}`))
	if err != nil || h.Liquid["uatom"].String() != "12345678901234567890" || h.Delegations["v"].Int64() != 5 || h.ErrorBound {
		t.Fatalf("got %+v %v", h, err)
	}
	h, err = parseHoldings([]byte(`{"liquid":{},"errors":{"delegations":"timeout"}}`))
	if err != nil || !h.ErrorBound {
		t.Fatal("an error key must mark the day untrusted")
	}
	if _, err := parseHoldings([]byte(`{"liquid":{"uatom":1.5}}`)); err == nil {
		t.Fatal("a fractional base amount must fail")
	}
}

func TestConservationTies(t *testing.T) {
	open, close := hold(1_000_000, 5_000_000), hold(1_490_000, 5_000_000)
	rows := []eventRow{row("reward", "in", "0.5"), row("fee", "out", "0.01"), row("delegate", "out", "3")}
	c := conservation(open, close, rows, "uatom", atomDecimals)
	if c.Status != statusPass {
		t.Fatalf("want pass, got %s %v", c.Status, c.Reasons)
	}
}

func TestConservationResidualFails(t *testing.T) {
	open, close := hold(1_000_000, 0), hold(1_000_001, 0)
	c := conservation(open, close, nil, "uatom", atomDecimals)
	if c.Status != statusFail || !hasReason(c, "RESIDUAL") {
		t.Fatalf("got %s %v", c.Status, c.Reasons)
	}
	c = conservation(hold(2, 0), hold(1, 0), nil, "uatom", atomDecimals)
	if c.Status != statusFail || !hasReason(c, "NATIVE_SHORTFALL_UNEXPLAINED") {
		t.Fatalf("got %s %v", c.Status, c.Reasons)
	}
}

func TestConservationNeverCountsUnknownAsPass(t *testing.T) {
	open, close := hold(1, 0), hold(1, 0)
	c := conservation(open, close, []eventRow{row("mystery", "in", "0")}, "uatom", atomDecimals)
	if c.Status != statusFail || !hasReason(c, "UNKNOWN_CATEGORY") {
		t.Fatalf("unknown category: %s %v", c.Status, c.Reasons)
	}
	r := row("transfer", "in", "1")
	r.Denom = "ibc/UNKNOWN"
	c = conservation(open, close, []eventRow{r}, "uatom", atomDecimals)
	if c.Status != statusFail || !hasReason(c, "DECIMALS_UNKNOWN") {
		t.Fatalf("unknown decimals: %s %v", c.Status, c.Reasons)
	}
	close.Status = "partial"
	c = conservation(open, close, nil, "uatom", atomDecimals)
	if c.Status != statusIncomplete || !hasReason(c, "BALANCE_DAY_UNTRUSTED") {
		t.Fatalf("untrusted day: %s %v", c.Status, c.Reasons)
	}
}

func TestConservationFeeOutcomeUnknownStillFails(t *testing.T) {
	r := row("fee", "out", "0")
	r.FeeOutcomeUnknown, r.DeclaredFee = true, "0.002"
	c := conservation(hold(10_000, 0), hold(8_000, 0), []eventRow{r}, "uatom", atomDecimals)
	if c.Status != statusFail || !hasReason(c, "FEE_OUTCOME_UNKNOWN_EXPLAINS") {
		t.Fatalf("got %s %v", c.Status, c.Reasons)
	}
}

func TestConservationLSMIsIncomplete(t *testing.T) {
	c := conservation(hold(10, 100), hold(10, 0), []eventRow{row("tokenize_shares", "out", "0.0001")}, "uatom", atomDecimals)
	if c.Status != statusIncomplete || !hasReason(c, "LSM_SHARES_UNMODELLED") {
		t.Fatalf("got %s %v", c.Status, c.Reasons)
	}
}

func rewardRow(tx, val, amount string) eventRow {
	r := row("reward", "in", amount)
	r.TxHash, r.Validator = tx, val
	return r
}

func TestRewardsOnce(t *testing.T) {
	raw := []rawReward{{TxHash: "aa", Validator: "v1", Denom: "uatom", Amount: b(500_000)}, {TxHash: "bb", Validator: "v1", Denom: "uatom", Amount: b(0)}}
	c := rewardsOnce(raw, []eventRow{rewardRow("AA", "v1", "0.5")}, testWallet, atomDecimals)
	if c.Status != statusPass || c.Counts["matched"] != 1 || c.Counts["chain_zero_events"] != 1 {
		t.Fatalf("match: %s %v %v", c.Status, c.Reasons, c.Counts)
	}
	c = rewardsOnce(raw, []eventRow{rewardRow("AA", "v1", "0.5"), rewardRow("AA", "v1", "0.5")}, testWallet, atomDecimals)
	if c.Status != statusFail || !hasReason(c, "REWARD_DUPLICATED") {
		t.Fatalf("duplicate: %s %v", c.Status, c.Reasons)
	}
	c = rewardsOnce(raw, nil, testWallet, atomDecimals)
	if c.Status != statusFail || !hasReason(c, "REWARD_MISSING") {
		t.Fatalf("missing: %s %v", c.Status, c.Reasons)
	}
	c = rewardsOnce(nil, []eventRow{rewardRow("CC", "v1", "0.5")}, testWallet, atomDecimals)
	if c.Status != statusFail || !hasReason(c, "REWARD_WITHOUT_CHAIN_EVENT") {
		t.Fatalf("extra: %s %v", c.Status, c.Reasons)
	}
	c = rewardsOnce(raw, []eventRow{rewardRow("AA", "v2", "0.5")}, testWallet, atomDecimals)
	if c.Status != statusFail {
		t.Fatal("wrong validator must not match")
	}
}

func TestRewardPriceDay(t *testing.T) {
	r := rewardRow("AA", "v1", "1")
	r.UnitPrice = "1.9556844494222985"
	oracle := func(_, day string) (oracleAnswer, error) {
		return oracleAnswer{USD: 1.9556844494222985, Date: day, Found: true}, nil
	}
	if c := rewardPriceDay([]eventRow{r}, oracle, noPeg); c.Status != statusPass {
		t.Fatalf("same day price: %s %v", c.Status, c.Reasons)
	}
	other := func(_, _ string) (oracleAnswer, error) {
		return oracleAnswer{USD: 2.1, Date: "2026-03-01", Found: true}, nil
	}
	if c := rewardPriceDay([]eventRow{r}, other, noPeg); c.Status != statusFail || !hasReason(c, "REWARD_PRICE_NOT_DAY_PRICE") {
		t.Fatalf("differs: %s %v", c.Status, c.Reasons)
	}
	stale := func(_, _ string) (oracleAnswer, error) {
		return oracleAnswer{USD: 1.9556844494222985, Date: "2026-02-27", Found: true}, nil
	}
	if c := rewardPriceDay([]eventRow{r}, stale, noPeg); c.Status != statusIncomplete || !hasReason(c, "ORACLE_ANSWERED_OTHER_DAY") {
		t.Fatalf("stale: %s %v", c.Status, c.Reasons)
	}
	none := func(_, _ string) (oracleAnswer, error) { return oracleAnswer{}, nil }
	if c := rewardPriceDay([]eventRow{r}, none, noPeg); c.Status != statusFail || !hasReason(c, "ROW_PRICED_ORACLE_HAS_NONE") {
		t.Fatalf("none: %s %v", c.Status, c.Reasons)
	}
	down := func(_, _ string) (oracleAnswer, error) { return oracleAnswer{}, errors.New("x") }
	if c := rewardPriceDay([]eventRow{r}, down, noPeg); c.Status != statusFail {
		t.Fatal("oracle down must fail, not pass")
	}
	r.PriceMissing = true
	if c := rewardPriceDay([]eventRow{r}, oracle, noPeg); c.Status != statusIncomplete || !hasReason(c, "REWARD_UNPRICED") {
		t.Fatalf("unpriced: %s %v", c.Status, c.Reasons)
	}
}

func TestTieCents(t *testing.T) {
	if ok, _, _ := tieCents(d("3.333333"), []decimal.Decimal{d("1.11"), d("1.11"), d("1.11")}); !ok {
		t.Fatal("an unrounded total that rounds to the lines' sum ties")
	}
	ok, _, _ := tieCents(d("3.33"), []decimal.Decimal{d("1.11"), d("1.11"), d("1.11")})
	if !ok {
		t.Fatal("exact cents must tie")
	}
	ok, drift, diff := tieCents(d("3.34"), []decimal.Decimal{d("1.11"), d("1.11"), d("1.11")})
	if ok || !drift || !diff.Equal(d("0.01")) {
		t.Fatalf("one cent over three lines is drift: %v %v %s", ok, drift, diff)
	}
	ok, drift, _ = tieCents(d("4"), []decimal.Decimal{d("1")})
	if ok || drift {
		t.Fatal("a dollar is a mismatch")
	}
}

func line(part, desc, proceeds, basis, gain string, unknown bool) form8949Line {
	q := strings.Fields(desc)
	return form8949Line{Address: testWallet, Part: part, Quantity: d(q[0]), Asset: q[1], Proceeds: d(proceeds), Basis: d(basis), Gain: d(gain),
		BasisUnknown: unknown, Acquired: "2025-01-02"}
}

func TestFormTies(t *testing.T) {
	fee := row("fee", "out", "0.01")
	fee.Value = "0.02"
	rows := []eventRow{fee, row("reward", "in", "1")}
	lines := []form8949Line{line("II (long-term)", "0.01 ATOM fee", "0.02", "0.01", "0.01", false)}
	sd := scheduleD{STProceeds: "0", STBasis: "0", STGain: "0", LTProceeds: "0.02", LTBasis: "0.01", LTGain: "0.01", Net: "0.01"}
	c := formTies(lines, sd, rows, testWallet)
	if c.Status != statusPass {
		t.Fatalf("want pass: %s %v", c.Status, c.Reasons)
	}
	sd.LTProceeds = "0.05"
	if c := formTies(lines, sd, rows, testWallet); c.Status != statusFail || !hasReason(c, "SCHEDULE_D_MISMATCH") {
		t.Fatalf("schedule D off: %s %v", c.Status, c.Reasons)
	}
	sd.LTProceeds = "0.02"
	lines[0].Quantity = d("0.02")
	if c := formTies(lines, sd, rows, testWallet); c.Status != statusFail || !hasReason(c, "DISPOSAL_QUANTITY_MISMATCH") {
		t.Fatalf("quantity off: %s %v", c.Status, c.Reasons)
	}
	lines[0].Quantity = d("0.01")
	lines[0].BasisUnknown, lines[0].Basis, lines[0].Gain = true, d("0"), d("0.02")
	sd.LTBasis, sd.LTGain, sd.Net, sd.UnknownBasis = "0", "0.02", "0.02", 1
	if c := formTies(lines, sd, rows, testWallet); c.Status != statusIncomplete || !hasReason(c, "BASIS_OR_PROCEEDS_UNKNOWN") {
		t.Fatalf("unknown basis is incomplete, not pass: %s %v", c.Status, c.Reasons)
	}
	sd.UnknownBasis = 0
	if c := formTies(lines, sd, rows, testWallet); c.Status != statusFail || !hasReason(c, "UNKNOWN_LINE_COUNT_MISMATCH") {
		t.Fatalf("count mismatch: %s %v", c.Status, c.Reasons)
	}
	sd.UnknownBasis = 1
	lines[0].Address = "cosmos1other"
	if c := formTies(lines, sd, rows, testWallet); c.Status != statusFail || !hasReason(c, "LINE_FOR_OTHER_WALLET") {
		t.Fatalf("other wallet: %s %v", c.Status, c.Reasons)
	}
}

func TestParse8949(t *testing.T) {
	body := "Address,Part,Description of property,Date acquired,Date sold,Proceeds (USD),Cost basis (USD),Gain or loss (USD),Basis unknown,Proceeds unknown,Chain ID\n" +
		testWallet + ",II (long-term),0.004 ATOM (fee),VARIOUS,2026-03-01,0.01,,0.01,true,false,cosmoshub-4\n"
	l, err := parse8949([]byte(body))
	if err != nil || len(l) != 1 || !l[0].Quantity.Equal(d("0.004")) || l[0].Asset != "ATOM" || !l[0].BasisUnknown {
		t.Fatalf("got %+v %v", l, err)
	}
	if _, err := parse8949([]byte("Address,Part\n")); err == nil {
		t.Fatal("missing columns must fail")
	}
}

func TestIncomeTies(t *testing.T) {
	body := "address,date_utc,type,symbol,denom,amount,unit_price_usd,value_usd,tx_hash\n" +
		"a,2026-03-01,reward,ATOM,uatom,1,2,2.00,x\n" +
		"a,2026-03-02,reward,ATOM,uatom,1,2.004,2.00,y\n" +
		"SUBTOTAL,,SUBTOTAL staking,,,,,4.004,\n" +
		",,TOTAL,,,,,4.004000000000000000001,\n"
	inc, err := parseIncomeCSV([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := row("reward", "in", "1"), row("reward", "in", "1")
	r1.Value, r2.Value = "2", "2.004"
	c := incomeTies(inc, []eventRow{r1, r2})
	if c.Status != statusPass {
		t.Fatalf("want pass: %s %v", c.Status, c.Reasons)
	}
	r2.Value = "3"
	if c := incomeTies(inc, []eventRow{r1, r2}); c.Status != statusFail || !hasReason(c, "INCOME_TOTAL_NOT_EVENTS_TOTAL") {
		t.Fatalf("events differ: %s %v", c.Status, c.Reasons)
	}
	unpriced := "address,date_utc,type,symbol,denom,amount,unit_price_usd,value_usd,tx_hash\n" +
		"a,2026-03-01,reward,ATOM,uatom,1,,,x\n,,TOTAL,,,,,0,\n"
	inc, _ = parseIncomeCSV([]byte(unpriced))
	r1.PriceMissing = true
	if c := incomeTies(inc, []eventRow{r1}); c.Status != statusFail || !hasReason(c, "UNPRICED_WITHOUT_WARNING") {
		t.Fatalf("unpriced without warning: %s %v", c.Status, c.Reasons)
	}
	inc.Warning = true
	if c := incomeTies(inc, []eventRow{r1}); c.Status != statusIncomplete {
		t.Fatalf("unpriced with warning is incomplete: %s %v", c.Status, c.Reasons)
	}
	if c := incomeTies(incomeCSV{}, nil); c.Status != statusFail {
		t.Fatal("no total must fail")
	}
}

func TestPriceCoverage(t *testing.T) {
	a, bb := row("reward", "in", "1"), row("fee", "out", "0.1")
	if c := priceCoverage([]eventRow{a, bb}); c.Status != statusPass || c.Counts["priced_source_reference"] != 2 {
		t.Fatalf("got %s %v", c.Status, c.Counts)
	}
	bb.PriceMissing = true
	if c := priceCoverage([]eventRow{a, bb}); c.Status != statusIncomplete || c.Counts["unpriced"] != 1 {
		t.Fatalf("unpriced: %s %v", c.Status, c.Counts)
	}
	bb.PriceMissing, bb.PriceSource = false, ""
	if c := priceCoverage([]eventRow{a, bb}); c.Status != statusFail {
		t.Fatal("priced row without source must fail")
	}
	bb.UserTreatment = "exclude"
	if c := priceCoverage([]eventRow{a, bb}); c.Status != statusPass {
		t.Fatal("excluded rows are out of scope")
	}
}

func TestPositionsVsChain(t *testing.T) {
	close := hold(1_000_000, 2_000_000)
	pos := []positionLine{{Denom: "uatom", Quantity: "3", BasisUnknownQuantity: "0"}}
	if c := positionsVsChain(pos, close, "uatom", nil, atomDecimals); c.Status != statusPass {
		t.Fatalf("want pass: %s %v", c.Status, c.Reasons)
	}
	pos[0].Quantity = "2.999999"
	if c := positionsVsChain(pos, close, "uatom", nil, atomDecimals); c.Status != statusFail || !hasReason(c, "LOTS_NOT_CHAIN") {
		t.Fatalf("off by one base unit: %s %v", c.Status, c.Reasons)
	}
	pos[0].Quantity, pos[0].BasisUnknownQuantity = "3", "0.5"
	if c := positionsVsChain(pos, close, "uatom", nil, atomDecimals); c.Status != statusIncomplete {
		t.Fatalf("basis unknown lots: %s %v", c.Status, c.Reasons)
	}
	close.Liquid["ibc/SPAM"] = b(5)
	pos[0].BasisUnknownQuantity = "0"
	if c := positionsVsChain(pos, close, "uatom", nil, atomDecimals); c.Status != statusFail || !hasReason(c, "CHAIN_HOLDING_WITHOUT_LOTS") {
		t.Fatalf("held denom without lots: %s %v", c.Status, c.Reasons)
	}
	if c := positionsVsChain(pos, close, "uatom", map[string]bool{"ibc/SPAM": true}, atomDecimals); c.Status != statusPass {
		t.Fatalf("excluded denom: %s %v", c.Status, c.Reasons)
	}
}

func TestNodeVsStored(t *testing.T) {
	if c := nodeVsStored(hold(5, 7), hold(5, 7)); c.Status != statusPass {
		t.Fatal("equal state must pass")
	}
	c := nodeVsStored(hold(5, 7), hold(5, 8))
	if c.Status != statusFail || !hasReason(c, "STORED_NOT_NODE_DELEGATIONS") {
		t.Fatalf("got %s %v", c.Status, c.Reasons)
	}
}

func TestDeterminism(t *testing.T) {
	a := map[string][]byte{"x": []byte(`{"a":1,"s":{"generated_at":"t1","n":2}}`), "csv": []byte("a,b\n")}
	bb := map[string][]byte{"x": []byte(`{"a":1,"s":{"generated_at":"t2","n":2}}`), "csv": []byte("a,b\n")}
	if c := determinism(a, bb); c.Status != statusFail {
		t.Fatal("raw bodies differ in generated_at")
	}
	if c := determinism(normalizeAll(a), normalizeAll(bb)); c.Status != statusPass {
		t.Fatalf("normalized: %s %v", c.Status, c.Reasons)
	}
	bb["x"] = []byte(`{"a":2,"s":{"generated_at":"t2","n":2}}`)
	if c := determinism(normalizeAll(a), normalizeAll(bb)); c.Status != statusFail || !hasReason(c, "RERUN_DIFFERS_X") {
		t.Fatal("content change must fail")
	}
}

func TestParseGenericCSVRequiresColumns(t *testing.T) {
	if _, err := parseGenericCSV([]byte("date_utc,tx_hash\n")); err == nil {
		t.Fatal("missing columns must fail")
	}
}

func TestWorst(t *testing.T) {
	if worst(statusPass, statusIncomplete) != statusIncomplete || worst(statusFail, statusIncomplete) != statusFail || worst(statusPass, statusNA) != statusPass {
		t.Fatal("ranking")
	}
}

func TestNormalizeVolatileGeneratedTimes(t *testing.T) {
	a := []byte(`{"s":{"generated_at":"2026-12-22T17:41:17.01Z","summary":"indexed through 1 at 2026-12-22 17:00 UTC; generated 2026-12-22T17:41:48Z","text":"Generated 2026-12-22 17:41 UTC from the live chain"}}`)
	b := []byte(`{"s":{"generated_at":"2026-12-22T17:42:08.75Z","summary":"indexed through 1 at 2026-12-22 17:00 UTC; generated 2026-12-22T17:42:08Z","text":"Generated 2026-12-22 17:42 UTC from the live chain"}}`)
	if !bytes.Equal(normalizeVolatile(a), normalizeVolatile(b)) {
		t.Fatalf("generation times still differ: %s vs %s", normalizeVolatile(a), normalizeVolatile(b))
	}
	c := []byte(`{"s":{"summary":"indexed through 1 at 2026-12-22 17:05 UTC; generated 2026-12-22T17:42:08Z"}}`)
	if bytes.Equal(normalizeVolatile(a), normalizeVolatile(c)) {
		t.Fatal("an indexed-through time is content and must still compare")
	}
}

func TestDisposalCategoryTransfersOut(t *testing.T) {
	base := eventRow{Direction: "out", Taxable: true}
	for _, c := range []struct {
		r    eventRow
		want bool
	}{
		{eventRow{Category: "transfer"}, true},
		{eventRow{Category: "ibc_out"}, true},
		{eventRow{Category: "transfer", RewardTrigger: "withdraw_address"}, false},
		{eventRow{Category: "transfer", UserTag: "internal_transfer"}, false},
		{eventRow{Category: "fee", UserTag: "spam"}, false},
		{eventRow{Category: "delegate"}, true},
	} {
		r := base
		r.Category, r.RewardTrigger, r.UserTag = c.r.Category, c.r.RewardTrigger, c.r.UserTag
		if c.r.Category == "delegate" {
			r.Taxable, c.want = false, false
		}
		if got := disposalCategory(r); got != c.want {
			t.Errorf("%+v: got %v want %v", c.r, got, c.want)
		}
	}
}

func TestClassifyTiesAndFullBasis(t *testing.T) {
	w := walletResult{Status: statusIncomplete, Checks: []checkResult{
		{Name: "unit_conservation", Status: statusPass},
		{Name: "form_8949_schedule_d", Status: statusIncomplete, Reasons: []string{"BASIS_OR_PROCEEDS_UNKNOWN"}, Counts: map[string]int{"lines": 3, "basis_unknown_lines": 2}},
		{Name: "lots_vs_chain", Status: statusIncomplete, Reasons: []string{"OPEN_LOTS_BASIS_UNKNOWN"}},
	}}
	if o := classify(w); !o.Ties || o.FullBasis || o.BasisUnknownLines != 2 {
		t.Fatalf("basis-only incomplete must tie without full basis: %+v", o)
	}
	w.Checks = append(w.Checks, checkResult{Name: "unit_conservation", Status: statusIncomplete, Reasons: []string{"LSM_NOT_MODELLED"}})
	if o := classify(w); o.Ties {
		t.Fatalf("an unmodelled share movement must not tie: %+v", o)
	}
	w.Checks = []checkResult{{Name: "form_8949_schedule_d", Status: statusPass, Counts: map[string]int{"lines": 3}}}
	if o := classify(w); !o.Ties || !o.FullBasis {
		t.Fatalf("all pass is full basis: %+v", o)
	}
	w.Checks = append(w.Checks, checkResult{Name: "income_total", Status: statusFail, Reasons: []string{"INCOME_ROUNDING_DRIFT"}})
	if o := classify(w); o.Ties {
		t.Fatalf("a failure never ties: %+v", o)
	}
}

func TestTransfersOutAsSales(t *testing.T) {
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	rows := []eventRow{
		{Time: day, Category: "transfer", Direction: "out", Taxable: true, Asset: "ATOM", Amount: decimal.RequireFromString("3"), Value: "30.00"},
		{Time: day, Category: "fee", Direction: "out", Taxable: true, Asset: "ATOM", Amount: decimal.RequireFromString("0.01"), Value: "0.10"},
		{Time: day, Category: "transfer", Direction: "out", Taxable: true, Asset: "ATOM", Amount: decimal.RequireFromString("1"), RewardTrigger: "withdraw_address", Value: "10.00"},
	}
	lines := []form8949Line{
		{Sold: "03/01/2026", Asset: "ATOM", Quantity: decimal.RequireFromString("2")},
		{Sold: "03/01/2026", Asset: "ATOM", Quantity: decimal.RequireFromString("0.01")},
		{Sold: "03/01/2026", Asset: "ATOM", Quantity: decimal.RequireFromString("1")},
	}
	c := transfersOutAsSales(lines, rows)
	if c.Counts["rows"] != 1 || c.Counts["lines"] != 2 || c.Counts["proceeds_share_bp"] != 9967 {
		t.Fatalf("counts %+v", c.Counts)
	}
}

func noUnitPrice(string, string) (decimal.Decimal, error) {
	return decimal.Zero, errors.New("no price")
}

// Printed cents can put HIFO below FIFO although it used the same lots: two
// lines of 0.004 print as 0.00, one line of 0.008 prints as 0.01.
func TestHIFOCheckRecomputesBeforeRounding(t *testing.T) {
	l := func(q, b string) form8949Line {
		return form8949Line{Asset: "ATOM", Quantity: decimal.RequireFromString(q), Basis: decimal.RequireFromString(b), Acquired: "03/01/2026"}
	}
	unit := func(_, day string) (decimal.Decimal, error) {
		if day != "2026-03-01" {
			return decimal.Zero, errors.New("wrong day")
		}
		return decimal.NewFromInt(2), nil
	}
	fifo, hifo := []form8949Line{l("0.004", "0.01")}, []form8949Line{l("0.002", "0.00"), l("0.002", "0.00")}
	if c := hifoCheck(fifo, hifo, hifo, []byte("{}"), []byte("{}"), unit); c.Status != statusPass || c.Counts["known_basis_not_below_fifo_recomputed"] != 1 {
		t.Fatalf("rounding only: %+v", c)
	}
	if err := knownBasisNotBelow(fifo, []form8949Line{l("0.002", "0.00")}, unit); err == nil {
		t.Fatal("a lower recomputed basis must not pass")
	}
	if err := knownBasisNotBelow([]form8949Line{l("0.004", "0.02")}, hifo, unit); err == nil {
		t.Fatal("a line that is not its recomputed basis must not pass")
	}
}

func TestHIFOCheck(t *testing.T) {
	l := func(q, p, b string, unknown bool) form8949Line {
		return form8949Line{Asset: "ATOM", Quantity: decimal.RequireFromString(q), Proceeds: decimal.RequireFromString(p), Basis: decimal.RequireFromString(b), BasisUnknown: unknown}
	}
	fifo := []form8949Line{l("1", "10.00", "0", true), l("1", "10.00", "4.00", false)}
	hifo := []form8949Line{l("1", "10.00", "8.00", false), l("1", "10.00", "4.00", false)}
	if c := hifoCheck(fifo, hifo, hifo, []byte("{}"), []byte("{}"), noUnitPrice); c.Status != statusPass {
		t.Fatalf("hifo pass expected: %+v", c)
	}
	low := []form8949Line{l("1", "10.00", "1.00", false), l("1", "10.00", "0", true)}
	if c := hifoCheck(fifo, low, low, []byte("{}"), []byte("{}"), noUnitPrice); c.Status != statusFail {
		t.Fatalf("lower known basis must fail: %+v", c)
	}
}

func TestTransfersOutAsSalesManyLines(t *testing.T) {
	day := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	rows := []eventRow{
		{Time: day, Category: "transfer", Direction: "out", Taxable: true, Asset: "ATOM", Amount: decimal.NewFromInt(25), Value: "250.00"},
		{Time: day, Category: "fee", Direction: "out", Taxable: true, Asset: "ATOM", Amount: decimal.RequireFromString("0.003"), Value: "0.03"},
	}
	var lines []form8949Line
	for i := 0; i < 25; i++ {
		lines = append(lines, form8949Line{Sold: "04/01/2026", Asset: "ATOM", Quantity: decimal.NewFromInt(1)})
	}
	lines = append(lines, form8949Line{Sold: "04/01/2026", Asset: "ATOM", Quantity: decimal.RequireFromString("0.003")})
	c := transfersOutAsSales(lines, rows)
	if c.Counts["lines"] != 25 || c.Counts["days_unattributed"] != 0 {
		t.Fatalf("counts %+v", c.Counts)
	}
}
