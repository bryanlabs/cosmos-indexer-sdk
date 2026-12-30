package taxapi

import (
	"testing"
	"time"

	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

// doubtFixture has one entry per validator, created at 100, visited empty at
// 200, with the given settlement evidence added.
func doubtFixture(amounts map[string]string, extra ...ledgerEvent) ledgerInput {
	in := unbondFixture(true)
	start := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	due := start.Add(flowUnbondingPeriod)
	history := []ledgerEvent{{Type: "before_maturity", Height: 199, Time: due.Add(-time.Minute)}}
	for v, n := range amounts {
		history = append(history,
			ledgerEvent{Height: 100, Time: start, Type: "unbond", heldPrincipal: n, Attrs: []ledgerAttr{{"delegator", in.Address}, {"validator", v}, {"amount", n}, {"completion_time", due.Format(time.RFC3339Nano)}}},
			ledgerEvent{Height: 200, Time: due.Add(time.Second), Type: "complete_unbonding", Attrs: []ledgerAttr{{"delegator", in.Address}, {"validator", v}, {"amount", ""}}})
	}
	in.Anchor.Height = 1000
	in.Anchor.Unbonding = nil
	in.Events = []ledgerEvent{{Height: 1000, Type: "settlement_history", settlement: append(history, extra...)}}
	return in
}

func doubtRelease(in ledgerInput, h int64, v, n string) ledgerEvent {
	return ledgerEvent{Height: h, Type: "delayed_unbonding", Attrs: []ledgerAttr{{"delegator", in.Address}, {"validator", v}, {"amount", n}}}
}

// Two validators held at once leave a payment without a name. Its amount
// gives it one when only one entry fits.
func TestDoubtAttributesReleaseByAmount(t *testing.T) {
	in := doubtFixture(map[string]string{ledgerTestVal: "70uatom", ledgerTestVal2: "30uatom"})
	h := in.Events[0].settlement
	in.Events[0].settlement = append(h, doubtRelease(in, 300, "", "30uatom"), doubtRelease(in, 310, "", "70uatom"))
	for at, want := range map[int64][2]int64{99: {0, 0}, 100: {70, 30}, 299: {70, 30}, 300: {70, 0}, 309: {70, 0}, 310: {0, 0}} {
		got, err := settlementAt(in, at)
		if err != nil {
			t.Fatalf("height %d: %v", at, err)
		}
		if got.exact[ledgerTestVal].Int64() != want[0] || got.exact[ledgerTestVal2].Int64() != want[1] {
			t.Fatalf("height %d: %v", at, got.exact)
		}
	}
}

// Equal entries cannot be told apart, so only the days either could have been
// open are refused.
func TestDoubtRefusesOnlyItsOwnDays(t *testing.T) {
	in := doubtFixture(map[string]string{ledgerTestVal: "50uatom", ledgerTestVal2: "50uatom"})
	h := in.Events[0].settlement
	in.Events[0].settlement = append(h, doubtRelease(in, 300, "", "50uatom"), doubtRelease(in, 310, "", "50uatom"))
	for at, refused := range map[int64]bool{99: false, 100: true, 250: true, 309: true, 310: false, 900: false} {
		got, err := settlementAt(in, at)
		if (err != nil) != refused {
			t.Fatalf("height %d: %v", at, err)
		}
		if !refused && (len(got.loose) != 2 || len(got.exact) != 0) {
			t.Fatalf("height %d: %v", at, got)
		}
	}
}

// Without the payment the entry may still be owed.
func TestDoubtMissingPaymentStaysOpen(t *testing.T) {
	in := doubtFixture(map[string]string{ledgerTestVal: "50uatom"})
	for at, refused := range map[int64]bool{99: false, 100: true, 200: true, 999: true} {
		if _, err := settlementAt(in, at); (err != nil) != refused {
			t.Fatalf("height %d: %v", at, err)
		}
	}
}

// A pool payment no empty visit explains leaves the days before it unknown,
// not the days after.
func TestDoubtUnexplainedPayment(t *testing.T) {
	in := doubtFixture(nil)
	in.Events[0].settlement = append(in.Events[0].settlement, doubtRelease(in, 300, "", "50uatom"))
	if _, err := settlementAt(in, 299); err == nil {
		t.Fatal("answered before an unexplained payment")
	}
	if _, err := settlementAt(in, 300); err != nil {
		t.Fatal(err)
	}
}

func TestCreationPrincipalZeroAndBatched(t *testing.T) {
	bonded, pool := moduleAccount(stakingtypes.BondedPoolName), moduleAccount(stakingtypes.NotBondedPoolName)
	unbond := ledgerEvent{Type: "unbond", Attrs: []ledgerAttr{{"validator", ledgerTestVal}, {"amount", "1uatom"}}}
	move := func(n string) ledgerEvent {
		return ledgerEvent{Type: "transfer", Attrs: []ledgerAttr{{"recipient", pool}, {"sender", bonded}, {"amount", n}}}
	}
	for _, c := range []struct {
		es   []ledgerEvent
		held string
		ok   bool
	}{
		{[]ledgerEvent{move(""), unbond}, zeroPrincipal, true},
		{[]ledgerEvent{move("1uatom"), unbond}, "1uatom", true},
		{[]ledgerEvent{unbond}, "", true},
		{[]ledgerEvent{move("1uatom"), move("1uatom"), unbond}, "", false},
		{[]ledgerEvent{move("1uatom"), unbond, move("2uatom"), unbond}, "", true},
	} {
		if held, ok := creationPrincipal(c.es); held != c.held || ok != c.ok {
			t.Fatalf("%v: %q %t", c, held, ok)
		}
	}
	// Such an entry never held anything, so its empty visit leaves no doubt.
	in := doubtFixture(map[string]string{ledgerTestVal: "1uatom"})
	in.Events[0].settlement[1].heldPrincipal = zeroPrincipal
	got, err := settlementAt(in, 150)
	if err != nil || got.exact[ledgerTestVal].Sign() != 0 {
		t.Fatalf("%v %v", got, err)
	}
}
