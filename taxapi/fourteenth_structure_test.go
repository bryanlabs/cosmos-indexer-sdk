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

// The brute-force comparison (bruteCompare) compares whole outputs and
// whole engine states, so a field added to the engines' state or to a
// report line or position must be seen by bruteState or the comparison. The
// tests below list every field by reflection and fail on one no change of
// which bruteState or the comparison sees.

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
	return lot{qty: d(2), cost: d(3), date: ownDay1, manual: true, basisUnknown: false, userPriced: true, msgID: 4, rewardWallet: "w", rewardSub: 5, denom: "uatom", note: "n", tie: lotTie{unit: 1, seq: seq}}
}

// keyEngines is the two lot engines with every field of their state set.
func keyEngines() (*engine8949, *enginePositions) {
	carry := func() *ownTransferCarry {
		c := newOwnTransferCarry()
		c.failed[7] = ownUnpairedOrderUnconfirmed
		c.sent[8] = ownTransferSent{lots: []lot{keyLot(6)}, short: d(1), from: "a|ATOM"}
		c.waiting[9] = Row{oracleID: 4, tie: lotTie{seq: 2}}
		c.block.chain, c.block.at = apiHubChainID, ownDay1
		return c
	}
	e := newEngine8949(true)
	e.lots["a|ATOM"] = []lot{keyLot(1), keyLot(3)}
	e.nftLots["a|nft"] = []lot{keyLot(5)}
	e.carry = carry()
	p := newEnginePositions(true)
	p.lots["a|ATOM"] = []lot{keyLot(1), keyLot(3)}
	p.denoms["a|ATOM"] = "uatom"
	p.carry = carry()
	return e, p
}

// bruteStateFields is every field of the lot engines' state, each with a
// change bruteState must see, or nil for one it leaves out: the lines
// written, which the comparison reads row by row, the chain, wallet and
// time of the row just run, which the next row sets again, and perWallet
// and the lot selection, one value in every run. A waiting leg's row is
// named by its oracleID and tie: every other field of it is fixed by its
// oracleID in one run.
var bruteStateFields = map[string]func(e *engine8949, p *enginePositions){
	"engine8949.perWallet":         nil,
	"engine8949.sel":               nil,
	"engine8949.rowSold":           nil,
	"lotSelection.method":          nil,
	"lotSelection.since":           nil,
	"enginePositions.sel":          nil,
	"engine8949.lots":              func(e *engine8949, p *enginePositions) { delete(e.lots, "a|ATOM") },
	"engine8949.nftLots":           func(e *engine8949, p *enginePositions) { delete(e.nftLots, "a|nft") },
	"engine8949.carry":             func(e *engine8949, p *enginePositions) { e.carry = newOwnTransferCarry() },
	"engine8949.out":               nil,
	"engine8949.stamped":           nil,
	"engine8949.rowChain":          nil,
	"engine8949.rowWallet":         nil,
	"enginePositions.perWallet":    nil,
	"enginePositions.lots":         func(e *engine8949, p *enginePositions) { delete(p.lots, "a|ATOM") },
	"enginePositions.denoms":       func(e *engine8949, p *enginePositions) { p.denoms["a|ATOM"] = "ibc/X" },
	"enginePositions.carry":        func(e *engine8949, p *enginePositions) { p.carry = newOwnTransferCarry() },
	"ownTransferCarry.failed":      func(e *engine8949, p *enginePositions) { e.carry.failed[7] = ownUnpairedMoveNotCarried },
	"ownTransferCarry.sent":        func(e *engine8949, p *enginePositions) { delete(e.carry.sent, 8) },
	"ownTransferCarry.waiting":     func(e *engine8949, p *enginePositions) { delete(e.carry.waiting, 9) },
	"ownTransferCarry.block":       func(e *engine8949, p *enginePositions) { e.carry.block.chain = "" },
	"ownTransferCarry.block.chain": func(e *engine8949, p *enginePositions) { e.carry.block.chain = "x" },
	"ownTransferCarry.block.at":    func(e *engine8949, p *enginePositions) { e.carry.block.at = ownDay1.Add(time.Second) },
	"ownTransferSent.lots":         func(e *engine8949, p *enginePositions) { x := e.carry.sent[8]; x.lots = nil; e.carry.sent[8] = x },
	"ownTransferSent.short":        func(e *engine8949, p *enginePositions) { x := e.carry.sent[8]; x.short = d(2); e.carry.sent[8] = x },
	"ownTransferSent.from":         func(e *engine8949, p *enginePositions) { x := e.carry.sent[8]; x.from = "b|ATOM"; e.carry.sent[8] = x },
	"lot.qty":                      func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].qty = d(9) },
	"lot.cost":                     func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].cost = d(9) },
	"lot.date":                     func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].date = ownDay1.Add(time.Second) },
	"lot.manual":                   func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].manual = false },
	"lot.dateUnknown":              func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].dateUnknown = true },
	"lot.genesis":                  func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].genesis = true },
	"lot.basisUnknown":             func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].basisUnknown = true },
	"lot.userPriced":               func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].userPriced = false },
	"lot.msgID":                    func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].msgID = 9 },
	"lot.rewardWallet":             func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].rewardWallet = "v" },
	"lot.rewardSub":                func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].rewardSub = 9 },
	"lot.denom":                    func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].denom = "ibc/X" },
	"lot.note":                     func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].note = "x" },
	"lot.tie":                      func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].tie = lotTie{unit: 2, seq: 100} },
	"lotTie.unit":                  func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].tie.unit = 3 },
	"lotTie.seq":                   func(e *engine8949, p *enginePositions) { e.lots["a|ATOM"][0].tie.seq = 100 },
	"ownTransferCarry.waiting.oracleID": func(e *engine8949, p *enginePositions) {
		r := e.carry.waiting[9]
		r.oracleID = 5
		e.carry.waiting[9] = r
	},
	"ownTransferCarry.waiting.tie": func(e *engine8949, p *enginePositions) {
		r := e.carry.waiting[9]
		r.tie.seq = 100
		e.carry.waiting[9] = r
	},
}

// Every field of the engines' state is in bruteState or left out on
// purpose: listing the fields by reflection gives exactly the fields
// bruteStateFields names, and each change it lists gives another text.
func TestFourteenthStateKeyCoversEveryField(t *testing.T) {
	listed := map[string]bool{}
	for n := range bruteStateFields {
		if !strings.HasPrefix(n, "ownTransferCarry.waiting.") {
			listed[n] = true
		}
	}
	stop := map[reflect.Type]bool{reflect.TypeOf(Row{}): true, reflect.TypeOf(Form8949Row{}): true}
	there := append(fieldNames(reflect.TypeOf(engine8949{}), stop), fieldNames(reflect.TypeOf(enginePositions{}), stop)...)
	seen := map[string]bool{}
	var names []string
	for _, n := range there {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	sameNames(t, names, listed, "lot engines")
	base := bruteState(keyEngines())
	if again := bruteState(keyEngines()); again != base {
		t.Fatal("the text of one state is not stable")
	}
	for n, change := range bruteStateFields {
		if change == nil {
			continue
		}
		e, p := keyEngines()
		change(e, p)
		if bruteState(e, p) == base {
			t.Errorf("changing %s leaves bruteState as it was", n)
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
	"Form8949Row.LotMethod":       func(l *Form8949Row) { l.LotMethod = lotMethodHIFO },
	"Form8949Row.SlashLoss":       func(l *Form8949Row) { l.SlashLoss = !l.SlashLoss },
	"Form8949Row.Gift":            func(l *Form8949Row) { l.Gift = &GiftLine{} },
	"GiftLine.TxHash":             func(l *Form8949Row) { l.Gift = &GiftLine{TxHash: "t"} },
	"GiftLine.To":                 func(l *Form8949Row) { l.Gift = &GiftLine{To: "t"} },
	"GiftLine.Asset":              func(l *Form8949Row) { l.Gift = &GiftLine{Asset: "t"} },
	"GiftLine.Amount":             func(l *Form8949Row) { l.Gift = &GiftLine{Amount: "t"} },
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

// The brute force reaches finding 4's history of 20,160 orders: listing
// every order, judged on the ordinary engines' whole outputs, finds the
// transfer unsafe in both read orders of the receipts, and the carry rule
// refuses it without listing any.
func TestFourteenthBruteForceCoversSplitHistory(t *testing.T) {
	for _, twoFirst := range []bool{false, true} {
		for _, sale := range []bool{false, true} {
			rows := fourteenthSplitRows(twoFirst, sale)
			markOrderUnconfirmed(rows)
			withoutCheck(func() { rows = MarkOwnTransfers(rows, ownTwoWallets()) })
			o := newBruteOracle(rows, assetClasses(rows))
			if len(o.pairs) == 0 {
				t.Fatal("the early refusals alone should pair the transfer")
			}
			all := o.all()
			with := o.withCarries(all)
			label := fmt.Sprintf("two first %v, sale %v", twoFirst, sale)
			for _, c := range o.components(all) {
				brute, listed, orders := bruteReplay(o, with, c.nodes, bruteLimit)
				if !listed {
					t.Fatalf("%s: not listed", label)
				}
				if orders < 20000 {
					t.Fatalf("%s: %d orders after pruning, want past twenty thousand", label, orders)
				}
				if brute {
					t.Fatalf("%s: every order agrees (%d orders); the lot structure should differ between orders", label, orders)
				}
				t.Logf("%s: %d orders, unsafe", label, orders)
			}
			kept := append([]Row(nil), rows...)
			keepCarries(kept, true)
			if hasOwnTransfer(kept) {
				t.Fatalf("%s: the rule keeps the transfer", label)
			}
		}
	}
}
