package taxapi

import (
	"encoding/json"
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
// fee takes the older lot. The positions are loaded before the own
// transfers are marked, as priceWalletRows stamps them on the rows it
// builds: with both transactions placed the block's order is proven and
// the transfer is paired.
func TestReviewFailedTransactionFeeKeepsBlockOrder(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	out, in := ownLeg(a, a, b, "T", at, 1, 3), ownLeg(b, a, b, "T", at, 1, 3)
	fee := ownFee(a, "F", at)
	old := ownReward(a, at.Add(-48*time.Hour), 1, 2, 1)
	old.Amount = fee.Amount
	newer := ownReward(a, at.Add(-24*time.Hour), 1, 4, 2)
	rows := []Row{old, newer, out, in, fee}
	reviewPlaces(t, []string{
		`INSERT INTO txes VALUES (1, 'T'), (3, 'F')`,
		`INSERT INTO messages VALUES (7, 1, 0)`,
		`INSERT INTO tx_block_positions VALUES (1, 7), (3, 3)`,
	}, []tax.TaxableEvent{{Timestamp: at, TxHash: "T", MessageID: 7}}, []feeRec{{Hash: "F", Ts: at}}, rows)
	rows = MarkOwnTransfers(rows, ownTwoWallets())
	if !hasOwnTransfer(rows) || hasOwnTransferUnpaired(rows) {
		t.Fatal("both transactions of the block are placed, so the transfer is paired")
	}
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
// nothing it did not receive. The move walls the block off, so the transfer
// is not paired: B receives it as with own transfers off, at unknown basis,
// and holds the moved reward's own lot at its basis of 3.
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
	rows := walledOff(t, "transfer beside the move", []Row{reward(0, 1), out, in, reward(2, 1), move[0], move[1]}, ownTwoWallets())
	pa, pb := ownPositionOf(rows, at, a), ownPositionOf(rows, at, b)
	if !pa.Quantity.IsZero() || !pb.Quantity.Equal(d(2)) || !pb.BasisUnknownQty.Equal(d(1)) || !pb.CostBasisUSD.Equal(d(3)) {
		t.Fatalf("A %s, B %s with %s unknown and basis %s; want 0, 2, 1, 3", pa.Quantity, pb.Quantity, pb.BasisUnknownQty, pb.CostBasisUSD)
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

// The orderings the fifth review of OPS-827 reproduced. Since the seventh
// review an own transfer is paired only in a block whose transaction order
// is stored; the same rows without positions come out exactly as with own
// transfers switched off (sameAsOwnOff).

// engineText is every position the wallets hold the day after ownDay1 and
// every Form 8949 line of rows, one line each and sorted, to compare runs
// by.
func engineText(rows []Row, wallets []string) string {
	end := ownDay1.AddDate(0, 0, 1)
	var lines []string
	e := positionsAsOf(rows, end, true)
	for _, w := range wallets {
		for _, p := range e.positions(w, func(string) (decimal.Decimal, bool) { return d(10), true }) {
			lines = append(lines, strings.Join([]string{"position", w, p.Asset, p.Quantity.String(), p.CostBasisUSD.String(), p.BasisUnknownQty.String(), strconv.Itoa(p.Lots), p.OldestLot}, " "))
		}
	}
	for _, f := range build8949(rows, true) {
		lines = append(lines, strings.Join([]string{"line", f.Address, f.Description, f.DateAcquired, f.DateSold, f.CostBasis.String(), f.Proceeds.String(), strconv.FormatBool(f.BasisUnknown), strconv.FormatBool(f.LongTerm)}, " "))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// replayOrderText is the order the per-wallet engines replay rows in.
func replayOrderText(rows []Row) string {
	var keys []string
	for _, r := range lotOrder(rows, true) {
		keys = append(keys, strings.Join([]string{r.wallet, r.TxHash, r.Direction, r.Category, r.Symbol, r.Amount.String(), strconv.Itoa(r.SubIndex)}, " "))
	}
	return strings.Join(keys, "\n")
}

// walletText is wallet w's replay order, positions the day after ownDay1
// and Form 8949 lines, in the order the engines give them. With joint the
// rows are the wallet set's, own transfers on; without it they are w's own,
// computed as w's report with own transfers off computes them.
func walletText(rows []Row, w string, joint bool) string {
	var lines []string
	for _, r := range lotOrder(rows, joint) {
		if r.wallet == w {
			lines = append(lines, strings.Join([]string{"replay", r.TxHash, r.Direction, r.Category, r.Symbol, r.Amount.String(), strconv.Itoa(int(r.MessageID)), strconv.Itoa(r.SubIndex)}, " "))
		}
	}
	price := func(string) (decimal.Decimal, bool) { return d(10), true }
	positions := buildPositions(rows, ownDay1.AddDate(0, 0, 1), price, joint, w)
	if !joint {
		positions = BuildPositions(rows, ownDay1.AddDate(0, 0, 1), price)
	}
	for _, p := range positions {
		lines = append(lines, fmt.Sprintf("position %+v", p))
	}
	for _, f := range form8949ForWallet(rows, w, joint) {
		lines = append(lines, fmt.Sprintf("line %+v", f))
	}
	return strings.Join(lines, "\n")
}

// ownOffDiff compares rows, read and marked as given, with own transfers on
// against each wallet's own report with them off (rowsOfWallet, then the
// one-wallet engines) on the same rows in the order they were read: with
// nothing carried the joint calculation replays every row in its read place
// (jointWallets). With them on, no leg may be paired and no reward move
// carried, every leg MarkOwnTransfers declines carries the order_unconfirmed,
// reward_move_in_block or move_not_carried mark, and each wallet's replay
// order, positions and Form 8949 lines must equal its report on its own. It
// returns the rows with own transfers on, how many legs carry the mark, and
// what differs, if anything.
func ownOffDiff(rows []Row, wallets []string) ([]Row, int, string) {
	off := append([]Row(nil), rows...)
	on := MarkOwnTransfers(append([]Row(nil), rows...), wallets)
	unpaired := 0
	for _, r := range on {
		if r.OwnTransfer || r.ownPair != 0 || r.movePair != 0 {
			return on, unpaired, fmt.Sprintf("%s/%s paired or carried in a block whose order is not given or that holds a reward move", r.wallet, r.TxHash)
		}
		if r.OwnTransferUnpaired != "" {
			if r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed && r.OwnTransferUnpaired != ownUnpairedRewardMove && r.OwnTransferUnpaired != ownUnpairedMoveNotCarried {
				return on, unpaired, "unpaired reason " + r.OwnTransferUnpaired
			}
			unpaired++
		}
	}
	for _, w := range wallets {
		if a, b := walletText(on, w, true), walletText(rowsOfWallet(off, w), w, false); a != b {
			return on, unpaired, fmt.Sprintf("%s with own transfers on:\n%s\non its own:\n%s", w, a, b)
		}
	}
	return on, unpaired, ""
}

// sameAsOwnOff is ownOffDiff for a test whose rows hold at least one own
// transfer.
func sameAsOwnOff(t *testing.T, label string, rows []Row, wallets []string) []Row {
	t.Helper()
	on, unpaired, diff := ownOffDiff(rows, wallets)
	if diff != "" {
		t.Fatalf("%s: %s", label, diff)
	}
	if unpaired == 0 {
		t.Fatalf("%s: no leg carries the unpaired mark", label)
	}
	return on
}

// orderNotGiven reports whether some stretch of the rows has an order of
// execution the stored facts do not give: a marked row, or a block,
// transaction, message or run of rows of no transaction the carry check
// treats as unordered (scopesOf). A carry the check unpairs over such a
// stretch carries order_unconfirmed even when its own block's order is
// given.
func orderNotGiven(rows []Row) bool {
	s := scopesOf(rows)
	loose := false
	for _, n := range s.loose {
		loose = loose || n > 1
	}
	return hasOrderUnconfirmed(rows) || len(s.blocks) > 0 || len(s.txs) > 0 || len(s.msgs) > 0 || loose
}

// walledOff is sameAsOwnOff for a block with a reward move of a wallet of
// the set: every leg MarkOwnTransfers declines carries
// reward_move_in_block.
func walledOff(t *testing.T, label string, rows []Row, wallets []string) []Row {
	t.Helper()
	on := sameAsOwnOff(t, label, rows, wallets)
	for _, r := range on {
		if r.OwnTransferUnpaired != "" && r.OwnTransferUnpaired != ownUnpairedRewardMove {
			t.Fatalf("%s: %s/%s unpaired as %s, want %s", label, r.wallet, r.TxHash, r.OwnTransferUnpaired, ownUnpairedRewardMove)
		}
	}
	return on
}

// fifthRoundTrip is A sending one coin to B in transaction X and B sending
// one back in Y, in one block, read in the given order and marked. A holds
// held of it beforehand. With stored the block's positions are stored, X
// first.
func fifthRoundTrip(held int64, reverse, stored bool) []Row {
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
	if stored {
		positioned(rows, "X", "Y")
	}
	markOrderUnconfirmed(rows)
	return rows
}

// Finding 1: A sends one coin to B and B sends one back in one block. With
// the block's order stored the round trip ends where it began: A holds its
// coin at its basis and B nothing, in either read order. Without it the
// legs are not paired, the block comes out as with own transfers off, and
// every row of the block is marked.
func TestReviewRoundTripKeepsHoldings(t *testing.T) {
	a, b, at := ownWalletA, ownWalletB, ownDay1
	end := at.AddDate(0, 0, 1)
	for _, reverse := range []bool{false, true} {
		for _, held := range []int64{0, 1} {
			for _, r := range sameAsOwnOff(t, fmt.Sprintf("reverse %v held %d", reverse, held), fifthRoundTrip(held, reverse, false), ownTwoWallets()) {
				if r.Time.Equal(at) && (!r.OrderUnconfirmed || r.OwnTransferUnpaired == "") {
					t.Fatalf("reverse %v: %s/%s not marked", reverse, r.wallet, r.TxHash)
				}
			}
		}
		rows := MarkOwnTransfers(fifthRoundTrip(1, reverse, true), ownTwoWallets())
		for _, r := range rows {
			if r.Time.Equal(at) && (r.OrderUnconfirmed || !r.OwnTransfer) {
				t.Fatalf("reverse %v: %s/%s should be a paired leg of a placed block", reverse, r.wallet, r.TxHash)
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
// one block. With the block's order stored the coin goes round to where it
// started; without it the block comes out as with own transfers off.
func TestReviewOwnTransferCycleOfThree(t *testing.T) {
	a, b, c, at := ownWalletA, ownWalletB, "cosmos1ownc", ownDay1
	wallets := []string{a, b, c}
	build := func() []Row {
		rows := []Row{ownReward(a, at.Add(-time.Hour), 1, 3, 1)}
		for i, hop := range [][2]string{{a, b}, {b, c}, {c, a}} {
			for _, w := range hop {
				r := ownLeg(w, hop[0], hop[1], "H"+strconv.Itoa(i), at, 1, 3)
				r.MessageID = uint(20 + i)
				rows = append(rows, r)
			}
		}
		return rows
	}
	rows := build()
	markOrderUnconfirmed(rows)
	sameAsOwnOff(t, "without positions", rows, wallets)
	rows = positioned(build(), "H0", "H1", "H2")
	markOrderUnconfirmed(rows)
	rows = MarkOwnTransfers(rows, wallets)
	end := at.AddDate(0, 0, 1)
	for _, w := range wallets {
		want, basis := decimal.Zero, decimal.Zero
		if w == a {
			want, basis = d(1), d(3)
		}
		if p := ownPositionOf(rows, end, w); !p.Quantity.Equal(want) || !p.BasisUnknownQty.IsZero() || !p.CostBasisUSD.Equal(basis) {
			t.Fatalf("%s holds %s (basis %s, %s unknown), want %s at %s", w, p.Quantity, p.CostBasisUSD, p.BasisUnknownQty, want, basis)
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

// sixthBlock is the transfers named, each from one wallet to another, every
// one its own transaction in one block, both legs read. With stored the
// block's positions are stored in the order of the names.
func sixthBlock(at time.Time, stored bool, hops map[string][3]string) []Row {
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
			if stored {
				r.txSeq, r.hasTxSeq = uint64(i), true
			}
			rows = append(rows, r)
		}
	}
	return rows
}

// Finding 1: A and B start with one coin each. A sends B one, B sends A
// two, and A sends B two, in one block. With the block's order stored A
// ends with nothing and B with two coins at basis 7, in every read order.
// Without it the block comes out as with own transfers off in every read
// order.
func TestReviewPartialCycleHoldsNetFlows(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	start := []Row{ownReward(a, h.Add(-time.Hour), 1, 3, 1), ownReward(b, h.Add(-2*time.Hour), 1, 4, 2)}
	hops := map[string][3]string{"X": {a, b, "1"}, "Y": {b, a, "2"}, "Z": {a, b, "2"}}
	for n, rows := range readOrders(append(append([]Row(nil), start...), sixthBlock(h, false, hops)...), 40, 1) {
		markOrderUnconfirmed(rows)
		sameAsOwnOff(t, fmt.Sprintf("order %d", n), rows, ownTwoWallets())
	}
	for n, rows := range readOrders(append(append([]Row(nil), start...), sixthBlock(h, true, hops)...), 40, 1) {
		markOrderUnconfirmed(rows)
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		pa, pb := ownPositionOf(rows, h, a), ownPositionOf(rows, h, b)
		if !pa.Quantity.IsZero() || !pb.Quantity.Equal(d(2)) || !pb.BasisUnknownQty.IsZero() || !pb.CostBasisUSD.Equal(d(7)) {
			t.Fatalf("order %d: A=%s B=%s (basis %s, %s unknown); want A=0, B=2 at basis 7", n, pa.Quantity, pb.Quantity, pb.CostBasisUSD, pb.BasisUnknownQty)
		}
	}
}

// Finding 2: C starts with three coins at 3 and sends A one and B two, and
// B sends C one back, paying a fee of 0.01 on it, in one block. With the
// block's order stored, in every read order A and C hold one coin each and
// B 0.99, and the fee line has its basis of 0.03. Without it the block comes
// out as with own transfers off.
func TestReviewFeeBesideWaitingTransferIsPaid(t *testing.T) {
	a, b, c, h := ownWalletA, ownWalletB, "cosmos1ownc", ownDay1
	wallets := []string{a, b, c}
	hops := map[string][3]string{"P": {c, a, "1"}, "Q": {c, b, "2"}, "R": {b, c, "1"}}
	for _, stored := range []bool{false, true} {
		rows := append([]Row{ownReward(c, h.Add(-time.Hour), 3, 3, 1)}, sixthBlock(h, stored, hops)...)
		fee := ownFee(b, "R", h)
		fee.txSeq, fee.hasTxSeq = 2, stored
		rows = append(rows, fee)
		for n, rows := range readOrders(rows, 40, 2) {
			markOrderUnconfirmed(rows)
			if !stored {
				sameAsOwnOff(t, fmt.Sprintf("order %d", n), rows, wallets)
				continue
			}
			rows = MarkOwnTransfers(rows, wallets)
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
}

// jointMarked is rows marked as a report of A and B with own transfers on
// marks them: the joint calculation adds the marks of its own order groups
// (orderGroups with strict) to those of each wallet's own report, which
// stay as at 762a031.
func jointMarked(rows []Row) []Row {
	return MarkOwnTransfers(append([]Row(nil), rows...), ownTwoWallets())
}

// Finding 3: one message pays two equal rewards to A and moves one of them
// out to another address, the move naming no reward row. Only the first
// reward has a price, the person's, and which reward the move took decides
// the basis A keeps. A report with own transfers on marks the message; A's
// own report marks nothing, as at 762a031 (twelfth review). With the move
// naming its reward row, or with one reward, neither marks it. When the
// person values both rewards alike, or neither, the two lots are the same
// lot, so no figure of A's can depend on which one the move took (ninth
// review) and A's own report marks nothing; a report with own transfers on
// still marks the message, since which of them stays behind sets where the
// other lands among another wallet's lots of the same date (twelfth
// review).
func TestReviewUnanchoredOutgoingMoveBesideTwoRewardsMarked(t *testing.T) {
	a, h, x := ownWalletA, ownDay1, strings.Repeat("A", 64)
	priced := func(rewards int, detail string, values ...string) []Row {
		var rows []Row
		for i := 0; i < rewards; i++ {
			rows = append(rows, ownReward(a, h, 1, 0, 7))
		}
		rows = append(rows, ownLeg(a, a, ownOutside, "T", h, 1, 0))
		dec := AssetDecisions{}
		for i := range rows {
			rows[i].TxHash, rows[i].SubIndex, rows[i].PriceMissing, rows[i].hasMessageIndex = x, i, true, true
			if i < len(values) && values[i] != "" {
				dec[DecisionKeyPricePrefix+rows[i].rowKey()] = AssetDecision{ValueUSD: values[i]}
			}
		}
		applyUserPrices(rows, dec)
		move := &rows[len(rows)-1]
		move.RewardTrigger, move.Detail = tax.TriggerWithdrawAddress, detail
		rows = append(rows, ownSale(a, h.Add(time.Hour), 1, 5))
		markOrderUnconfirmed(rows)
		return rows
	}
	build := func(rewards int, detail string) []Row { return priced(rewards, detail, "5") }
	rows := build(2, "")
	if hasOrderUnconfirmed(rows) {
		t.Fatal("A's own report marks rows 762a031 did not")
	}
	for i, r := range jointMarked(rows) {
		if r.OrderUnconfirmed != (i < 3) {
			t.Fatalf("row %d (%s %s) marked %v", i, r.Category, r.Direction, r.OrderUnconfirmed)
		}
	}
	if hasOrderUnconfirmed(jointMarked(build(2, anchoredMove(1)))) {
		t.Fatal("the move names its reward row")
	}
	if hasOrderUnconfirmed(jointMarked(build(1, ""))) {
		t.Fatal("the move has one reward lot to take")
	}
	for _, values := range [][]string{{"5", "5"}, nil} {
		rows := priced(2, "", values...)
		if hasOrderUnconfirmed(rows) || !hasOrderUnconfirmed(jointMarked(rows)) {
			t.Fatalf("values %v: own report marked %v, with own transfers on %v", values, hasOrderUnconfirmed(rows), hasOrderUnconfirmed(jointMarked(rows)))
		}
		want := decimal.Zero
		if values != nil {
			want = d(5)
		}
		if f := build8949(rows, false); len(f) != 1 || !f[0].CostBasis.Equal(want) {
			t.Fatalf("values %v: lines %+v", values, f)
		}
	}
	if !hasOrderUnconfirmed(jointMarked(priced(2, "", "5", "6"))) {
		t.Fatal("rewards of 5 and 6: which one left sets the basis kept")
	}
}

// Finding 4: an unanchored incoming move and a reward of two flagged IBC
// denoms in one message, which the person's decisions map to one token X at
// 4 and 2 a unit. Before the decisions the two are different assets, after
// them they compete for the place in A's queue, so a report with own
// transfers on marks the reviewed rows; A's own report marks them as
// 762a031 did, which is not at all (twelfth review). With the move naming
// its reward row neither marks them.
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
		if hasOrderUnconfirmed(out) {
			t.Fatalf("detail %q: A's own report marks rows 762a031 did not", detail)
		}
		out = jointMarked(out)
		if got := out[0].OrderUnconfirmed && out[1].OrderUnconfirmed; got != (detail == "") || out[2].OrderUnconfirmed {
			t.Fatalf("detail %q: marks %v %v %v", detail, out[0].OrderUnconfirmed, out[1].OrderUnconfirmed, out[2].OrderUnconfirmed)
		}
	}
}

// netBlock is a random block for the own-transfer block properties: rows of
// earlier blocks that give the wallets their lots, then one block of two or
// more transactions mixing own transfers both ways, fees, rewards, sales and
// MsgExec messages in which one wallet's reward, an own transfer from it,
// another wallet's reward with a value the person supplied and an anchored
// move of that reward to a wallet of the set or out of it share one
// message, and crossing messages in which a wallet's reward, one to three
// own transfers either way between it and another wallet, sometimes a
// second reward of the wallet, and a move of one of the rewards share one
// message. The move names its reward row, names one that does not identify
// the rewards it moves, or names none; with either of the last two the
// block is open. seen is each asset's coins the rows bring in less those
// they spend, across the wallets; basis is the known basis of every lot the
// rows bring in, less that of rewards moved out of the set. walled is the
// assets of the MsgExec and crossing messages. With stored the block's
// transactions get stored positions in a random order.
type netBlock struct {
	wallets   []string
	start     []Row
	block     []Row
	seen      map[string]decimal.Decimal
	basis     decimal.Decimal
	execs     int
	crossings int
	open      bool
	walled    map[string]bool
}

func randomNetBlock(rng *rand.Rand, stored bool) netBlock {
	all := []string{ownWalletA, ownWalletB, "cosmos1ownc", "cosmos1ownd"}
	type asset struct{ symbol, denom string }
	assets := []asset{{apiSymbolATOM, apiUatom}, {"OSMO", "uosmo"}}[:1+rng.Intn(2)]
	nb := netBlock{wallets: all[:2+rng.Intn(3)], seen: map[string]decimal.Decimal{}, walled: map[string]bool{}}
	at := ownDay1
	decisions := AssetDecisions{}
	set := func(r *Row, as asset, amount decimal.Decimal, price int64) {
		r.Symbol, r.Denom, r.Amount, r.PriceUSD, r.ValueUSD = as.symbol, as.denom, amount, d(price), amount.Mul(d(price))
	}
	receive := func(w string, as asset, when time.Time, hash string, msg uint) Row {
		amount, price := d(1+rng.Int63n(3)), 1+rng.Int63n(5)
		r := ownReward(w, when, 1, 1, msg)
		set(&r, as, amount, price)
		r.TxHash = hash
		nb.seen[as.symbol] = nb.seen[as.symbol].Add(amount)
		nb.basis = nb.basis.Add(r.ValueUSD)
		return r
	}
	other := func(w string) string {
		o := nb.wallets[rng.Intn(len(nb.wallets))]
		for o == w {
			o = nb.wallets[rng.Intn(len(nb.wallets))]
		}
		return o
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
		kinds[i] = rng.Intn(14)
	}
	if kinds[0] > 4 && kinds[0] < 10 {
		kinds[0] = 0
	}
	userPriced := func(r Row, value decimal.Decimal) Row {
		r.PriceMissing, r.PriceUSD, r.ValueUSD = true, decimal.Zero, decimal.Zero
		decisions[DecisionKeyPricePrefix+r.rowKey()] = AssetDecision{ValueUSD: value.String()}
		return r
	}
	sent := map[string]string{}
	hashes := map[string]bool{}
	for i, kind := range kinds {
		w := nb.wallets[rng.Intn(len(nb.wallets))]
		as := assets[rng.Intn(len(assets))]
		id := strconv.Itoa(i)
		switch {
		case kind <= 4:
			to := other(w)
			amount, price := d(1+rng.Int63n(3)), 1+rng.Int63n(5)
			for _, leg := range []string{w, to} {
				r := ownLeg(leg, w, to, "T"+id, at, 1, 1)
				set(&r, as, amount, price)
				r.MessageID = uint(100 + i)
				nb.block = append(nb.block, r)
			}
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
			nb.seen[assets[0].symbol] = nb.seen[assets[0].symbol].Sub(amount)
			hashes[hash] = true
		case kind == 7:
			nb.block = append(nb.block, receive(w, as, at, "R"+id, uint(200+i)))
			hashes["R"+id] = true
		case kind <= 9:
			amount := d(1 + rng.Int63n(3))
			r := ownSale(w, at, 1, 5)
			set(&r, as, amount, 5)
			r.TxHash, r.MessageID = "S"+id, uint(300+i)
			nb.block = append(nb.block, r)
			nb.seen[as.symbol] = nb.seen[as.symbol].Sub(amount)
			hashes["S"+id] = true
		case kind <= 11:
			hash, msg, o := "E"+id, uint(500+i), other(w)
			row := func(r Row, sub int) Row {
				r.TxHash, r.MessageID, r.SubIndex, r.hasMessageIndex = hash, msg, sub, true
				return r
			}
			nb.block = append(nb.block, row(receive(o, as, at, hash, msg), 0))
			amount, price := d(1+rng.Int63n(3)), 1+rng.Int63n(5)
			for _, leg := range []string{o, w} {
				r := ownLeg(leg, o, w, hash, at, 1, 1)
				set(&r, as, amount, price)
				nb.block = append(nb.block, row(r, 1))
			}
			reward := row(receive(w, as, at, hash, msg), 2)
			value := reward.Amount.Mul(d(1 + rng.Int63n(6)))
			nb.basis = nb.basis.Sub(reward.ValueUSD).Add(value)
			nb.block = append(nb.block, userPriced(reward, value))
			to := ownOutside
			if rng.Intn(2) == 0 {
				to = other(w)
			}
			legs := []string{w}
			if to != ownOutside {
				legs = append(legs, to)
			} else {
				nb.seen[as.symbol] = nb.seen[as.symbol].Sub(reward.Amount)
				nb.basis = nb.basis.Sub(value)
			}
			for _, leg := range legs {
				r := ownLeg(leg, w, to, hash, at, 1, 1)
				set(&r, as, reward.Amount, 1)
				r.RewardTrigger, r.Detail = tax.TriggerWithdrawAddress, anchoredMove(2)
				nb.block = append(nb.block, userPriced(row(r, 3), value))
			}
			hashes[hash] = true
			nb.walled[as.symbol] = true
			nb.execs++
		default:
			hash, msg, o := "C"+id, uint(700+i), other(w)
			sub := 0
			row := func(r Row, at int) Row {
				r.TxHash, r.MessageID, r.SubIndex, r.hasMessageIndex = hash, msg, at, true
				return r
			}
			type paid struct {
				sub           int
				amount, value decimal.Decimal
			}
			var rewards []paid
			reward := func() {
				r := receive(w, as, at, hash, msg)
				value := r.Amount.Mul(d(1 + rng.Int63n(6)))
				nb.basis = nb.basis.Sub(r.ValueUSD).Add(value)
				rewards = append(rewards, paid{sub, r.Amount, value})
				nb.block = append(nb.block, userPriced(row(r, sub), value))
				sub++
			}
			reward()
			for c := 1 + rng.Intn(3); c > 0; c-- {
				from, to := w, o
				if rng.Intn(2) == 0 {
					from, to = o, w
				}
				amount, price := d(1+rng.Int63n(3)), 1+rng.Int63n(5)
				for _, leg := range []string{from, to} {
					r := ownLeg(leg, from, to, hash, at, 1, 1)
					set(&r, as, amount, price)
					nb.block = append(nb.block, row(r, sub))
				}
				sub++
			}
			if rng.Intn(2) == 0 {
				reward()
			}
			moved := rewards[rng.Intn(len(rewards))]
			amount, detail := moved.amount, anchoredMove(moved.sub)
			switch rng.Intn(4) {
			case 0:
				detail, nb.open = "", true
			case 1:
				amount, nb.open = amount.Add(d(1)), true
			}
			to := ownOutside
			if rng.Intn(2) == 0 {
				to = other(w)
			}
			legs := []string{w}
			if to != ownOutside {
				legs = append(legs, to)
			} else {
				nb.seen[as.symbol] = nb.seen[as.symbol].Sub(amount)
				nb.basis = nb.basis.Sub(moved.value)
			}
			for _, leg := range legs {
				r := ownLeg(leg, w, to, hash, at, 1, 1)
				set(&r, as, amount, 1)
				r.RewardTrigger, r.Detail = tax.TriggerWithdrawAddress, detail
				nb.block = append(nb.block, userPriced(row(r, sub), moved.value))
			}
			hashes[hash] = true
			nb.walled[as.symbol] = true
			nb.crossings++
		}
	}
	if len(hashes) < 2 {
		r := ownSale(nb.wallets[0], at, 1, 5)
		r.TxHash, r.MessageID = "SX", 399
		nb.block = append(nb.block, r)
		nb.seen[apiSymbolATOM] = nb.seen[apiSymbolATOM].Sub(d(1))
	}
	applyUserPrices(nb.block, decisions)
	if stored {
		var order []string
		seen := map[string]bool{}
		for _, r := range nb.block {
			if !seen[r.TxHash] {
				seen[r.TxHash] = true
				order = append(order, r.TxHash)
			}
		}
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		positioned(nb.block, order...)
	}
	return nb
}

// netReplay is what the engines make of one read order of a netBlock with
// own transfers on: the engines' text (engineText), the coins each asset's
// wallets hold together, the quantity spent or held with unknown basis, the
// known basis held and spent, and the marks.
type netReplay struct {
	text     string
	held     map[string]decimal.Decimal
	unknown  map[string]decimal.Decimal
	basis    decimal.Decimal
	marked   bool
	paired   int
	unpaired int
}

func replayNetBlock(nb netBlock, rows []Row) netReplay {
	markOrderUnconfirmed(rows)
	rows = MarkOwnTransfers(rows, nb.wallets)
	end := ownDay1.AddDate(0, 0, 1)
	out := netReplay{text: engineText(rows, nb.wallets), held: map[string]decimal.Decimal{}, unknown: map[string]decimal.Decimal{}, marked: true}
	for _, w := range nb.wallets {
		for _, p := range buildPositions(rows, end, func(string) (decimal.Decimal, bool) { return d(10), true }, true, w) {
			out.held[p.Asset] = out.held[p.Asset].Add(p.Quantity)
			out.unknown[p.Asset] = out.unknown[p.Asset].Add(p.BasisUnknownQty)
			out.basis = out.basis.Add(p.CostBasisUSD)
		}
	}
	for _, f := range build8949(rows, true) {
		fields := strings.Fields(f.Description)
		if f.BasisUnknown {
			out.unknown[fields[1]] = out.unknown[fields[1]].Add(decimal.RequireFromString(fields[0]))
		}
		out.basis = out.basis.Add(f.CostBasis)
	}
	for _, r := range rows {
		if r.Time.Equal(ownDay1) {
			out.marked = out.marked && r.OrderUnconfirmed
		}
		if r.OwnTransfer {
			out.paired++
		}
		if r.OwnTransferUnpaired != "" {
			out.unpaired++
		}
	}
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

// netReadOrders is every order of the block's rows when it has four or
// fewer, else its order, reversed and six seeded shuffles, with the earlier
// blocks' rows read first or among the block's.
func netReadOrders(nb netBlock, seed int64) (full bool, reads [][]Row) {
	if full = len(nb.block) <= 4; full {
		eachPermutation(nb.block, func(p []Row) { reads = append(reads, append(append([]Row(nil), nb.start...), p...)) })
		return full, reads
	}
	return full, readOrders(append(append([]Row(nil), nb.start...), nb.block...), 6, seed)
}

// netStats counts what a property run covered.
type netStats struct {
	permuted, orders, legs, execs, crossings, open, mixed, unfixed atomic.Int64
}

// unfixedOrderRefusal reports whether, in read (rows as read, before
// marking), the carry rule refuses for its order a component, as the early
// refusals leave the carries, whose order the chain data does not fix
// (chainOrder). Unpairing only splits components, so a refusal for an
// unfixed order is always seen there.
func unfixedOrderRefusal(read []Row, wallets []string) bool {
	rows := append([]Row(nil), read...)
	markOrderUnconfirmed(rows)
	early := markOwnTransfers(rows, wallets, func([]Row) {})
	component, refused := unorderedComponents(early)
	subs := map[string][]Row{}
	for i, r := range early {
		r.oracleID = i
		if c := component(r); c != "" {
			subs[c] = append(subs[c], r)
		}
	}
	for c, sub := range subs {
		if _, fixed := chainOrder(sub); refused[c] && !fixed {
			return true
		}
	}
	return false
}

// runNetBlocks checks cases random blocks in parallel, seeded 1 to cases.
func runNetBlocks(t *testing.T, cases int64, check func(seed int64, stats *netStats) string) *netStats {
	t.Helper()
	stats := &netStats{}
	seeds := make(chan int64)
	var wg sync.WaitGroup
	for w := 0; w < runtime.GOMAXPROCS(0); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seed := range seeds {
				if err := check(seed, stats); err != "" {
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
	return stats
}

// In a block whose transaction order is not stored, own transfers are not
// paired: in every read order of each random block every row of the block
// is marked, every own-transfer leg carries the order_unconfirmed mark, and
// the replay order, positions and Form 8949 lines equal those with own
// transfers off.
func TestOwnTransferUnconfirmedBlockMatchesOff(t *testing.T) {
	const cases = 1000
	stats := runNetBlocks(t, cases, func(seed int64, stats *netStats) string {
		nb := randomNetBlock(rand.New(rand.NewSource(seed)), false)
		full, reads := netReadOrders(nb, seed)
		if full {
			stats.permuted.Add(1)
		}
		stats.orders.Add(int64(len(reads)))
		stats.execs.Add(int64(nb.execs))
		for i, rows := range reads {
			markOrderUnconfirmed(rows)
			on, unpaired, diff := ownOffDiff(rows, nb.wallets)
			if diff != "" {
				return fmt.Sprintf("read order %d: %s", i, diff)
			}
			stats.legs.Add(int64(unpaired))
			for _, r := range on {
				if r.Time.Equal(ownDay1) && !r.OrderUnconfirmed {
					return fmt.Sprintf("read order %d: %s/%s not marked", i, r.wallet, r.TxHash)
				}
				if r.Time.Equal(ownDay1) && ownTransferCandidate(r) && ownCounterparty(r, nb.wallets) && r.OwnTransferUnpaired == "" {
					return fmt.Sprintf("read order %d: own leg %s/%s carries no unpaired mark", i, r.wallet, r.TxHash)
				}
			}
		}
		return ""
	})
	t.Logf("%d blocks, %d in every read order, %d read orders, %d unpaired legs, %d MsgExec messages", cases, stats.permuted.Load(), stats.orders.Load(), stats.legs.Load(), stats.execs.Load())
}

// ownCounterparty reports whether the other side of a transfer row is a
// wallet of the set.
func ownCounterparty(r Row, wallets []string) bool {
	other := r.From
	if r.Direction == apiOut {
		other = r.To
	}
	for _, w := range wallets {
		if strings.EqualFold(w, other) && !strings.EqualFold(w, r.wallet) {
			return true
		}
	}
	return false
}

// In a block whose transaction order is stored, own transfers are paired
// and move lots without making or losing any. In every read order of each
// random block:
//
//	(a) positions and Form 8949 lines are the same;
//	(b) the coins each asset's wallets hold together are the coins the rows
//	    bring in less those they spend, plus only the quantity held or
//	    spent with unknown basis;
//	(c) the known basis held and spent is exactly the basis the rows bring
//	    in, so own transfers never make basis;
//
// and no leg carries the unpaired mark, unless the carry rule refuses a
// component whose order the chain data does not fix (unfixedOrderRefusal),
// as when one transaction holds two fees of one asset. A block with a crossing message
// whose move names no reward row, or names one that does not identify the
// rewards it moves, is open inside that message: in every read order its
// own transfers are not paired, each own leg of the block carries the
// order_unconfirmed mark, and the replay order, positions and Form 8949
// lines equal those with own transfers off. A block with a MsgExec or
// crossing message holds a withdraw-address move of a wallet of the set and
// is walled off for the move's asset: own legs of that asset are not paired
// and carry reward_move_in_block where the order is given, and where every
// own leg of the block is of such an asset the block equals own transfers
// off. Own legs of another asset are paired or carry a mark, and the
// block's figures are the same in every read order (twelfth review);
// TestRewardMovesBetweenWalletsConserveBasis checks such moves carry basis
// between blocks of paired transfers.
func TestOwnTransferConfirmedBlockConservesBasis(t *testing.T) {
	const cases = 1000
	stats := runNetBlocks(t, cases, func(seed int64, stats *netStats) string {
		nb := randomNetBlock(rand.New(rand.NewSource(seed)), true)
		full, reads := netReadOrders(nb, seed)
		if full {
			stats.permuted.Add(1)
		}
		stats.orders.Add(int64(len(reads)))
		stats.execs.Add(int64(nb.execs))
		stats.crossings.Add(int64(nb.crossings))
		mixed := false
		for _, r := range nb.block {
			mixed = mixed || ownTransferCandidate(r) && ownCounterparty(r, nb.wallets) && !nb.walled[r.Symbol]
		}
		if !nb.open && nb.execs+nb.crossings > 0 && mixed {
			stats.mixed.Add(1)
			var first string
			for i, rows := range reads {
				markOrderUnconfirmed(rows)
				on := MarkOwnTransfers(rows, nb.wallets)
				for _, r := range on {
					if !ownTransferCandidate(r) || !ownCounterparty(r, nb.wallets) {
						continue
					}
					switch {
					case nb.walled[r.Symbol] && (r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedRewardMove):
						return fmt.Sprintf("walled asset, read order %d: %s/%s paired %v, marked %q", i, r.wallet, r.TxHash, r.OwnTransfer, r.OwnTransferUnpaired)
					case r.OwnTransfer == (r.OwnTransferUnpaired != ""):
						return fmt.Sprintf("read order %d: %s/%s paired %v, marked %q", i, r.wallet, r.TxHash, r.OwnTransfer, r.OwnTransferUnpaired)
					}
				}
				text := engineText(on, nb.wallets)
				if i == 0 {
					first = text
				} else if text != first {
					return fmt.Sprintf("read order %d differs:\n%s\nfirst:\n%s", i, text, first)
				}
			}
			return ""
		}
		if nb.open || nb.execs+nb.crossings > 0 {
			if nb.open {
				stats.open.Add(1)
			}
			for i, rows := range reads {
				markOrderUnconfirmed(rows)
				on, _, diff := ownOffDiff(rows, nb.wallets)
				if diff != "" {
					return fmt.Sprintf("open or walled block, read order %d: %s", i, diff)
				}
				for _, r := range on {
					if r.Time.Equal(ownDay1) && ownTransferCandidate(r) && ownCounterparty(r, nb.wallets) && r.OwnTransferUnpaired == "" {
						return fmt.Sprintf("open or walled block, read order %d: own leg %s/%s carries no unpaired mark", i, r.wallet, r.TxHash)
					}
					if !nb.open && r.OwnTransferUnpaired != "" && r.OwnTransferUnpaired != ownUnpairedRewardMove {
						return fmt.Sprintf("walled block, read order %d: %s/%s marked %s", i, r.wallet, r.TxHash, r.OwnTransferUnpaired)
					}
				}
			}
			return ""
		}
		read0 := append([]Row(nil), reads[0]...)
		first := replayNetBlock(nb, reads[0])
		stats.legs.Add(int64(first.paired))
		for i, rows := range reads[1:] {
			if got := replayNetBlock(nb, rows); got.text != first.text {
				return fmt.Sprintf("read order %d differs:\n%s\nfirst:\n%s", i+1, got.text, first.text)
			}
		}
		if first.unpaired != 0 {
			if !unfixedOrderRefusal(read0, nb.wallets) {
				return fmt.Sprintf("%d legs unpaired in a placed block", first.unpaired)
			}
			stats.unfixed.Add(1)
			return ""
		}
		if !first.basis.Equal(nb.basis) {
			return fmt.Sprintf("basis held and spent %s, brought in %s", first.basis, nb.basis)
		}
		for _, as := range []string{apiSymbolATOM, "OSMO"} {
			if want := nb.seen[as].Add(first.unknown[as]); !first.held[as].Equal(want) {
				return fmt.Sprintf("wallets hold %s %s, rows bring in %s net and %s has unknown basis", first.held[as], as, nb.seen[as], first.unknown[as])
			}
		}
		return ""
	})
	t.Logf("%d blocks, %d in every read order, %d read orders, %d paired legs, %d MsgExec messages, %d crossing messages, %d open blocks, %d walled for one asset with own transfers of another, %d placed blocks refused for rows of one transaction in no given order", cases, stats.permuted.Load(), stats.orders.Load(), stats.legs.Load(), stats.execs.Load(), stats.crossings.Load(), stats.open.Load(), stats.mixed.Load(), stats.unfixed.Load())
	if stats.mixed.Load() == 0 {
		t.Fatal("no block walled for one asset with own transfers of another")
	}
}

// The findings of the seventh review of OPS-827.

// seventhRewards is the seventh review's finding 1: A and B each receive one
// unpriced X in message 7 of one transaction, which the person values at 5
// and 2, and an anchored move sends A's to C; B sends one X to A in
// transaction X of the same block. With exec the transfer is instead a
// message of the same MsgExec, between B's reward and A's.
func seventhRewards(exec bool) ([]Row, []string) {
	a, b, c, h := ownWalletA, ownWalletB, "cosmos1ownc", ownDay1
	hash := strings.Repeat("A", 64)
	ra, rb := ownReward(a, h, 1, 0, 7), ownReward(b, h, 1, 0, 7)
	ra.TxHash, rb.TxHash = hash, hash
	move, moved := ownLeg(a, a, c, hash, h, 1, 0), ownLeg(c, a, c, hash, h, 1, 0)
	sent, got := ownLeg(b, b, a, "X", h, 1, 0), ownLeg(a, b, a, "X", h, 1, 0)
	sent.MessageID, got.MessageID = 8, 8
	ra.SubIndex, rb.SubIndex, move.SubIndex, moved.SubIndex = 0, 1, 2, 2
	if exec {
		rb.SubIndex, ra.SubIndex, move.SubIndex, moved.SubIndex = 0, 2, 3, 3
		sent.TxHash, got.TxHash, sent.MessageID, got.MessageID, sent.SubIndex, got.SubIndex = hash, hash, 7, 7, 1, 1
	}
	for _, r := range []*Row{&move, &moved} {
		r.RewardTrigger, r.Detail = tax.TriggerWithdrawAddress, anchoredMove(ra.SubIndex)
	}
	rows := []Row{ra, move, got, rb, sent, moved}
	values := map[int]string{ra.SubIndex: "5", rb.SubIndex: "2", move.SubIndex: "5"}
	decisions := AssetDecisions{}
	for i := range rows {
		r := &rows[i]
		r.PriceMissing, r.hasMessageIndex, r.Symbol, r.Denom = true, true, "X", "ux"
		if v, ok := values[r.SubIndex]; ok && r.TxHash == hash && r.MessageID == 7 {
			decisions[DecisionKeyPricePrefix+r.rowKey()] = AssetDecision{ValueUSD: v}
		}
	}
	applyUserPrices(rows, decisions)
	return rows, []string{a, b, c}
}

// knownBasis is the known basis the wallets hold the day after ownDay1 and
// have spent on Form 8949 lines.
func knownBasis(rows []Row, wallets []string) decimal.Decimal {
	total := decimal.Zero
	for _, w := range wallets {
		for _, p := range buildPositions(rows, ownDay1.AddDate(0, 0, 1), func(string) (decimal.Decimal, bool) { return d(10), true }, true, w) {
			total = total.Add(p.CostBasisUSD)
		}
	}
	for _, f := range build8949(rows, true) {
		total = total.Add(f.CostBasis)
	}
	return total
}

// Finding 1: an anchored move takes only the reward lot of its own wallet,
// never one an own transfer carried in from another wallet of the message,
// so own transfers make no basis: the person's 5 and 2 stay 7 in all. In a
// block without positions the transfer is not paired and the block comes
// out as with own transfers off, which makes no basis either. With the
// block's positions stored, in either order, the reward move walls the block
// off all the same (ninth review), and C holds A's reward lot at 5, carried
// from A. Within one MsgExec too.
func TestSeventhReviewMoveTakesOwnRewardLot(t *testing.T) {
	a, c, h := ownWalletA, "cosmos1ownc", ownDay1
	end := h.AddDate(0, 0, 1)
	rows, wallets := seventhRewards(false)
	markOrderUnconfirmed(rows)
	off := sameAsOwnOff(t, "without positions", rows, wallets)
	if got := knownBasis(off, wallets); !got.Equal(d(7)) {
		t.Fatalf("without positions known basis %s, want 7", got)
	}
	for _, order := range [][]string{{strings.Repeat("A", 64), "X"}, {"X", strings.Repeat("A", 64)}} {
		rows, wallets := seventhRewards(false)
		positioned(rows, order...)
		markOrderUnconfirmed(rows)
		rows = walledOff(t, fmt.Sprintf("order %v", order), rows, wallets)
		if got := knownBasis(rows, wallets); !got.Equal(d(7)) {
			t.Fatalf("order %v: known basis %s, want 7", order, got)
		}
		if p := ownPositionOf(rows, end, c); !p.CostBasisUSD.Equal(d(5)) {
			t.Fatalf("order %v: C holds basis %s, want A's reward at 5", order, p.CostBasisUSD)
		}
	}
	rows, wallets = seventhRewards(true)
	markOrderUnconfirmed(rows)
	if hasOrderUnconfirmed(rows) {
		t.Fatal("the MsgExec message is placed")
	}
	rows = walledOff(t, "MsgExec", rows, wallets)
	pa, pc := ownPositionOf(rows, end, a), ownPositionOf(rows, end, c)
	if !pa.Quantity.Equal(d(1)) || !pc.CostBasisUSD.Equal(d(5)) || !knownBasis(rows, wallets).Equal(d(7)) {
		t.Fatalf("MsgExec: A holds %s, C at %s, known basis %s; want A one, C at 5, 7 in all", pa.Quantity, pc.CostBasisUSD, knownBasis(rows, wallets))
	}
}

// A carried reward lot keeps its message and wallet, so evidence can still
// trace it to its reward, and in the joint calculation a move takes only its
// own wallet's lot of the message. A single-wallet report holds no lot of
// another wallet and takes the first lot of the message, as at 762a031.
func TestTakeRewardLotsMatchesTheMovesWallet(t *testing.T) {
	carried := lot{qty: d(1), cost: d(2), denom: "ux", msgID: 7, rewardWallet: ownWalletB}
	own := lot{qty: d(1), cost: d(5), denom: "ux", msgID: 7, rewardWallet: ownWalletA}
	move := ownLeg(ownWalletA, ownWalletA, "cosmos1ownc", "M", ownDay1, 1, 0)
	move.Denom, move.RewardTrigger = "ux", tax.TriggerWithdrawAddress
	kept, taken := takeRewardLots([]lot{carried, own}, move, true)
	if len(taken) != 1 || !taken[0].cost.Equal(d(5)) || len(kept) != 1 || kept[0].rewardWallet != ownWalletB || kept[0].msgID != 7 {
		t.Fatalf("taken %+v kept %+v, want A's own lot taken and B's kept with its message", taken, kept)
	}
	if _, taken = takeRewardLots([]lot{carried, own}, move, false); len(taken) != 1 || !taken[0].cost.Equal(d(2)) {
		t.Fatalf("one wallet's report took %+v, want the first lot of the message", taken)
	}
}

// Finding 2: in a block with an own transfer, A buys an NFT for 20 USDC and
// sells it for 30 in ATOM. The sale takes the purchase's basis, with or
// without the block's positions stored: basis 20, gain 10.
func TestSeventhReviewNFTSaleKeepsItsBasis(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	for _, stored := range []bool{false, true} {
		buy, sell := ownReward(a, h, 20, 1, 1), ownSale(a, h, 5, 6)
		buy.Category, sell.Category, buy.Asset, sell.Asset = apiNFTSale, apiNFTSale, "coll/42", "coll/42"
		buy.Symbol, buy.Denom = "USDC", "uusdc"
		sent, got := ownLeg(b, b, a, "X", h, 1, 0), ownLeg(a, b, a, "X", h, 1, 0)
		sent.MessageID, got.MessageID = 8, 8
		rows := []Row{ownReward(b, h.Add(-time.Hour), 1, 6, 3), buy, sell, sent, got}
		if stored {
			positioned(rows, buy.TxHash, sell.TxHash, "X")
		}
		markOrderUnconfirmed(rows)
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		var nft []Form8949Row
		for _, f := range build8949(rows, true) {
			if strings.Contains(f.Description, "coll/42") {
				nft = append(nft, f)
			}
		}
		if len(nft) != 1 || !nft[0].CostBasis.Equal(d(20)) || nft[0].BasisUnknown || !nft[0].GainLoss.Equal(d(10)) {
			t.Fatalf("stored %v: NFT lines %+v, want one at basis 20 with gain 10", stored, nft)
		}
	}
}

// Finding 3: a review read in windows marks exactly the rows a review read
// whole marks. One message pays each of two wallets an ATOM reward and moves
// it out unanchored; neither wallet has a second lot of the message, so
// neither marks a row. When A also receives a transfer of ATOM in the
// message, the message's five rows are marked in both.
func TestSeventhReviewWindowedMarksAsWhole(t *testing.T) {
	k, o := apiMainnet, NewOracle("", "")
	o.at[k] = time.Now()
	o.denoms[k] = map[string]DenomMeta{apiUatom: {Symbol: apiSymbolATOM, Decimals: 6}}
	o.prices[k+"|"+apiUatom+"|2025-01-01"] = priceCacheEntry{usd: 4, found: true, settled: true}
	s, ws := &Server{oracle: o}, ownTwoWallets()
	for _, second := range []bool{false, true} {
		in := reportInput{}
		for i, w := range ws {
			r := tax.TaxableEvent{Timestamp: ownDay1, TxHash: "T", MessageID: 7, SubIndex: i, Category: apiReward, Amount: "1000000", Denom: apiUatom, ToAddr: w}
			u := r
			u.Category, u.RewardTrigger, u.FromAddr, u.ToAddr, u.SubIndex = apiTransfer, tax.TriggerWithdrawAddress, w, ownOutside, i+2
			events := []tax.TaxableEvent{r, u}
			if second && i == 0 {
				extra := r
				extra.SubIndex, extra.Category, extra.FromAddr = 4, apiTransfer, ownOutside
				events = append(events, extra)
			}
			in.Wallets = append(in.Wallets, walletRows{Events: events})
		}
		whole, err := s.reviewedInputRows(k, ws, in, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		win, err := s.reviewedWindows(s, k, ws, []reportWindow{{}}, nil, func(reportWindow) (reportInput, error) { return in, nil })
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if second {
			want = 5
		}
		if got := readinessForRows(whole).OrderUnconfirmed; got != want || win.OrderUnconfirmed != got {
			t.Fatalf("second reward %v: whole marks %d, windowed %d, want %d", second, got, win.OrderUnconfirmed, want)
		}
	}
}

// The unpaired mark reaches the site: each leg's Row JSON names the reason,
// the preview gains an Own Transfer Unpaired column after Order
// Unconfirmed, and the readiness counts the legs. A block with stored
// positions has neither.
func TestOwnTransferUnpairedMarkExposed(t *testing.T) {
	for _, stored := range []bool{false, true} {
		rows := fifthRoundTrip(1, false, stored)
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		var out strings.Builder
		if err := WritePreviewCSV(&out, apiSumm, rows); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		readiness := readinessForRows(rows)
		js, _ := json.Marshal(readiness)
		if stored {
			if strings.Contains(lines[0], "Own Transfer Unpaired") || readiness.OwnTransferUnpaired != 0 || strings.Contains(string(js), "own_transfer_unpaired") {
				t.Fatalf("a placed block has no unpaired legs:\n%s\n%s", lines[0], js)
			}
			continue
		}
		if !strings.HasSuffix(lines[0], ",Order Unconfirmed,Own Transfer Unpaired") {
			t.Fatalf("header %s", lines[0])
		}
		legs := 0
		for i, r := range rows {
			if r.TxHash != "X" && r.TxHash != "Y" {
				continue
			}
			legs++
			row, _ := json.Marshal(r)
			if !strings.Contains(string(row), `"OwnTransferUnpaired":"order_unconfirmed"`) || !strings.HasSuffix(lines[i+1], ",true,order_unconfirmed") {
				t.Fatalf("leg %d: %s\n%s", i, row, lines[i+1])
			}
		}
		if legs != 4 || readiness.OwnTransferUnpaired != 4 || !strings.Contains(string(js), `"own_transfer_unpaired":4`) {
			t.Fatalf("legs %d, readiness %s", legs, js)
		}
	}
}

// The findings of the eighth review of OPS-827.

// eighthTx builds the rows of one transaction of the eighth review, all of
// message 7, with the block's position stored.
type eighthTx struct{ rows []Row }

const eighthHash = "EIGHTH"

func (x *eighthTx) reward(w string, sub int) {
	r := ownReward(w, ownDay1, 1, 3, 7)
	r.TxHash, r.RewardTrigger, r.SubIndex = eighthHash, "claim", sub
	x.rows = append(x.rows, r)
}

// send adds the legs read for wallets of the set of a transfer from one
// wallet to another, or of a withdraw-address move naming detail's reward
// row.
func (x *eighthTx) send(from, to string, sub int, move bool, detail string) {
	for _, w := range []string{from, to} {
		if w == ownOutside {
			continue
		}
		r := ownLeg(w, from, to, eighthHash, ownDay1, 1, 3)
		r.SubIndex = sub
		if move {
			r.RewardTrigger, r.Detail = tax.TriggerWithdrawAddress, detail
		}
		x.rows = append(x.rows, r)
	}
}

func (x *eighthTx) done() []Row {
	rows := positioned(x.rows, eighthHash)
	markOrderUnconfirmed(rows)
	return rows
}

// Finding 1: one transaction pays A's reward to B with a move that names no
// reward row, then B sends that coin to A, A to B and B to A. Whether the
// move ran before the transfers is not stored, so although the block's
// order is, no transfer of the block is paired: every leg carries
// order_unconfirmed, the block comes out as with own transfers off, and the
// two wallets hold the one coin the chain left, not one each. With the move
// naming the reward row the reward move walls the block off all the same
// (ninth review): every leg carries reward_move_in_block and the wallets
// again hold the one coin.
func TestEighthReviewUnanchoredMoveUnpairsTheBlock(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	build := func(detail string) []Row {
		var x eighthTx
		x.reward(a, 0)
		x.send(b, a, 1, false, "")
		x.send(a, b, 2, false, "")
		x.send(b, a, 3, false, "")
		x.send(a, b, 4, true, detail)
		return x.done()
	}
	end := ownDay1.AddDate(0, 0, 1)
	rows := sameAsOwnOff(t, "move naming no reward row", build(""), ownTwoWallets())
	if hasOwnTransfer(rows) {
		t.Fatal("a leg is paired")
	}
	for _, r := range rows {
		if ownTransferCandidate(r) && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
			t.Fatalf("leg %s %s sub %d unmarked", r.wallet, r.Direction, r.SubIndex)
		}
	}
	pa, pb := ownPositionOf(rows, end, a), ownPositionOf(rows, end, b)
	if !pa.Quantity.Add(pb.Quantity).Equal(d(1)) {
		t.Fatalf("A holds %s and B %s, want one coin in all", pa.Quantity, pb.Quantity)
	}
	rows = walledOff(t, "anchored", build(anchoredMove(0)), ownTwoWallets())
	pa, pb = ownPositionOf(rows, end, a), ownPositionOf(rows, end, b)
	if !pa.Quantity.Add(pb.Quantity).Equal(d(1)) {
		t.Fatalf("anchored: A %+v B %+v", pa, pb)
	}
}

// eighthAnchor is the eighth review's finding 2: A receives a reward the
// person values at 2, sends it to B and gets it back, then receives a
// second reward valued at 5 whose move, naming that row, pays B moved.
func eighthAnchor(moved int64) []Row {
	a, b := ownWalletA, ownWalletB
	var x eighthTx
	x.reward(a, 0)
	x.send(a, b, 1, false, "")
	x.send(b, a, 2, false, "")
	x.reward(a, 3)
	x.send(a, b, 4, true, anchoredMove(3))
	dec := AssetDecisions{}
	for i := range x.rows {
		r := &x.rows[i]
		r.Symbol, r.Denom, r.hasMessageIndex, r.PriceMissing, r.PriceUSD, r.ValueUSD = "X", "ux", true, true, d(0), d(0)
		v := "5"
		switch {
		case r.SubIndex == 0:
			v = "2"
		case r.SubIndex < 3:
			continue
		case r.SubIndex == 4:
			r.Amount = d(moved)
		}
		dec[DecisionKeyPricePrefix+r.rowKey()] = AssetDecision{ValueUSD: v}
	}
	applyUserPrices(x.rows, dec)
	return x.done()
}

// Finding 2: the anchored move takes the reward lot of its own withdrawal,
// not A's earlier reward lot that went out and came back: B holds the
// withdrawal's 5. The reward move walls the block off (ninth review), so the
// transfers are not paired and the block comes out as with own transfers
// off. A move whose amount the rewards it names do not make up identifies
// no lot: with own transfers on the message is marked and the block again
// comes out as with own transfers off.
func TestEighthReviewAnchoredMoveTakesItsOwnWithdrawal(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	end := ownDay1.AddDate(0, 0, 1)
	rows := eighthAnchor(1)
	if hasOrderUnconfirmed(rows) {
		t.Fatal("marked")
	}
	rows = walledOff(t, "anchored", rows, ownTwoWallets())
	pa, pb := ownPositionOf(rows, end, a), ownPositionOf(rows, end, b)
	if !pa.Quantity.Equal(d(1)) || !pb.Quantity.Equal(d(1)) || !pb.CostBasisUSD.Equal(d(5)) || !pb.BasisUnknownQty.IsZero() {
		t.Fatalf("A %+v B %+v, want one coin each and B holding the withdrawal at 5", pa, pb)
	}
	rows = eighthAnchor(2)
	for _, r := range jointMarked(rows) {
		if !r.OrderUnconfirmed {
			t.Fatalf("row %s %s sub %d unmarked", r.wallet, r.Direction, r.SubIndex)
		}
	}
	sameAsOwnOff(t, "unidentified withdrawal", rows, ownTwoWallets())
}

// eighthSingleWallet is the preview of the eighth review's finding 3 as
// 762a031 wrote it: one wallet receives two identical rewards and both move
// to its withdraw address, with no row marked and no mark column.
const eighthSingleWallet = "Timestamp (UTC),Type,Base Currency,Base Amount,Quote Currency (Optional),Quote Amount (Optional),Fee Currency (Optional),Fee Amount (Optional),From (Optional),To (Optional),Blockchain (Optional),ID (Optional),Description (Optional),Reference Price Per Unit (Optional),Reference Price Currency (Optional),Asset Identity Metadata,Staking Metadata,Category,Taxable,Detail,Price Implied,User Tag,Source,Fee Outcome Unknown,Declared Fee,Denom,Row Key,Price Source,User Price Key\n" +
	"2025-01-01 00:00:00,staking,ATOM,1,,,,,,cosmos1owna,cosmos,AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA,reward,3,USD,,,reward,true,,false,,claim,false,,uatom,,reference,\n" +
	"2025-01-01 00:00:00,staking,ATOM,1,,,,,,cosmos1owna,cosmos,AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA,reward,3,USD,,,reward,true,,false,,claim,false,,uatom,,reference,\n" +
	"2025-01-01 00:00:00,transfer-out,ATOM,1,,,,,cosmos1owna,cosmos1outside,cosmos,AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA,transfer | source=withdraw_address,3,USD,,,transfer,true,,false,,withdraw_address,false,,uatom,,reference,\n" +
	"2025-01-01 00:00:00,transfer-out,ATOM,1,,,,,cosmos1owna,cosmos1outside,cosmos,AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA,transfer | source=withdraw_address,3,USD,,,transfer,true,,false,,withdraw_address,false,,uatom,,reference,\n"

// Finding 3: one wallet receives two identical rewards in one message and
// moves both, naming no reward row, to its withdraw address outside the
// report. No lot of the message stays behind, so nothing competes for which
// one a move takes: no row is marked, readiness counts none, and the
// preview is byte for byte what 762a031 wrote. A move that leaves a reward
// behind (TestReviewUnanchoredOutgoingMoveBesideTwoRewardsMarked) is still
// marked.
func TestEighthReviewFullyMovedRewardsNotMarked(t *testing.T) {
	a := ownWalletA
	var x eighthTx
	x.reward(a, 0)
	x.reward(a, 1)
	x.send(a, ownOutside, 2, true, "")
	x.send(a, ownOutside, 3, true, "")
	for i := range x.rows {
		x.rows[i].TxHash = strings.Repeat("A", 64)
	}
	before, err := json.Marshal(x.rows)
	if err != nil {
		t.Fatal(err)
	}
	rows := x.rows
	for i := range rows {
		rows[i].hasTxSeq = true
	}
	markOrderUnconfirmed(rows)
	if n := readinessForRows(rows).OrderUnconfirmed; n != 0 {
		t.Fatalf("readiness counts %d", n)
	}
	var buf strings.Builder
	if err := WritePreviewCSV(&buf, apiSumm, rows); err != nil {
		t.Fatal(err)
	}
	if buf.String() != eighthSingleWallet {
		t.Fatalf("preview:\n%s\nwant:\n%s", buf.String(), eighthSingleWallet)
	}
	if after, _ := json.Marshal(rows); string(after) != string(before) {
		t.Fatalf("rows changed:\n%s\n%s", after, before)
	}
}
