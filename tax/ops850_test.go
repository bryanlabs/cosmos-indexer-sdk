package tax

import (
	"testing"

	indexerTxTypes "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
)

const (
	swapRouter = "cosmos1routercontractxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	swapPoolA  = "cosmos1poolacontractxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	swapPoolB  = "cosmos1poolbcontractxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	swapIBCA   = "ibc/AAA"
	swapIBCB   = "ibc/BBB"
)

func swapEv(pool, sender, receiver, offer, offerAmount, ask, returnAmount string) indexerTxTypes.LogMessageEvent {
	return ev(eventWasm,
		[2]string{attributeContractAddress, pool},
		[2]string{attributeAction, string(CategorySwap)},
		[2]string{"ask_asset", ask},
		[2]string{"offer_amount", offerAmount},
		[2]string{"offer_asset", offer},
		[2]string{attributeReceiver, receiver},
		[2]string{"return_amount", returnAmount},
		[2]string{attributeSender, sender},
	)
}

func wantSwapLegs(t *testing.T, out []TaxableEvent, want ...TaxableEvent) {
	t.Helper()
	if len(out) != len(want) {
		t.Fatalf("want %d swap legs, got %d: %+v", len(want), len(out), out)
	}
	for i := range want {
		w := want[i]
		w.Category = string(CategorySwap)
		if got := summary(out[i : i+1]); got != summary([]TaxableEvent{w}) {
			t.Fatalf("leg %d: want %+v, got %s", i, w, got)
		}
	}
}

// The stored log of a two-hop router swap at cosmoshub-4 height 30789913: the
// wallet pays the router an IBC token, the router swaps it for ATOM, then
// offers that ATOM for another IBC token paid to the wallet. The wallet never
// held the ATOM, so it disposes only the token it sent and acquires only the
// token it received.
func TestRouterMultiHopSwapFixtureChargesNoIntermediateATOM(t *testing.T) {
	out := replayFixture(t, "wasm-router-multihop-swap")
	typ, log := protocolFixture(t, "wasm-router-multihop-swap")
	if typ != typeURLExecuteContract {
		t.Fatalf("fixture type %s", typ)
	}
	wallet := messageSender(log)
	var legs []TaxableEvent
	for _, e := range out {
		if e.FromAddr == wallet && e.Denom == fixtureNativeDenom {
			t.Fatalf("wallet charged ATOM it never held: %+v", e)
		}
		if e.Category != string(CategorySwap) {
			t.Fatalf("only the two swap legs should remain, got %+v", e)
		}
		legs = append(legs, e)
	}
	ibcA := "ibc/0F8D3C0F081E126A4E275703DA67165DA5353C81F45E945140D0F961B9F7692A"
	ibcB := "ibc/985E70DE9FDED9F0772CF561D3779903F49D5293C214EA2C5B1370D9B78C4D7B"
	wantSwapLegs(t, legs,
		TaxableEvent{FromAddr: wallet, Amount: "4607399436", Denom: ibcA},
		TaxableEvent{ToAddr: wallet, Amount: "1642122846", Denom: ibcB},
	)
}

// A wallet trading with the pool directly keeps the two legs it always had.
func TestSingleHopSwapUnchanged(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(del, swapPoolA, "330000uatom"),
		swapEv(swapPoolA, del, del, fixtureNativeDenom, "330000", swapIBCA, "15362"),
		transferEv(swapPoolA, del, "15362"+swapIBCA),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: del, Amount: "330000", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: del, Amount: "15362", Denom: swapIBCA},
	)
}

// One hop through a router the wallet paid: the router is the pool's sender,
// but the coin it offered was the wallet's.
func TestSingleHopRouterSwapOwnedBySigner(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(del, swapRouter, "330000uatom"),
		transferEv(swapRouter, swapPoolA, "330000uatom"),
		swapEv(swapPoolA, swapRouter, del, fixtureNativeDenom, "330000", swapIBCA, "15362"),
		transferEv(swapPoolA, del, "15362"+swapIBCA),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: del, Amount: "330000", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: del, Amount: "15362", Denom: swapIBCA},
	)
}

// The wallet is the first hop's sender and the last hop's receiver, with the
// router holding the coin in between: one trade of the coin sent for the coin
// received.
func TestRouterSwapWalletSendsAndReceives(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(del, swapPoolA, "900"+swapIBCA),
		swapEv(swapPoolA, del, swapRouter, swapIBCA, "900", fixtureNativeDenom, "500"),
		transferEv(swapPoolA, swapRouter, "500uatom"),
		transferEv(swapRouter, swapPoolB, "500uatom"),
		swapEv(swapPoolB, swapRouter, del, fixtureNativeDenom, "500", swapIBCB, "70"),
		transferEv(swapPoolB, del, "70"+swapIBCB),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: del, Amount: "900", Denom: swapIBCA},
		TaxableEvent{ToAddr: del, Amount: "70", Denom: swapIBCB},
	)
}

// Hops whose coin in between the wallet itself received are two trades the
// wallet made, not a router's, and keep their own legs.
func TestSwapHopsThroughTheWalletStaySeparate(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		swapEv(swapPoolA, del, del, swapIBCA, "900", fixtureNativeDenom, "500"),
		swapEv(swapPoolB, del, del, fixtureNativeDenom, "500", swapIBCB, "70"),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: del, Amount: "900", Denom: swapIBCA},
		TaxableEvent{ToAddr: del, Amount: "500", Denom: fixtureNativeDenom},
		TaxableEvent{FromAddr: del, Amount: "500", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: del, Amount: "70", Denom: swapIBCB},
	)
}

// A swap paid to someone else: the signer disposes, the receiver acquires.
func TestSwapToAnotherReceiver(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		swapEv(swapPoolA, del, other, fixtureNativeDenom, "500", swapIBCA, "70"),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: del, Amount: "500", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: other, Amount: "70", Denom: swapIBCA},
	)
}
