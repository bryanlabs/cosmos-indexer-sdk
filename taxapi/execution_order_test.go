package taxapi

import (
	"reflect"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

const ibcX = "ibc/X"

// Each move of a message belongs to the withdrawal it pays on: two denoms
// of one withdrawal, a second withdrawal of the same delegator, another
// delegator, a withdrawal from two validators moved as one sum, a move with
// no reward, and both legs of a move given.
func TestRewardMoveAnchors(t *testing.T) {
	const del, other = "cosmos1del", "cosmos1other"
	ev := func(sub int, reward bool, who, denom string, amount int64) anchorEvent {
		return anchorEvent{sub: sub, reward: reward, move: !reward, delegator: who, denom: denom, amount: d(amount)}
	}
	got := rewardMoveAnchors([]anchorEvent{
		ev(0, true, del, apiUatom, 1),
		ev(1, true, del, ibcX, 2),
		ev(2, true, del, apiUatom, 1),
		ev(3, true, other, apiUatom, 5),
		ev(4, true, del, apiUatom, 2),
		ev(5, true, del, apiUatom, 3),
		ev(6, false, del, apiUatom, 1),
		ev(6, false, del, apiUatom, 1),
		ev(7, false, del, ibcX, 2),
		ev(8, false, del, apiUatom, 1),
		ev(9, false, other, apiUatom, 5),
		ev(10, false, del, apiUatom, 5),
		ev(11, false, del, "ibc/Y", 1),
	})
	want := map[int]int{6: 0, 7: 1, 8: 2, 9: 3, 10: 5}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("anchors %v, want %v", got, want)
	}
	// A withdrawal paid to the delegator itself has no move, so the move of
	// the next one skips it; a smaller payment goes after the rewards that
	// cover it.
	got = rewardMoveAnchors([]anchorEvent{
		ev(0, true, del, apiUatom, 1),
		ev(1, true, del, apiUatom, 2),
		ev(2, true, del, apiUatom, 4),
		ev(3, false, del, apiUatom, 2),
		ev(4, false, del, apiUatom, 3),
	})
	if want := map[int]int{3: 1, 4: 2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("anchors %v, want %v", got, want)
	}
}

// One MsgExec withdraws 1 ATOM twice for A paid to B, sends 2 ATOM from B to
// A, and withdraws 1 ATOM again: each move follows its own withdrawal, so B
// holds 1 ATOM and A's returned coins carry their reward basis.
func TestConsecutiveAuthzWithdrawalsKeepHoldings(t *testing.T) {
	at := ownDay1
	reward := ownReward(ownWalletA, at, 1, 3, 2)
	reward.TxHash = "T"
	send := func(from, to string) []Row {
		return []Row{ownLeg(from, from, to, "T", at, 1, 3), ownLeg(to, from, to, "T", at, 1, 3)}
	}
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
			batch = append(batch, m)
		}
	}
	rows := MarkOwnTransfers(batch, ownTwoWallets())
	a, b := ownPositionOf(rows, at, ownWalletA), ownPositionOf(rows, at, ownWalletB)
	if !a.BasisUnknownQty.IsZero() || !a.Quantity.Equal(d(2)) || !b.Quantity.Equal(d(1)) {
		t.Fatalf("A %+v B %+v", a, b)
	}
}

// A sends A's first coin of a transaction to B and gets it back: of two
// lots acquired at one time, the sale still spends the earlier one.
func TestRoundTripKeepsEqualTimeFIFO(t *testing.T) {
	at := ownDay1
	external := ownLeg(ownWalletA, ownOutside, ownWalletA, "T", at, 1, 3)
	external.MessageID = 1
	reward := ownReward(ownWalletA, at, 1, 3, 2)
	reward.TxHash = "T"
	leg := func(from, to, hash string, hour int) []Row {
		t := at.Add(time.Duration(hour) * time.Hour)
		return []Row{ownLeg(from, from, to, hash, t, 1, 3), ownLeg(to, from, to, hash, t, 1, 3)}
	}
	rows := append([]Row{external, reward}, leg(ownWalletA, ownWalletB, "X", 1)...)
	rows = append(rows, leg(ownWalletB, ownWalletA, "Y", 2)...)
	rows = MarkOwnTransfers(append(rows, ownSale(ownWalletA, at.Add(3*time.Hour), 1, 3)), ownTwoWallets())
	lines := build8949(rows, true)
	if len(lines) != 1 || !lines[0].BasisUnknown {
		t.Fatalf("the sale should spend the external receipt: %+v", lines)
	}
	if p := ownPositionOf(rows, at.Add(4*time.Hour), ownWalletA); !p.BasisUnknownQty.IsZero() || !p.Quantity.Equal(d(1)) {
		t.Fatalf("A should keep the reward: %+v", p)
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
// nothing and B holds the reward at its basis.
func TestAuthzWithdrawThenSendKeepsHoldings(t *testing.T) {
	at := ownDay1
	out := ownLeg(ownWalletA, ownWalletA, ownWalletB, "T", at, 1, 3)
	out.SubIndex = 1
	in := out
	in.wallet, in.Direction = ownWalletB, "in"
	move := ownLeg(ownWalletA, ownOutside, ownWalletA, "T", at, 1, 3)
	move.SubIndex, move.RewardTrigger, move.moveAnchor, move.hasMoveAnchor = 2, tax.TriggerWithdrawAddress, 0, true
	rows := MarkOwnTransfers([]Row{out, move, in}, ownTwoWallets())
	a, b := ownPositionOf(rows, at.AddDate(0, 0, 1), ownWalletA), ownPositionOf(rows, at.AddDate(0, 0, 1), ownWalletB)
	if !a.Quantity.IsZero() || !b.Quantity.Equal(d(1)) || !b.BasisUnknownQty.IsZero() || !b.CostBasisUSD.Equal(d(3)) {
		t.Fatalf("A %+v B %+v", a, b)
	}
	// With the delegator in the report the rows alone place the move.
	reward := ownReward(ownWalletB, at, 1, 3, 7)
	reward.TxHash = "T"
	away := move
	away.wallet, away.Direction, away.From, away.hasMoveAnchor = ownWalletB, apiOut, ownWalletB, false
	arrive := away
	arrive.wallet, arrive.Direction = ownWalletA, "in"
	sale := ownSale(ownWalletB, at.AddDate(0, 0, 1), 1, 5)
	rows = MarkOwnTransfers([]Row{reward, away, out, arrive, in, sale}, ownTwoWallets())
	lines := Build8949(rows)
	if len(lines) != 1 || lines[0].BasisUnknown || !lines[0].CostBasis.Equal(d(3)) {
		t.Fatalf("B's sale should spend the reward that came back: %+v", lines)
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
// position (unplaced ones after, in read order), its fee first, then
// messages by index, a leg the reader made up right after its stored row,
// then end-block rows.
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
	placed := row("P", 30, 0, apiTransfer)
	placed.txSeq, placed.hasTxSeq = 30, true
	placedFee := ownFee(ownWalletA, "P", at)
	placedFee.txSeq, placedFee.hasTxSeq = 30, true
	end, begin := block(tax.BlockPhaseEnd, 5), block(tax.BlockPhaseBegin, 9)
	rows := []Row{leg, end, fill, failed, other, placedFee, first, fee, begin, placed}
	sortExecution(rows)
	want := []Row{begin, placedFee, placed, fee, first, fill, leg, failed, other, end}
	for i := range want {
		if rows[i].TxHash != want[i].TxHash || rows[i].MessageID != want[i].MessageID || rows[i].SubIndex != want[i].SubIndex || rows[i].Category != want[i].Category {
			t.Fatalf("place %d: got %s/%d/%d/%s, want %s/%d/%d/%s", i, rows[i].TxHash, rows[i].MessageID, rows[i].SubIndex, rows[i].Category, want[i].TxHash, want[i].MessageID, want[i].SubIndex, want[i].Category)
		}
	}
}

// The reader anchors the withdraw address's move from the stored rows of
// its message, which name a delegator outside the report. A message whose
// rows in the report are all moves is not read: its moves keep their order.
func TestLoadRewardMoveAnchors(t *testing.T) {
	db := isolatedAPIFixtureDB(t)
	if err := db.Exec(`CREATE TABLE taxable_events (id serial PRIMARY KEY, message_id bigint, sub_index int, category text, from_addr text, to_addr text, denom text, amount numeric, reward_trigger text)`).Error; err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO taxable_events (message_id, sub_index, category, from_addr, to_addr, denom, amount, reward_trigger) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
	stored := [][]any{
		{40, 0, string(tax.CategoryReward), "", ownOutside, apiUatom, "1000000", waClaimTrigger},
		{40, 1, string(tax.CategoryTransfer), ownWalletA, ownWalletB, apiUatom, "1000000", ""},
		{40, 2, string(tax.CategoryTransfer), ownOutside, ownWalletA, apiUatom, "1000000", tax.TriggerWithdrawAddress},
		{41, 0, string(tax.CategoryTransfer), ownOutside, ownWalletA, apiUatom, "5", tax.TriggerWithdrawAddress},
		{41, 1, string(tax.CategoryReward), "", ownOutside, apiUatom, "5", waClaimTrigger},
	}
	for _, r := range stored {
		if err := db.Exec(insert, r...).Error; err != nil {
			t.Fatal(err)
		}
	}
	events := []tax.TaxableEvent{
		{MessageID: 40, SubIndex: 1, Category: string(tax.CategoryTransfer), FromAddr: ownWalletA, ToAddr: ownWalletB, Denom: apiUatom},
		{MessageID: 40, SubIndex: 2, Category: string(tax.CategoryTransfer), FromAddr: ownOutside, ToAddr: ownWalletA, Denom: apiUatom, RewardTrigger: tax.TriggerWithdrawAddress},
		{MessageID: 41, SubIndex: 0, Category: string(tax.CategoryTransfer), FromAddr: ownOutside, ToAddr: ownWalletA, Denom: apiUatom, RewardTrigger: tax.TriggerWithdrawAddress},
	}
	got, err := (&Server{db: db}).loadRewardMoveAnchors(events)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[eventAt]int{{40, 2}: 0}; !reflect.DeepEqual(got, want) {
		t.Fatalf("anchors %v, want %v", got, want)
	}
}

// The reader loads positions only for blocks with two transactions or a
// transaction with two messages: each transaction's first message id, a
// fee-only transaction's through its hash, and each message's index. A
// transaction with no message stays without one.
func TestLoadExecPositions(t *testing.T) {
	db := isolatedAPIFixtureDB(t)
	for _, q := range []string{
		`CREATE TABLE txes (id bigint PRIMARY KEY, hash text)`,
		`CREATE TABLE messages (id bigint PRIMARY KEY, tx_id bigint, message_index int)`,
		`INSERT INTO txes VALUES (1, 'T'), (2, 'U'), (3, 'F'), (4, 'S'), (5, 'M')`,
		`INSERT INTO messages VALUES (50, 1, 0), (51, 1, 1), (40, 2, 0), (60, 4, 0), (70, 5, 0), (71, 5, 1)`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	block, alone, multi := ownDay1, ownDay1.Add(time.Hour), ownDay1.Add(2*time.Hour)
	events := []tax.TaxableEvent{
		{TxHash: "T", MessageID: 51, Timestamp: block},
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
	if want := map[string]uint64{"T": 50, "U": 40, "M": 70}; !reflect.DeepEqual(got.txSeq, want) {
		t.Fatalf("transactions %v, want %v", got.txSeq, want)
	}
	if want := map[uint]int{51: 1, 70: 0, 71: 1}; !reflect.DeepEqual(got.msgIndex, want) {
		t.Fatalf("messages %v, want %v", got.msgIndex, want)
	}
}
