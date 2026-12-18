package taxapi

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// The findings of the tenth review of OPS-827.

// tenthMove is wallet w's row of an anchored withdraw-address move in
// message msg of transaction A at ownDay1.
func tenthMove(w, from, to string, msg uint) Row {
	r := ownLeg(w, from, to, "A", ownDay1, 1, 5)
	r.MessageID, r.SubIndex, r.Detail, r.RewardTrigger = msg, 1, anchoredMove(0), tax.TriggerWithdrawAddress
	return r
}

// Finding 1: A's reward moves to B, B sells one, and B's reward moves to A,
// all in transaction A, while A receives a coin in transaction F of the same
// block, which has no stored position. The block's order is not given, so
// neither move is carried: each wallet comes out exactly as on its own, its
// move rows carry order_unconfirmed, and B ends with nothing, in every read
// order.
func TestTenthReviewReciprocalMovesInAnUnpositionedBlock(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	ra := ownReward(a, h, 1, 5, 7)
	ra.TxHash = "A"
	rb := ownReward(b, h, 1, 5, 9)
	rb.TxHash = "A"
	other := ownLeg(a, ownOutside, a, "F", h, 1, 5)
	other.MessageID = 10
	spend := ownSale(b, h, 1, 5)
	spend.TxHash, spend.MessageID = "A", 8
	rows := []Row{ra, tenthMove(a, a, b, 7), tenthMove(a, b, a, 9), other, tenthMove(b, a, b, 7), spend, rb, tenthMove(b, b, a, 9)}
	for i, read := range readOrders(rows, 30, 10) {
		markOrderUnconfirmed(read)
		label := fmt.Sprintf("read order %d", i)
		on := sameAsOwnOff(t, label, read, ownTwoWallets())
		for _, r := range on {
			if r.isRewardMove() && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
				t.Fatalf("%s: %s move of message %d marked %q, want %s", label, r.wallet, r.MessageID, r.OwnTransferUnpaired, ownUnpairedOrderUnconfirmed)
			}
		}
		if p := ownPositionOf(on, h.AddDate(0, 0, 1), b); !p.Quantity.IsZero() {
			t.Fatalf("%s: B holds %s, want 0", label, p.Quantity)
		}
	}
}

// Finding 2: A's reward, valued at 5, moves to B by an unpriced anchored
// move and B sends one X back to A in the same transaction. The own transfer
// is walled off, and so is the move: nothing is carried, so B's own transfer
// back is a disposal at no known basis, exactly as B's report on its own
// gives it, and both rows of the move carry reward_move_in_block.
func TestTenthReviewWalledBlockCarriesNoRewardMove(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	z := anchoredMove(0)
	rows := ninthPrice([]Row{
		ninthReward(a, 0), ninthMove(a, a, b, 1, z), ninthMove(b, a, b, 1, z),
		ninthSend(b, b, a, ninthTx, ownDay1), ninthSend(a, b, a, ninthTx, ownDay1),
	}, map[int]string{0: "5"})
	on := walledOff(t, "sent back in the same transaction", rows, ownTwoWallets())
	moves := 0
	for _, r := range on {
		if r.isRewardMove() {
			moves++
			if r.movePair != 0 || r.OwnTransferUnpaired != ownUnpairedRewardMove {
				t.Fatalf("%s move: carried %v, mark %q", r.wallet, r.movePair != 0, r.OwnTransferUnpaired)
			}
		}
	}
	f := form8949ForWallet(on, b, true)
	if moves != 2 || len(f) != 1 || !f[0].BasisUnknown || !f[0].CostBasis.IsZero() {
		t.Fatalf("%d move rows, B's lines %+v, want B's send at no known basis", moves, f)
	}
}

// Finding 3: A receives a coin from outside in transaction F and a reward
// worth 5 in transaction A of the same block, whose order is not stored, and
// later sells one. Lots of one date go in the order the replay ran their
// rows, so the sale takes the coin read first, as at 762a031: F's coin at no
// known basis when F is read first, the reward when it is. A's report on
// its own, with own transfers off, and with own transfers on beside B
// (nothing to pair) agree.
func TestTenthReviewSingleWalletTiesGoByReplay(t *testing.T) {
	a := ownWalletA
	r := ownReward(a, ownDay1, 1, 5, 7)
	r.TxHash = "A"
	x := ownLeg(a, ownOutside, a, "F", ownDay1, 1, 5)
	x.MessageID = 10
	sale := ownSale(a, ownDay1.Add(time.Hour), 1, 9)
	other := ownReward(ownWalletB, ownDay1, 1, 3, 11)
	for _, c := range []struct {
		rows         []Row
		basis, gain  int64
		basisUnknown bool
		label        string
	}{
		{[]Row{x, r, sale}, 0, 9, true, "F read first"},
		{[]Row{r, x, sale}, 5, 4, false, "reward read first"},
	} {
		for _, f := range [][]Form8949Row{Build8949(c.rows), form8949ForWallet(rowsOfWallet(append(c.rows, other), a), a, false)} {
			if len(f) != 1 || f[0].BasisUnknown != c.basisUnknown || !f[0].CostBasis.Equal(d(c.basis)) || !f[0].GainLoss.Equal(d(c.gain)) {
				t.Fatalf("%s: %+v, want basis %d, unknown %v, gain %d", c.label, f, c.basis, c.basisUnknown, c.gain)
			}
		}
		rows := append(append([]Row(nil), c.rows...), other)
		markOrderUnconfirmed(rows)
		if _, _, diff := ownOffDiff(rows, ownTwoWallets()); diff != "" {
			t.Fatalf("%s: %s", c.label, diff)
		}
	}
}

// Finding 4: A receives two rewards in one message, worth 5 and 2, and an
// anchored move naming the second sends one to a wallet outside the report;
// A then sells one. A move that is not carried takes the reward lots of its
// message as at 762a031, so A keeps the reward at 2.
func TestTenthReviewUncarriedAnchoredMoveAsBefore(t *testing.T) {
	a := ownWalletA
	r := ownReward(a, ownDay1, 1, 5, 7)
	r.TxHash, r.PriceUserSupplied = "A", true
	r2 := r
	r2.SubIndex, r2.PriceUSD, r2.ValueUSD = 1, d(2), d(2)
	q := tenthMove(a, a, ownOutside, 7)
	q.SubIndex, q.Detail, q.PriceMissing, q.PriceUSD, q.ValueUSD = 2, anchoredMove(1), true, d(0), d(0)
	sale := ownSale(a, ownDay1.Add(time.Hour), 1, 9)
	rows := []Row{r, r2, q, sale}
	for _, f := range [][]Form8949Row{Build8949(rows), form8949ForWallet(rowsOfWallet(rows, a), a, false)} {
		if len(f) != 1 || f[0].BasisUnknown || !f[0].CostBasis.Equal(d(2)) || !f[0].GainLoss.Equal(d(7)) {
			t.Fatalf("%+v, want basis 2 and gain 7", f)
		}
	}
	if p := BuildPositions(rows[:3], ownDay1.AddDate(0, 0, 1), func(string) (decimal.Decimal, bool) { return d(10), true }); len(p) != 1 || !p[0].CostBasisUSD.Equal(d(2)) {
		t.Fatalf("positions %+v, want the reward at 2 left", p)
	}
}

// Finding 5: marking again is marking once. The two sends of finding 2 are
// marked alone, so they pair; marked again with the reward move of their
// block read since, they are walled off, with no pairing left behind and the
// tags they had before. Every row equals the rows marked once, and the
// walled sends marked again alone pair with no mark left behind.
func TestTenthReviewMarkingAgainIsMarkingOnce(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	z := anchoredMove(0)
	for _, tag := range []string{"", TagInternalTransfer} {
		rows := ninthPrice([]Row{
			ninthReward(a, 0), ninthMove(a, a, b, 1, z), ninthMove(b, a, b, 1, z),
			ninthSend(b, b, a, ninthTx, ownDay1), ninthSend(a, b, a, ninthTx, ownDay1),
		}, map[int]string{0: "5"})
		rows[3].UserTag, rows[4].UserTag = tag, tag
		first := MarkOwnTransfers(append([]Row(nil), rows[3:]...), ownTwoWallets())
		if !first[0].OwnTransfer || !first[1].OwnTransfer {
			t.Fatalf("tag %q: the sends alone should pair", tag)
		}
		again := MarkOwnTransfers(append(append([]Row(nil), first...), rows[:3]...), ownTwoWallets())
		once := MarkOwnTransfers(append(append([]Row(nil), rows[3:]...), rows[:3]...), ownTwoWallets())
		for i := range again {
			if !reflect.DeepEqual(again[i], once[i]) {
				t.Fatalf("tag %q, row %d marked again %+v, once %+v", tag, i, again[i], once[i])
			}
		}
		for _, r := range again[:2] {
			if r.OwnTransfer || r.ownPair != 0 || r.OwnTransferUnpaired != ownUnpairedRewardMove || r.UserTag != tag {
				t.Fatalf("tag %q: %s send paired %v (%d), mark %q, tag %q", tag, r.wallet, r.OwnTransfer, r.ownPair, r.OwnTransferUnpaired, r.UserTag)
			}
		}
		twice := MarkOwnTransfers(append([]Row(nil), once...), ownTwoWallets())
		if !reflect.DeepEqual(twice, once) {
			t.Fatalf("tag %q: marking the marked rows again changed them", tag)
		}
		if lone := MarkOwnTransfers(append([]Row(nil), first...), []string{a}); lone[0].OwnTransfer || lone[0].ownPair != 0 || lone[0].UserTag != tag {
			t.Fatalf("tag %q: marked again for one wallet, the send stays paired %+v", tag, lone[0])
		}
		for _, r := range MarkOwnTransfers(append([]Row(nil), once[:2]...), ownTwoWallets()) {
			if !r.OwnTransfer || r.OwnTransferUnpaired != "" {
				t.Fatalf("tag %q: the sends marked again alone: paired %v, mark %q", tag, r.OwnTransfer, r.OwnTransferUnpaired)
			}
		}
	}
}

// Lot ties come out the same whichever wallet's address sorts first. A and
// B each receive a reward in a block with two transactions and no stored
// positions, A's in transaction P and B's in Q, and A sends one to B in the
// next block, an own transfer. Carried, A's lot and B's own would share a
// date with no order the chain gives between them, so the transfer is not
// paired, its legs carry order_unconfirmed, every wallet comes out as on
// its own, and B's sale takes its own reward at 5, gain 4, in every read
// order, whether A's address sorts before B's or after it (twelfth review).
func TestTenthReviewTiesDoNotFollowTheWalletName(t *testing.T) {
	b := ownWalletB
	for _, a := range []string{ownWalletA, "cosmos1ownc"} {
		ra := ownReward(a, ownDay1, 1, 2, 7)
		ra.TxHash = "P"
		rb := ownReward(b, ownDay1, 1, 5, 8)
		rb.TxHash = "Q"
		at := ownDay1.Add(time.Minute)
		rows := []Row{ra, rb, ownLeg(a, a, b, "Y", at, 1, 4), ownLeg(b, a, b, "Y", at, 1, 4), ownSale(b, at.Add(time.Hour), 1, 9)}
		for i, read := range readOrders(rows, 8, 1) {
			markOrderUnconfirmed(read)
			on, unpaired, diff := ownOffDiff(read, []string{a, b})
			if diff != "" || unpaired != 2 {
				t.Fatalf("A %s, read order %d: %d legs marked, %s", a[len(a)-4:], i, unpaired, diff)
			}
			f := form8949ForWallet(on, b, true)
			if len(f) != 1 || !f[0].CostBasis.Equal(d(5)) || !f[0].GainLoss.Equal(d(4)) {
				t.Fatalf("A %s, read order %d: B's lines %+v, want the sale at basis 5 with gain 4", a[len(a)-4:], i, f)
			}
		}
	}
}

// A pays B one coin it has no lot for, a paired own transfer in transaction
// Q, after B's reward worth 5 in transaction P of the same block. The part
// A had no lot for reaches B as a receipt of unknown basis at the
// transfer's place in the replay, after the reward, so B's sale takes the
// reward at 5.
func TestTenthReviewShortReceiptKeepsItsReplayPlace(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	early := ownDay1.AddDate(0, 0, -1)
	gone := ownSale(a, early.Add(time.Hour), 1, 4)
	gone.TxHash = "GONE"
	reward := ownReward(b, ownDay1, 1, 5, 7)
	reward.TxHash = "P"
	rows := positioned([]Row{ownReward(a, early, 1, 3, 3), gone, reward, ownLeg(a, a, b, "Q", ownDay1, 1, 4), ownLeg(b, a, b, "Q", ownDay1, 1, 4), ownSale(b, ownDay1.Add(time.Hour), 1, 9)}, "P", "Q")
	for i, read := range readOrders(rows, 8, 3) {
		markOrderUnconfirmed(read)
		read = MarkOwnTransfers(read, ownTwoWallets())
		f := form8949ForWallet(read, b, true)
		if !hasOwnTransfer(read) || len(f) != 1 || f[0].BasisUnknown || !f[0].CostBasis.Equal(d(5)) || !f[0].GainLoss.Equal(d(4)) {
			t.Fatalf("read order %d: B's lines %+v, want the sale of the reward at 5 with gain 4", i, f)
		}
	}
}

// A message pays A a reward worth 5, sells one, pays a reward worth 2 and
// moves 2 out naming the first reward, which holds only 1, so the rows do
// not say which rewards the move takes. Every move of the message names its
// reward row, so its rows keep their stored places, the move right after
// the reward it names, as at 762a031: the move takes the reward at 5, the
// sale finds no lot, and A keeps the reward at 2. A report with own
// transfers on marks the message.
func TestTenthReviewMarkedMessageKeepsItsStoredPlaces(t *testing.T) {
	a := ownWalletA
	r0 := ownReward(a, ownDay1, 1, 5, 7)
	r0.TxHash = "A"
	sale := ownSale(a, ownDay1, 1, 9)
	sale.TxHash, sale.MessageID, sale.SubIndex = "A", 7, 1
	r2 := r0
	r2.SubIndex, r2.PriceUSD, r2.ValueUSD = 2, d(2), d(2)
	move := tenthMove(a, a, ownOutside, 7)
	move.SubIndex, move.Amount, move.ValueUSD = 3, d(2), d(10)
	price := func(string) (decimal.Decimal, bool) { return d(10), true }
	for i, read := range readOrders([]Row{r0, sale, r2, move}, 8, 4) {
		markOrderUnconfirmed(read)
		if !hasOrderUnconfirmed(jointMarked(read)) {
			t.Fatalf("read order %d: the message is not marked", i)
		}
		f := form8949ForWallet(read, a, false)
		p := BuildPositions(read, ownDay1.AddDate(0, 0, 1), price)
		if len(f) != 1 || !f[0].BasisUnknown || len(p) != 1 || !p[0].Quantity.Equal(d(1)) || !p[0].CostBasisUSD.Equal(d(2)) {
			t.Fatalf("read order %d: lines %+v, positions %+v, want the sale at no known basis and the reward at 2 held", i, f, p)
		}
	}
}

// A row the reader marked OrderUnconfirmed opens its block, though the
// stored facts of the rows given place it: A's send to B there is not
// paired and A's reward move to B in it is not carried, both marked
// order_unconfirmed.
func TestTenthReviewReaderMarkOpensTheBlock(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	reward := ownReward(a, ownDay1, 1, 5, 7)
	reward.TxHash = "A"
	sent, got := ownLeg(a, a, b, "Y", ownDay1, 1, 4), ownLeg(b, a, b, "Y", ownDay1, 1, 4)
	sent.MessageID, got.MessageID = 20, 20
	rows := positioned([]Row{reward, tenthMove(a, a, b, 7), tenthMove(b, a, b, 7), sent, got}, "A", "Y")
	markOrderUnconfirmed(rows)
	if hasOrderUnconfirmed(rows) {
		t.Fatal("the stored facts should place every row")
	}
	rows[3].OrderUnconfirmed = true
	for _, r := range MarkOwnTransfers(rows, ownTwoWallets()) {
		if (r.isRewardMove() || r.TxHash == "Y") && (r.OwnTransfer || r.movePair != 0 || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed) {
			t.Fatalf("%s row of %s: paired %v, carried %v, mark %q", r.wallet, r.TxHash, r.OwnTransfer, r.movePair != 0, r.OwnTransferUnpaired)
		}
	}
}
