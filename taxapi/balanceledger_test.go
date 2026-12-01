package taxapi

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/shopspring/decimal"
)

const (
	ledgerTestAddr = "cosmos1wallet"
	ledgerTestVal  = "cosmosvaloper1a"
	ledgerTestVal2 = "cosmosvaloper1b"
)

func bi(n int64) *big.Int { return big.NewInt(n) }

func ev(id uint64, h int64, phase int, typ string, kv ...string) ledgerEvent {
	e := ledgerEvent{ID: id, Height: h, Phase: phase, Type: typ}
	for i := 0; i+1 < len(kv); i += 2 {
		e.Attrs = append(e.Attrs, ledgerAttr{kv[i], kv[i+1]})
	}
	return e
}

func intsEqual(t *testing.T, what string, got map[string]*big.Int, want map[string]int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g.Int64() != v {
			t.Fatalf("%s[%s]: got %v, want %d", what, k, got[k], v)
		}
	}
}

func TestLedgerRecordsSplitOnRepeatedKey(t *testing.T) {
	merged := ev(1, 10, phaseTx, "coin_spent",
		"spender", "a", "amount", "5uatom",
		"spender", "b", "amount", "7uatom")
	if got := merged.records(); len(got) != 2 || got[1]["spender"] != "b" || got[1]["amount"] != "7uatom" {
		t.Fatalf("merged log records = %v", got)
	}
	// LSM emits the amount before the address.
	lsm := ev(2, 10, phaseTx, "coin_received",
		"amount", "1uatom", "receiver", "a",
		"amount", "2uatom", "receiver", "b")
	if got := lsm.records(); len(got) != 2 || got[0]["receiver"] != "a" || got[1]["amount"] != "2uatom" {
		t.Fatalf("amount-first records = %v", got)
	}
}

func TestWalkBackLiquidAndFees(t *testing.T) {
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor:    ledgerAnchor{Height: 100, Bank: map[string]*big.Int{"uatom": bi(1000), "ibc/X": bi(5)}},
		Events: []ledgerEvent{
			ev(1, 50, phaseTx, "coin_received", "receiver", ledgerTestAddr, "amount", "300uatom,5ibc/X"),
			ev(2, 60, phaseTx, "coin_spent", "spender", ledgerTestAddr, "amount", "100uatom"),
			ev(3, 60, phaseTx, "coin_spent", "spender", "cosmos1other", "amount", "999uatom"),
			ev(4, 90, phaseEnd, "coin_received", "receiver", ledgerTestAddr, "amount", "50uatom"),
		},
		Fees: []ledgerFee{{Height: 60, Coins: sdk.NewCoins(sdk.NewInt64Coin("uatom", 20))}},
	}
	got, err := walkBack(in, []int64{100, 89, 55, 49})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h100", got[100].Liquid, map[string]int64{"uatom": 1000, "ibc/X": 5})
	intsEqual(t, "h89", got[89].Liquid, map[string]int64{"uatom": 950, "ibc/X": 5})
	intsEqual(t, "h55", got[55].Liquid, map[string]int64{"uatom": 1070, "ibc/X": 5})
	intsEqual(t, "h49", got[49].Liquid, map[string]int64{"uatom": 770})
}

func TestWalkBackNegativeIsInconsistent(t *testing.T) {
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor:    ledgerAnchor{Height: 100, Bank: map[string]*big.Int{"uatom": bi(10)}},
		Events:    []ledgerEvent{ev(1, 50, phaseTx, "coin_received", "receiver", ledgerTestAddr, "amount", "30uatom")},
	}
	_, err := walkBack(in, []int64{40})
	var inc ledgerInconsistent
	if !errors.As(err, &inc) {
		t.Fatalf("err = %v, want ledgerInconsistent", err)
	}
}

func TestWalkBackStaking(t *testing.T) {
	in := ledgerInput{
		Address:   ledgerTestAddr,
		Operator:  ledgerTestVal,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Bank:        map[string]*big.Int{},
			Delegations: map[string]*big.Int{ledgerTestVal: bi(500), ledgerTestVal2: bi(200)},
			Rates:       map[string]validatorRate{ledgerTestVal: unitRate(1000), ledgerTestVal2: unitRate(300)},
		},
		Events: []ledgerEvent{
			ev(1, 20, phaseTx, "create_validator", "validator", ledgerTestVal, "amount", "100"),
			ev(2, 30, phaseTx, "delegate", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "400uatom"),
			ev(3, 40, phaseTx, "redelegate", "delegator", ledgerTestAddr, "source_validator", ledgerTestVal, "destination_validator", ledgerTestVal2, "amount", "150uatom"),
			ev(4, 50, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "50uatom"),
		},
	}
	got, err := walkBack(in, []int64{45, 35, 25, 10})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h45", got[45].Delegations, map[string]int64{ledgerTestVal: 550, ledgerTestVal2: 200})
	intsEqual(t, "h35", got[35].Delegations, map[string]int64{ledgerTestVal: 700, ledgerTestVal2: 50})
	intsEqual(t, "h25", got[25].Delegations, map[string]int64{ledgerTestVal: 300, ledgerTestVal2: 50})
	intsEqual(t, "h10", got[10].Delegations, map[string]int64{ledgerTestVal: 200, ledgerTestVal2: 50})
	if len(got[10].DelegationError) > 0 {
		t.Fatalf("validators at one token per share rebuild exactly, got bounds %v", got[10].DelegationError)
	}
}

func unitRate(n int64) validatorRate {
	return validatorRate{Tokens: bi(n), Shares: decimal.NewFromInt(n)}
}

func rate(tokens, shares int64) validatorRate {
	return validatorRate{Tokens: bi(tokens), Shares: decimal.NewFromInt(shares)}
}

func TestWalkBackSharesAtRecordedRates(t *testing.T) {
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Bank:        map[string]*big.Int{},
			Delegations: map[string]*big.Int{ledgerTestVal: bi(99), ledgerTestVal2: bi(10)},
			Shares:      map[string]decimal.Decimal{ledgerTestVal: decimal.NewFromInt(100), ledgerTestVal2: decimal.NewFromInt(10)},
			Rates:       map[string]validatorRate{ledgerTestVal: rate(999, 1000), ledgerTestVal2: unitRate(500)},
		},
		// Other delegators' rounding raised the rate from 0.985 to 0.999.
		Samples: map[string][]rateSample{ledgerTestVal: {{10, rate(985, 1000)}, {25, rate(990, 1000)}, {50, rate(998, 1000)}}},
	}
	got, err := walkBack(in, []int64{50, 25})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h50", got[50].Delegations, map[string]int64{ledgerTestVal: 99, ledgerTestVal2: 10})
	intsEqual(t, "h25", got[25].Delegations, map[string]int64{ledgerTestVal: 99, ledgerTestVal2: 10})
	if len(got[25].DelegationError) > 0 {
		t.Fatalf("a delegation with no movement is shown exactly at the recorded rate, got bounds %v", got[25].DelegationError)
	}

	// A delegation names its shares; an undelegation names only the tokens
	// paid out, rounded down.
	in.Events = []ledgerEvent{
		ev(1, 30, phaseTx, "delegate", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "50uatom", "new_shares", "50.505050505050505050"),
		ev(2, 20, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "1000uatom"),
		ev(3, 15, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal2, "amount", "5uatom"),
	}
	in.Anchor.Shares[ledgerTestVal] = decimal.RequireFromString("150.505050505050505050")
	in.Anchor.Delegations[ledgerTestVal] = bi(150)
	got, err = walkBack(in, []int64{25, 12})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h25", got[25].Delegations, map[string]int64{ledgerTestVal: 99, ledgerTestVal2: 10})
	if len(got[25].DelegationError) > 0 {
		t.Fatalf("a delegation's own shares undo exactly, got bounds %v", got[25].DelegationError)
	}
	if got[12].Delegations[ledgerTestVal2].Int64() != 15 || got[12].DelegationError[ledgerTestVal2] != nil {
		t.Fatalf("an undelegation at one token per share undoes exactly, got %v %v", got[12].Delegations, got[12].DelegationError)
	}
	// 1000 tokens paid out at a rate in [0.985, 0.990] are 1010.1 to 1016.3
	// shares, 994 to 1001 tokens at 0.985 with the 99 still held.
	d, bound := got[12].Delegations[ledgerTestVal], got[12].DelegationError[ledgerTestVal]
	if bound == nil || bound.Int64() < 1 || bound.Int64() > 8 || d.Int64() < 1093 || d.Int64() > 1100 {
		t.Fatalf("an undelegation on a validator below one token per share is bounded, got %v ± %v", d, bound)
	}

	in.Samples = nil
	_, err = walkBack(in, []int64{25})
	var unk ledgerUnknown
	if !errors.As(err, &unk) {
		t.Fatalf("a delegation below one token per share without recorded rates must be unknown, got %v", err)
	}
}

func TestWalkBackRedeemShares(t *testing.T) {
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Bank:        map[string]*big.Int{},
			Delegations: map[string]*big.Int{ledgerTestVal: bi(630)},
			Shares:      map[string]decimal.Decimal{ledgerTestVal: decimal.NewFromInt(1400)},
			Rates:       map[string]validatorRate{ledgerTestVal: rate(900, 2000)},
		},
		// LSM names the redeemed shares in the record's share denom. They are
		// paid out at the rate of the redemption, before a later slash.
		Events:  []ledgerEvent{ev(1, 50, phaseTx, "redeem_shares", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "400"+ledgerTestVal+"/7")},
		Slashes: []ledgerSlash{{Height: 60, Validator: ledgerTestVal, Fraction: decimal.RequireFromString("0.1")}},
		Samples: map[string][]rateSample{ledgerTestVal: {{40, rate(1000, 2000)}}},
	}
	got, err := walkBack(in, []int64{40})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h40", got[40].Delegations, map[string]int64{ledgerTestVal: 500})
	if len(got[40].DelegationError) > 0 {
		t.Fatalf("redeemed shares between recorded rates rebuild exactly, got bounds %v", got[40].DelegationError)
	}
	// When the wallet's own spend in the message names the tokens delegated
	// back, they decide the shares, not the share tokens times the rate.
	in.Events[0].Msg = 9
	in.Events = append(in.Events, ledgerEvent{ID: 2, Msg: 9, Height: 50, Phase: phaseTx, Type: "coin_spent", Attrs: []ledgerAttr{{"spender", ledgerTestAddr}, {"amount", "201uatom"}}},
		ledgerEvent{ID: 3, Msg: 9, Height: 50, Phase: phaseTx, Type: "coin_received", Attrs: []ledgerAttr{{"receiver", ledgerTestAddr}, {"amount", "201uatom"}}})
	in.Anchor.Shares[ledgerTestVal] = decimal.NewFromInt(1402)
	got, err = walkBack(in, []int64{40})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h40 spent", got[40].Delegations, map[string]int64{ledgerTestVal: 500})
	in.Samples = nil
	_, err = walkBack(in, []int64{40})
	var unk ledgerUnknown
	if !errors.As(err, &unk) {
		t.Fatalf("redeemed shares of a validator without recorded rates must be unknown, got %v", err)
	}
}

func TestScanHole(t *testing.T) {
	chain := []nodeTx{
		{Hash: "AA", Accounts: []string{"cosmos1a"}},
		{Hash: "BB", Accounts: []string{"cosmos1b"}},
		{Hash: "BB", Code: 18, Accounts: []string{"cosmos1b"}},
		{Hash: "CC", Code: 5, Accounts: []string{"cosmos1c"}},
	}
	full := []indexedTx{{Hash: "aa", Messages: true}, {Hash: "BB", Messages: true}, {Hash: "CC", Code: 5}}
	if n, _, _ := scanHole(chain, full); n != 0 {
		t.Fatalf("a block with every transaction and its messages is no hole, got %d", n)
	}
	n, accounts, _ := scanHole(chain, []indexedTx{{Hash: "AA"}, {Hash: "BB", Messages: true}})
	if n != 3 {
		t.Fatalf("the included-twice copy counts once, got %d chain txs", n)
	}
	if strings.Join(accounts, ",") != "cosmos1a,cosmos1c" {
		t.Fatalf("a successful tx without messages and a missing failed tx name their accounts, got %v", accounts)
	}
}

func TestWalkBackSlashBetweenRates(t *testing.T) {
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Bank:        map[string]*big.Int{},
			Delegations: map[string]*big.Int{ledgerTestVal: bi(10990)},
			Shares:      map[string]decimal.Decimal{ledgerTestVal: decimal.RequireFromString("11001.001001001001001001")},
			Rates:       map[string]validatorRate{ledgerTestVal: rate(19980, 20000)},
		},
		// The delegation made in the slash block's transactions was not slashed.
		Events:  []ledgerEvent{ev(1, 60, phaseTx, "delegate", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "1000uatom", "new_shares", "1001.001001001001001001")},
		Slashes: []ledgerSlash{{Height: 60, Validator: ledgerTestVal, Fraction: decimal.RequireFromString("0.001")}},
		Samples: map[string][]rateSample{ledgerTestVal: {{50, unitRate(20000)}}},
	}
	got, err := walkBack(in, []int64{70, 59})
	if err != nil {
		t.Fatal(err)
	}
	// The new shares were truncated, but the chain rounds their value to 18
	// places before rounding down, so the truncation does not show.
	intsEqual(t, "h70", got[70].Delegations, map[string]int64{ledgerTestVal: 10990})
	intsEqual(t, "h59", got[59].Delegations, map[string]int64{ledgerTestVal: 10000})
	if len(got[70].DelegationError)+len(got[59].DelegationError) > 0 {
		t.Fatalf("a slash that explains the recorded rates exactly leaves no error, got %v %v", got[70].DelegationError, got[59].DelegationError)
	}

	// Rounding by other delegators also raised the rate after the slash, so
	// between the records the slash's exact share of the change is unknown.
	in.Anchor.Rates[ledgerTestVal] = rate(999050, 1000000)
	in.Anchor.Shares[ledgerTestVal] = decimal.NewFromInt(100000)
	in.Anchor.Delegations[ledgerTestVal] = bi(99905)
	in.Events = nil
	got, err = walkBack(in, []int64{100, 55})
	if err != nil {
		t.Fatal(err)
	}
	if got[100].Delegations[ledgerTestVal].Int64() != 99905 || got[100].DelegationError[ledgerTestVal] != nil {
		t.Fatalf("the anchor is exact, got %v %v", got[100].Delegations, got[100].DelegationError)
	}
	d, bound := got[55].Delegations[ledgerTestVal], got[55].DelegationError[ledgerTestVal]
	if bound == nil || bound.Int64() < 1 || bound.Int64() > 5 || d.Int64() < 100000 || d.Int64() > 100005 {
		t.Fatalf("between records across a slash the delegation is bounded, got %v ± %v", d, bound)
	}
}

func TestUnbondingAt(t *testing.T) {
	anchorTime := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height: 100,
			Time:   anchorTime,
			Unbonding: []unbondingEntry{
				{Validator: ledgerTestVal, CreationHeight: 10, Balance: bi(70)},
				{Validator: ledgerTestVal, CreationHeight: 80, Balance: bi(40)},
			},
		},
		Events: []ledgerEvent{
			// Part of the height-10 entry was cancelled after the target.
			ev(1, 60, phaseTx, "cancel_unbonding_delegation", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "30uatom", "creation_height", "10"),
			// An entry open at the target completed before the anchor.
			ev(2, 70, phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", ledgerTestVal2, "amount", "25uatom"),
			// Created after the target and completed by the anchor: never open at the target.
			ev(3, 55, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal2, "amount", "15uatom", "completion_time", anchorTime.Add(-time.Hour).Format(time.RFC3339Nano)),
			ev(4, 90, phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", ledgerTestVal2, "amount", "15uatom"),
			// Created after the target and still open at the anchor.
			ev(5, 80, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "40uatom", "completion_time", anchorTime.Add(time.Hour).Format(time.RFC3339Nano)),
		},
	}
	got, bounds := unbondingAt(in, 50)
	intsEqual(t, "unbonding", pruneZero(got), map[string]int64{ledgerTestVal: 100, ledgerTestVal2: 25})
	if len(bounds) != 0 {
		t.Fatalf("bounds = %v", bounds)
	}
	in.Slashes = []ledgerSlash{{Height: 75, Validator: ledgerTestVal, DoubleSign: true, Fraction: decimal.RequireFromString("0.05")}}
	if _, bounds = unbondingAt(in, 50); bounds[ledgerTestVal] == nil || bounds[ledgerTestVal].Int64() != 7 {
		t.Fatalf("an entry open across a double sign slash is bounded by the slashed share, got %v", bounds)
	}
}

func TestTouchedValidators(t *testing.T) {
	anchor := ledgerAnchor{Delegations: map[string]*big.Int{ledgerTestVal: bi(1)}, Unbonding: []unbondingEntry{{Validator: ledgerTestVal2}}}
	got := touchedValidators(anchor, []ledgerEvent{
		ev(1, 5, phaseTx, "redelegate", "source_validator", "cosmosvaloper1c", "destination_validator", "cosmosvaloper1d", "amount", "1uatom"),
	})
	for _, v := range []string{ledgerTestVal, ledgerTestVal2, "cosmosvaloper1c", "cosmosvaloper1d"} {
		if !got[v] {
			t.Fatalf("missing %s in %v", v, got)
		}
	}
	if len(got) != 4 {
		t.Fatalf("got %v", got)
	}
}

func redelRow(msg, ev uint64, height int64, typ, key, value string) ledgerAttrRow {
	return ledgerAttrRow{EventID: ev, MessageID: msg, Height: height, Phase: 1, Type: typ, Key: key, Value: value}
}

func TestAttributeRedelegations(t *testing.T) {
	other := "cosmos1other"
	rows := []ledgerAttrRow{
		// The wallet's own MsgBeginRedelegate.
		redelRow(1, 10, 100, "message", "action", "/cosmos.staking.v1beta1.MsgBeginRedelegate"),
		redelRow(1, 10, 100, "message", "sender", ledgerTestAddr),
		redelRow(1, 10, 100, "message", "module", "staking"),
		redelRow(1, 11, 100, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(1, 11, 100, "withdraw_rewards", "delegator", ledgerTestAddr),
		redelRow(1, 12, 100, "redelegate", "source_validator", ledgerTestVal),
		redelRow(1, 12, 100, "redelegate", "destination_validator", ledgerTestVal2),
		redelRow(1, 12, 100, "redelegate", "amount", "5uatom"),
		// Someone else's redelegation that only sent rewards to the wallet.
		redelRow(2, 20, 110, "message", "sender", other),
		redelRow(2, 20, 110, "message", "module", "staking"),
		redelRow(2, 21, 110, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(2, 21, 110, "withdraw_rewards", "delegator", other),
		redelRow(2, 22, 110, "redelegate", "source_validator", ledgerTestVal),
		redelRow(2, 22, 110, "redelegate", "destination_validator", ledgerTestVal2),
		redelRow(2, 22, 110, "redelegate", "amount", "7uatom"),
		// An authz exec for two granters, matched by the preceding withdrawal.
		redelRow(3, 30, 120, "message", "module", "authz"),
		redelRow(3, 31, 120, "withdraw_rewards", "validator", ledgerTestVal2),
		redelRow(3, 31, 120, "withdraw_rewards", "delegator", other),
		redelRow(3, 32, 120, "redelegate", "source_validator", ledgerTestVal2),
		redelRow(3, 32, 120, "redelegate", "destination_validator", ledgerTestVal),
		redelRow(3, 32, 120, "redelegate", "amount", "3uatom"),
		redelRow(3, 33, 120, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(3, 33, 120, "withdraw_rewards", "delegator", ledgerTestAddr),
		redelRow(3, 34, 120, "redelegate", "source_validator", ledgerTestVal),
		redelRow(3, 34, 120, "redelegate", "destination_validator", ledgerTestVal2),
		redelRow(3, 34, 120, "redelegate", "amount", "4uatom"),
	}
	events, unattributed := attributeRedelegations(rows, ledgerTestAddr)
	if unattributed != 0 {
		t.Fatalf("unattributed = %d", unattributed)
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v", events)
	}
	for i, want := range []string{"5uatom", "4uatom"} {
		rec := events[i].records()
		if len(rec) != 1 || rec[0]["delegator"] != ledgerTestAddr || rec[0]["amount"] != want {
			t.Fatalf("event %d = %+v", i, rec)
		}
	}

	// Two granters withdrawing from the same source leave it ambiguous.
	ambiguous := []ledgerAttrRow{
		redelRow(4, 40, 130, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(4, 40, 130, "withdraw_rewards", "delegator", other),
		redelRow(4, 41, 130, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(4, 41, 130, "withdraw_rewards", "delegator", ledgerTestAddr),
		redelRow(4, 42, 130, "redelegate", "source_validator", ledgerTestVal),
		redelRow(4, 42, 130, "redelegate", "destination_validator", ledgerTestVal2),
		redelRow(4, 42, 130, "redelegate", "amount", "1uatom"),
	}
	events, unattributed = attributeRedelegations(ambiguous, ledgerTestAddr)
	if len(events) != 0 || unattributed != 130 {
		t.Fatalf("events = %+v, unattributed = %d", events, unattributed)
	}
}

// Before Gaia v15 the delegate and unbond events name no delegator; the
// wallet gets them from its own staking message. Events that do name it are
// read with the wallet's other events and are not given twice.
func TestAttributePreV15DelegateAndUnbond(t *testing.T) {
	other := "cosmos1other"
	rows := []ledgerAttrRow{
		// The wallet's own MsgDelegate, first delegation to the validator.
		redelRow(1, 10, 100, "message", "action", "/cosmos.staking.v1beta1.MsgDelegate"),
		redelRow(1, 10, 100, "message", "module", "staking"),
		redelRow(1, 10, 100, "message", "sender", ledgerTestAddr),
		redelRow(1, 11, 100, "delegate", "validator", ledgerTestVal),
		redelRow(1, 11, 100, "delegate", "amount", "1000uatom"),
		redelRow(1, 11, 100, "delegate", "new_shares", "1000.000000000000000000"),
		// The wallet's own MsgUndelegate.
		redelRow(2, 20, 110, "message", "module", "staking"),
		redelRow(2, 20, 110, "message", "sender", ledgerTestAddr),
		redelRow(2, 21, 110, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(2, 21, 110, "withdraw_rewards", "delegator", ledgerTestAddr),
		redelRow(2, 22, 110, "unbond", "validator", ledgerTestVal),
		redelRow(2, 22, 110, "unbond", "amount", "400uatom"),
		redelRow(2, 22, 110, "unbond", "completion_time", "2022-03-22T00:00:00Z"),
		// Someone else's delegation.
		redelRow(3, 30, 120, "message", "module", "staking"),
		redelRow(3, 30, 120, "message", "sender", other),
		redelRow(3, 31, 120, "delegate", "validator", ledgerTestVal),
		redelRow(3, 31, 120, "delegate", "amount", "9uatom"),
		// Gaia v15 and later: the delegator is on the event already.
		redelRow(4, 40, 130, "message", "module", "staking"),
		redelRow(4, 40, 130, "message", "sender", ledgerTestAddr),
		redelRow(4, 41, 130, "delegate", "validator", ledgerTestVal),
		redelRow(4, 41, 130, "delegate", "delegator", ledgerTestAddr),
		redelRow(4, 41, 130, "delegate", "amount", "5uatom"),
		// An authz exec for two granters: matched by the preceding withdrawal.
		redelRow(5, 50, 140, "message", "module", "authz"),
		redelRow(5, 51, 140, "withdraw_rewards", "validator", ledgerTestVal2),
		redelRow(5, 51, 140, "withdraw_rewards", "delegator", other),
		redelRow(5, 52, 140, "delegate", "validator", ledgerTestVal2),
		redelRow(5, 52, 140, "delegate", "amount", "3uatom"),
		redelRow(5, 53, 140, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(5, 53, 140, "withdraw_rewards", "delegator", ledgerTestAddr),
		redelRow(5, 54, 140, "unbond", "validator", ledgerTestVal),
		redelRow(5, 54, 140, "unbond", "amount", "2uatom"),
	}
	events, unattributed := attributeRedelegations(rows, ledgerTestAddr)
	if unattributed != 0 {
		t.Fatalf("unattributed = %d", unattributed)
	}
	want := []struct {
		typ, amount string
		height      int64
	}{{"delegate", "1000uatom", 100}, {"unbond", "400uatom", 110}, {"unbond", "2uatom", 140}}
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	for i, w := range want {
		rec := events[i].records()
		if events[i].Type != w.typ || events[i].Height != w.height || len(rec) != 1 || rec[0]["delegator"] != ledgerTestAddr || rec[0]["amount"] != w.amount || rec[0]["validator"] != ledgerTestVal {
			t.Fatalf("event %d = %s %d %+v", i, events[i].Type, events[i].Height, rec)
		}
	}

	// Two granters withdrawing from the same validator leave it ambiguous.
	ambiguous := []ledgerAttrRow{
		redelRow(6, 60, 150, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(6, 60, 150, "withdraw_rewards", "delegator", other),
		redelRow(6, 61, 150, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(6, 61, 150, "withdraw_rewards", "delegator", ledgerTestAddr),
		redelRow(6, 62, 150, "delegate", "validator", ledgerTestVal),
		redelRow(6, 62, 150, "delegate", "amount", "1uatom"),
	}
	events, unattributed = attributeRedelegations(ambiguous, ledgerTestAddr)
	if len(events) != 0 || unattributed != 150 {
		t.Fatalf("events = %+v, unattributed = %d", events, unattributed)
	}

	// SDK 0.42 to 0.45 merge a message's message events into one: the
	// distribution module's sender for the reward payout comes first, the
	// staking delegator after module=staking. Only the latter is the owner.
	distr := "cosmos1distribution"
	merged := []ledgerAttrRow{
		redelRow(7, 70, 160, "message", "action", "/cosmos.staking.v1beta1.MsgDelegate"),
		redelRow(7, 70, 160, "message", "sender", distr),
		redelRow(7, 70, 160, "message", "module", "staking"),
		redelRow(7, 70, 160, "message", "sender", ledgerTestAddr),
		redelRow(7, 71, 160, "delegate", "validator", ledgerTestVal),
		redelRow(7, 71, 160, "delegate", "amount", "3700000uatom"),
		redelRow(7, 72, 160, "withdraw_rewards", "validator", ledgerTestVal),
		redelRow(7, 72, 160, "withdraw_rewards", "amount", "8569uatom"),
	}
	events, unattributed = attributeRedelegations(merged, ledgerTestAddr)
	if unattributed != 0 || len(events) != 1 || events[0].records()[0]["delegator"] != ledgerTestAddr || events[0].records()[0]["amount"] != "3700000uatom" {
		t.Fatalf("merged: events = %+v, unattributed = %d", events, unattributed)
	}
	if events, _ = attributeRedelegations(merged, distr); len(events) != 0 {
		t.Fatalf("merged: the payout sender got %+v", events)
	}

	// Before Gaia v15 the unbond event names the amount asked for; the
	// unbonding entry holds what the bonded pool moved.
	bonded, notBonded := moduleAccount("bonded_tokens_pool"), moduleAccount("not_bonded_tokens_pool")
	unbond := []ledgerAttrRow{
		redelRow(9, 90, 180, "message", "action", "/cosmos.staking.v1beta1.MsgUndelegate"),
		redelRow(9, 90, 180, "message", "sender", distr),
		redelRow(9, 90, 180, "message", "sender", bonded),
		redelRow(9, 90, 180, "message", "module", "staking"),
		redelRow(9, 90, 180, "message", "sender", ledgerTestAddr),
		redelRow(9, 91, 180, "transfer", "recipient", ledgerTestAddr),
		redelRow(9, 91, 180, "transfer", "sender", distr),
		redelRow(9, 91, 180, "transfer", "amount", "10815uatom"),
		redelRow(9, 91, 180, "transfer", "recipient", notBonded),
		redelRow(9, 91, 180, "transfer", "sender", bonded),
		redelRow(9, 91, 180, "transfer", "amount", "941999uatom"),
		redelRow(9, 92, 180, "unbond", "validator", ledgerTestVal),
		redelRow(9, 92, 180, "unbond", "amount", "942000uatom"),
		redelRow(9, 92, 180, "unbond", "completion_time", "2023-04-11T17:03:33Z"),
	}
	events, unattributed = attributeRedelegations(unbond, ledgerTestAddr)
	if unattributed != 0 || len(events) != 1 || events[0].records()[0]["amount"] != "941999uatom" || events[0].records()[0]["requested"] != "942000uatom" {
		t.Fatalf("unbond paid: events = %+v, unattributed = %d", events, unattributed)
	}
	// An unbonded validator: no pool transfer, the event's amount stands.
	events, _ = attributeRedelegations(append(append([]ledgerAttrRow{}, unbond[:5]...), unbond[11:]...), ledgerTestAddr)
	if len(events) != 1 || events[0].records()[0]["amount"] != "942000uatom" || events[0].records()[0]["requested"] != "942000uatom" {
		t.Fatalf("unbond unpaid: events = %+v", events)
	}

	// A message that names the wallet but no delegator anywhere is refused.
	nameless := []ledgerAttrRow{
		redelRow(8, 80, 170, "message", "action", "/cosmos.staking.v1beta1.MsgUndelegate"),
		redelRow(8, 81, 170, "unbond", "validator", ledgerTestVal),
		redelRow(8, 81, 170, "unbond", "amount", "5uatom"),
	}
	events, unattributed = attributeRedelegations(nameless, ledgerTestAddr)
	if len(events) != 0 || unattributed != 170 {
		t.Fatalf("nameless: events = %+v, unattributed = %d", events, unattributed)
	}
}

func TestApproximateLinesCarryTheirBound(t *testing.T) {
	s := &Server{native: DefaultNativeAsset, oracle: NewOracle(apiTestUnusedOrigin, "")}
	h := ledgerHoldings{
		Delegations:     map[string]*big.Int{ledgerTestVal: bi(500), ledgerTestVal2: bi(10)},
		DelegationError: map[string]*big.Int{ledgerTestVal: bi(3)},
		Unbonding:       map[string]*big.Int{ledgerTestVal2: bi(7)},
		UnbondingError:  map[string]*big.Int{ledgerTestVal2: bi(1)},
	}
	var hb HistoricalBalance
	s.fillBalanceLines("cosmoshub", nil, &hb, h, time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC))
	if hb.Status != balanceApproximate {
		t.Fatalf("status = %s", hb.Status)
	}
	for _, l := range hb.Lines {
		if l.Approximate != (l.MaxErrorBase != "") {
			t.Fatalf("an approximate line must give its bound and only then: %+v", l)
		}
	}
	h.DelegationError[ledgerTestVal] = new(big.Int).Add(balanceMaxError, bi(1))
	hb = HistoricalBalance{}
	s.fillBalanceLines("cosmoshub", nil, &hb, h, time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC))
	if hb.Status != balanceIncompleteS || len(hb.Lines) != 0 || !strings.Contains(hb.Reason, ledgerTestVal) {
		t.Fatalf("a bound over the limit must refuse the date, got %s %q %d lines", hb.Status, hb.Reason, len(hb.Lines))
	}
}

func TestRateBookToleratesPayoutRounding(t *testing.T) {
	in := ledgerInput{
		Anchor:  ledgerAnchor{Height: 100, Rates: map[string]validatorRate{ledgerTestVal: {Tokens: bi(44099567617), Shares: decimal.RequireFromString("44112799918.151163393115632111")}}},
		Samples: map[string][]rateSample{ledgerTestVal: {{50, validatorRate{Tokens: bi(44488811520), Shares: decimal.RequireFromString("44502160615.778051406490846151")}}}},
	}
	lo, hi, err := newRateBook(in).at(ledgerTestVal, 60, 60, 60)
	if err != nil || lo.GreaterThan(hi) {
		t.Fatalf("a fall of 1e-29 between records is payout rounding, got %s %s %v", lo, hi, err)
	}
	in.Samples[ledgerTestVal][0].Rate.Tokens = bi(44488811520 + 10)
	if _, _, err := newRateBook(in).at(ledgerTestVal, 60, 60, 60); err == nil {
		t.Fatal("a fall larger than rounding with no slash must be unknown")
	}
}

func TestChainTokensRoundsTo18PlacesFirst(t *testing.T) {
	for in, want := range map[string]int64{
		"51782136.9999999999999999996": 51782137,
		"51782136.999999999999999999":  51782136,
		"7.5":                          7,
	} {
		if got := chainTokens(decimal.RequireFromString(in)); got.IntPart() != want {
			t.Fatalf("chainTokens(%s) = %s, want %d", in, got, want)
		}
	}
}

// A pre-v15 unbond names the tokens asked for. When the wallet keeps shares
// on the validator, the shares taken are those tokens over the rate,
// truncated, so undoing it gives the chain's shares instead of a one-token
// span. Figures are a mainnet unbond at 14558149: 942000 asked, 941999 paid.
func TestUndoPreV15UnbondFromRequestedTokens(t *testing.T) {
	tokens := func(s string) *big.Int { n, _ := new(big.Int).SetString(s, 10); return n }
	in := ledgerInput{Address: "w", BondDenom: "uatom",
		Samples: map[string][]rateSample{"val": {
			{14558148, validatorRate{tokens("3937452193313"), decimal.RequireFromString("3937845934960.16505149177549495")}},
		}},
		Anchor: ledgerAnchor{Height: 14558150, Rates: map[string]validatorRate{
			"val": {tokens("3937451251314"), decimal.RequireFromString("3937844992865.965906100400790647")},
		}},
	}
	after := decimal.RequireFromString("2000460.025532312090476741")
	chain := decimal.RequireFromString("2942554.224677703465181044")
	undo := func(attrs []ledgerAttr) shareSpan {
		shares := map[string]*shareSpan{"val": {after, after}}
		ev := ledgerEvent{ID: 1, Msg: 1, Height: 14558149, Phase: 1, Type: "unbond", Attrs: attrs}
		if err := undoEvent(in, newRateBook(in), map[uint64]*big.Int{}, ev, map[string]*big.Int{}, shares); err != nil {
			t.Fatal(err)
		}
		return *shares["val"]
	}
	base := []ledgerAttr{{Key: "validator", Value: "val"}, {Key: "amount", Value: "941999uatom"}, {Key: "delegator", Value: "w"}}
	sp := undo(append(base, ledgerAttr{Key: "requested", Value: "942000uatom"}))
	if sp.lo.GreaterThan(chain) || sp.hi.LessThan(chain) || sp.hi.Sub(sp.lo).GreaterThan(decimal.New(1, -6)) {
		t.Fatalf("requested tokens: shares %s..%s, chain %s", sp.lo, sp.hi, chain)
	}
	sp = undo(base)
	if sp.lo.GreaterThan(chain) || sp.hi.LessThan(chain) || sp.hi.Sub(sp.lo).LessThan(decimal.NewFromInt(1)) {
		t.Fatalf("paid tokens only: shares %s..%s, chain %s", sp.lo, sp.hi, chain)
	}
	// Nothing left after the unbond: the chain may have capped the shares
	// at the delegation's, so the requested tokens do not fix them.
	shares := map[string]*shareSpan{"val": {decimal.Zero, decimal.Zero}}
	ev := ledgerEvent{ID: 1, Msg: 1, Height: 14558149, Phase: 1, Type: "unbond", Attrs: append(base, ledgerAttr{Key: "requested", Value: "942000uatom"})}
	if err := undoEvent(in, newRateBook(in), map[uint64]*big.Int{}, ev, map[string]*big.Int{}, shares); err != nil {
		t.Fatal(err)
	}
	if shares["val"].hi.Sub(shares["val"].lo).LessThan(decimal.NewFromInt(1)) {
		t.Fatalf("emptied delegation used the requested tokens: %s..%s", shares["val"].lo, shares["val"].hi)
	}
}

// A rate the index lacks below some targets refuses only those: the targets
// walked before the rebuild stopped come back exactly as a walk that stops
// above the gap gives them.
func TestWalkBackKeepsTargetsAboveUnknownRate(t *testing.T) {
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Bank:        map[string]*big.Int{},
			Delegations: map[string]*big.Int{ledgerTestVal: bi(150), ledgerTestVal2: bi(10)},
			Shares:      map[string]decimal.Decimal{ledgerTestVal: decimal.RequireFromString("150.505050505050505050"), ledgerTestVal2: decimal.NewFromInt(10)},
			Rates:       map[string]validatorRate{ledgerTestVal: rate(999, 1000), ledgerTestVal2: unitRate(500)},
		},
		// Nothing is recorded for ledgerTestVal before height 25.
		Samples: map[string][]rateSample{ledgerTestVal: {{25, rate(990, 1000)}, {50, rate(998, 1000)}}},
		Events: []ledgerEvent{
			ev(1, 30, phaseTx, "delegate", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "50uatom", "new_shares", "50.505050505050505050"),
			ev(2, 20, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "1000uatom"),
		},
	}
	above, err := walkBack(in, []int64{50, 25})
	if err != nil {
		t.Fatal(err)
	}
	got, err := walkBack(in, []int64{50, 25, 12})
	var unk ledgerUnknown
	if !errors.As(err, &unk) {
		t.Fatalf("the undelegation at 20 needs a rate below 25, want unknown, got %v", err)
	}
	if _, ok := got[12]; ok || len(got) != 2 {
		t.Fatalf("only the targets above the gap are returned, got %d targets", len(got))
	}
	for _, h := range []int64{50, 25} {
		if fmt.Sprint(got[h]) != fmt.Sprint(above[h]) {
			t.Fatalf("target %d differs from the walk that stops above the gap: %v vs %v", h, got[h], above[h])
		}
	}

	// Any other failure returns nothing.
	in.Anchor.Bank = map[string]*big.Int{"uatom": bi(-1)}
	got, err = walkBack(in, []int64{50})
	var inc ledgerInconsistent
	if !errors.As(err, &inc) || got != nil {
		t.Fatalf("a history that goes negative returns no holdings, got %v %v", got, err)
	}
}

// absentInput is a wallet that delegated 50 tokens on ledgerTestVal at 30
// and took them all back at 60. The undelegation names the tokens paid out,
// so the shares put back carry a token of rounding, and the walk back to 20
// holds between zero and about one share there. The archive answers that
// ledgerTestVal did not exist at 20. ledgerTestVal2 is held throughout.
func absentInput(answer error) ledgerInput {
	return ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Bank:        map[string]*big.Int{},
			Delegations: map[string]*big.Int{ledgerTestVal2: bi(10)},
			Shares:      map[string]decimal.Decimal{ledgerTestVal2: decimal.NewFromInt(10)},
			Rates:       map[string]validatorRate{ledgerTestVal: rate(999, 1000), ledgerTestVal2: unitRate(500)},
		},
		Samples: map[string][]rateSample{ledgerTestVal: {{40, rate(999, 1000)}}},
		Events: []ledgerEvent{
			ev(1, 30, phaseTx, "delegate", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "50uatom", "new_shares", "50.050050050050050050"),
			ev(2, 60, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "50uatom"),
		},
		RateAt: func(v string, h int64) (validatorRate, error) {
			if v == ledgerTestVal && h == 20 {
				return validatorRate{}, answer
			}
			return validatorRate{}, errArchiveFailed
		},
	}
}

type absentNote struct {
	v        string
	h        int64
	accepted bool
}

func noteAbsents(in *ledgerInput) *[]absentNote {
	var notes []absentNote
	in.OnAbsent = func(v string, h int64, sp shareSpan, accepted bool) {
		notes = append(notes, absentNote{v, h, accepted})
	}
	return &notes
}

// A validator the archive says did not exist at a target holds no
// delegation there, so a rebuilt span that allows zero is shown as zero, and
// the other validators of the day are untouched.
func TestWalkBackShowsZeroOnAValidatorNotYetCreated(t *testing.T) {
	in := absentInput(errArchiveAbsent)
	notes := noteAbsents(&in)
	got, err := walkBack(in, []int64{50, 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[20].Delegations[ledgerTestVal]; ok {
		t.Fatalf("a validator that did not exist shows a delegation: %v", got[20].Delegations)
	}
	if _, ok := got[20].DelegationError[ledgerTestVal]; ok {
		t.Fatalf("a validator that did not exist shows an error bound: %v", got[20].DelegationError)
	}
	if got[20].Delegations[ledgerTestVal2].Cmp(bi(10)) != 0 || got[50].Delegations[ledgerTestVal2].Cmp(bi(10)) != 0 {
		t.Fatalf("the other validator changed: %v %v", got[20].Delegations, got[50].Delegations)
	}
	if got[50].Delegations[ledgerTestVal] == nil || got[50].Delegations[ledgerTestVal].Cmp(bi(49)) < 0 {
		t.Fatalf("the delegation at 50 is shown from the recorded rates, got %v", got[50].Delegations)
	}
	if want := []absentNote{{ledgerTestVal, 20, true}}; fmt.Sprint(*notes) != fmt.Sprint(want) {
		t.Fatalf("notes %v, want %v", *notes, want)
	}
}

// Zero that comes from records the walk could not read is refused, however
// the archive answers: a staking record on the validator that names no
// delegator, or one that names no validator, may be the wallet's.
func TestWalkBackRefusesZeroFromUnnamedRecords(t *testing.T) {
	for name, rec := range map[string]ledgerEvent{
		"no delegator": ev(3, 45, phaseTx, "delegate", "validator", ledgerTestVal, "amount", "5uatom"),
		"no validator": ev(3, 45, phaseTx, "unbond", "delegator", ledgerTestAddr, "amount", "5uatom"),
	} {
		t.Run(name, func(t *testing.T) {
			in := absentInput(errArchiveAbsent)
			in.Events = append(in.Events, rec)
			notes := noteAbsents(&in)
			got, err := walkBack(in, []int64{50, 20})
			var unk ledgerUnknown
			if name == "no validator" {
				// The walk cannot undo it at all.
				if err == nil {
					t.Fatal("an unbond that names no validator was undone")
				}
				return
			}
			if !errors.As(err, &unk) || !strings.Contains(unk.msg, "tokens per share") {
				t.Fatalf("want the rate refusal, got %v", err)
			}
			if _, ok := got[20]; ok {
				t.Fatal("the target below the unnamed record was served")
			}
			if len(*notes) != 0 {
				t.Fatalf("a refused zero was noted as absent: %v", *notes)
			}
		})
	}

	// A record naming no validator is refused by the check itself, before
	// the walk would use it.
	if stakeRecordsNamed([]ledgerEvent{ev(3, 45, phaseTx, "unbond", "delegator", ledgerTestAddr, "amount", "5uatom")}, ledgerTestVal) {
		t.Fatal("a record naming no validator passed")
	}
	if !stakeRecordsNamed([]ledgerEvent{ev(3, 45, phaseTx, "delegate", "validator", ledgerTestVal2, "amount", "5uatom")}, ledgerTestVal) {
		t.Fatal("an unnamed record on another validator failed the check for this one")
	}
}

// When the walk's own records hold shares that cannot be zero (here the
// index lacks the delegation the undelegation took back), a validator the
// archive says did not exist means the index and the chain disagree.
func TestWalkBackRefusesAbsentValidatorWithShares(t *testing.T) {
	in := absentInput(errArchiveAbsent)
	in.Events = in.Events[1:]
	notes := noteAbsents(&in)
	_, err := walkBack(in, []int64{50, 20})
	var inc ledgerInconsistent
	if !errors.As(err, &inc) {
		t.Fatalf("want inconsistent, got %v", err)
	}
	if want := []absentNote{{ledgerTestVal, 20, false}}; fmt.Sprint(*notes) != fmt.Sprint(want) {
		t.Fatalf("notes %v, want %v", *notes, want)
	}
}

// Any other answer for the validator stays the refusal it was.
func TestWalkBackRefusesOtherArchiveAnswers(t *testing.T) {
	for _, answer := range []error{errArchiveFailed, errArchiveHeight, errArchiveCeiling} {
		in := absentInput(answer)
		notes := noteAbsents(&in)
		got, err := walkBack(in, []int64{50, 20})
		var unk ledgerUnknown
		if !errors.As(err, &unk) {
			t.Fatalf("%v: want unknown, got %v", answer, err)
		}
		if _, ok := got[20]; ok || got[50].Height != 50 {
			t.Fatalf("%v: only 50 is served, got %v", answer, got)
		}
		if len(*notes) != 0 {
			t.Fatalf("%v: noted as absent: %v", answer, *notes)
		}
	}
}

func TestWalkBackNegativeSharesRefuseTheWallet(t *testing.T) {
	// The anchor holds nothing on the validator and the index has the
	// delegation but not the undelegation that emptied it. Between the two,
	// the walk would show 0 for a delegation that existed; below the
	// delegation the shares go negative, which is how the gap shows.
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height: 100,
			Bank:   map[string]*big.Int{"uatom": bi(1000)},
			Rates:  map[string]validatorRate{ledgerTestVal: unitRate(1000)},
		},
		Events: []ledgerEvent{
			ev(1, 30, phaseTx, "delegate", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "100uatom", "new_shares", "100.000000000000000000"),
		},
	}
	got, err := walkBack(in, []int64{40, 20})
	var inc ledgerInconsistent
	if !errors.As(err, &inc) || got != nil {
		t.Fatalf("a negative share span must refuse the whole wallet, got %v, %v", got, err)
	}

	// A span within the epsilon of zero, on either side, is still empty.
	in.Events = []ledgerEvent{
		ev(1, 30, phaseTx, "delegate", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "0uatom", "new_shares", "0.000000000000000001"),
	}
	got, err = walkBack(in, []int64{40, 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[20].Delegations) != 0 || len(got[20].DelegationError) != 0 {
		t.Fatalf("a span within the epsilon of zero shows nothing, got %v ± %v", got[20].Delegations, got[20].DelegationError)
	}
}

// A liquid staking contract redeems share records on several validators in
// one call, and delegates more in the same call. The events follow the shape
// Gaia records for such a call (an authz exec of a contract): for each
// record the contract sends the share tokens, is paid their tokens, has its
// rewards withdrawn, and delegates the payout back just before the
// redeem_shares event, which names the share tokens.
func TestWalkBackRedeemSharesManyInOneMessage(t *testing.T) {
	const msg = 7
	nest := []string{"authz_msg_index", "0", "msg_index", "0"}
	tx := func(id uint64, typ string, kv ...string) ledgerEvent {
		e := ev(id, 50, phaseTx, typ, append(kv, nest...)...)
		e.Msg = msg
		return e
	}
	redeem := func(id uint64, val, shares, payout, rewards string) []ledgerEvent {
		return []ledgerEvent{
			tx(id, "coin_spent", "spender", ledgerTestAddr, "amount", shares+val+"/101"),
			tx(id+1, "coin_received", "receiver", ledgerTestAddr, "amount", payout+"uatom"),
			tx(id+2, "coin_received", "receiver", ledgerTestAddr, "amount", rewards+"uatom"),
			tx(id+3, "coin_spent", "spender", ledgerTestAddr, "amount", payout+"uatom"),
			tx(id+4, "redeem_shares", "delegator", ledgerTestAddr, "validator", val, "amount", shares+val+"/101"),
		}
	}
	// The call first hands the contract the share tokens it redeems.
	events := []ledgerEvent{tx(5, "coin_received", "receiver", ledgerTestAddr, "amount", "400"+ledgerTestVal+"/101,400"+ledgerTestVal2+"/101")}
	// The first payout differs from its share tokens at the recorded rate
	// (200), so the rebuild shows which of the two decided it.
	events = append(events, redeem(10, ledgerTestVal, "400", "210", "3")...)
	events = append(events, redeem(20, ledgerTestVal2, "400", "300", "4")...)
	events = append(events,
		tx(30, "coin_spent", "spender", ledgerTestAddr, "amount", "5uatom"),
		tx(31, "coin_spent", "spender", ledgerTestAddr, "amount", "30uatom"),
		tx(32, "delegate", "validator", ledgerTestVal2, "delegator", ledgerTestAddr, "amount", "30uatom", "new_shares", "40.000000000000000000"))
	in := ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Bank:        map[string]*big.Int{"uatom": bi(1000)},
			Delegations: map[string]*big.Int{ledgerTestVal: bi(700), ledgerTestVal2: bi(330)},
			Shares:      map[string]decimal.Decimal{ledgerTestVal: decimal.NewFromInt(1400), ledgerTestVal2: decimal.NewFromInt(440)},
			Rates:       map[string]validatorRate{ledgerTestVal: rate(1000, 2000), ledgerTestVal2: rate(3000, 4000)},
		},
		Events:  events,
		Samples: map[string][]rateSample{ledgerTestVal: {{40, rate(1000, 2000)}}, ledgerTestVal2: {{40, rate(3000, 4000)}}},
	}
	paid := redeemedTokensByEvent(in)
	if len(paid) != 2 || paid[14].Int64() != 210 || paid[24].Int64() != 300 {
		t.Fatalf("each redemption takes its own spend, got %v", paid)
	}
	got, err := walkBack(in, []int64{40})
	if err != nil {
		t.Fatal(err)
	}
	// Each redemption is undone by its own payout, not the message's 545
	// bond tokens spent: that left 155 on the first validator and a negative
	// rebuild on the second.
	intsEqual(t, "h40", got[40].Delegations, map[string]int64{ledgerTestVal: 490})
	if len(got[40].DelegationError) > 0 {
		t.Fatalf("paired redemptions rebuild exactly, got bounds %v", got[40].DelegationError)
	}
	intsEqual(t, "h40 liquid", got[40].Liquid, map[string]int64{"uatom": 1000 - 3 - 4 + 5 + 30})

	// A redemption whose spend has no payout of the same tokens before it is
	// not paired; its share tokens at the recorded rate decide it.
	in.Events = append([]ledgerEvent(nil), events...)
	in.Events[2] = tx(11, "coin_received", "receiver", ledgerTestAddr, "amount", "209uatom")
	in.Anchor.Bank = map[string]*big.Int{"uatom": bi(1001)}
	if p := redeemedTokensByEvent(in); p[14] != nil || p[24].Int64() != 300 {
		t.Fatalf("an unmatched payout leaves only that redemption unpaired, got %v", p)
	}
	got, err = walkBack(in, []int64{40})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h40 unpaired", got[40].Delegations, map[string]int64{ledgerTestVal: 500})
	in.Samples = map[string][]rateSample{ledgerTestVal2: {{40, rate(3000, 4000)}}}
	var unk ledgerUnknown
	if _, err = walkBack(in, []int64{40}); !errors.As(err, &unk) {
		t.Fatalf("an unpaired redemption without recorded rates must be unknown, got %v", err)
	}

	// A nested authz call adds an execution index per level; the records
	// still pair.
	nest = []string{"authz_msg_index", "0", "authz_msg_index", "0", "msg_index", "0"}
	var nested []ledgerEvent
	nested = append(nested, tx(5, "coin_received", "receiver", ledgerTestAddr, "amount", "400"+ledgerTestVal+"/101,400"+ledgerTestVal2+"/101"))
	nested = append(nested, redeem(10, ledgerTestVal, "400", "210", "3")...)
	nested = append(nested, redeem(20, ledgerTestVal2, "400", "300", "4")...)
	in.Events = nested
	if p := redeemedTokensByEvent(in); len(p) != 2 || p[14].Int64() != 210 || p[24].Int64() != 300 {
		t.Fatalf("nested authz records pair, got %v", p)
	}

	// With one redemption and one bond spend, a spend after the redemption
	// is not its payout in a log of single events.
	nest = []string{"msg_index", "0"}
	in.Events = []ledgerEvent{
		tx(1, "coin_spent", "spender", ledgerTestAddr, "amount", "400"+ledgerTestVal+"/101"),
		tx(2, "coin_received", "receiver", ledgerTestAddr, "amount", "200uatom"),
		tx(3, "redeem_shares", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "400"+ledgerTestVal+"/101"),
		tx(4, "coin_spent", "spender", ledgerTestAddr, "amount", "5uatom"),
	}
	if p := redeemedTokensByEvent(in); len(p) != 0 {
		t.Fatalf("a later spend is not a payout, got %v", p)
	}
	// Nor when each event type occurs once: events tagged with msg_index
	// are single events, so their order holds.
	in.Events = in.Events[1:]
	if p := redeemedTokensByEvent(in); len(p) != 0 {
		t.Fatalf("a later spend is not a payout with one event of each type, got %v", p)
	}
	// Untagged events with one of each type are a merged log, which keeps
	// no order between types, so the one spend is the payout.
	nest = nil
	in.Events = []ledgerEvent{
		tx(2, "coin_received", "receiver", ledgerTestAddr, "amount", "200uatom"),
		tx(3, "redeem_shares", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "400"+ledgerTestVal+"/101"),
		tx(4, "coin_spent", "spender", ledgerTestAddr, "amount", "200uatom"),
	}
	if p := redeemedTokensByEvent(in); len(p) != 1 || p[3].Int64() != 200 {
		t.Fatalf("a merged log's one spend is the payout, got %v", p)
	}
}

// A nested authz call repeats authz_msg_index in every event. The records
// keep it out, so a delegate is one record that names its delegator, not a
// second record without one.
func TestRecordsIgnoreExecutionIndexes(t *testing.T) {
	e := ev(2, 50, phaseTx, "delegate", "validator", ledgerTestVal, "delegator", ledgerTestAddr, "amount", "30uatom",
		"authz_msg_index", "0", "authz_msg_index", "0", "msg_index", "0")
	recs := e.records()
	if len(recs) != 1 || recs[0]["delegator"] != ledgerTestAddr || recs[0]["validator"] != ledgerTestVal || len(recs[0]) != 3 {
		t.Fatalf("one delegate record, got %v", recs)
	}
	rows := []ledgerAttrRow{redelRow(7, 1, 50, "withdraw_rewards", "delegator", ledgerTestAddr)}
	for _, a := range e.Attrs {
		rows = append(rows, redelRow(7, 2, 50, "delegate", a.Key, a.Value))
	}
	extra, unattributed := attributeRedelegations(rows, ledgerTestAddr)
	if len(extra) != 0 || unattributed != 0 {
		t.Fatalf("a named nested delegate adds nothing, got %v (unattributed %d)", extra, unattributed)
	}
}
