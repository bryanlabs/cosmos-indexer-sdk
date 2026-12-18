package taxapi

import (
	"fmt"
	"math/rand"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// The four orderings the fourth review of OPS-827 reproduced. Each replay
// must hold exactly what the chain left, with every lot's basis known, from
// stored facts only: the transaction's index in its block, the message's
// index, and the reward row a withdraw-address move pays out.

func reviewPosition(rows []Row, at time.Time, wallet, denom string) Position {
	for _, p := range buildPositions(rows, at, func(string) (decimal.Decimal, bool) { return d(10), true }, true, wallet) {
		if p.Denom == denom {
			return p
		}
	}
	return Position{}
}

func reviewPlaces(t *testing.T, stmts []string, events []tax.TaxableEvent, fees []feeRec, rows []Row) {
	t.Helper()
	db := isolatedAPIFixtureDB(t)
	for _, q := range append([]string{
		`CREATE TABLE txes (id bigint PRIMARY KEY, hash text)`,
		`CREATE TABLE messages (id bigint PRIMARY KEY, tx_id bigint, message_index int)`,
		`CREATE TABLE tx_block_positions (tx_id bigint PRIMARY KEY, block_index int NOT NULL)`,
	}, stmts...) {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	p, err := (&Server{db: db}).loadExecPositions(events, fees)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		rows[i].txSeq, rows[i].hasTxSeq = p.txSeq[rows[i].TxHash]
		if rows[i].MessageID != 0 {
			rows[i].MessageIndex, rows[i].hasMessageIndex = p.msgIndex[rows[i].MessageID]
		}
	}
}

// Finding 1: a transaction backfilled after a later one has the lower
// message ids. The stored block index puts the reward first, so the sale
// spends it.
func TestReviewBackfilledTransactionKeepsBlockOrder(t *testing.T) {
	a, at := ownWalletA, ownDay1
	reward, sale := ownReward(a, at, 1, 3, 20), ownSale(a, at, 1, 3)
	reward.TxHash, sale.TxHash, sale.MessageID = "T", "U", 30
	rows := []Row{reward, sale}
	reviewPlaces(t, []string{
		`INSERT INTO txes VALUES (1, 'T'), (2, 'U')`,
		`INSERT INTO messages VALUES (20, 1, 0), (10, 2, 0), (30, 2, 1)`,
		`INSERT INTO tx_block_positions VALUES (1, 0), (2, 1)`,
	}, []tax.TaxableEvent{{Timestamp: at, TxHash: "T", MessageID: 20}, {Timestamp: at, TxHash: "U", MessageID: 30}}, nil, rows)
	if first := lotOrder(rows, false, lotAsset)[0].TxHash; first != "T" {
		t.Fatalf("first transaction %s, want T", first)
	}
	if f := Build8949(rows); len(f) != 1 || f[0].BasisUnknown {
		t.Fatalf("sale lines %+v, want one with known basis", f)
	}
	if q := ownPositionOf(rows, at, a).Quantity; !q.IsZero() {
		t.Fatalf("A holds %s, want 0", q)
	}
	markOrderUnconfirmed(rows)
	if hasOrderUnconfirmed(rows) {
		t.Fatal("both positions are stored")
	}
}

// Finding 1 without stored positions: the rows keep their read order with
// receipts first, so the replay still holds what the chain did, and they are
// marked for review.
func TestReviewUnplacedBlockReceiptsFirstAndMarked(t *testing.T) {
	a, at := ownWalletA, ownDay1
	reward, sale := ownReward(a, at, 1, 3, 20), ownSale(a, at, 1, 3)
	reward.TxHash, sale.TxHash, sale.MessageID = "T", "U", 30
	rows := []Row{sale, reward}
	if f := Build8949(rows); len(f) != 1 || f[0].BasisUnknown {
		t.Fatalf("sale lines %+v, want one with known basis", f)
	}
	if q := ownPositionOf(rows, at, a).Quantity; !q.IsZero() {
		t.Fatalf("A holds %s, want 0", q)
	}
	markOrderUnconfirmed(rows)
	for _, r := range rows {
		if !r.OrderUnconfirmed {
			t.Fatalf("%s not marked", r.TxHash)
		}
	}
}

// Finding 4: a failed transaction that paid only its fee ran before the
// transfer in the same block. Its stored index places its fee first, so the
// fee takes the older lot.
func TestReviewFailedTransactionFeeKeepsBlockOrder(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	out, in := ownLeg(a, a, b, "T", at, 1, 3), ownLeg(b, a, b, "T", at, 1, 3)
	fee := ownFee(a, "F", at)
	old := ownReward(a, at.Add(-48*time.Hour), 1, 2, 1)
	old.Amount = fee.Amount
	newer := ownReward(a, at.Add(-24*time.Hour), 1, 4, 2)
	rows := MarkOwnTransfers([]Row{old, newer, out, in, fee}, ownTwoWallets())
	reviewPlaces(t, []string{
		`INSERT INTO txes VALUES (1, 'T'), (3, 'F')`,
		`INSERT INTO messages VALUES (7, 1, 0)`,
		`INSERT INTO tx_block_positions VALUES (1, 7), (3, 3)`,
	}, []tax.TaxableEvent{{Timestamp: at, TxHash: "T", MessageID: 7}}, []feeRec{{Hash: "F", Ts: at}}, rows)
	f := build8949(rows, true)
	if len(f) == 0 || !f[0].CostBasis.Equal(decimal.RequireFromString("0.02")) {
		t.Fatalf("fee lines %+v, want the older lot's 0.02 basis", f)
	}
	if got := ownPositionOf(rows, at, b).CostBasisUSD; !got.Equal(d(4)) {
		t.Fatalf("B basis %s, want 4", got)
	}
}

// Finding 3: two equal withdrawals around a withdraw-address change. The
// move names its reward row, so it follows the second withdrawal and A keeps
// nothing it did not receive.
func TestReviewMoveFollowsTheRewardItNames(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	reward := func(sub int, n int64) Row {
		r := ownReward(a, at, n, 3, 7)
		r.TxHash, r.SubIndex = "T", sub
		return r
	}
	out, in := ownLeg(a, a, b, "T", at, 1, 3), ownLeg(b, a, b, "T", at, 1, 3)
	out.SubIndex, in.SubIndex = 1, 1
	move := []Row{out, in}
	for i := range move {
		move[i].SubIndex, move[i].RewardTrigger, move[i].Detail = 3, tax.TriggerWithdrawAddress, anchoredMove(2)
	}
	rows := MarkOwnTransfers([]Row{reward(0, 1), out, in, reward(2, 1), move[0], move[1]}, ownTwoWallets())
	pa, pb := ownPositionOf(rows, at, a), ownPositionOf(rows, at, b)
	if !pa.Quantity.IsZero() || !pb.Quantity.Equal(d(2)) || !pb.BasisUnknownQty.IsZero() {
		t.Fatalf("A %s, B %s with %s unknown; want 0, 2, 0", pa.Quantity, pb.Quantity, pb.BasisUnknownQty)
	}
	markOrderUnconfirmed(rows)
	if hasOrderUnconfirmed(rows) {
		t.Fatal("every move names its reward row")
	}
}

// Finding 2: a payment from two validators repeats a denomination, then the
// withdraw address spends, then a later withdrawal pays it again. Each move
// follows the reward row it names, so B spends only what had arrived.
func TestReviewMovesFollowRewardsAcrossRepeatedDenoms(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	reward := func(sub int, n int64) Row {
		r := ownReward(a, at, n, 3, 7)
		r.TxHash, r.SubIndex = "T", sub
		return r
	}
	token := func(r Row) Row {
		r.Denom, r.Symbol = ibcX, "X"
		return r
	}
	move := func(sub int, n int64, anchor int) []Row {
		out, in := ownLeg(a, a, b, "T", at, n, 3), ownLeg(b, a, b, "T", at, n, 3)
		rows := []Row{out, in}
		for i := range rows {
			rows[i].SubIndex, rows[i].RewardTrigger, rows[i].Detail = sub, tax.TriggerWithdrawAddress, anchoredMove(anchor)
		}
		return rows
	}
	send := ownLeg(b, b, ownOutside, "T", at, 6, 3)
	send.SubIndex = 6
	rows := []Row{reward(0, 1), token(reward(1, 1)), reward(2, 2), token(reward(3, 1)), reward(4, 3), send, reward(7, 4)}
	rows = append(rows, move(8, 1, 0)...)
	for _, r := range move(9, 2, 3) {
		rows = append(rows, token(r))
	}
	rows = append(rows, move(10, 5, 4)...)
	rows = append(rows, move(11, 4, 7)...)
	if p := reviewPosition(rows, at, b, apiUatom); !p.Quantity.Equal(d(4)) || !p.BasisUnknownQty.IsZero() {
		t.Fatalf("B holds %s ATOM with %s unknown, want 4 and 0", p.Quantity, p.BasisUnknownQty)
	}
	if p := reviewPosition(rows, at, b, ibcX); !p.Quantity.Equal(d(2)) {
		t.Fatalf("B holds %s X, want 2", p.Quantity)
	}
	if p := reviewPosition(rows, at, a, apiUatom); !p.Quantity.IsZero() {
		t.Fatalf("A holds %s ATOM, want 0", p.Quantity)
	}
}

// Finding 2 with moves stored before the parser named their reward rows:
// the message's receipts go first, moves next, spends last, so no coin is
// spent before it arrives, and the message is marked for review.
func TestReviewUnanchoredMovesReceiptsFirstAndMarked(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	reward := func(sub int, n int64) Row {
		r := ownReward(a, at, n, 3, 7)
		r.TxHash, r.SubIndex = "T", sub
		return r
	}
	move := func(sub int, n int64) []Row {
		out, in := ownLeg(a, a, b, "T", at, n, 3), ownLeg(b, a, b, "T", at, n, 3)
		rows := []Row{out, in}
		for i := range rows {
			rows[i].SubIndex, rows[i].RewardTrigger = sub, tax.TriggerWithdrawAddress
		}
		return rows
	}
	send := ownLeg(b, b, ownOutside, "T", at, 6, 3)
	send.SubIndex = 6
	rows := []Row{reward(0, 1), reward(2, 2), reward(4, 3), send, reward(7, 4)}
	rows = append(rows, move(8, 1)...)
	rows = append(rows, move(10, 5)...)
	rows = append(rows, move(11, 4)...)
	if p := reviewPosition(rows, at, b, apiUatom); !p.Quantity.Equal(d(4)) || !p.BasisUnknownQty.IsZero() {
		t.Fatalf("B holds %s ATOM with %s unknown, want 4 and 0", p.Quantity, p.BasisUnknownQty)
	}
	if p := reviewPosition(rows, at, a, apiUatom); !p.Quantity.IsZero() {
		t.Fatalf("A holds %s ATOM, want 0", p.Quantity)
	}
	markOrderUnconfirmed(rows)
	for _, r := range rows {
		if !r.OrderUnconfirmed {
			t.Fatalf("%s/%d not marked", r.Category, r.SubIndex)
		}
	}
}

// The orderings the fifth review of OPS-827 reproduced.

// fifthRoundTrip is A sending one coin to B and B sending one back in one
// block, in two transactions without stored positions, read in the given
// order, marked and paired. A holds held of it beforehand.
func fifthRoundTrip(wallets []string, held int64, reverse bool) []Row {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	var rows []Row
	if held > 0 {
		rows = append(rows, ownReward(a, at.Add(-time.Hour), held, 3, 1))
	}
	for _, w := range []string{a, b} {
		x, y := ownLeg(w, a, b, "X", at, 1, 3), ownLeg(w, b, a, "Y", at, 1, 3)
		y.MessageID = 8
		rows = append(rows, x, y)
	}
	if reverse {
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
	}
	markOrderUnconfirmed(rows)
	return MarkOwnTransfers(rows, wallets)
}

// Finding 1: A sends one coin to B and B sends one back in one block whose
// transaction order is not stored. The coin that goes round never leaves
// A, so the round trip ends where it began: A holds its coin at its basis
// and B nothing, in either read order, and every row of the block is
// marked.
func TestReviewRoundTripWithoutPositionsKeepsHoldings(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	end := at.AddDate(0, 0, 1)
	for _, reverse := range []bool{false, true} {
		rows := fifthRoundTrip(ownTwoWallets(), 1, reverse)
		for _, r := range rows {
			if r.Time.Equal(at) && !r.OrderUnconfirmed {
				t.Fatalf("reverse %v: %s/%s not marked", reverse, r.wallet, r.TxHash)
			}
		}
		pa, pb := ownPositionOf(rows, end, a), ownPositionOf(rows, end, b)
		if !pa.Quantity.Equal(d(1)) || !pa.BasisUnknownQty.IsZero() || !pa.CostBasisUSD.Equal(d(3)) || !pb.Quantity.IsZero() {
			t.Fatalf("reverse %v: A=%s (basis %s, %s unknown) B=%s; want A=1 at basis 3, B=0", reverse, pa.Quantity, pa.CostBasisUSD, pa.BasisUnknownQty, pb.Quantity)
		}
		sold := build8949(append(rows, ownSale(a, end, 1, 5)), true)
		if len(sold) != 1 || sold[0].BasisUnknown || !sold[0].CostBasis.Equal(d(3)) || sold[0].Address != a {
			t.Fatalf("reverse %v: A's later sale %+v, want its own lot at basis 3", reverse, sold)
		}
	}
}

// Finding 1 around three wallets: A sends to B, B to C and C back to A in
// one block without positions. The coin goes round to where it started.
func TestReviewOwnTransferCycleOfThree(t *testing.T) {
	a, b, c, at := ownWalletA, ownWalletB, "cosmos1ownc", ownDay1
	wallets := []string{a, b, c}
	rows := []Row{ownReward(a, at.Add(-time.Hour), 1, 3, 1)}
	for i, hop := range [][2]string{{a, b}, {b, c}, {c, a}} {
		for _, w := range hop {
			r := ownLeg(w, hop[0], hop[1], "H"+strconv.Itoa(i), at, 1, 3)
			r.MessageID = uint(20 + i)
			rows = append(rows, r)
		}
	}
	markOrderUnconfirmed(rows)
	rows = MarkOwnTransfers(rows, wallets)
	end := at.AddDate(0, 0, 1)
	for _, w := range wallets {
		want := decimal.Zero
		if w == a {
			want = d(1)
		}
		if p := ownPositionOf(rows, end, w); !p.Quantity.Equal(want) || !p.BasisUnknownQty.IsZero() {
			t.Fatalf("%s holds %s (%s unknown), want %s", w, p.Quantity, p.BasisUnknownQty, want)
		}
	}
}

// Finding 1 when neither wallet had a lot: each wallet sends what it
// receives, so no wallet's net flow in the block is short and the block
// makes up nothing, in either read order. The coin the chain needed sat
// outside our view before the block, in one of the wallets, and which one
// is not stored; a later spend of it finds no lot, as without the block.
// (The fifth round made one coin up here; the sixth round's rule that a
// block funds exactly its net flows replaces that.)
func TestReviewRoundTripWithoutLotsMakesUpNothing(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	end := at.AddDate(0, 0, 1)
	for _, reverse := range []bool{false, true} {
		rows := fifthRoundTrip(ownTwoWallets(), 0, reverse)
		if pa, pb := ownPositionOf(rows, end, a), ownPositionOf(rows, end, b); !pa.Quantity.IsZero() || !pb.Quantity.IsZero() {
			t.Fatalf("reverse %v: A=%s B=%s, want nothing held", reverse, pa.Quantity, pb.Quantity)
		}
		if f := build8949(rows, true); len(f) != 0 {
			t.Fatalf("reverse %v: lines %+v, want none", reverse, f)
		}
		sold := build8949(append(rows, ownSale(a, end, 1, 5)), true)
		if len(sold) != 1 || !sold[0].BasisUnknown || sold[0].DateAcquired != apiVariousDates {
			t.Fatalf("reverse %v: A's next-day sale %+v, want one line with no lot", reverse, sold)
		}
	}
}

// Finding 3: one MsgExec pays another delegator's reward to B, then B's own
// reward, both one unit of an unpriced asset, and only the incoming move has
// a price, the person's. The move names no reward row, so whether B got it
// before or after its own reward is not stored, and that decides which lot
// B's later sale takes. The message is marked. The same rows with the move
// naming its reward row are not, nor is a message in which B acquires
// nothing else of the moved asset.
func TestReviewUnanchoredIncomingMoveBesideRewardMarked(t *testing.T) {
	b, at, x := ownWalletB, ownDay1, strings.Repeat("A", 64)
	build := func(detail string, rewardDenom, rewardSymbol string) []Row {
		rows := []Row{ownReward(b, at, 1, 0, 7), ownLeg(b, ownOutside, b, x, at, 1, 0), ownSale(b, at.Add(time.Hour), 1, 5)}
		rows[0].Denom, rows[0].Symbol = rewardDenom, rewardSymbol
		for i := 0; i < 2; i++ {
			rows[i].TxHash, rows[i].SubIndex, rows[i].PriceMissing, rows[i].hasMessageIndex = x, i+1, true, true
		}
		rows[1].RewardTrigger, rows[1].Detail = tax.TriggerWithdrawAddress, detail
		applyUserPrices(rows, AssetDecisions{DecisionKeyPricePrefix + rows[1].rowKey(): {ValueUSD: "4"}})
		markOrderUnconfirmed(rows)
		return rows
	}
	rows := build("", apiUatom, apiSymbolATOM)
	if !rows[0].OrderUnconfirmed || !rows[1].OrderUnconfirmed || rows[2].OrderUnconfirmed {
		t.Fatalf("marks %v %v %v, want the message's two rows", rows[0].OrderUnconfirmed, rows[1].OrderUnconfirmed, rows[2].OrderUnconfirmed)
	}
	anchored := build(anchoredMove(0), apiUatom, apiSymbolATOM)
	if hasOrderUnconfirmed(anchored) {
		t.Fatal("the move names its reward row")
	}
	if f := Build8949(anchored); len(f) != 1 || f[0].BasisUnknown || !f[0].CostBasis.Equal(d(4)) {
		t.Fatalf("with the move placed first the sale takes its lot: %+v", f)
	}
	if hasOrderUnconfirmed(build("", ibcX, "X")) {
		t.Fatal("B's reward is another asset, so the move's place changes no lot")
	}
}

// The orderings the sixth review of OPS-827 reproduced.

// readOrders is rows in their order, reversed, and n seeded shuffles of
// them.
func readOrders(rows []Row, n int, seed int64) [][]Row {
	rev := make([]Row, len(rows))
	for i, r := range rows {
		rev[len(rows)-1-i] = r
	}
	out := [][]Row{append([]Row(nil), rows...), rev}
	rng := rand.New(rand.NewSource(seed))
	for i := 0; i < n; i++ {
		s := append([]Row(nil), rows...)
		rng.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
		out = append(out, s)
	}
	return out
}

// sixthBlock is the transfers named in order, each from one wallet to
// another, every one its own transaction in one block without positions,
// both legs read.
func sixthBlock(at time.Time, hops map[string][3]string) []Row {
	names := make([]string, 0, len(hops))
	for n := range hops {
		names = append(names, n)
	}
	sort.Strings(names)
	var rows []Row
	for i, n := range names {
		h := hops[n]
		amount, _ := strconv.ParseInt(h[2], 10, 64)
		for _, w := range []string{h[0], h[1]} {
			r := ownLeg(w, h[0], h[1], n, at, amount, 3)
			r.MessageID = uint(40 + i)
			rows = append(rows, r)
		}
	}
	return rows
}

// Finding 1: A and B start with one coin each. A sends B one, B sends A
// two, and A sends B two, in one block without positions. Around the cycle
// two coins never leave, so A sends B its one coin and holds nothing, and
// B holds two, both of known basis, in every read order. Read backwards
// the replay used to hold three.
func TestReviewPartialCycleHoldsNetFlows(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	start := []Row{ownReward(a, h.Add(-time.Hour), 1, 3, 1), ownReward(b, h.Add(-2*time.Hour), 1, 4, 2)}
	block := sixthBlock(h, map[string][3]string{"X": {a, b, "1"}, "Y": {b, a, "2"}, "Z": {a, b, "2"}})
	for n, rows := range readOrders(append(start, block...), 40, 1) {
		markOrderUnconfirmed(rows)
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		pa, pb := ownPositionOf(rows, h, a), ownPositionOf(rows, h, b)
		if !pa.Quantity.IsZero() || !pb.Quantity.Equal(d(2)) || !pb.BasisUnknownQty.IsZero() || !pb.CostBasisUSD.Equal(d(7)) {
			t.Fatalf("order %d: A=%s B=%s (basis %s, %s unknown); want A=0, B=2 at basis 7", n, pa.Quantity, pb.Quantity, pb.CostBasisUSD, pb.BasisUnknownQty)
		}
	}
}

// Finding 2: C starts with three coins at 3 and sends A one and B two, and
// B sends C one back, paying a fee of 0.01 on it, in one block without
// positions. B's fee comes from the coins B receives in the block, so in
// every read order A and C hold one coin each and B 0.99, and the fee line
// has its basis of 0.03.
func TestReviewFeeBesideWaitingTransferIsPaid(t *testing.T) {
	a, b, c, h := ownWalletA, ownWalletB, "cosmos1ownc", ownDay1
	rows := append([]Row{ownReward(c, h.Add(-time.Hour), 3, 3, 1)}, sixthBlock(h, map[string][3]string{"P": {c, a, "1"}, "Q": {c, b, "2"}, "R": {b, c, "1"}})...)
	rows = append(rows, ownFee(b, "R", h))
	for n, rows := range readOrders(rows, 40, 2) {
		markOrderUnconfirmed(rows)
		rows = MarkOwnTransfers(rows, []string{a, b, c})
		for w, want := range map[string]string{a: "1", b: "0.99", c: "1"} {
			p := ownPositionOf(rows, h, w)
			if !p.Quantity.Equal(decimal.RequireFromString(want)) || !p.BasisUnknownQty.IsZero() || !p.CostBasisUSD.Equal(p.Quantity.Mul(d(3)).Round(2)) {
				t.Fatalf("order %d: %s holds %s (basis %s, %s unknown), want %s at 3", n, w, p.Quantity, p.CostBasisUSD, p.BasisUnknownQty, want)
			}
		}
		f := build8949(rows, true)
		if len(f) != 1 || f[0].Address != b || f[0].BasisUnknown || !f[0].CostBasis.Equal(decimal.RequireFromString("0.03")) {
			t.Fatalf("order %d: fee lines %+v, want B's fee at basis 0.03", n, f)
		}
	}
}

// Finding 3: one message pays two equal rewards to A and moves one of them
// out to another address, the move naming no reward row. Only the first
// reward has a price, the person's, and which reward the move took decides
// the basis A keeps. The message is marked. With the move naming its
// reward row, or with one reward, it is not.
func TestReviewUnanchoredOutgoingMoveBesideTwoRewardsMarked(t *testing.T) {
	a, h, x := ownWalletA, ownDay1, strings.Repeat("A", 64)
	build := func(rewards int, detail string) []Row {
		var rows []Row
		for i := 0; i < rewards; i++ {
			rows = append(rows, ownReward(a, h, 1, 0, 7))
		}
		rows = append(rows, ownLeg(a, a, ownOutside, "T", h, 1, 0))
		for i := range rows {
			rows[i].TxHash, rows[i].SubIndex, rows[i].PriceMissing, rows[i].hasMessageIndex = x, i, true, true
		}
		move := &rows[len(rows)-1]
		move.RewardTrigger, move.Detail = tax.TriggerWithdrawAddress, detail
		rows = append(rows, ownSale(a, h.Add(time.Hour), 1, 5))
		markOrderUnconfirmed(rows)
		return rows
	}
	rows := build(2, "")
	for i, r := range rows {
		if r.OrderUnconfirmed != (i < 3) {
			t.Fatalf("row %d (%s %s) marked %v", i, r.Category, r.Direction, r.OrderUnconfirmed)
		}
	}
	if hasOrderUnconfirmed(build(2, anchoredMove(1))) {
		t.Fatal("the move names its reward row")
	}
	if hasOrderUnconfirmed(build(1, "")) {
		t.Fatal("the move has one reward lot to take")
	}
}

// Finding 4: an unanchored incoming move and a reward of two flagged IBC
// denoms in one message, which the person's decisions map to one token X at
// 4 and 2 a unit. Before the decisions the two are different assets, after
// them they compete for the place in A's queue, so the reviewed rows are
// marked. With the move naming its reward row they are not.
func TestReviewAssetOverrideMarksCompetingAcquisitions(t *testing.T) {
	a, h := ownWalletA, ownDay1
	for _, detail := range []string{"", anchoredMove(0)} {
		rows := []Row{ownReward(a, h, 1, 0, 7), ownLeg(a, ownOutside, a, "T", h, 1, 0), ownSale(a, h.Add(time.Hour), 1, 5)}
		dec := AssetDecisions{}
		for i, v := range []string{"2", "4"} {
			x := &rows[i]
			x.TxHash, x.SubIndex, x.PriceMissing = "T", i+1, true
			x.Denom, x.Symbol = "ibc/"+strings.Repeat(v, 64), "X"
			attachSpamEvidence(x, tax.TaxableEvent{Denom: x.Denom, MessageID: 7, SubIndex: i + 1}, apiMainnet, a, "claim https://example.org")
			dec[DecisionKeyDenomPrefix+x.Denom] = AssetDecision{Mode: AssetDecisionOverride, Token: "X", UnitValueUSD: v}
		}
		rows[1].RewardTrigger, rows[1].Detail, rows[2].Symbol = tax.TriggerWithdrawAddress, detail, "X"
		markOrderUnconfirmed(rows)
		if hasOrderUnconfirmed(rows) {
			t.Fatalf("detail %q: marked before the decisions", detail)
		}
		out, err := applyReviewedRows(rows, dec, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := out[0].OrderUnconfirmed && out[1].OrderUnconfirmed; got != (detail == "") || out[2].OrderUnconfirmed {
			t.Fatalf("detail %q: marks %v %v %v", detail, out[0].OrderUnconfirmed, out[1].OrderUnconfirmed, out[2].OrderUnconfirmed)
		}
	}
}

// netBlock is a random block for TestOwnTransferBlockFundsNetFlows: rows
// of earlier blocks that give the wallets their lots, then one block of two
// or more transactions without positions mixing own transfers both ways,
// fees, a reward and a sale. net is each wallet's net flow of each asset
// (wallet, then asset) and seen each asset's coins the rows bring in less
// those they spend, across the wallets; basis is the known basis of every
// lot the rows bring in.
type netBlock struct {
	wallets []string
	start   []Row
	block   []Row
	net     map[string]map[string]decimal.Decimal
	seen    map[string]decimal.Decimal
	basis   decimal.Decimal
}

func randomNetBlock(rng *rand.Rand) netBlock {
	all := []string{ownWalletA, ownWalletB, "cosmos1ownc", "cosmos1ownd"}
	type asset struct{ symbol, denom string }
	assets := []asset{{apiSymbolATOM, apiUatom}, {"OSMO", "uosmo"}}[:1+rng.Intn(2)]
	nb := netBlock{wallets: all[:2+rng.Intn(3)], net: map[string]map[string]decimal.Decimal{}, seen: map[string]decimal.Decimal{}}
	flow := func(w, a string, q decimal.Decimal) {
		if nb.net[w] == nil {
			nb.net[w] = map[string]decimal.Decimal{}
		}
		nb.net[w][a] = nb.net[w][a].Add(q)
	}
	at := ownDay1
	set := func(r *Row, as asset, amount decimal.Decimal, price int64) {
		r.Symbol, r.Denom, r.Amount, r.PriceUSD, r.ValueUSD = as.symbol, as.denom, amount, d(price), amount.Mul(d(price))
	}
	receive := func(w string, as asset, when time.Time, hash string, msg uint) Row {
		amount, price := d(1+rng.Int63n(3)), 1+rng.Int63n(5)
		r := ownReward(w, when, 1, 1, msg)
		set(&r, as, amount, price)
		r.TxHash = hash
		flow(w, as.symbol, amount)
		nb.seen[as.symbol] = nb.seen[as.symbol].Add(amount)
		nb.basis = nb.basis.Add(r.ValueUSD)
		return r
	}
	n := 0
	for _, w := range nb.wallets {
		for _, as := range assets {
			for k := rng.Intn(3); k > 0; k-- {
				n++
				nb.start = append(nb.start, receive(w, as, at.Add(-time.Duration(n)*time.Hour), "START"+strconv.Itoa(n), uint(1000+n)))
			}
		}
	}
	ops := 2 + rng.Intn(5)
	kinds := make([]int, ops)
	for i := range kinds {
		kinds[i] = rng.Intn(10)
	}
	if kinds[0] > 4 {
		kinds[0] = 0
	}
	sent := map[string]string{}
	hashes := map[string]bool{}
	for i, kind := range kinds {
		w := nb.wallets[rng.Intn(len(nb.wallets))]
		as := assets[rng.Intn(len(assets))]
		id := strconv.Itoa(i)
		switch {
		case kind <= 4:
			to := nb.wallets[rng.Intn(len(nb.wallets))]
			for to == w {
				to = nb.wallets[rng.Intn(len(nb.wallets))]
			}
			amount, price := d(1+rng.Int63n(3)), 1+rng.Int63n(5)
			for _, leg := range []string{w, to} {
				r := ownLeg(leg, w, to, "T"+id, at, 1, 1)
				set(&r, as, amount, price)
				r.MessageID = uint(100 + i)
				nb.block = append(nb.block, r)
			}
			flow(w, as.symbol, amount.Neg())
			flow(to, as.symbol, amount)
			sent[w], hashes["T"+id] = "T"+id, true
		case kind <= 6:
			hash := "F" + id
			if h, ok := sent[w]; ok && rng.Intn(2) == 0 && len(hashes) > 1 {
				hash = h
			}
			amount := decimal.RequireFromString([]string{"0.5", "1"}[rng.Intn(2)])
			r := ownFee(w, hash, at)
			set(&r, assets[0], amount, 3)
			nb.block = append(nb.block, r)
			flow(w, assets[0].symbol, amount.Neg())
			nb.seen[assets[0].symbol] = nb.seen[assets[0].symbol].Sub(amount)
			hashes[hash] = true
		case kind == 7:
			nb.block = append(nb.block, receive(w, as, at, "R"+id, uint(200+i)))
			hashes["R"+id] = true
		default:
			amount := d(1 + rng.Int63n(3))
			r := ownSale(w, at, 1, 5)
			set(&r, as, amount, 5)
			r.TxHash, r.MessageID = "S"+id, uint(300+i)
			nb.block = append(nb.block, r)
			flow(w, as.symbol, amount.Neg())
			nb.seen[as.symbol] = nb.seen[as.symbol].Sub(amount)
			hashes["S"+id] = true
		}
	}
	if len(hashes) < 2 {
		r := ownSale(nb.wallets[0], at, 1, 5)
		r.TxHash, r.MessageID = "SX", 399
		nb.block = append(nb.block, r)
		flow(nb.wallets[0], apiSymbolATOM, d(-1))
		nb.seen[apiSymbolATOM] = nb.seen[apiSymbolATOM].Sub(d(1))
	}
	return nb
}

// netReplay is what the engines make of one read order: a text of every
// position, Form 8949 line and mark, to compare read orders by, and the
// numbers the properties check.
type netReplay struct {
	text    string
	held    map[string]map[string]decimal.Decimal
	unknown map[string]decimal.Decimal
	basis   decimal.Decimal
	marked  bool
}

func replayNetBlock(nb netBlock, rows []Row) netReplay {
	markOrderUnconfirmed(rows)
	rows = MarkOwnTransfers(rows, nb.wallets)
	end := ownDay1.AddDate(0, 0, 1)
	out := netReplay{held: map[string]map[string]decimal.Decimal{}, unknown: map[string]decimal.Decimal{}, marked: true}
	var lines []string
	for _, w := range nb.wallets {
		out.held[w] = map[string]decimal.Decimal{}
		for _, p := range buildPositions(rows, end, func(string) (decimal.Decimal, bool) { return d(10), true }, true, w) {
			out.held[w][p.Asset] = p.Quantity
			out.unknown[p.Asset] = out.unknown[p.Asset].Add(p.BasisUnknownQty)
			out.basis = out.basis.Add(p.CostBasisUSD)
			lines = append(lines, strings.Join([]string{"position", w, p.Asset, p.Quantity.String(), p.CostBasisUSD.String(), p.BasisUnknownQty.String(), strconv.Itoa(p.Lots), p.OldestLot}, " "))
		}
	}
	for _, f := range build8949(rows, true) {
		fields := strings.Fields(f.Description)
		if f.BasisUnknown {
			out.unknown[fields[1]] = out.unknown[fields[1]].Add(decimal.RequireFromString(fields[0]))
		}
		out.basis = out.basis.Add(f.CostBasis)
		lines = append(lines, strings.Join([]string{"line", f.Address, f.Description, f.DateAcquired, f.CostBasis.String(), f.Proceeds.String(), strconv.FormatBool(f.BasisUnknown)}, " "))
	}
	for _, r := range rows {
		if r.Time.Equal(ownDay1) {
			out.marked = out.marked && r.OrderUnconfirmed
		}
		lines = append(lines, strings.Join([]string{"mark", r.wallet, r.TxHash, r.Direction, r.Category, r.Symbol, r.Amount.String(), strconv.FormatBool(r.OrderUnconfirmed)}, " "))
	}
	sort.Strings(lines)
	out.text = strings.Join(lines, "\n")
	return out
}

// eachPermutation calls fn with every order of rows (Heap's algorithm).
func eachPermutation(rows []Row, fn func([]Row)) {
	p := append([]Row(nil), rows...)
	c := make([]int, len(p))
	fn(append([]Row(nil), p...))
	for i := 0; i < len(p); {
		if c[i] < i {
			if i%2 == 0 {
				p[0], p[i] = p[i], p[0]
			} else {
				p[c[i]], p[i] = p[i], p[c[i]]
			}
			fn(append([]Row(nil), p...))
			c[i]++
			i = 0
			continue
		}
		c[i] = 0
		i++
	}
}

// In a block whose transaction order is not stored, the lots the wallets
// end with may not depend on the order the rows were read in, and the
// block may make up no coin its net flows fund. Each random block is
// replayed in every order of its rows when it has four or fewer, else in
// its order, reversed and six seeded shuffles, with the earlier blocks'
// rows read first or among the block's. For each:
//
//	(a) the coins each asset's wallets hold together are the coins the
//	    rows bring in less those they spend, plus only what was made up;
//	(b) positions, Form 8949 lines and marks are the same in every order;
//	(c) the made-up quantity, held or spent with unknown basis, is exactly
//	    the part of the wallets' net flows that goes below zero, wallet by
//	    wallet, and each wallet holds its net flow or nothing;
//
// and no basis is made or lost, and every row of the block is marked.
func TestOwnTransferBlockFundsNetFlows(t *testing.T) {
	const cases = 3000
	var permuted, orders atomic.Int64
	seeds := make(chan int64)
	var wg sync.WaitGroup
	for w := 0; w < runtime.GOMAXPROCS(0); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seed := range seeds {
				full, n, err := checkNetBlock(seed)
				if full {
					permuted.Add(1)
				}
				orders.Add(int64(n))
				if err != "" {
					t.Errorf("seed %d: %s", seed, err)
				}
			}
		}()
	}
	for seed := int64(1); seed <= cases; seed++ {
		seeds <- seed
	}
	close(seeds)
	wg.Wait()
	t.Logf("%d blocks, %d in every read order, %d read orders", cases, permuted.Load(), orders.Load())
}

// checkNetBlock replays the random block of seed in its read orders and
// says what of TestOwnTransferBlockFundsNetFlows fails, if anything.
func checkNetBlock(seed int64) (full bool, orders int, err string) {
	nb := randomNetBlock(rand.New(rand.NewSource(seed)))
	var reads [][]Row
	if full = len(nb.block) <= 4; full {
		eachPermutation(nb.block, func(p []Row) { reads = append(reads, append(append([]Row(nil), nb.start...), p...)) })
	} else {
		reads = readOrders(append(append([]Row(nil), nb.start...), nb.block...), 6, seed)
	}
	first := replayNetBlock(nb, reads[0])
	for i, rows := range reads[1:] {
		if got := replayNetBlock(nb, rows); got.text != first.text {
			return full, i + 2, fmt.Sprintf("read order %d differs:\n%s\nfirst:\n%s", i+1, got.text, first.text)
		}
	}
	if !first.marked {
		return full, len(reads), "a row of the block is not marked"
	}
	if !first.basis.Equal(nb.basis) {
		return full, len(reads), fmt.Sprintf("basis held and spent %s, brought in %s", first.basis, nb.basis)
	}
	for _, as := range []string{apiSymbolATOM, "OSMO"} {
		short, total := decimal.Zero, decimal.Zero
		for _, w := range nb.wallets {
			want := decimal.Max(decimal.Zero, nb.net[w][as])
			short = short.Add(decimal.Max(decimal.Zero, nb.net[w][as].Neg()))
			if !first.held[w][as].Equal(want) {
				return full, len(reads), fmt.Sprintf("%s holds %s %s, net flow %s", w, first.held[w][as], as, nb.net[w][as])
			}
			total = total.Add(first.held[w][as])
		}
		if !first.unknown[as].Equal(short) {
			return full, len(reads), fmt.Sprintf("%s %s made up, net flows short %s", first.unknown[as], as, short)
		}
		if !total.Equal(nb.seen[as].Add(short)) {
			return full, len(reads), fmt.Sprintf("wallets hold %s %s, rows bring in %s net and %s was made up", total, as, nb.seen[as], short)
		}
	}
	return full, len(reads), ""
}
