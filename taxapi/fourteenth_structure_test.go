package taxapi

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// The carry check compares whole outputs and merges states by their whole
// state, so a field added to the engines' state or to a report line or
// position must be seen by the merge key or the comparison. The tests below
// list every field by reflection and fail on one no change of which the key
// or the comparison sees.

// fieldNames is every field of t and of the struct types it holds (through
// pointers, slices and maps), as "type.field", stopping at the types of
// stop, at types of other packages and at basic types. An unnamed struct
// is named by its field's path.
func fieldNames(t reflect.Type, stop map[reflect.Type]bool) []string {
	var out []string
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type, name string)
	walk = func(t reflect.Type, name string) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || stop[t] || seen[t] || (t.Name() != "" && t.PkgPath() != reflect.TypeOf(lot{}).PkgPath()) {
			return
		}
		seen[t] = true
		if t.Name() != "" {
			name = t.Name()
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			out = append(out, name+"."+f.Name)
			walk(f.Type, name+"."+f.Name)
		}
	}
	walk(t, "")
	sort.Strings(out)
	return out
}

// sameNames fails t unless the fields listed are exactly the fields there.
func sameNames(t *testing.T, there []string, listed map[string]bool, what string) {
	t.Helper()
	have := map[string]bool{}
	for _, n := range there {
		have[n] = true
		if !listed[n] {
			t.Errorf("%s: field %s is not covered", what, n)
		}
	}
	for n := range listed {
		if !have[n] {
			t.Errorf("%s: %s is listed but is no field", what, n)
		}
	}
}

// keyLot is a lot with every field set.
func keyLot(seq int) lot {
	return lot{qty: d(2), cost: d(3), date: ownDay1, manual: true, basisUnknown: false, userPriced: true, msgID: 4, rewardWallet: "w", rewardSub: 5, denom: "uatom", tie: lotTie{unit: 1, seq: seq}}
}

// keyState is a state with every field set, its engines unlike each other.
func keyState() *oracleState {
	carry := func(failed bool) *ownTransferCarry {
		c := newOwnTransferCarry()
		if failed {
			c.failed[7] = ownUnpairedOrderUnconfirmed
		}
		c.sent[8] = ownTransferSent{lots: []lot{keyLot(6)}, short: d(1), from: "a|ATOM"}
		c.waiting[9] = Row{oracleID: 4, tie: lotTie{seq: 2}}
		c.block.chain, c.block.at = apiHubChainID, ownDay1
		return c
	}
	on := newEngine8949(true)
	on.lots["a|ATOM"] = []lot{keyLot(1), keyLot(3)}
	on.nftLots["a|nft"] = []lot{keyLot(5)}
	on.carry = carry(true)
	off := on.clone()
	off.carry = carry(false)
	onPos := newEnginePositions(true)
	onPos.lots["a|ATOM"] = []lot{keyLot(1), keyLot(3)}
	onPos.denoms["a|ATOM"] = "uatom"
	onPos.carry = carry(true)
	offPos := onPos.clone()
	offPos.carry = carry(false)
	return &oracleState{on: on, off: off, onPos: onPos, offPos: offPos, seq: 10}
}

// oracleKeyFields is every field of the carry check's state, each with a
// change the merge key must see. A waiting leg's row is named by its
// oracleID and tie: every other field of it is fixed by its oracleID in one
// replay.
var oracleKeyFields = map[string]func(s *oracleState){
	"oracleState.on":                    func(s *oracleState) { s.on = s.off.clone() },
	"oracleState.off":                   func(s *oracleState) { s.off = s.on.clone() },
	"oracleState.onPos":                 func(s *oracleState) { s.onPos = s.offPos.clone() },
	"oracleState.offPos":                func(s *oracleState) { s.offPos = s.onPos.clone() },
	"oracleState.seq":                   func(s *oracleState) { s.seq++ },
	"engine8949.perWallet":              func(s *oracleState) { s.on.perWallet = false },
	"engine8949.lots":                   func(s *oracleState) { delete(s.on.lots, "a|ATOM") },
	"engine8949.nftLots":                func(s *oracleState) { delete(s.on.nftLots, "a|nft") },
	"engine8949.carry":                  func(s *oracleState) { s.on.carry = newOwnTransferCarry() },
	"engine8949.out":                    func(s *oracleState) { s.on.out = append(s.on.out, Form8949Row{Description: "1 ATOM"}) },
	"engine8949.stamped":                func(s *oracleState) { s.on.stamped = 1 },
	"engine8949.rowChain":               func(s *oracleState) { s.on.rowChain = apiHubChainID },
	"engine8949.rowWallet":              func(s *oracleState) { s.on.rowWallet = "w" },
	"enginePositions.perWallet":         func(s *oracleState) { s.onPos.perWallet = false },
	"enginePositions.lots":              func(s *oracleState) { delete(s.onPos.lots, "a|ATOM") },
	"enginePositions.denoms":            func(s *oracleState) { s.onPos.denoms["a|ATOM"] = "ibc/X" },
	"enginePositions.carry":             func(s *oracleState) { s.onPos.carry = newOwnTransferCarry() },
	"ownTransferCarry.failed":           func(s *oracleState) { s.on.carry.failed[7] = ownUnpairedMoveNotCarried },
	"ownTransferCarry.sent":             func(s *oracleState) { delete(s.on.carry.sent, 8) },
	"ownTransferCarry.waiting":          func(s *oracleState) { delete(s.on.carry.waiting, 9) },
	"ownTransferCarry.block":            func(s *oracleState) { s.on.carry.block.chain = "" },
	"ownTransferCarry.block.chain":      func(s *oracleState) { s.on.carry.block.chain = "x" },
	"ownTransferCarry.block.at":         func(s *oracleState) { s.on.carry.block.at = ownDay1.Add(time.Second) },
	"ownTransferSent.lots":              func(s *oracleState) { x := s.on.carry.sent[8]; x.lots = nil; s.on.carry.sent[8] = x },
	"ownTransferSent.short":             func(s *oracleState) { x := s.on.carry.sent[8]; x.short = d(2); s.on.carry.sent[8] = x },
	"ownTransferSent.from":              func(s *oracleState) { x := s.on.carry.sent[8]; x.from = "b|ATOM"; s.on.carry.sent[8] = x },
	"lot.qty":                           func(s *oracleState) { s.on.lots["a|ATOM"][0].qty = d(9) },
	"lot.cost":                          func(s *oracleState) { s.on.lots["a|ATOM"][0].cost = d(9) },
	"lot.date":                          func(s *oracleState) { s.on.lots["a|ATOM"][0].date = ownDay1.Add(time.Second) },
	"lot.manual":                        func(s *oracleState) { s.on.lots["a|ATOM"][0].manual = false },
	"lot.basisUnknown":                  func(s *oracleState) { s.on.lots["a|ATOM"][0].basisUnknown = true },
	"lot.userPriced":                    func(s *oracleState) { s.on.lots["a|ATOM"][0].userPriced = false },
	"lot.msgID":                         func(s *oracleState) { s.on.lots["a|ATOM"][0].msgID = 9 },
	"lot.rewardWallet":                  func(s *oracleState) { s.on.lots["a|ATOM"][0].rewardWallet = "v" },
	"lot.rewardSub":                     func(s *oracleState) { s.on.lots["a|ATOM"][0].rewardSub = 9 },
	"lot.denom":                         func(s *oracleState) { s.on.lots["a|ATOM"][0].denom = "ibc/X" },
	"lot.tie":                           func(s *oracleState) { s.on.lots["a|ATOM"][0].tie = lotTie{unit: 2, seq: 100} },
	"lot.carried":                       func(s *oracleState) { s.on.lots["a|ATOM"][0].carried = !s.on.lots["a|ATOM"][0].carried },
	"lotTie.unit":                       func(s *oracleState) { s.on.lots["a|ATOM"][0].tie.unit = 3 },
	"lotTie.seq":                        func(s *oracleState) { s.on.lots["a|ATOM"][0].tie.seq = 100 },
	"ownTransferCarry.waiting.oracleID": func(s *oracleState) { r := s.on.carry.waiting[9]; r.oracleID = 5; s.on.carry.waiting[9] = r },
	"ownTransferCarry.waiting.tie":      func(s *oracleState) { r := s.on.carry.waiting[9]; r.tie.seq = 100; s.on.carry.waiting[9] = r },
}

// Every field of the state is in the merge key: listing the fields by
// reflection gives exactly the fields oracleKeyFields changes, and each
// change gives another key.
func TestFourteenthStateKeyCoversEveryField(t *testing.T) {
	listed := map[string]bool{}
	for n := range oracleKeyFields {
		if !strings.HasPrefix(n, "ownTransferCarry.waiting.") {
			listed[n] = true
		}
	}
	sameNames(t, fieldNames(reflect.TypeOf(oracleState{}), map[reflect.Type]bool{reflect.TypeOf(Row{}): true, reflect.TypeOf(Form8949Row{}): true}), listed, "oracleState")
	text := func(x decimal.Decimal) string { return x.String() }
	base := keyState().key(text)
	if again := keyState().key(text); again != base {
		t.Fatal("the key of one state is not stable")
	}
	for n, change := range oracleKeyFields {
		s := keyState()
		change(s)
		if s.key(text) == base {
			t.Errorf("changing %s leaves the key as it was", n)
		}
	}
}

// oracleLineFields is every field of a Form 8949 line, each with a change
// lineText must see.
var oracleLineFields = map[string]func(l *Form8949Row){
	"Form8949Row.Address":         func(l *Form8949Row) { l.Address = "x" },
	"Form8949Row.Description":     func(l *Form8949Row) { l.Description = "2 ATOM" },
	"Form8949Row.DateAcquired":    func(l *Form8949Row) { l.DateAcquired = "Various" },
	"Form8949Row.DateSold":        func(l *Form8949Row) { l.DateSold = "01/04/2025" },
	"Form8949Row.Proceeds":        func(l *Form8949Row) { l.Proceeds = d(8) },
	"Form8949Row.CostBasis":       func(l *Form8949Row) { l.CostBasis = d(8) },
	"Form8949Row.GainLoss":        func(l *Form8949Row) { l.GainLoss = d(8) },
	"Form8949Row.LongTerm":        func(l *Form8949Row) { l.LongTerm = !l.LongTerm },
	"Form8949Row.BasisUnknown":    func(l *Form8949Row) { l.BasisUnknown = !l.BasisUnknown },
	"Form8949Row.ProceedsUnknown": func(l *Form8949Row) { l.ProceedsUnknown = !l.ProceedsUnknown },
	"Form8949Row.ChainID":         func(l *Form8949Row) { l.ChainID = "cosmoshub-3" },
}

// Every field of a line is in lineText, and so are the number of lines and
// their order.
func TestFourteenthLineTextCoversEveryField(t *testing.T) {
	listed := map[string]bool{}
	for n := range oracleLineFields {
		listed[n] = true
	}
	sameNames(t, fieldNames(reflect.TypeOf(Form8949Row{}), nil), listed, "Form8949Row")
	line := Form8949Row{Address: "a", Description: "1 ATOM", DateAcquired: "01/01/2025", DateSold: "01/03/2025", Proceeds: d(9), CostBasis: d(5), GainLoss: d(4), ChainID: apiHubChainID}
	other := line
	other.Description = "3 ATOM"
	base := lineText([]Form8949Row{line, other})
	for n, change := range oracleLineFields {
		l := line
		change(&l)
		if lineText([]Form8949Row{l, other}) == base {
			t.Errorf("changing %s leaves lineText as it was", n)
		}
	}
	for _, lines := range [][]Form8949Row{{line}, {line, other, other}, {other, line}} {
		if lineText(lines) == base {
			t.Errorf("lineText of %d lines in another order or number is the same", len(lines))
		}
	}
}

// oraclePositionFields is every field of a position: in the text, or
// priced from the denom, quantities and exact basis the text holds.
var oraclePositionFields = map[string]bool{
	"Position.Asset": true, "Position.Denom": true, "Position.Quantity": true, "Position.CostBasisUSD": true,
	"Position.BasisUnknownQty": true, "Position.Lots": true, "Position.OldestLot": true,
	"Position.MarketPriceUSD": false, "Position.MarketValueUSD": false, "Position.UnrealizedGainUSD": false, "Position.PriceMissing": false,
}

// Two queues with one positionText give one position under every price:
// over every queue of up to two lots from a small set, positions with equal
// texts are equal, field by field, under each of several prices and none.
func TestFourteenthPositionTextDecidesThePosition(t *testing.T) {
	listed := map[string]bool{}
	for n := range oraclePositionFields {
		listed[n] = true
	}
	sameNames(t, fieldNames(reflect.TypeOf(Position{}), nil), listed, "Position")
	var one []lot
	for _, qty := range []string{"1", "3"} {
		for _, cost := range []string{"1", "1.004", "1.001", "2"} {
			for _, unknown := range []bool{false, true} {
				for _, day := range []int{0, 1} {
					one = append(one, lot{qty: decimal.RequireFromString(qty), cost: decimal.RequireFromString(cost), basisUnknown: unknown, date: ownDay1.AddDate(0, 0, day)})
				}
			}
		}
	}
	var queues [][]lot
	for _, a := range one {
		queues = append(queues, []lot{a})
		for _, b := range one {
			queues = append(queues, []lot{a, b})
		}
	}
	prices := []func(string) (decimal.Decimal, bool){
		noPrice,
		func(string) (decimal.Decimal, bool) { return d(10), true },
		func(string) (decimal.Decimal, bool) { return decimal.RequireFromString("10.005"), true },
		func(string) (decimal.Decimal, bool) { return decimal.RequireFromString("0.333"), true },
		func(denom string) (decimal.Decimal, bool) { return d(7), denom == apiUatom },
	}
	by := map[string]string{}
	shared := 0
	for _, denom := range []string{apiUatom, "ibc/X"} {
		for _, q := range queues {
			text := positionText("ATOM", denom, q)
			var all []string
			for _, price := range prices {
				b, _ := json.Marshal(positionOf("ATOM", denom, q, price))
				all = append(all, string(b))
			}
			got := strings.Join(all, "\n")
			if prev, ok := by[text]; ok {
				shared++
				if prev != got {
					t.Fatalf("one positionText %q, positions\n%s\nvs\n%s", text, prev, got)
				}
				continue
			}
			by[text] = got
		}
	}
	if shared == 0 {
		t.Fatal("no two queues share a text")
	}
	t.Logf("%d queues, %d texts", 2*len(queues), len(by))
}

// The brute-force agreement reaches finding 4's history of 20,160 orders:
// the replay and the listing of every order, judged on the ordinary
// engines' whole outputs, agree on it in both read orders of the receipts.
func TestFourteenthBruteForceCoversSplitHistory(t *testing.T) {
	for _, twoFirst := range []bool{false, true} {
		for _, sale := range []bool{false, true} {
			rows := fourteenthSplitRows(twoFirst, sale)
			markOrderUnconfirmed(rows)
			withoutCheck(func() { rows = MarkOwnTransfers(rows, ownTwoWallets()) })
			o := newOwnOracle(rows, assetClasses(rows))
			if len(o.pairs) == 0 {
				t.Fatal("the early refusals alone should pair the transfer")
			}
			all := map[int]bool{}
			for _, p := range o.pairs {
				all[p] = true
			}
			with := o.withCarries(all)
			lines, pos, _ := oracleActual(with)
			offLines, offPos, _ := oracleActual(o.offRows(with))
			for _, c := range o.components(all) {
				dp, trip := o.replay(with, c.nodes, lines, pos, offLines, offPos)
				brute, listed, orders := bruteReplay(o, with, c.nodes, bruteLimit)
				label := fmt.Sprintf("two first %v, sale %v", twoFirst, sale)
				if trip || !listed {
					t.Fatalf("%s: stopped by a bound %v, listed %v", label, trip, listed)
				}
				if orders < 20000 {
					t.Fatalf("%s: %d orders after pruning, want past twenty thousand", label, orders)
				}
				if dp != brute || dp {
					t.Fatalf("%s: replay %v, every order %v (%d orders); the lot structure differs between orders", label, dp, brute, orders)
				}
				t.Logf("%s: %d orders, both unsafe", label, orders)
			}
		}
	}
}
