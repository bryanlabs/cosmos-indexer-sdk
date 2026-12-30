package taxapi

import (
	"errors"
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

// Equal payments of one block are interchangeable between the validators
// whose entries they fit.
func TestDoubtPairsEqualPaymentsOfOneBlock(t *testing.T) {
	in := doubtFixture(map[string]string{ledgerTestVal: "50uatom", ledgerTestVal2: "50uatom"})
	h := in.Events[0].settlement
	in.Events[0].settlement = append(h, doubtRelease(in, 300, "", "50uatom"), doubtRelease(in, 300, "", "50uatom"))
	for at, want := range map[int64]int64{99: 0, 100: 50, 299: 50, 300: 0} {
		got, err := settlementAt(in, at)
		if err != nil || got.exact[ledgerTestVal].Int64() != want || got.exact[ledgerTestVal2].Int64() != want {
			t.Fatalf("height %d: %v %v", at, got.exact, err)
		}
	}
	// A third payment one of them would also fit leaves no single pairing.
	in.Events[0].settlement = append(in.Events[0].settlement, doubtRelease(in, 320, "", "50uatom"))
	if _, err := settlementAt(in, 250); err == nil {
		t.Fatal("a spare payment was ignored")
	}
}

// Before unbondings could be held, a visit that paid nothing owed nothing.
func TestDoubtVisitBeforeHolds(t *testing.T) {
	in := doubtFixture(nil)
	in.Events[0].settlement = append(in.Events[0].settlement, ledgerEvent{Height: 200, Type: "complete_unbonding", Attrs: []ledgerAttr{{"delegator", in.Address}, {"validator", ledgerTestVal}, {"amount", ""}}})
	for _, c := range []struct {
		from    int64
		refused bool
	}{{0, true}, {200, true}, {201, false}} {
		in.HoldsFrom = c.from
		for _, at := range []int64{50, 199, 500} {
			if _, err := settlementAt(in, at); (err != nil) != c.refused {
				t.Fatalf("holds from %d, height %d: %v", c.from, at, err)
			}
		}
	}
	if unbondHoldsFrom("mainnet") != 14470501 || unbondHoldsFrom("testnet") != 0 {
		t.Fatal("wrong chain")
	}
}

// A day in doubt is refused alone: the days below it are still answered.
func TestDoubtDayDoesNotStopTheWalk(t *testing.T) {
	in := doubtFixture(map[string]string{ledgerTestVal: "50uatom"})
	out, err := walkBack(in, []int64{1000, 500, 150, 99, 50})
	var unk ledgerUnknown
	if !errors.As(err, &unk) {
		t.Fatal(err)
	}
	for h, answered := range map[int64]bool{1000: false, 500: false, 150: false, 99: true, 50: true} {
		if _, ok := out[h]; ok != answered {
			t.Fatalf("height %d: answered %v", h, ok)
		}
	}
}

// A cancel can take an entry whole and leave the request a unit above it.
func TestCancelledEntryLeavesNoRounding(t *testing.T) {
	in := unbondFixture(true)
	start := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	in.Anchor.Height, in.Anchor.Unbonding, in.Anchor.Time = 1000, nil, start.Add(2*flowUnbondingPeriod)
	event := func(cancelled string) []ledgerEvent {
		return []ledgerEvent{
			{Height: 100, Time: start, Type: "unbond", Attrs: []ledgerAttr{{"delegator", in.Address}, {"validator", ledgerTestVal}, {"amount", "50uatom"}, {"completion_time", start.Add(flowUnbondingPeriod).Format(time.RFC3339)}}},
			{Height: 120, Time: start.Add(time.Hour), Type: "cancel_unbonding_delegation", Attrs: []ledgerAttr{{"delegator", in.Address}, {"validator", ledgerTestVal}, {"amount", cancelled}, {"creation_height", "100"}}},
		}
	}
	for cancelled, want := range map[string]int64{"50uatom": 0, "49uatom": 0, "48uatom": -2} {
		in.Events = event(cancelled)
		got, _, err := checkedUnbondingAt(in, 50)
		n := int64(0)
		if got[ledgerTestVal] != nil {
			n = got[ledgerTestVal].Int64()
		}
		if err != nil || n != want {
			t.Fatalf("%s: %d %v", cancelled, n, err)
		}
	}
}

func isUnknown(err error) bool {
	var unk ledgerUnknown
	return errors.As(err, &unk)
}
