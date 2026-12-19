package tax

import (
	"bytes"
	"math/rand"
	"strconv"
	"testing"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	indexerTxTypes "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/cosmos/cosmos-sdk/x/authz"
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
		t.Fatalf("want %d swap legs, got %d:\n%s", len(want), len(out), summary(out))
	}
	for i := range want {
		w := want[i]
		w.Category = string(CategorySwap)
		if got := summary(out[i : i+1]); got != summary([]TaxableEvent{w}) {
			t.Fatalf("leg %d: want %s, got %s", i, summary([]TaxableEvent{w}), got)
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

// Offer assets that are not valid SDK denoms, such as a pool's LP label or a
// CW20 contract address, never stop the parser.
func TestRouterSwapOddOfferAssets(t *testing.T) {
	for _, asset := range []string{"LP", "x", "1abc", "ibc/", "a b", "", swapRouter} {
		log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
			transferEv(del, swapRouter, "330000uatom"),
			swapEv(swapPoolA, swapRouter, swapRouter, asset, "330000", swapIBCA, "15362"),
			swapEv(swapPoolB, swapRouter, del, swapIBCA, "15362", asset, "not-a-number"),
			swapEv(swapPoolB, swapRouter, del, swapIBCA, "-1", asset, "5"),
		}}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("offer asset %q panics: %v", asset, r)
				}
			}()
			swapEvents(log, del)
		}()
	}
}

// Two router hops whose amounts do not join are not shown to be one trade:
// the signer still owns the hop it paid for, and the next hop keeps its
// receiver as owner, as before hops were collapsed.
func TestRouterHopsWithUnjoinedAmountsStaySeparate(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(del, swapRouter, "900"+swapIBCA),
		swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "900", fixtureNativeDenom, "600"),
		swapEv(swapPoolB, swapRouter, del, fixtureNativeDenom, "500", swapIBCB, "70"),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: del, Amount: "900", Denom: swapIBCA},
		TaxableEvent{ToAddr: swapRouter, Amount: "600", Denom: fixtureNativeDenom},
		TaxableEvent{FromAddr: del, Amount: "500", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: del, Amount: "70", Denom: swapIBCB},
	)
}

// A router paid less than it offered was funded by more than the signer, so
// the rows stay as they were before the sender was read.
func TestRouterSwapUnderpaidBySignerKeepsReceiver(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(del, swapRouter, "1"+swapIBCA),
		swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "900", fixtureNativeDenom, "500"),
		swapEv(swapPoolB, swapRouter, other, fixtureNativeDenom, "500", swapIBCB, "70"),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: swapRouter, Amount: "900", Denom: swapIBCA},
		TaxableEvent{ToAddr: swapRouter, Amount: "500", Denom: fixtureNativeDenom},
		TaxableEvent{FromAddr: other, Amount: "500", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: other, Amount: "70", Denom: swapIBCB},
	)
}

// One payment to a router owns no more trades than it paid for: the signer
// paid 100 once, so of two unchained swaps of 100 for other receivers it owns
// the first, and the second keeps its receiver as owner.
func TestRouterPaymentOwnsNoMoreThanItPaid(t *testing.T) {
	second := "cosmos1secondreceiverxxxxxxxxxxxxxxxxxxxxxxxxx"
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(del, swapRouter, "100uatom"),
		transferEv(swapRouter, swapPoolA, "100uatom"),
		swapEv(swapPoolA, swapRouter, other, fixtureNativeDenom, "100", swapIBCA, "10"),
		transferEv(swapPoolA, other, "10"+swapIBCA),
		transferEv(swapRouter, swapPoolB, "100uatom"),
		swapEv(swapPoolB, swapRouter, second, fixtureNativeDenom, "100", swapIBCB, "20"),
		transferEv(swapPoolB, second, "20"+swapIBCB),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: del, Amount: "100", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: other, Amount: "10", Denom: swapIBCA},
		TaxableEvent{FromAddr: second, Amount: "100", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: second, Amount: "20", Denom: swapIBCB},
	)

	// From the log alone: one payment of 900 and two router trades of 900
	// back to the payer. The first is the payer's; the second is not shown
	// to be, so its hops keep their receivers.
	log = &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(other, swapRouter, "900"+swapIBCA),
		swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "900", fixtureNativeDenom, "500"),
		swapEv(swapPoolB, swapRouter, other, fixtureNativeDenom, "500", swapIBCB, "70"),
		swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "900", fixtureNativeDenom, "400"),
		swapEv(swapPoolB, swapRouter, other, fixtureNativeDenom, "400", swapIBCB, "60"),
	}}
	wantSwapLegs(t, swapEvents(log, ""),
		TaxableEvent{FromAddr: other, Amount: "900", Denom: swapIBCA},
		TaxableEvent{ToAddr: other, Amount: "70", Denom: swapIBCB},
		TaxableEvent{FromAddr: swapRouter, Amount: "900", Denom: swapIBCA},
		TaxableEvent{ToAddr: swapRouter, Amount: "400", Denom: fixtureNativeDenom},
		TaxableEvent{FromAddr: other, Amount: "400", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: other, Amount: "60", Denom: swapIBCB},
	)
}

// A payment a router splits across routes that add up to it owns every
// route, as before payments were used up.
func TestRouterSplitRoutesStayWithThePayer(t *testing.T) {
	second := "cosmos1secondreceiverxxxxxxxxxxxxxxxxxxxxxxxxx"
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(del, swapRouter, "100uatom"),
		transferEv(swapRouter, swapPoolA, "60uatom"),
		swapEv(swapPoolA, swapRouter, other, fixtureNativeDenom, "60", swapIBCA, "6"),
		transferEv(swapRouter, swapPoolB, "40uatom"),
		swapEv(swapPoolB, swapRouter, second, fixtureNativeDenom, "40", swapIBCB, "8"),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: del, Amount: "60", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: other, Amount: "6", Denom: swapIBCA},
		TaxableEvent{FromAddr: del, Amount: "40", Denom: fixtureNativeDenom},
		TaxableEvent{ToAddr: second, Amount: "8", Denom: swapIBCB},
	)

	log = &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(other, swapRouter, "900"+swapIBCA),
		swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "500", fixtureNativeDenom, "300"),
		swapEv(swapPoolB, swapRouter, other, fixtureNativeDenom, "300", swapIBCB, "40"),
		swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "400", fixtureNativeDenom, "200"),
		swapEv(swapPoolB, swapRouter, other, fixtureNativeDenom, "200", swapIBCB, "30"),
	}}
	wantSwapLegs(t, swapEvents(log, ""),
		TaxableEvent{FromAddr: other, Amount: "500", Denom: swapIBCA},
		TaxableEvent{ToAddr: other, Amount: "40", Denom: swapIBCB},
		TaxableEvent{FromAddr: other, Amount: "400", Denom: swapIBCA},
		TaxableEvent{ToAddr: other, Amount: "30", Denom: swapIBCB},
	)
}

// A router funded with a CW20 send moves no bank coins to the router, so
// nothing in the log shows whose coin it offered: the receiver keeps the
// disposal, as before the sender was read, and never the router.
func TestCW20FundedRouterSwapKeepsReceiver(t *testing.T) {
	cw20 := "cosmos1cw20tokenxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		swapEv(swapPoolA, swapRouter, other, cw20, "330000", swapIBCA, "15362"),
		transferEv(swapPoolA, other, "15362"+swapIBCA),
	}}
	wantSwapLegs(t, swapEvents(log, del),
		TaxableEvent{FromAddr: other, Amount: "330000", Denom: cw20},
		TaxableEvent{ToAddr: other, Amount: "15362", Denom: swapIBCA},
	)
}

// A router swap inside a MsgExec, with the execute event of each contract a
// real log carries. The indexer and the repair give the supplement only the
// stored log, so the swap's owner must come from the log alone; otherwise
// the granter's payment to the router is booked again as a fallback
// transfer.
func TestAuthzRouterSwapBooksTheGranterOnce(t *testing.T) {
	granter, err := bech32.ConvertAndEncode("cosmos", bytes.Repeat([]byte{7}, 20))
	if err != nil {
		t.Fatal(err)
	}
	grantee, err := bech32.ConvertAndEncode("cosmos", bytes.Repeat([]byte{9}, 20))
	if err != nil {
		t.Fatal(err)
	}
	execute := func(contract string) indexerTxTypes.LogMessageEvent {
		return ev("execute", [2]string{attributeContractAddress, contract})
	}
	for _, hops := range [][]indexerTxTypes.LogMessageEvent{
		{
			execute(swapRouter),
			transferEv(granter, swapRouter, "330000uatom"),
			transferEv(swapRouter, swapPoolA, "330000uatom"),
			execute(swapPoolA),
			swapEv(swapPoolA, swapRouter, granter, fixtureNativeDenom, "330000", swapIBCA, "15362"),
			transferEv(swapPoolA, granter, "15362"+swapIBCA),
		},
		{
			execute(swapRouter),
			transferEv(granter, swapRouter, "900"+swapIBCA),
			transferEv(swapRouter, swapPoolA, "900"+swapIBCA),
			execute(swapPoolA),
			swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "900", fixtureNativeDenom, "500"),
			transferEv(swapPoolA, swapRouter, "500uatom"),
			transferEv(swapRouter, swapPoolB, "500uatom"),
			execute(swapPoolB),
			swapEv(swapPoolB, swapRouter, granter, fixtureNativeDenom, "500", swapIBCB, "70"),
			transferEv(swapPoolB, granter, "70"+swapIBCB),
		},
	} {
		log := authzRouterLog(hops)
		out := parseAuthzRouterSwap(t, granter, grantee, log)
		for _, e := range out {
			if e.Category != string(CategorySwap) {
				t.Fatalf("authz router swap books more than its two legs: %s", summary(out))
			}
		}
		if extra := AuthzWasmSupplementForLog(log); len(extra) != 0 {
			t.Fatalf("repair supplement adds rows: %s", summary(extra))
		}
		if len(out) != 2 || out[0].FromAddr != granter || out[1].ToAddr != granter {
			t.Fatalf("authz router swap rows wrong: %s", summary(out))
		}
	}

	// A payment to the router that no swap explains: the indexer and the
	// repair each book it once, as a bank fallback, so the fixtures above
	// show the supplement ran and found nothing to add.
	log := authzRouterLog([]indexerTxTypes.LogMessageEvent{execute(swapRouter), transferEv(granter, swapRouter, "330000uatom")})
	out := parseAuthzRouterSwap(t, granter, grantee, log)
	extra := AuthzWasmSupplementForLog(log)
	if len(out) != 1 || len(extra) != 1 || summary(out) != summary(extra) {
		t.Fatalf("unexplained payment: indexer\n%s\nrepair\n%s", summary(out), summary(extra))
	}
	if supplement, fallback := SupplementRow(out[0]); !supplement || !fallback || out[0].FromAddr != granter || out[0].Amount != "330000" {
		t.Fatalf("unexplained payment is not the granter's bank fallback: %s", summary(out))
	}
}

func authzRouterLog(events []indexerTxTypes.LogMessageEvent) *indexerTxTypes.LogMessage {
	log := &indexerTxTypes.LogMessage{}
	for _, e := range events {
		e.Attributes = append(e.Attributes, indexerTxTypes.Attribute{Key: attributeAuthzMsgIndex, Value: "0"})
		log.Events = append(log.Events, e)
	}
	return log
}

func parseAuthzRouterSwap(t *testing.T, granter, grantee string, log *indexerTxTypes.LogMessage) []TaxableEvent {
	t.Helper()
	inner, err := codectypes.NewAnyWithValue(&wasmtypes.MsgExecuteContract{Sender: granter, Contract: swapRouter})
	if err != nil {
		t.Fatal(err)
	}
	return parseFixtureMsg(t, &authz.MsgExec{Grantee: grantee, Msgs: []*codectypes.Any{inner}}, log)
}

// A single-hop trade back to the payer uses its payment up as a router
// trade does, so a later router trade cannot claim the same 900 again.
func TestSingleHopTradeUsesUpItsPayment(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		transferEv(other, swapRouter, "900"+swapIBCA),
		swapEv(swapPoolA, swapRouter, other, swapIBCA, "900", fixtureNativeDenom, "500"),
		swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "900", fixtureNativeDenom, "400"),
		swapEv(swapPoolB, swapRouter, other, fixtureNativeDenom, "400", swapIBCB, "60"),
	}}
	want := []TaxableEvent{
		{FromAddr: other, Amount: "900", Denom: swapIBCA},
		{ToAddr: other, Amount: "500", Denom: fixtureNativeDenom},
		{FromAddr: swapRouter, Amount: "900", Denom: swapIBCA},
		{ToAddr: swapRouter, Amount: "400", Denom: fixtureNativeDenom},
		{FromAddr: other, Amount: "400", Denom: fixtureNativeDenom},
		{ToAddr: other, Amount: "60", Denom: swapIBCB},
	}
	wantSwapLegs(t, swapEvents(log, ""), want...)
	wantSwapLegs(t, swapEvents(log, other), want...)
}

// One payment of 900, a router trade that uses all of it, then a single hop
// offering another 900 back to the payer: the payer disposes 900 once,
// whichever trade comes first, with or without the signer. The uncovered
// hop's disposal is the router's; the payer keeps its acquisition.
func TestExhaustedPaymentOwnsNoFurtherTrade(t *testing.T) {
	pay := transferEv(other, swapRouter, "900"+swapIBCA)
	router := []indexerTxTypes.LogMessageEvent{
		swapEv(swapPoolA, swapRouter, swapRouter, swapIBCA, "900", fixtureNativeDenom, "400"),
		swapEv(swapPoolB, swapRouter, other, fixtureNativeDenom, "400", swapIBCB, "60"),
	}
	single := swapEv(swapPoolA, swapRouter, other, swapIBCA, "900", fixtureNativeDenom, "500")
	routerLegs := []TaxableEvent{
		{FromAddr: other, Amount: "900", Denom: swapIBCA},
		{ToAddr: other, Amount: "60", Denom: swapIBCB},
	}
	for _, signer := range []string{"", other} {
		log := &indexerTxTypes.LogMessage{Events: append([]indexerTxTypes.LogMessageEvent{pay}, append(router, single)...)}
		wantSwapLegs(t, swapEvents(log, signer), append(routerLegs,
			TaxableEvent{FromAddr: swapRouter, Amount: "900", Denom: swapIBCA},
			TaxableEvent{ToAddr: other, Amount: "500", Denom: fixtureNativeDenom},
		)...)
		log = &indexerTxTypes.LogMessage{Events: append([]indexerTxTypes.LogMessageEvent{pay, single}, router...)}
		wantSwapLegs(t, swapEvents(log, signer),
			TaxableEvent{FromAddr: other, Amount: "900", Denom: swapIBCA},
			TaxableEvent{ToAddr: other, Amount: "500", Denom: fixtureNativeDenom},
			TaxableEvent{FromAddr: swapRouter, Amount: "900", Denom: swapIBCA},
			TaxableEvent{ToAddr: swapRouter, Amount: "400", Denom: fixtureNativeDenom},
			TaxableEvent{FromAddr: other, Amount: "400", Denom: fixtureNativeDenom},
			TaxableEvent{ToAddr: other, Amount: "60", Denom: swapIBCB},
		)
	}
}

// For generated runs of one to four independent router trades with random
// offers and one or two bank payments to the router, with no signer, the
// payer as signer, or a signer that paid nothing: no payer disposes more of
// a coin than it paid the router, every acquisition stays with its
// receiver, and a trade no payment funded is owned as it was before the
// budget, by a paying signer or else its receiver.
func TestPaymentBudgetHoldsForEveryOrder(t *testing.T) {
	const stranger = "cosmos1strangeraddrxxxxxxxxxxxxxxxxxxxxxxx"
	rng := rand.New(rand.NewSource(850))
	wallets := []string{other, del}
	for run := 0; run < 4000; run++ {
		var events []indexerTxTypes.LogMessageEvent
		paid := map[string]int64{}
		for range 1 + rng.Intn(2) {
			payer, amount := wallets[rng.Intn(2)], 1+rng.Int63n(300)
			paid[payer] += amount
			events = append(events, transferEv(payer, swapRouter, strconv.FormatInt(amount, 10)+fixtureNativeDenom))
		}
		type trade struct{ receiver, denom string }
		var trades []trade
		for range 1 + rng.Intn(4) {
			tr := trade{wallets[rng.Intn(2)], fixtureNativeDenom}
			if rng.Intn(4) == 0 {
				tr.denom = "ufoo"
			}
			trades = append(trades, tr)
			offer := strconv.FormatInt(1+rng.Int63n(300), 10)
			events = append(events,
				transferEv(swapRouter, swapPoolA, offer+tr.denom),
				swapEv(swapPoolA, swapRouter, tr.receiver, tr.denom, offer, swapIBCA, "10"),
				transferEv(swapPoolA, tr.receiver, "10"+swapIBCA))
		}
		log := &indexerTxTypes.LogMessage{Events: events}
		for _, signer := range []string{"", other, stranger} {
			out := swapEvents(log, signer)
			if len(out) != 2*len(trades) {
				t.Fatalf("run %d signer %q: %d legs for %d trades", run, signer, len(out), len(trades))
			}
			spent := map[string]int64{}
			for i, tr := range trades {
				d, a := out[2*i], out[2*i+1]
				if a.ToAddr != tr.receiver {
					t.Fatalf("run %d signer %q trade %d: acquisition moved to %s", run, signer, i, a.ToAddr)
				}
				if tr.denom == fixtureNativeDenom {
					n, _ := strconv.ParseInt(d.Amount, 10, 64)
					spent[d.FromAddr] += n
					continue
				}
				if d.FromAddr != tr.receiver {
					t.Fatalf("run %d signer %q trade %d: unfunded disposal moved to %s", run, signer, i, d.FromAddr)
				}
			}
			for _, w := range wallets {
				if paid[w] > 0 && spent[w] > paid[w] {
					t.Fatalf("run %d signer %q: %s paid %d and disposes %d\n%s", run, signer, w, paid[w], spent[w], summary(out))
				}
			}
			if spent[stranger] != 0 {
				t.Fatalf("run %d: a signer that paid nothing disposes %d", run, spent[stranger])
			}
		}
	}
}
