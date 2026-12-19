package main

import (
	"bytes"
	"slices"
	"testing"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"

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

// requireRefused plans one MsgExec, with its body and without, and requires
// the swap refusal with its stored rows left exactly as they were.
func requireRefused(t *testing.T, name string, body []byte, log *txlog.LogMessage, old []tax.TaxableEvent) {
	t.Helper()
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{nil, body} {
		before := slices.Clone(old)
		got, _, refused := planMessage(codec, execRow(b), log, old)
		if refused != errAuthzSwapNotReplayed.Error() {
			t.Errorf("%s, body %t: refused %q with %d planned rows, want %q", name, b != nil, refused, len(got), errAuthzSwapNotReplayed)
		}
		if !same(before, old) {
			t.Errorf("%s, body %t: stored rows changed", name, b != nil)
		}
	}
}

// indexed is what the indexer writes for a MsgExec body over its full log.
func indexed(t *testing.T, body []byte, log *txlog.LogMessage) []tax.TaxableEvent {
	t.Helper()
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	var msg sdk.Msg
	if err := codec.UnpackAny(&codectypes.Any{TypeUrl: typeURLAuthzExec, Value: body}, &msg); err != nil {
		t.Fatal(err)
	}
	rows, err := parse(msg, log)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// Every message shape three reviews showed losing, re-owning, reordering
// or deleting wallet rows on replay is refused whole, body or no body, and
// its stored rows are left alone.
func TestAuthzSwapIsNeverReplayedFromStoredLog(t *testing.T) {
	f := newAuthzSwapFixture()
	l, credit := f.withLaterMessages()
	legs := f.laterLegs()
	body := f.execBody(t)

	requireRefused(t, "per-hop rows", body, f.log, f.perHopRows())
	requireRefused(t, "truncated", body, f.log, legs)
	requireRefused(t, "placement", body, l, append(f.perHopRows()[:4], credit))

	reward := withEvent(l, len(f.log.Events), authzEvent("withdraw_rewards", "amount", "500uatom", "validator", waValidator, "delegator", f.wallet, "authz_msg_index", "1"))
	r := credit
	r.Category, r.FromAddr, r.ValidatorAddress = categoryReward, "", waValidator
	requireRefused(t, "reward", body, reward, slices.Insert(slices.Clone(legs), 2, r))

	untagged := withEvent(f.log, 2, txlog.LogMessageEvent{Type: "transfer", Attributes: slices.Delete(slices.Clone(f.log.Events[2].Attributes), 3, 4)})
	requireRefused(t, "untagged", body, untagged, f.perHopRows())

	onePayment := &txlog.LogMessage{Events: append(slices.Clone(f.log.Events),
		authzEvent("transfer", "sender", f.router, "recipient", f.poolA, "amount", "900ibc/AAA", "authz_msg_index", "0"),
		authzEvent("wasm", "_contract_address", f.poolA, "action", "swap", "ask_asset", "uatom", "offer_amount", "900", "offer_asset", "ibc/AAA", "receiver", f.wallet, "return_amount", "400", "sender", f.router, "authz_msg_index", "0"),
		authzEvent("transfer", "sender", f.poolA, "recipient", f.wallet, "amount", "400uatom", "authz_msg_index", "0"))}
	requireRefused(t, "one payment", body, onePayment, nil)

	trivial := &txlog.LogMessage{Events: f.log.Events[:1]}
	requireRefused(t, "trivial", body, trivial, legs[:2])

	es := f.log.Events
	full := &txlog.LogMessage{Events: es}
	requireRefused(t, "first hop", body, &txlog.LogMessage{Events: es[:7]}, indexed(t, body, full))
	requireRefused(t, "no payment", body, &txlog.LogMessage{Events: slices.Delete(slices.Clone(es), 2, 3)}, indexed(t, body, full))
	paidBack := &txlog.LogMessage{Events: append(slices.Clone(es), authzEvent("transfer", "sender", f.router, "recipient", f.wallet, "amount", "25uatom", "authz_msg_index", "0"))}
	requireRefused(t, "lost credit", body, full, indexed(t, body, paidBack))

	var tail []txlog.LogMessageEvent
	for _, e := range l.Events[12:] {
		e.Attributes = slices.Clone(e.Attributes)
		for i, a := range e.Attributes {
			if a.Key == "authz_msg_index" {
				e.Attributes[i].Value = "1"
			}
		}
		tail = append(tail, e)
	}
	two := f.execBody(t, &wasmtypes.MsgExecuteContract{Sender: f.wallet, Contract: f.poolB, Msg: []byte(`{"swap":{}}`), Funds: sdk.NewCoins(sdk.NewInt64Coin("uatom", 500))})
	requireRefused(t, "execute only", two, &txlog.LogMessage{Events: slices.Concat(es, tail[:1])}, indexed(t, two, &txlog.LogMessage{Events: slices.Concat(es, tail)}))
}

func withEvent(log *txlog.LogMessage, i int, e txlog.LogMessageEvent) *txlog.LogMessage {
	out := &txlog.LogMessage{Events: slices.Clone(log.Events)}
	out.Events[i] = e
	return out
}

// A MsgExec with no swap in its stored rows or its log replays as before:
// from its body, and without one its rows are kept.
func TestAuthzWithoutSwapStillReplays(t *testing.T) {
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	grantee := sdk.AccAddress(bytes.Repeat([]byte{4}, 20))
	wallet := sdk.AccAddress(bytes.Repeat([]byte{9}, 20)).String()
	payee := sdk.AccAddress(bytes.Repeat([]byte{8}, 20)).String()
	exec := authz.NewMsgExec(grantee, []sdk.Msg{&banktypes.MsgSend{FromAddress: wallet, ToAddress: payee, Amount: sdk.NewCoins(sdk.NewInt64Coin("uatom", 5))}})
	body, err := exec.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	log := &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		authzEvent("message", "action", typeURLAuthzExec, "msg_index", "0"),
		authzEvent("transfer", "sender", wallet, "recipient", payee, "amount", "5uatom", "authz_msg_index", "0", "msg_index", "0"),
	}}
	got, fromBody, refused := planMessage(codec, execRow(body), log, nil)
	if refused != "" || !fromBody || len(got) == 0 {
		t.Fatalf("bodied send refused %q, from body %t, %d rows", refused, fromBody, len(got))
	}
	again, _, refused := planMessage(codec, execRow(body), log, got)
	if refused != "" || !same(got, again) {
		t.Fatalf("second replay refused %q or changed the rows", refused)
	}
	kept, _, refused := planMessage(codec, execRow(nil), log, got)
	if refused != "" || !same(got, kept) {
		t.Fatalf("bodyless send refused %q or changed the rows", refused)
	}
}

func TestSkippedByReasonCountsEachReason(t *testing.T) {
	c := map[string]int{}
	for _, sk := range []skip{{1, "a", errAuthzSwapNotReplayed.Error()}, {2, "a", skipNoStoredBody}, {3, "b", errAuthzSwapNotReplayed.Error()}} {
		c[sk.Reason]++
	}
	want := `{"` + errAuthzSwapNotReplayed.Error() + `":2,"no stored body":1}`
	if got := jsonCounts(c); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if got := jsonCounts(nil); got != "{}" {
		t.Fatalf("no skips printed %s, want {}", got)
	}
}
