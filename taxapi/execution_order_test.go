package taxapi

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

const ibcX = "ibc/X"

// anchoredMove is a withdraw-address move's detail naming reward row sub.
func anchoredMove(sub int) string {
	return `{"protocol":"distribution","reward_sub":"` + strconv.Itoa(sub) + `","reward_trigger":"claim"}`
}

// One MsgExec withdraws 1 ATOM twice for A paid to B, sends 2 ATOM from B to
// A, and withdraws 1 ATOM again: each move follows its own withdrawal, so B
// holds 1 ATOM and A 2. A reward move of a wallet of the set shares the
// block with the transfer, so the transfer is not paired and the block comes
// out as with own transfers off, holding the same quantities, whether the
// moves name their reward rows or not.
func TestConsecutiveAuthzWithdrawalsKeepHoldings(t *testing.T) {
	at := ownDay1
	reward := ownReward(ownWalletA, at, 1, 3, 2)
	reward.TxHash = "T"
	send := func(from, to string) []Row {
		return []Row{ownLeg(from, from, to, "T", at, 1, 3), ownLeg(to, from, to, "T", at, 1, 3)}
	}
	build := func(anchored bool) []Row {
		batch := send(ownWalletB, ownWalletA)
		for i := range batch {
			batch[i].Amount, batch[i].ValueUSD, batch[i].MessageID, batch[i].SubIndex = d(2), d(6), 2, 2
		}
		for i, sub := range []int{0, 1, 3} {
			r := reward
			r.SubIndex = sub
			batch = append(batch, r)
			for _, m := range send(ownWalletA, ownWalletB) {
				m.MessageID, m.SubIndex, m.RewardTrigger = 2, 4+i, tax.TriggerWithdrawAddress
				if anchored {
					m.Detail = anchoredMove(sub)
				}
				batch = append(batch, m)
			}
		}
		markOrderUnconfirmed(batch)
		return batch
	}
	rows := walledOff(t, "moves naming their reward rows", build(true), ownTwoWallets())
	a, b := ownPositionOf(rows, at, ownWalletA), ownPositionOf(rows, at, ownWalletB)
	if !a.Quantity.Equal(d(2)) || !b.Quantity.Equal(d(1)) || !b.BasisUnknownQty.IsZero() {
		t.Fatalf("A %+v B %+v", a, b)
	}
	rows = sameAsOwnOff(t, "moves naming no reward row", build(false), ownTwoWallets())
	a, b = ownPositionOf(rows, at, ownWalletA), ownPositionOf(rows, at, ownWalletB)
	if !a.Quantity.Equal(d(2)) || !b.Quantity.Equal(d(1)) {
		t.Fatalf("unanchored: A %+v B %+v", a, b)
	}
}

// A sends A's first coin of a transaction to B and gets it back: of two
// lots acquired at one time, the sale still spends the earlier one. Without
// the message indexes the transaction's two messages have no order the
// stored facts give, so which coin left first is not known and the transfer
// out is not paired: its legs carry order_unconfirmed (twelfth review). The
// transfer back carries the lot B received, whatever the order, so the carry
// check keeps it.
func TestRoundTripKeepsEqualTimeFIFO(t *testing.T) {
	at := ownDay1
	for _, indexed := range []bool{true, false} {
		external := ownLeg(ownWalletA, ownOutside, ownWalletA, "T", at, 1, 3)
		external.MessageID, external.MessageIndex, external.hasMessageIndex = 1, 0, indexed
		reward := ownReward(ownWalletA, at, 1, 3, 2)
		reward.TxHash, reward.MessageIndex, reward.hasMessageIndex = "T", 1, indexed
		leg := func(from, to, hash string, hour int) []Row {
			t := at.Add(time.Duration(hour) * time.Hour)
			return []Row{ownLeg(from, from, to, hash, t, 1, 3), ownLeg(to, from, to, hash, t, 1, 3)}
		}
		rows := append([]Row{external, reward}, leg(ownWalletA, ownWalletB, "X", 1)...)
		rows = append(rows, leg(ownWalletB, ownWalletA, "Y", 2)...)
		rows = append(rows, ownSale(ownWalletA, at.Add(3*time.Hour), 1, 3))
		if !indexed {
			for _, r := range MarkOwnTransfers(rows, ownTwoWallets()) {
				if r.TxHash == "X" && (r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed) || r.TxHash == "Y" && !r.OwnTransfer {
					t.Fatalf("no message indexes: %s/%s paired %v, marked %q", r.wallet, r.TxHash, r.OwnTransfer, r.OwnTransferUnpaired)
				}
			}
			continue
		}
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		lines := build8949(rows, true)
		if len(lines) != 1 || !lines[0].BasisUnknown {
			t.Fatalf("the sale should spend the external receipt: %+v", lines)
		}
		if p := ownPositionOf(rows, at.Add(4*time.Hour), ownWalletA); !p.BasisUnknownQty.IsZero() || !p.Quantity.Equal(d(1)) {
			t.Fatalf("A should keep the reward: %+v", p)
		}
	}
}

// A repair reinserts transaction T's delegation, so the read gives T's
// reward, then U's send, then T's delegation. T runs whole before U: the
// send spends the reward and nothing is left.
func TestRepairedTransactionRunsWhole(t *testing.T) {
	at := ownDay1
	reward := Row{Time: at, TxHash: "T", MessageID: 2, Category: apiReward, Direction: "in", Symbol: apiSymbolATOM, Denom: apiUatom, Amount: d(1), PriceUSD: d(3), ValueUSD: d(3), To: ownWalletA}
	delegation := reward
	delegation.MessageID, delegation.Category, delegation.Direction, delegation.From, delegation.To = 1, apiDelegate, apiOut, ownWalletA, ownOutside
	send := delegation
	send.MessageID, send.Category, send.TxHash, send.To = 3, apiTransfer, "U", ownWalletB
	rows := []Row{reward, send, delegation}
	lines := Build8949(rows)
	if len(lines) != 1 || !lines[0].CostBasis.Equal(d(3)) {
		t.Fatalf("lines %+v", lines)
	}
	if p := BuildPositions(rows, at, func(string) (decimal.Decimal, bool) { return d(3), true }); len(p) != 0 {
		t.Fatalf("positions %+v", p)
	}
	// Loaded positions order transactions against read order.
	reward.txSeq, reward.hasTxSeq, delegation.txSeq, delegation.hasTxSeq = 20, true, 20, true
	send.txSeq, send.hasTxSeq = 10, true
	if lines := Build8949([]Row{reward, delegation, send}); len(lines) != 1 || !lines[0].BasisUnknown {
		t.Fatalf("U runs first by position: %+v", lines)
	}
}

// An authz MsgExec withdraws a reward to wallet A from a delegator outside
// the report, then sends it from A to B. The parser writes the move after
// the send; the reader's anchor puts it where the chain paid it, so A holds
// nothing. The reward move walls the block off: the transfer is not paired
// and B holds the coin as with own transfers off.
func TestAuthzWithdrawThenSendKeepsHoldings(t *testing.T) {
	at := ownDay1
	out := ownLeg(ownWalletA, ownWalletA, ownWalletB, "T", at, 1, 3)
	out.SubIndex = 1
	in := out
	in.wallet, in.Direction = ownWalletB, "in"
	move := ownLeg(ownWalletA, ownOutside, ownWalletA, "T", at, 1, 3)
	move.SubIndex, move.RewardTrigger, move.Detail = 2, tax.TriggerWithdrawAddress, anchoredMove(0)
	rows := walledOff(t, "anchored move", []Row{out, move, in}, ownTwoWallets())
	a, b := ownPositionOf(rows, at.AddDate(0, 0, 1), ownWalletA), ownPositionOf(rows, at.AddDate(0, 0, 1), ownWalletB)
	if !a.Quantity.IsZero() || !b.Quantity.Equal(d(1)) {
		t.Fatalf("A %+v B %+v", a, b)
	}
	// A move stored before the parser named its reward row: the order inside
	// the message is not stored, so the transfer is not paired and the block
	// comes out as with own transfers off. The message's receipts go first,
	// so the totals hold and B's sale finds a lot.
	reward := ownReward(ownWalletB, at, 1, 3, 7)
	reward.TxHash = "T"
	away := move
	away.wallet, away.Direction, away.From, away.Detail = ownWalletB, apiOut, ownWalletB, ""
	arrive := away
	arrive.wallet, arrive.Direction = ownWalletA, "in"
	sale := ownSale(ownWalletB, at.AddDate(0, 0, 1), 1, 5)
	rows = []Row{reward, away, out, arrive, in, sale}
	markOrderUnconfirmed(rows)
	rows = sameAsOwnOff(t, "move naming no reward row", rows, ownTwoWallets())
	end := at.AddDate(0, 0, 2)
	if lines := Build8949(rows); len(lines) == 0 || !lines[len(lines)-1].Proceeds.Equal(d(5)) {
		t.Fatalf("B's sale: %+v", lines)
	}
	for _, w := range ownTwoWallets() {
		if p := ownPositionOf(rows, end, w); !p.Quantity.IsZero() {
			t.Fatalf("%s holds %+v", w, p)
		}
	}
}

// A transaction's rows replay by message, then position, whatever order
// the read gave them in after a repair reinserted the earlier message's
// rows: message 0 receives coins of unknown basis, message 1 a reward
// moved in or a swap; the next day's sale spends message 0's coins first.
func TestSameTransactionRowsReplayInMessageOrder(t *testing.T) {
	at := ownDay1
	external := ownLeg(ownWalletA, "external", ownWalletA, "T", at, 1, 3)
	external.MessageID, external.MessageIndex, external.hasMessageIndex = 6, 0, true
	move := ownLeg(ownWalletA, ownOutside, ownWalletA, "T", at, 1, 3)
	move.MessageIndex, move.hasMessageIndex, move.RewardTrigger = 1, true, tax.TriggerWithdrawAddress
	swap := move
	swap.Category, swap.RewardTrigger = apiSwap, ""
	sale := ownSale(ownWalletA, at.AddDate(0, 0, 1), 1, 3)
	for _, second := range []Row{move, swap} {
		for _, rows := range [][]Row{{external, second, sale}, {second, external, sale}} {
			lines := Build8949(rows)
			if len(lines) != 1 || !lines[0].BasisUnknown || !lines[0].GainLoss.Equal(d(3)) {
				t.Fatalf("%s first: %+v", rows[0].Category, lines)
			}
		}
	}
	// Without loaded message indexes the message ids give the order.
	external.hasMessageIndex, move.hasMessageIndex = false, false
	if lines := Build8949([]Row{move, external, sale}); len(lines) != 1 || !lines[0].BasisUnknown {
		t.Fatalf("by message id: %+v", lines)
	}
}

// The total order: begin-block rows, then each transaction whole by its
// stored position, its fee first, then messages by index, a leg the reader
// made up right after its stored row, then end-block rows. With one
// position missing the block's transaction rows keep their read order,
// receipts first, and are marked.
func TestExecutionOrder(t *testing.T) {
	at := ownDay1
	row := func(hash string, msg uint, sub int, cat string) Row {
		r := ownLeg(ownWalletA, "external", ownWalletA, hash, at, 1, 3)
		r.MessageID, r.SubIndex, r.Category = msg, sub, cat
		return r
	}
	block := func(phase string, id int) Row {
		r := row("", 0, id, apiTransfer)
		r.Detail = `{"source":"block_event","phase":"` + phase + `"}`
		return r
	}
	leg := row("T", 8, limitLegBase-1, apiSwap)
	fill := row("T", 8, 0, apiSwap)
	first := row("T", 7, 0, apiTransfer)
	fee := ownFee(ownWalletA, "T", at)
	other := row("U", 9, 0, apiTransfer)
	failed := ownFee(ownWalletA, "F", at)
	stored := row("P", 30, 0, apiTransfer)
	storedFee := ownFee(ownWalletA, "P", at)
	end, begin := block(tax.BlockPhaseEnd, 5), block(tax.BlockPhaseBegin, 9)
	at3 := func(rs []*Row, seq uint64) {
		for _, r := range rs {
			r.txSeq, r.hasTxSeq = seq, true
		}
	}
	at3([]*Row{&leg, &fill, &first, &fee}, 10)
	at3([]*Row{&failed}, 20)
	at3([]*Row{&stored, &storedFee}, 30)
	check := func(rows, want []Row) {
		t.Helper()
		for i := range want {
			if rows[i].TxHash != want[i].TxHash || rows[i].MessageID != want[i].MessageID || rows[i].SubIndex != want[i].SubIndex || rows[i].Category != want[i].Category {
				t.Fatalf("place %d: got %s/%d/%d/%s, want %s/%d/%d/%s", i, rows[i].TxHash, rows[i].MessageID, rows[i].SubIndex, rows[i].Category, want[i].TxHash, want[i].MessageID, want[i].SubIndex, want[i].Category)
			}
		}
	}
	other.txSeq, other.hasTxSeq = 25, true
	rows := []Row{leg, end, fill, failed, other, storedFee, first, fee, begin, stored}
	sortExecution(rows)
	check(rows, []Row{begin, fee, first, fill, leg, failed, other, storedFee, stored, end})
	markOrderUnconfirmed(rows)
	if hasOrderUnconfirmed(rows) {
		t.Fatal("every position is stored")
	}
	other.hasTxSeq = false
	rows = []Row{leg, end, fill, failed, other, storedFee, first, fee, begin, stored}
	sortExecution(rows)
	check(rows, []Row{begin, leg, fill, other, first, stored, failed, storedFee, fee, end})
	markOrderUnconfirmed(rows)
	for _, r := range rows {
		if r.OrderUnconfirmed != (r.TxHash != "") {
			t.Fatalf("%s/%d marked %v", r.TxHash, r.SubIndex, r.OrderUnconfirmed)
		}
	}
}

// The reader loads positions only for blocks with two transactions or a
// transaction with two messages: each transaction's stored block index,
// a fee-only transaction's through its hash, and each message's index. A
// transaction without a stored index stays without one.
func TestLoadExecPositions(t *testing.T) {
	db := isolatedAPIFixtureDB(t)
	for _, q := range []string{
		`CREATE TABLE txes (id bigint PRIMARY KEY, hash text)`,
		`CREATE TABLE messages (id bigint PRIMARY KEY, tx_id bigint, message_index int)`,
		`CREATE TABLE tx_block_positions (tx_id bigint PRIMARY KEY, block_index int NOT NULL)`,
		`INSERT INTO txes VALUES (1, 'T'), (2, 'U'), (3, 'F'), (4, 'S'), (5, 'M'), (6, 'N')`,
		`INSERT INTO messages VALUES (50, 1, 0), (51, 1, 1), (40, 2, 0), (60, 4, 0), (70, 5, 0), (71, 5, 1), (20, 6, 0)`,
		`INSERT INTO tx_block_positions VALUES (1, 3), (2, 0), (3, 1), (4, 0), (5, 0)`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	block, alone, multi := ownDay1, ownDay1.Add(time.Hour), ownDay1.Add(2*time.Hour)
	events := []tax.TaxableEvent{
		{TxHash: "T", MessageID: 51, Timestamp: block},
		{TxHash: "N", MessageID: 20, Timestamp: block},
		{TxHash: "S", MessageID: 60, Timestamp: alone},
		{TxHash: "M", MessageID: 71, Timestamp: multi},
		{TxHash: "M", MessageID: 70, Timestamp: multi},
		{TxHash: "X", MessageID: 80, Timestamp: block, ChainID: hub3ChainID},
	}
	fees := []feeRec{{Hash: "U", Ts: block}, {Hash: "F", Ts: block}, {Hash: "S", Ts: alone}}
	got, err := (&Server{db: db}).loadExecPositions(events, fees)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]uint64{"T": 3, "U": 0, "F": 1, "M": 0}; !reflect.DeepEqual(got.txSeq, want) {
		t.Fatalf("transactions %v, want %v", got.txSeq, want)
	}
	if want := map[uint]int{51: 1, 20: 0, 70: 0, 71: 1}; !reflect.DeepEqual(got.msgIndex, want) {
		t.Fatalf("messages %v, want %v", got.msgIndex, want)
	}
}
