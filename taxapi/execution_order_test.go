package taxapi

import (
	"reflect"
	"testing"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

const ibcX = "ibc/X"

// Each move of a message belongs to the withdrawal its reward rows ran in:
// two withdrawals of one MsgExec with a send between them, two denoms, and
// both legs of a move given.
func TestRewardMoveAnchors(t *testing.T) {
	const del, other = "cosmos1del", "cosmos1other"
	got := rewardMoveAnchors([]anchorEvent{
		{sub: 0, reward: true, delegator: del, denom: apiUatom},
		{sub: 1, reward: true, delegator: del, denom: ibcX},
		{sub: 2, reward: true, delegator: del, denom: apiUatom},
		{sub: 4, reward: true, delegator: del, denom: apiUatom},
		{sub: 5, reward: true, delegator: other, denom: apiUatom},
		{sub: 6, move: true, delegator: del, denom: apiUatom},
		{sub: 6, move: true, delegator: del, denom: apiUatom},
		{sub: 7, move: true, delegator: del, denom: ibcX},
		{sub: 8, move: true, delegator: del, denom: apiUatom},
		{sub: 9, move: true, delegator: other, denom: apiUatom},
		{sub: 10, move: true, delegator: del, denom: "ibc/Y"},
	})
	want := map[int]int{6: 2, 7: 2, 8: 4, 9: 5}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("anchors %v, want %v", got, want)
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

// A leg the reader makes up after a stored row (negative index) follows
// that row in its transaction, and fees and other transactions keep their
// places.
func TestOrderTransactionsKeepsLegsFeesAndOtherTransactions(t *testing.T) {
	at := ownDay1
	row := func(hash string, msg uint, sub int, cat string) Row {
		r := ownLeg(ownWalletA, "external", ownWalletA, hash, at, 1, 3)
		r.MessageID, r.SubIndex, r.Category = msg, sub, cat
		return r
	}
	fill := row("T", 8, 0, apiSwap)
	leg := row("T", 8, limitLegBase, apiSwap)
	first := row("T", 7, 0, apiTransfer)
	other := row("U", 9, 0, apiTransfer)
	fee := ownFee(ownWalletA, "T", at)
	group := []Row{fill, leg, other, first, fee}
	orderTransactions(group)
	want := []Row{first, fill, other, leg, fee}
	for i := range want {
		if group[i].MessageID != want[i].MessageID || group[i].SubIndex != want[i].SubIndex || group[i].Category != want[i].Category {
			t.Fatalf("place %d: got %+v, want %+v", i, group[i], want[i])
		}
	}
}

// The reader anchors the withdraw address's move from the stored rows of
// its message, which name a delegator outside the report.
func TestLoadRewardMoveAnchors(t *testing.T) {
	db := isolatedAPIFixtureDB(t)
	if err := db.Exec(`CREATE TABLE taxable_events (id serial PRIMARY KEY, message_id bigint, sub_index int, category text, from_addr text, to_addr text, denom text, reward_trigger text)`).Error; err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO taxable_events (message_id, sub_index, category, from_addr, to_addr, denom, reward_trigger) VALUES (?, ?, ?, ?, ?, ?, ?)`
	stored := [][]any{
		{40, 0, string(tax.CategoryReward), "", ownOutside, apiUatom, "claim"},
		{40, 1, string(tax.CategoryTransfer), ownWalletA, ownWalletB, apiUatom, ""},
		{40, 2, string(tax.CategoryTransfer), ownOutside, ownWalletA, apiUatom, tax.TriggerWithdrawAddress},
		{41, 0, string(tax.CategoryTransfer), ownOutside, ownWalletA, apiUatom, tax.TriggerWithdrawAddress},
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
