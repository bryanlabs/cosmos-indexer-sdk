package main

import (
	"errors"
	"testing"
	"time"
)

func slashRow(amount, status string) eventRow {
	r := row("slash_loss", "out", amount)
	r.Validator = "cosmosvaloper1a"
	r.Detail = `{"slash_height":"100","status":"` + status + `"}`
	return r
}

func TestSlashRowsVsChain(t *testing.T) {
	at := func(int64) (time.Time, error) { return time.Date(2026, 3, 1, 12, 0, 0, 515, time.UTC), nil }
	node := func(val string, h int64) (bool, error) { return val == "cosmosvaloper1a" && h == 100, nil }
	check := func(r eventRow) checkResult { return slashRowsVsChain([]eventRow{r}, "uatom", at, node) }

	if c := check(slashRow("0.001", "exact")); c.Status != statusPass || c.Counts["matched"] != 1 {
		t.Fatalf("a slash the chain holds: %+v", c)
	}
	if c := check(slashRow("0", "incomplete")); c.Status != statusIncomplete || !hasReason(c, "SLASH_LOSS_UNSETTLED") {
		t.Fatalf("a slash with no amount must stay incomplete: %+v", c)
	}
	if c := check(slashRow("0", "exact")); c.Status != statusIncomplete {
		t.Fatalf("a zero loss must not pass: %+v", c)
	}
	other := slashRow("0.001", "exact")
	other.Validator = "cosmosvaloper1b"
	if c := check(other); c.Status != statusFail || !hasReason(c, "SLASH_NOT_ON_CHAIN") {
		t.Fatalf("a slash the chain lacks must fail: %+v", c)
	}
	late := slashRow("0.001", "exact")
	late.Time = late.Time.Add(6 * time.Second)
	if c := check(late); c.Status != statusFail || !hasReason(c, "SLASH_ROW_TIME_NOT_BLOCK_TIME") {
		t.Fatalf("a row at another block's time must fail: %+v", c)
	}
	none := slashRow("0.001", "exact")
	none.Detail = "{}"
	if c := check(none); c.Status != statusFail {
		t.Fatalf("a row that names no height must fail: %+v", c)
	}
	down := func(string, int64) (bool, error) { return false, errors.New("down") }
	if c := slashRowsVsChain([]eventRow{slashRow("0.001", "exact")}, "uatom", at, down); c.Status != statusFail {
		t.Fatalf("an unreachable node must fail: %+v", c)
	}
	if c := slashRowsVsChain([]eventRow{row("fee", "out", "1")}, "uatom", at, down); c.Status != statusPass || c.Counts["rows"] != 0 {
		t.Fatalf("a wallet with no slash: %+v", c)
	}
}

func TestSlashLossIsAnOutflow(t *testing.T) {
	r := slashRow("0.001", "exact")
	if c := conservation(hold(0, 1000000), hold(0, 999000), []eventRow{r}, "uatom", atomDecimals); c.Status != statusPass {
		t.Fatalf("a slash that explains the fall must tie: %+v", c)
	}
	if c := conservation(hold(0, 1000000), hold(0, 998999), []eventRow{r}, "uatom", atomDecimals); c.Status != statusFail {
		t.Fatalf("a slash of the wrong size must fail: %+v", c)
	}
	if c := conservation(hold(0, 1000000), hold(0, 999000), nil, "uatom", atomDecimals); c.Status != statusFail {
		t.Fatalf("a slash with no row must fail: %+v", c)
	}
	r.Direction = "in"
	if c := conservation(hold(0, 1000000), hold(0, 1001000), []eventRow{r}, "uatom", atomDecimals); c.Status != statusFail {
		t.Fatalf("slashed coins cannot arrive: %+v", c)
	}
}
