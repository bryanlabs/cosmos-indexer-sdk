package taxapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// The fourteenth review of OPS-827 reproduced six results the carry check
// let through. Under the carry rule each is now refused or correct. The replay itself held; what failed was around it: figures
// compared as hand-picked sums, an order model tighter than the chain for
// contract supplement rows, carries judged on rows after the periods they
// belong to, and unpaired rows replayed in another order than the
// single-wallet report's. Each test below is one finding, written as the
// result the report must give.

// fourteenthNoATOMVoucher prices native ATOM at 10 and nothing else.
func fourteenthNoATOMVoucher(denom string) (decimal.Decimal, bool) {
	if denom == apiUatom {
		return d(10), true
	}
	return decimal.Zero, false
}

// fourteenthPositions is wallet's positions on day as JSON, every field.
func fourteenthPositions(rows []Row, day time.Time, wallet string) string {
	b, _ := json.Marshal(buildPositions(rows, day, fourteenthNoATOMVoucher, true, wallet))
	return string(b)
}

// fourteenthLines is wallet's Form 8949 lines with own transfers on, every
// field of every line in order.
func fourteenthLines(rows []Row, wallet string) string {
	var out []string
	for _, l := range form8949ForWallet(rows, wallet, true) {
		out = append(out, fmt.Sprintf("%+v", l))
	}
	return strings.Join(out, "\n")
}

// unpositionedFee is a fee of a transaction with no stored position and no
// message row, as a failed transaction's is.
func unpositionedFee(wallet, hash string, at time.Time) Row { return ownFee(wallet, hash, at) }

// Finding 2: in January 2025 A sends two reward coins bought at 5 to B,
// which sells one for 9 on January 3. In 2026 B sells again in a block that
// also holds a failed transaction's fee with no stored position. A report
// through 2025 pairs the transfer: B's 2025 sale has basis 5 and gain 4. The
// carry rule judges a carry over the whole history of its component, so a
// report through 2026 holds the unordered block and unpairs the transfer,
// marked order_unconfirmed, and every wallet's lines are those of its own
// report with own transfers off. Rows after a period can change the carry,
// but never to figures other than those two. Positions as of a date are
// those of a report through that date (positionsAsOf).
func TestFourteenthPeriod(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u := h.AddDate(0, 0, 1)
	later := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	sale25 := ownSale(b, h.AddDate(0, 0, 2), 1, 9)
	sale26 := ownSale(b, later, 1, 9)
	sale26.TxHash = "S26"
	history := positioned([]Row{ownReward(a, h, 2, 5, 1), ownLeg(a, a, b, "T", u, 2, 4), ownLeg(b, a, b, "T", u, 2, 4), sale25, sale26, unpositionedFee(b, "F", later)}, "T")
	through25 := append([]Row(nil), history[:4]...)
	markOrderUnconfirmed(through25)
	through25 = MarkOwnTransfers(through25, ownTwoWallets())
	var basis, gain string
	for _, l := range form8949ForWallet(through25, b, true) {
		if l.DateSold == "01/03/2025" {
			basis, gain = l.CostBasis.String(), l.GainLoss.String()
		}
	}
	if !hasOwnTransfer(through25) || basis != "5" || gain != "4" {
		t.Fatalf("through 2025 the transfer should be paired with basis 5: paired %v basis %s gain %s", hasOwnTransfer(through25), basis, gain)
	}
	through26 := append([]Row(nil), history...)
	markOrderUnconfirmed(through26)
	marked := MarkOwnTransfers(append([]Row(nil), through26...), ownTwoWallets())
	for _, r := range marked {
		if r.TxHash == "T" && (r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed) {
			t.Fatalf("through 2026: %s leg paired %v, marked %q, want order_unconfirmed", r.Direction, r.OwnTransfer, r.OwnTransferUnpaired)
		}
	}
	for _, w := range ownTwoWallets() {
		if on, off := lineText(form8949ForWallet(marked, w, true)), lineText(form8949ForWallet(rowsOfWallet(through26, w), w, false)); on != off {
			t.Fatalf("through 2026: %s lines with own transfers on:\n%s\non its own:\n%s", w, on, off)
		}
	}
}

// fourteenthDenomRows is finding 3's history: A sends B three ATOM bought at
// 5, B receives a voucher overridden to ATOM, and later that day, or the
// next day with nextDay, B spends one native ATOM and one voucher in two
// transactions with no stored position, read in the order given. With
// nextDay A's reward and B's voucher have stored positions, so B's queue
// after the transfer has one order (fifteenth review, finding 1) and only
// the spends' block is unordered.
func fourteenthDenomRows(voucherFirst, nextDay bool) []Row {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u, next := h.Add(time.Minute), h.Add(time.Hour)
	if nextDay {
		next = h.AddDate(0, 0, 1)
	}
	voucher := ownReward(b, h, 1, 5, 4)
	voucher.TxHash, voucher.Denom = "V", "ibc/X"
	native, spentVoucher := ownSale(b, next, 1, 9), ownSale(b, next, 1, 9)
	native.TxHash, spentVoucher.TxHash, spentVoucher.Denom = "S1", "S2", "ibc/X"
	spends := []Row{native, spentVoucher}
	if voucherFirst {
		spends = []Row{spentVoucher, native}
	}
	hashes := []string{"T"}
	if nextDay {
		hashes = []string{"REWARD" + a, "V", "T"}
	}
	rows := positioned([]Row{ownReward(a, h, 3, 5, 1), voucher, ownLeg(a, a, b, "T", u, 3, 4), ownLeg(b, a, b, "T", u, 3, 4)}, hashes...)
	return append(rows, spends...)
}

// Finding 3: which spend runs last decides the denom B's ATOM position is
// priced by, so its market value and price flag. A carry is kept only when
// every order the chain allows gives B the same position, denom included.
func TestFourteenthDenom(t *testing.T) {
	var got []string
	paired := 0
	for _, first := range []bool{false, true} {
		rows := fourteenthDenomRows(first, false)
		markOrderUnconfirmed(rows)
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		if hasOwnTransfer(rows) {
			paired++
		}
		got = append(got, fourteenthPositions(rows, ownDay1.AddDate(0, 0, 3), ownWalletB))
	}
	if paired == 2 && got[0] != got[1] {
		t.Fatalf("paired in both read orders with different positions for B:\n%s\n%s", got[0], got[1])
	}
	if paired == 1 {
		t.Fatal("paired in one read order of the spends only")
	}
}

// Finding 3 a day later: the spends' block has no given order and lies in
// the transfer's component, so the carry rule unpairs the transfer in both
// read orders, marked order_unconfirmed, and every wallet's lines and
// positions are those of its own report with own transfers off. The
// spends' block runs in read order, every row marked order_unconfirmed, and
// B's position follows the read order exactly as it does with own transfers
// off.
func TestFourteenthDenomLaterDay(t *testing.T) {
	var on, off []string
	for _, first := range []bool{false, true} {
		rows := fourteenthDenomRows(first, true)
		markOrderUnconfirmed(rows)
		off = append(off, fourteenthPositions(rowsOfWallet(rows, ownWalletB), ownDay1.AddDate(0, 0, 3), ownWalletB))
		rows = sameAsOwnOff(t, fmt.Sprintf("voucher first %v", first), rows, ownTwoWallets())
		for _, r := range rows {
			if (r.TxHash == "S1" || r.TxHash == "S2") && !r.OrderUnconfirmed {
				t.Fatalf("voucher first %v: spend %s not marked order_unconfirmed", first, r.TxHash)
			}
		}
		on = append(on, fourteenthPositions(rows, ownDay1.AddDate(0, 0, 3), ownWalletB))
	}
	if on[0] != off[0] || on[1] != off[1] {
		t.Fatalf("B's position with own transfers on differs from off:\non %s\n   %s\noff %s\n    %s", on[0], on[1], off[0], off[1])
	}
}

// fourteenthSplitRows is findings 4 and 6: A receives lots of one and two
// ATOM of unknown basis in two transactions with no stored position, read
// in the order given, sends two to B in a positioned transaction, and with
// sale B sells both a day later. Two later blocks of A's fees in
// transactions with no stored position (seven and two) give the history
// over twenty thousand orders.
func fourteenthSplitRows(twoFirst, sale bool) []Row {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	one, two := ownLeg(a, ownOutside, a, "R1", h, 1, 0), ownLeg(a, ownOutside, a, "R2", h, 2, 0)
	one.PriceMissing, two.PriceMissing = true, true
	receipts := []Row{one, two}
	if twoFirst {
		receipts = []Row{two, one}
	}
	u := h.Add(time.Minute)
	rows := append(receipts, ownLeg(a, a, b, "T", u, 2, 4), ownLeg(b, a, b, "T", u, 2, 4))
	positioned(rows, "T")
	for blk, n := range []int{7, 2} {
		at := h.Add(time.Duration(blk+2) * time.Hour)
		for k := 0; k < n; k++ {
			rows = append(rows, unpositionedFee(a, fmt.Sprintf("F%d%d", blk, k), at))
		}
	}
	if sale {
		rows = append(rows, ownSale(b, h.AddDate(0, 0, 1), 2, 9))
	}
	return rows
}

// fourteenthOrders is how many orders the carry check's model allows for
// rows.
func fourteenthOrders(rows []Row) int {
	total := 1
	for _, n := range chainOrders(rows) {
		listed, ok := enumerateOrders(n, 1<<20)
		if !ok {
			return -1
		}
		total *= len(listed)
	}
	return total
}

// Finding 4: which receipt runs first decides whether B gets one lot of two
// or two lots of one, so whether B's sale is one line or two. The summed
// figures agree; the lines do not. A carry is kept only when every order
// gives the same lines, one by one.
func TestFourteenthLines(t *testing.T) {
	var got []string
	paired := 0
	for _, twoFirst := range []bool{false, true} {
		rows := fourteenthSplitRows(twoFirst, true)
		markOrderUnconfirmed(rows)
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		if hasOwnTransfer(rows) {
			paired++
		}
		got = append(got, fourteenthLines(rows, ownWalletB))
	}
	orders := fourteenthOrders(fourteenthSplitRows(false, true))
	if orders <= 20000 {
		t.Fatalf("%d orders, the history should be past twenty thousand", orders)
	}
	if paired == 2 && got[0] != got[1] {
		t.Fatalf("%d orders, transfer paired both ways: B's lines\n%s\nvs\n%s", orders, got[0], got[1])
	}
	if paired == 1 {
		t.Fatal("paired in one read order of the receipts only")
	}
}

// Finding 6: finding 4 without the sale. B's position holds two ATOM in
// one lot or two; a carry is kept only when every order gives the same
// open lots.
func TestFourteenthLots(t *testing.T) {
	var got []string
	paired := 0
	for _, twoFirst := range []bool{false, true} {
		rows := fourteenthSplitRows(twoFirst, false)
		markOrderUnconfirmed(rows)
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		if hasOwnTransfer(rows) {
			paired++
		}
		got = append(got, fourteenthPositions(rows, ownDay1.AddDate(0, 0, 3), ownWalletB))
	}
	if paired == 2 && got[0] != got[1] {
		t.Fatalf("paired both ways: B's positions\n%s\nvs\n%s", got[0], got[1])
	}
	if paired == 1 {
		t.Fatal("paired in one read order of the receipts only")
	}
}

// Finding 5: A holds a reward bought at 5 and a receipt of unknown basis,
// then sends one ATOM to B in a block that holds the send's fee and a
// failed transaction's fee with no stored position. The transfer is
// unpaired and marked, and then every figure of every wallet is exactly
// what each wallet's own report with own transfers off gives, in every
// read order of the block.
func TestFourteenthUnpairedFallback(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u := h.Add(time.Hour)
	start := []Row{ownReward(a, h, 1, 5, 1), ownLeg(a, ownOutside, a, "R", h.Add(time.Minute), 1, 0)}
	start[1].PriceMissing = true
	block := []Row{ownLeg(a, a, b, "T", u, 1, 4), ownFee(a, "T", u), ownLeg(b, a, b, "T", u, 1, 4), unpositionedFee(a, "F", u)}
	eachPermutation(block, func(read []Row) {
		rows := append(append([]Row(nil), start...), read...)
		markOrderUnconfirmed(rows)
		on := MarkOwnTransfers(append([]Row(nil), rows...), ownTwoWallets())
		label := replayOrderText(read)
		for _, r := range on {
			if r.TxHash == "T" && r.Category == apiTransfer && (r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed) {
				t.Fatalf("%s: T %s paired %v, marked %q", label, r.Direction, r.OwnTransfer, r.OwnTransferUnpaired)
			}
		}
		for _, w := range ownTwoWallets() {
			off := rowsOfWallet(rows, w)
			if x, y := walletText(on, w, true), walletText(off, w, false); x != y {
				var unknownOff, unknownOn int
				for _, l := range form8949ForWallet(off, w, false) {
					if l.BasisUnknown {
						unknownOff++
					}
				}
				for _, l := range form8949ForWallet(on, w, true) {
					if l.BasisUnknown {
						unknownOn++
					}
				}
				t.Fatalf("read\n%s\nT order_unconfirmed; %s 8949 unknown basis lines off=%d auto=%d, total lines off=%d auto=%d\nauto:\n%s\noff:\n%s",
					label, w, unknownOff, unknownOn, len(form8949ForWallet(off, w, false)), len(form8949ForWallet(on, w, true)), x, y)
			}
		}
	})
}
