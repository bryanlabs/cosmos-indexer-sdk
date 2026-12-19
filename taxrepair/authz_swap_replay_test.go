package main

import (
	"bytes"
	"errors"
	"testing"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

type authzSwapFixture struct {
	router, poolA, poolB, wallet string
	log                          *txlog.LogMessage
}

// A bodyless MsgExec holding a two-hop router swap: the wallet pays the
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

// Replaying it rebuilds the legs from the log, so the wallet disposes the
// coin it sent, never the ATOM it never held, and a second replay is a no-op.
func TestAuthzRouterSwapReplayKeepsWalletDisposal(t *testing.T) {
	f := newAuthzSwapFixture()
	got, err := authzFromStoredLog(f.log, f.perHopRows())
	if err != nil {
		t.Fatal(err)
	}
	f.requireOneTrade(t, got)
	again, err := authzFromStoredLog(f.log, got)
	if err != nil {
		t.Fatal(err)
	}
	f.requireOneTrade(t, again)

	// Rows written before contract messages inside a MsgExec were
	// classified at all get the legs too.
	got, err = authzFromStoredLog(f.log, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.requireOneTrade(t, got)
}

// The legs take the place of the first stored leg; the rows around them
// keep their order.
func TestAuthzRouterSwapReplayKeepsOtherRowsInPlace(t *testing.T) {
	f := newAuthzSwapFixture()
	before := tax.TaxableEvent{Category: string(tax.CategoryTransfer), FromAddr: f.wallet, ToAddr: f.router, Amount: "1", Denom: "uatom", RewardTrigger: "withdraw_address"}
	after := tax.TaxableEvent{Category: string(tax.CategorySwap), FromAddr: f.wallet, Amount: "5", Denom: "uatom", RewardTrigger: "vault_deposit", Detail: `{"contract":"x"}`}
	old := append([]tax.TaxableEvent{before}, f.perHopRows()[:4]...)
	old = append(old, after)
	got, err := authzFromStoredLog(f.log, old)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d rows, want 4", len(got))
	}
	if rowKey(got[0]) != rowKey(before) || rowKey(got[3]) != rowKey(after) {
		t.Fatalf("rows around the legs moved: %s, %s", rowKey(got[0]), rowKey(got[3]))
	}
	f.requireOneTrade(t, got[1:3])
}

func withoutEvents(log *txlog.LogMessage, drop func(txlog.LogMessageEvent) bool) *txlog.LogMessage {
	out := &txlog.LogMessage{}
	for _, e := range log.Events {
		if !drop(e) {
			out.Events = append(out.Events, e)
		}
	}
	return out
}

// A MsgExec whose log cannot give its legs back is refused, named by class.
func TestAuthzSwapReplayRefusesUnrebuildableLogs(t *testing.T) {
	f := newAuthzSwapFixture()
	untagged := &txlog.LogMessage{}
	for _, e := range f.log.Events {
		var attrs []txlog.Attribute
		for _, a := range e.Attributes {
			if a.Key != "authz_msg_index" {
				attrs = append(attrs, a)
			}
		}
		untagged.Events = append(untagged.Events, txlog.LogMessageEvent{Type: e.Type, Attributes: attrs})
	}
	lastSwapUntagged := &txlog.LogMessage{Events: append([]txlog.LogMessageEvent(nil), f.log.Events...)}
	last := 0
	for i, e := range lastSwapUntagged.Events {
		if e.Type == "wasm" {
			last = i
		}
	}
	var attrs []txlog.Attribute
	for _, a := range lastSwapUntagged.Events[last].Attributes {
		if a.Key != "authz_msg_index" {
			attrs = append(attrs, a)
		}
	}
	lastSwapUntagged.Events[last] = txlog.LogMessageEvent{Type: "wasm", Attributes: attrs}
	cases := []struct {
		name string
		log  *txlog.LogMessage
		want error
	}{
		{"no inner message index", untagged, tax.ErrAuthzSwapUnsplit},
		{"one swap with no inner message index", lastSwapUntagged, tax.ErrAuthzSwapUnsplit},
		{"no contract message", withoutEvents(f.log, func(e txlog.LogMessageEvent) bool { return e.Type == "execute" }), tax.ErrAuthzSwapOutsideContract},
		{"stored legs with no swap in the log", withoutEvents(f.log, func(e txlog.LogMessageEvent) bool { return e.Type == "wasm" }), errAuthzSwapRowsNotInLog},
	}
	for _, c := range cases {
		_, err := authzFromStoredLog(c.log, f.perHopRows())
		if !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
}

// Rows an indexer with the supplement wrote are left as they are, legs
// included.
func TestAuthzSwapReplayLeavesSupplementedRows(t *testing.T) {
	f := newAuthzSwapFixture()
	old := append(f.perHopRows()[:4], tax.TaxableEvent{Category: string(tax.CategoryProtocolDeposit), FromAddr: f.wallet, ToAddr: f.router, Amount: "1", Denom: "uatom", RewardTrigger: tax.TriggerStreamSubscribe, Detail: `{"contract":"` + f.router + `","stream_id":"4"}`})
	got, err := authzFromStoredLog(f.log, old)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(old) {
		t.Fatalf("got %d rows, want the %d stored", len(got), len(old))
	}
	for i := range old {
		if rowKey(got[i]) != rowKey(old[i]) {
			t.Fatalf("row %d changed: %s", i, rowKey(got[i]))
		}
	}
}

// A bodyless MsgExec whose stored log kept only the generic message event
// still holds two stored swap legs. Its refusal stands: the planner's empty
// replacement for a trivial log would delete them.
func TestAuthzSwapRefusalOutranksTrivialLog(t *testing.T) {
	f := newAuthzSwapFixture()
	log := &txlog.LogMessage{Events: f.log.Events[:1]}
	if !trivialLog(log) {
		t.Fatal("fixture log is not trivial")
	}
	r := row{Type: "/cosmos.authz.v1beta1.MsgExec"}
	expected, _, refused := planMessage(nil, r, log, f.perHopRows()[:4])
	if refused == "" {
		t.Fatalf("planned %d rows over 2 stored legs, want a refusal", len(expected))
	}
	if refused != errAuthzSwapRowsNotInLog.Error() {
		t.Fatalf("refused for %q, want %q", refused, errAuthzSwapRowsNotInLog)
	}
}

func TestSkippedByReasonCountsEachReason(t *testing.T) {
	c := map[string]int{}
	for _, sk := range []skip{{1, "a", errAuthzSwapRowsNotInLog.Error()}, {2, "a", skipNoStoredBody}, {3, "b", errAuthzSwapRowsNotInLog.Error()}} {
		c[sk.Reason]++
	}
	want := `{"no stored body":1,"` + errAuthzSwapRowsNotInLog.Error() + `":2}`
	if got := jsonCounts(c); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if got := jsonCounts(nil); got != "{}" {
		t.Fatalf("no skips printed %s, want {}", got)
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

// Each inner message's legs take the place of its own stored legs, so the
// credit that funds a later swap stays ahead of it.
func TestAuthzSwapReplayKeepsEachMessagesLegsInPlace(t *testing.T) {
	f := newAuthzSwapFixture()
	log, credit := f.withLaterMessages()
	sw := string(tax.CategorySwap)
	later := []tax.TaxableEvent{
		{Category: sw, FromAddr: f.wallet, Amount: "500", Denom: "uatom"},
		{Category: sw, ToAddr: f.wallet, Amount: "70", Denom: "ibc/BBB"},
	}
	old := append(append(f.perHopRows()[:4], credit), later...)
	got, err := authzFromStoredLog(log, old)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d rows, want 5", len(got))
	}
	f.requireOneTrade(t, got[:2])
	for i, want := range append([]tax.TaxableEvent{credit}, later...) {
		if rowKey(got[2+i]) != rowKey(want) {
			t.Fatalf("row %d: got %s, want %s", 2+i, rowKey(got[2+i]), rowKey(want))
		}
	}
	again, err := authzFromStoredLog(log, got)
	if err != nil {
		t.Fatal(err)
	}
	if !same(got, again) {
		t.Fatal("a second replay changed the rows")
	}
}

// Where the stored rows do not show which run of legs is whose, the message
// is refused rather than given legs in a guessed place.
func TestAuthzSwapReplayRefusesUnplacedLegs(t *testing.T) {
	f := newAuthzSwapFixture()
	log, credit := f.withLaterMessages()
	sw := string(tax.CategorySwap)
	later := []tax.TaxableEvent{
		{Category: sw, FromAddr: f.wallet, Amount: "500", Denom: "uatom"},
		{Category: sw, ToAddr: f.wallet, Amount: "70", Denom: "ibc/BBB"},
	}
	hops := f.perHopRows()[:4]
	cases := []struct {
		name string
		log  *txlog.LogMessage
		old  []tax.TaxableEvent
	}{
		{"no stored legs beside a kept row", log, []tax.TaxableEvent{credit}},
		{"more runs than swap messages", f.log, append(append(append([]tax.TaxableEvent(nil), hops[:2]...), credit), hops[2:]...)},
		{"runs in another message's order", log, append(append(append([]tax.TaxableEvent(nil), later...), credit), hops...)},
	}
	for _, c := range cases {
		_, err := authzFromStoredLog(c.log, c.old)
		if !errors.Is(err, errAuthzSwapLegsUnplaced) {
			t.Errorf("%s: got %v, want %v", c.name, err, errAuthzSwapLegsUnplaced)
		}
		var refusal storedRowsRefusal
		if !errors.As(err, &refusal) {
			t.Errorf("%s: a trivial log could override %v", c.name, err)
		}
	}
}
