package main

import (
	"bytes"
	"slices"
	"testing"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

type authzSwapFixture struct {
	router, poolA, poolB, wallet string
	log                          *txlog.LogMessage
}

// A MsgExec holding a two-hop router swap: the wallet pays the
// router one IBC token, the router trades it for ATOM and the ATOM for
// another IBC token paid to the wallet.
func newAuthzSwapFixture() authzSwapFixture {
	f := authzSwapFixture{
		router: sdk.AccAddress(bytes.Repeat([]byte{1}, 32)).String(),
		poolA:  sdk.AccAddress(bytes.Repeat([]byte{2}, 32)).String(),
		poolB:  sdk.AccAddress(bytes.Repeat([]byte{3}, 32)).String(),
		wallet: sdk.AccAddress(bytes.Repeat([]byte{9}, 20)).String(),
	}
	idx := []string{"authz_msg_index", "0", "msg_index", "0"}
	e := func(typ string, kv ...string) txlog.LogMessageEvent { return authzEvent(typ, append(kv, idx...)...) }
	swap := func(pool, sender, receiver, offer, offerAmt, ask, ret string) txlog.LogMessageEvent {
		return e("wasm", "_contract_address", pool, "action", "swap", "ask_asset", ask, "offer_amount", offerAmt, "offer_asset", offer, "receiver", receiver, "return_amount", ret, "sender", sender)
	}
	f.log = &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		authzEvent("message", "action", "/cosmos.authz.v1beta1.MsgExec", "msg_index", "0"),
		e("execute", "_contract_address", f.router),
		e("transfer", "recipient", f.router, "sender", f.wallet, "amount", "900ibc/AAA"),
		e("transfer", "recipient", f.poolA, "sender", f.router, "amount", "900ibc/AAA"),
		e("execute", "_contract_address", f.poolA),
		swap(f.poolA, f.router, f.router, "ibc/AAA", "900", "uatom", "500"),
		e("transfer", "recipient", f.router, "sender", f.poolA, "amount", "500uatom"),
		e("transfer", "recipient", f.poolB, "sender", f.router, "amount", "500uatom"),
		e("execute", "_contract_address", f.poolB),
		swap(f.poolB, f.router, f.wallet, "uatom", "500", "ibc/BBB", "70"),
		e("transfer", "recipient", f.wallet, "sender", f.poolB, "amount", "70ibc/BBB"),
	}}
	return f
}

// The rows the classifier before 00d0fbe wrote, one owner per hop, and the
// bank fallback an earlier repair gave the wallet's payment.
func (f authzSwapFixture) perHopRows() []tax.TaxableEvent {
	sw := string(tax.CategorySwap)
	return []tax.TaxableEvent{
		{Category: sw, FromAddr: f.router, Amount: "900", Denom: "ibc/AAA"},
		{Category: sw, ToAddr: f.router, Amount: "500", Denom: "uatom"},
		{Category: sw, FromAddr: f.wallet, Amount: "500", Denom: "uatom"},
		{Category: sw, ToAddr: f.wallet, Amount: "70", Denom: "ibc/BBB"},
		{Category: string(tax.CategoryTransfer), FromAddr: f.wallet, ToAddr: f.router, Amount: "900", Denom: "ibc/AAA", Detail: `{"contract":"` + f.router + `","fallback":"bank","review_reason":"unclassified_contract_movement","review_required":"true"}`},
	}
}

func (f authzSwapFixture) requireOneTrade(t *testing.T, got []tax.TaxableEvent) {
	t.Helper()
	want := []tax.TaxableEvent{
		{Category: string(tax.CategorySwap), FromAddr: f.wallet, Amount: "900", Denom: "ibc/AAA"},
		{Category: string(tax.CategorySwap), ToAddr: f.wallet, Amount: "70", Denom: "ibc/BBB"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want the wallet's one trade in %d", len(got), len(want))
	}
	for i := range want {
		if rowKey(got[i]) != rowKey(want[i]) {
			t.Fatalf("row %d: got %s, want %s", i, rowKey(got[i]), rowKey(want[i]))
		}
	}
}

// withLaterMessages adds two inner messages after the router swap: a bank
// credit of 500 ATOM to the wallet, then a direct pool swap of that ATOM.
func (f authzSwapFixture) withLaterMessages() (*txlog.LogMessage, tax.TaxableEvent) {
	payer := sdk.AccAddress(bytes.Repeat([]byte{8}, 20)).String()
	at := func(i string) func(typ string, kv ...string) txlog.LogMessageEvent {
		return func(typ string, kv ...string) txlog.LogMessageEvent {
			return authzEvent(typ, append(kv, "authz_msg_index", i, "msg_index", "0")...)
		}
	}
	one, two := at("1"), at("2")
	log := &txlog.LogMessage{Events: append(append([]txlog.LogMessageEvent(nil), f.log.Events...),
		one("transfer", "recipient", f.wallet, "sender", payer, "amount", "500uatom"),
		two("execute", "_contract_address", f.poolB),
		two("transfer", "recipient", f.poolB, "sender", f.wallet, "amount", "500uatom"),
		two("wasm", "_contract_address", f.poolB, "action", "swap", "ask_asset", "ibc/BBB", "offer_amount", "500", "offer_asset", "uatom", "receiver", f.wallet, "return_amount", "70", "sender", f.wallet),
		two("transfer", "recipient", f.wallet, "sender", f.poolB, "amount", "70ibc/BBB"),
	)}
	credit := tax.TaxableEvent{Category: string(tax.CategoryTransfer), FromAddr: payer, ToAddr: f.wallet, Amount: "500", Denom: "uatom"}
	return log, credit
}

// laterLegs is the wallet's legs for withLaterMessages as the indexer
// writes them: the router trade, then the direct swap of the credited ATOM.
func (f authzSwapFixture) laterLegs() []tax.TaxableEvent {
	sw := string(tax.CategorySwap)
	return []tax.TaxableEvent{
		{Category: sw, FromAddr: f.wallet, Amount: "900", Denom: "ibc/AAA"},
		{Category: sw, ToAddr: f.wallet, Amount: "70", Denom: "ibc/BBB"},
		{Category: sw, FromAddr: f.wallet, Amount: "500", Denom: "uatom"},
		{Category: sw, ToAddr: f.wallet, Amount: "70", Denom: "ibc/BBB"},
	}
}

// execBody is a MsgExec whose grantee runs the wallet's router swap, with
// any further inner messages.
func (f authzSwapFixture) execBody(t *testing.T, more ...sdk.Msg) []byte {
	t.Helper()
	grantee := sdk.AccAddress(bytes.Repeat([]byte{4}, 20))
	inner := append([]sdk.Msg{&wasmtypes.MsgExecuteContract{Sender: f.wallet, Contract: f.router, Msg: []byte(`{"swap":{}}`), Funds: sdk.NewCoins(sdk.NewInt64Coin("ibc/AAA", 900))}}, more...)
	exec := authz.NewMsgExec(grantee, inner)
	b, err := exec.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func execRow(body []byte) row {
	r := row{Type: typeURLAuthzExec}
	r.MessageBytes = body
	return r
}

// requireRefused plans one MsgExec and requires the refusal reason, with
// its stored rows left exactly as they were.
func requireRefused(t *testing.T, name string, body []byte, log *txlog.LogMessage, old []tax.TaxableEvent, want error) {
	t.Helper()
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	before := slices.Clone(old)
	got, _, refused := planMessage(codec, execRow(body), log, old)
	if refused != want.Error() {
		t.Errorf("%s: refused %q with %d planned rows, want %q", name, refused, len(got), want)
	}
	if !same(before, old) {
		t.Errorf("%s: stored rows changed", name)
	}
}

// Every message shape a second review showed losing, reordering or
// deleting wallet rows when its legs were rebuilt from the stored log is
// refused whole, and its stored rows are left alone.
func TestAuthzSwapReplayRefusesWithoutBodyOrCompleteLog(t *testing.T) {
	f := newAuthzSwapFixture()
	l, credit := f.withLaterMessages()
	legs := f.laterLegs()

	requireRefused(t, "per-hop rows, no body", nil, f.log, f.perHopRows(), errAuthzSwapNeedsBody)
	requireRefused(t, "truncated", nil, f.log, legs, errAuthzSwapNeedsBody)
	requireRefused(t, "placement", nil, l, append(f.perHopRows()[:4], credit), errAuthzSwapNeedsBody)

	reward := withEvent(l, len(f.log.Events), authzEvent("withdraw_rewards", "amount", "500uatom", "validator", waValidator, "delegator", f.wallet, "authz_msg_index", "1"))
	r := credit
	r.Category, r.FromAddr, r.ValidatorAddress = categoryReward, "", waValidator
	requireRefused(t, "reward", nil, reward, slices.Insert(slices.Clone(legs), 2, r), errAuthzSwapNeedsBody)

	untagged := withEvent(f.log, 2, txlog.LogMessageEvent{Type: "transfer", Attributes: slices.Delete(slices.Clone(f.log.Events[2].Attributes), 3, 4)})
	requireRefused(t, "untagged", nil, untagged, f.perHopRows(), errAuthzSwapNeedsBody)

	onePayment := &txlog.LogMessage{Events: append(slices.Clone(f.log.Events),
		authzEvent("transfer", "sender", f.router, "recipient", f.poolA, "amount", "900ibc/AAA", "authz_msg_index", "0"),
		authzEvent("wasm", "_contract_address", f.poolA, "action", "swap", "ask_asset", "uatom", "offer_amount", "900", "offer_asset", "ibc/AAA", "receiver", f.wallet, "return_amount", "400", "sender", f.router, "authz_msg_index", "0"),
		authzEvent("transfer", "sender", f.poolA, "recipient", f.wallet, "amount", "400uatom", "authz_msg_index", "0"))}
	requireRefused(t, "one payment", nil, onePayment, nil, errAuthzSwapNeedsBody)

	body := f.execBody(t)
	trivial := &txlog.LogMessage{Events: f.log.Events[:1]}
	requireRefused(t, "trivial", body, trivial, legs[:2], errAuthzSwapLogIncomplete)
	requireRefused(t, "trivial, no stored legs left to keep", body, trivial, f.perHopRows(), errAuthzSwapLogIncomplete)
	requireRefused(t, "untagged, with body", body, untagged, f.perHopRows(), errAuthzSwapLogUnassigned)

	full := f.execBody(t,
		&wasmtypes.MsgExecuteContract{Sender: f.wallet, Contract: f.poolB, Msg: []byte(`{"swap":{}}`), Funds: sdk.NewCoins(sdk.NewInt64Coin("uatom", 500))},
		&wasmtypes.MsgExecuteContract{Sender: f.wallet, Contract: f.poolB, Msg: []byte(`{"swap":{}}`), Funds: sdk.NewCoins(sdk.NewInt64Coin("uatom", 500))})
	requireRefused(t, "truncated, with body", full, f.log, legs, errAuthzSwapLogMissesMessage)
}

func withEvent(log *txlog.LogMessage, i int, e txlog.LogMessageEvent) *txlog.LogMessage {
	out := &txlog.LogMessage{Events: slices.Clone(log.Events)}
	out.Events[i] = e
	return out
}

// With its body over a complete log, the router swap replays as the indexer
// classifies it: the wallet disposes the coin it sent, once, and a second
// replay is a no-op.
func TestAuthzSwapReplaysFromBodyOverCompleteLog(t *testing.T) {
	f := newAuthzSwapFixture()
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	r := execRow(f.execBody(t))
	got, fromBody, refused := planMessage(codec, r, f.log, f.perHopRows())
	if refused != "" || !fromBody {
		t.Fatalf("refused %q, from body %t", refused, fromBody)
	}
	f.requireOneTrade(t, got)
	again, _, refused := planMessage(codec, r, f.log, got)
	if refused != "" || !same(got, again) {
		t.Fatalf("second replay refused %q or changed the rows", refused)
	}
}

func TestSkippedByReasonCountsEachReason(t *testing.T) {
	c := map[string]int{}
	for _, sk := range []skip{{1, "a", errAuthzSwapNeedsBody.Error()}, {2, "a", skipNoStoredBody}, {3, "b", errAuthzSwapNeedsBody.Error()}} {
		c[sk.Reason]++
	}
	want := `{"` + errAuthzSwapNeedsBody.Error() + `":2,"no stored body":1}`
	if got := jsonCounts(c); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if got := jsonCounts(nil); got != "{}" {
		t.Fatalf("no skips printed %s, want {}", got)
	}
}
