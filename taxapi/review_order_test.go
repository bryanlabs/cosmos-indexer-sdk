package taxapi

import (
	"strconv"
	"strings"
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
	if first := lotOrder(rows, false)[0].TxHash; first != "T" {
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

// Finding 1: with receipts ranked first, each wallet's receiving leg waits
// on the other's sending leg, and B's sending leg ran before its own coin
// arrived. It owes the coin instead of making one up, so the round trip
// ends where it began: A holds its coin at its basis and B nothing, in
// either read order, and every row of the block is marked.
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
// one block without positions. Every receiving leg waits on another
// wallet, and the one coin goes round to A.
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

// Finding 1 when neither wallet had a lot: the chain needed one coin
// somewhere, and the replay makes up exactly one, of unknown basis, before
// the next block; the result does not depend on the read order.
func TestReviewRoundTripWithoutLotsMakesUpOneCoin(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	end := at.AddDate(0, 0, 1)
	var first [2]Position
	for n, reverse := range []bool{false, true} {
		rows := fifthRoundTrip(ownTwoWallets(), 0, reverse)
		got := [2]Position{ownPositionOf(rows, end, a), ownPositionOf(rows, end, b)}
		total, unknown := got[0].Quantity.Add(got[1].Quantity), got[0].BasisUnknownQty.Add(got[1].BasisUnknownQty)
		if !total.Equal(d(1)) || !unknown.Equal(d(1)) {
			t.Fatalf("reverse %v: A=%s B=%s, %s unknown; want one coin in all, of unknown basis", reverse, got[0].Quantity, got[1].Quantity, unknown)
		}
		if n == 0 {
			first = got
		} else if !got[0].Quantity.Equal(first[0].Quantity) || !got[1].Quantity.Equal(first[1].Quantity) {
			t.Fatalf("read order moved the coin: %s/%s then %s/%s", first[0].Quantity, first[1].Quantity, got[0].Quantity, got[1].Quantity)
		}
		holder := a
		if got[1].Quantity.IsPositive() {
			holder = b
		}
		sold := build8949(append(rows, ownSale(holder, end, 1, 5)), true)
		if len(sold) != 1 || !sold[0].BasisUnknown || sold[0].DateAcquired != ownDay1US {
			t.Fatalf("reverse %v: the holder's next-day sale %+v, want the coin made up in the block", reverse, sold)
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
