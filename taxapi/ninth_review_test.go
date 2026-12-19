package taxapi

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// The findings of the ninth review of OPS-827. Every row is of one unpriced
// asset X; ninthPrice applies the values the person gave.

var ninthTx = strings.Repeat("9", 64)

// ninthReward is wallet w's reward of a claim in message 7, which the parser
// writes in the order the chain paid it (logOrdered).
func ninthReward(w string, sub int) Row {
	r := ownReward(w, ownDay1, 1, 0, 7)
	r.TxHash, r.SubIndex, r.RewardTrigger = ninthTx, sub, "claim"
	return r
}

// ninthMove is wallet w's row of a withdraw-address move in message 7.
func ninthMove(w, from, to string, sub int, detail string) Row {
	r := ownLeg(w, from, to, ninthTx, ownDay1, 1, 0)
	r.SubIndex, r.RewardTrigger, r.Detail = sub, tax.TriggerWithdrawAddress, detail
	return r
}

// ninthSend is wallet w's row of a transfer of one X in message 8 of
// transaction hash, the message after message 7 when hash is ninthTx.
func ninthSend(w, from, to, hash string, at time.Time) Row {
	r := ownLeg(w, from, to, hash, at, 1, 0)
	r.MessageID, r.MessageIndex = 8, 1
	return r
}

// ninthPrice gives the rows asset X, with the person's value for each
// message 7 row whose sub index values names.
func ninthPrice(rows []Row, values map[int]string) []Row {
	dec := AssetDecisions{}
	for i := range rows {
		r := &rows[i]
		r.PriceMissing, r.hasMessageIndex, r.Symbol, r.Denom = true, true, "X", "ux"
		if v, ok := values[r.SubIndex]; ok && r.TxHash == ninthTx && r.MessageID == 7 {
			dec[DecisionKeyPricePrefix+r.rowKey()] = AssetDecision{ValueUSD: v}
		}
	}
	applyUserPrices(rows, dec)
	return rows
}

func ninthSale(w string, at time.Time) Row {
	r := ownSale(w, at, 1, 9)
	r.Symbol, r.Denom = "X", "ux"
	return r
}

// Finding 1: A receives two rewards in one message, one unpriced and one the
// person values at 5, and an anchored move, itself unpriced, sends the
// valued one to B. The move carries A's reward lot to B with its basis, date
// and reward, not a lot rebuilt from the move row, so a
// sale from B takes basis 5, and when B sends one X back to A in the next
// block, a paired own transfer, A ends with 2 units, 5 of known basis and 1
// of unknown basis, as at 762a031. Sent back in the same transaction, the
// block holds a reward move and is walled off: no leg is paired, each
// carries reward_move_in_block and the block equals own transfers off.
func TestNinthReviewRewardMoveCarriesTheRewardLot(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	build := func(hash string, back time.Time) []Row {
		z := anchoredMove(1)
		return ninthPrice([]Row{
			ninthReward(a, 0), ninthReward(a, 1), ninthMove(a, a, b, 2, z), ninthMove(b, a, b, 2, z),
			ninthSend(b, b, a, hash, back), ninthSend(a, b, a, hash, back),
		}, map[int]string{1: "5"})
	}
	rows := build("BACK", ownDay1.Add(time.Minute))
	markOrderUnconfirmed(rows)
	if hasOrderUnconfirmed(rows) {
		t.Fatal("the move names its reward row")
	}
	rows = MarkOwnTransfers(rows, ownTwoWallets())
	end := ownDay1.AddDate(0, 0, 1)
	pa, pb := ownPositionOf(rows, end, a), ownPositionOf(rows, end, b)
	if !hasOwnTransfer(rows) || hasOwnTransferUnpaired(rows) || !pa.Quantity.Equal(d(2)) || !pa.CostBasisUSD.Equal(d(5)) || !pa.BasisUnknownQty.Equal(d(1)) || !pb.Quantity.IsZero() {
		t.Fatalf("A %s at %s with %s unknown, B %s; want 2 at 5 with 1 unknown, B 0", pa.Quantity, pa.CostBasisUSD, pa.BasisUnknownQty, pb.Quantity)
	}
	sold := ninthPrice(build("BACK", ownDay1.Add(time.Minute))[:4], map[int]string{1: "5"})
	sold = MarkOwnTransfers(append(sold, ninthSale(b, ownDay1.Add(time.Hour))), ownTwoWallets())
	f := build8949(sold, true)
	if len(f) != 1 || f[0].Address != b || f[0].BasisUnknown || !f[0].CostBasis.Equal(d(5)) || f[0].DateAcquired != ownDay1.Format("01/02/2006") {
		t.Fatalf("B's sale %+v, want A's reward lot at 5 acquired on the reward's date", f)
	}
	rows = walledOff(t, "sent back in the same transaction", build(ninthTx, ownDay1), ownTwoWallets())
	if hasOwnTransfer(rows) {
		t.Fatal("a leg is paired")
	}
}

// Finding 2: one message pays rewards to A, C and A that the person values
// at 2, 5 and 3; A's two rewards move to B and out of the set; C sends one X
// to B, and B sells one. With the transfer in the same transaction the
// block holds reward moves and is walled off, equal to own transfers off
// (without anchors its legs carry order_unconfirmed, the mark checked
// first); with it in the next block and the moves anchored it is paired and
// C's reward lot reaches B keeping its place in message 7. In every read
// order and whichever wallet is called A, B's sale takes A's reward at 2
// where the move to B is carried: lots of one date go by the chain facts of
// the row that acquired them, and A's sub 0 comes before C's sub 1. Without
// anchors the report marks the message in every wallet, B's rows too, since
// which of A's rewards reached B sets B's basis (each wallet's own report
// marks rows as 762a031 did); its order is not given, so the move to B is
// not carried and both its rows carry order_unconfirmed. Then, with the
// transfer in the next block, whether B's lot from the move comes before
// C's in B's queue rests on which reward moved, so the transfer is not
// paired either (twelfth review): every wallet comes out as on its own and
// B's sale takes the move, booked at its own value, 2.
func TestNinthReviewRewardMovesBesideAPairedTransfer(t *testing.T) {
	b := ownWalletB
	for _, names := range [][2]string{{ownWalletA, "cosmos1ownc"}, {"cosmos1ownc", ownWalletA}} {
		a, c := names[0], names[1]
		for _, next := range []bool{false, true} {
			for _, anchored := range []bool{false, true} {
				u, v := "", ""
				if anchored {
					u, v = anchoredMove(0), anchoredMove(2)
				}
				at, hash := ownDay1, ninthTx
				if next {
					at, hash = ownDay1.Add(time.Minute), "NEXT"
				}
				rows := ninthPrice([]Row{
					ninthReward(a, 0), ninthReward(c, 1), ninthReward(a, 2),
					ninthMove(a, a, b, 3, u), ninthMove(b, a, b, 3, u), ninthMove(a, a, ownOutside, 4, v),
					ninthSend(c, c, b, hash, at), ninthSend(b, c, b, hash, at),
					ninthSale(b, at.Add(time.Hour)),
				}, map[int]string{0: "2", 1: "5", 2: "3", 3: "2", 4: "3"})
				label := fmt.Sprintf("A %s next %v anchored %v", a[len(a)-4:], next, anchored)
				var first string
				for i, read := range readOrders(rows, 8, 1) {
					markOrderUnconfirmed(read)
					for _, r := range MarkOwnTransfers(append([]Row(nil), read...), []string{a, b, c}) {
						if want := !anchored && r.TxHash == ninthTx && r.MessageID == 7; r.OrderUnconfirmed != want {
							t.Fatalf("%s: %s %s sub %d marked %v", label, r.wallet, r.Direction, r.SubIndex, r.OrderUnconfirmed)
						}
					}
					var on []Row
					switch {
					case next && anchored:
						on = MarkOwnTransfers(read, []string{a, b, c})
						if !hasOwnTransfer(on) {
							t.Fatalf("%s: the next block's transfer should be paired", label)
						}
						for _, r := range on {
							if r.OwnTransferUnpaired != "" {
								t.Fatalf("%s: %s %s message %d marked %q", label, r.wallet, r.Direction, r.MessageID, r.OwnTransferUnpaired)
							}
						}
					case anchored:
						on = walledOff(t, label, read, []string{a, b, c})
					default:
						on = sameAsOwnOff(t, label, read, []string{a, b, c})
						for _, r := range on {
							if (r.TxHash == "NEXT" || r.isRewardMove() && r.To == b) && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
								t.Fatalf("%s: %s %s message %d marked %q, want %q", label, r.wallet, r.Direction, r.MessageID, r.OwnTransferUnpaired, ownUnpairedOrderUnconfirmed)
							}
						}
					}
					var sale []Form8949Row
					for _, f := range build8949(on, true) {
						if f.Address == b {
							sale = append(sale, f)
						}
					}
					basis := int64(2)
					if len(sale) != 1 || sale[0].BasisUnknown || !sale[0].CostBasis.Equal(d(basis)) || !sale[0].GainLoss.Equal(d(9-basis)) {
						t.Fatalf("%s, read order %d: B's sale %+v, want basis %d and gain %d", label, i, sale, basis, 9-basis)
					}
					text := engineText(on, []string{a, b, c})
					if i == 0 {
						first = text
					} else if text != first {
						t.Fatalf("%s: read order %d differs:\n%s\nfirst:\n%s", label, i, text, first)
					}
				}
			}
		}
	}
}

// moveChain is a random run of blocks for the reward-move properties: lots
// from earlier blocks, then two to six blocks, each either own transfers
// between wallets of the set and sales, or withdrawal messages that pay a
// wallet one to three rewards of one ATOM, alike or not, and move some of
// them to another wallet of the set or out of it, naming the reward row or
// not, sometimes with an own transfer in the same block, or a cycle: in one
// transaction a wallet's reward moves to another wallet of the set, which
// sells one and moves its own reward back. A block is left without stored
// positions, beside a receipt from outside in a transaction of its own,
// one time in ten, and every block of one chain in six is. No wallet
// spends more than it holds, and held is what each wallet holds at the end.
// basis is the known basis the wallets can hold and spend in all: what the
// rows bring in less what moves out of the set, one value for each choice
// of the reward lots of its message a move out takes: it is not carried, so
// it takes them as at 762a031, whether it names its reward row or not.
// walled is the own transfers of blocks with a reward move and walls the
// transactions of those blocks, paired the own transfers of the other
// blocks whose order is given, and open the transactions of the blocks
// whose order is not given.
type moveChain struct {
	wallets              []string
	rows                 []Row
	basis                map[string]bool
	held                 map[string]decimal.Decimal
	walled, paired, open map[string]bool
	walls                map[string]bool
	setMoves, outside    int
	unnamed, cycles      int
}

func randomMoveChain(rng *rand.Rand) moveChain {
	all := []string{ownWalletA, ownWalletB, "cosmos1ownc", "cosmos1ownd"}
	mc := moveChain{wallets: all[:2+rng.Intn(3)], walled: map[string]bool{}, paired: map[string]bool{}, open: map[string]bool{}, walls: map[string]bool{}}
	held := map[string]decimal.Decimal{}
	mc.held = held
	brought := decimal.Zero
	sums := []decimal.Decimal{decimal.Zero}
	other := func(w string) string {
		for {
			if o := mc.wallets[rng.Intn(len(mc.wallets))]; o != w {
				return o
			}
		}
	}
	n := 0
	for _, w := range mc.wallets {
		for k := rng.Intn(3); k > 0; k-- {
			n++
			r := ownReward(w, ownDay1.Add(-time.Duration(n)*time.Hour), 1+rng.Int63n(3), 1+rng.Int63n(5), uint(1000+n))
			r.TxHash = "START" + strconv.Itoa(n)
			mc.rows = append(mc.rows, r)
			held[w] = held[w].Add(r.Amount)
			brought = brought.Add(r.ValueUSD)
		}
	}
	transfer := func(hash string, at time.Time, walled bool) bool {
		var from string
		for _, w := range mc.wallets {
			if held[w].IsPositive() && (from == "" || rng.Intn(2) == 0) {
				from = w
			}
		}
		if from == "" {
			return false
		}
		to, amount, msg := other(from), decimal.Min(held[from], d(1+rng.Int63n(3))), uint(2000+len(mc.rows))
		for _, leg := range []string{from, to} {
			r := ownLeg(leg, from, to, hash, at, 1, 2)
			r.Amount, r.ValueUSD, r.MessageID = amount, amount.Mul(d(2)), msg
			mc.rows = append(mc.rows, r)
		}
		held[from], held[to] = held[from].Sub(amount), held[to].Add(amount)
		if walled {
			mc.walled[hash] = true
		} else {
			mc.paired[hash] = true
		}
		return true
	}
	unpositioned := rng.Intn(6) == 0
	blocks := 2 + rng.Intn(5)
	for b := 0; b < blocks; b++ {
		at, id := ownDay1.Add(time.Duration(b)*time.Minute), strconv.Itoa(b)
		var hashes []string
		open := unpositioned || rng.Intn(10) == 0
		if open {
			w := mc.wallets[rng.Intn(len(mc.wallets))]
			r := ownLeg(w, ownOutside, w, "F"+id, at, 1, 3)
			r.MessageID = uint(5000 + b)
			mc.rows = append(mc.rows, r)
			held[w] = held[w].Add(d(1))
			hashes = append(hashes, r.TxHash)
		}
		switch rng.Intn(3) {
		case 0:
			for k := 1 + rng.Intn(2); k > 0; k-- {
				hash := "T" + id + strconv.Itoa(k)
				transfer(hash, at, false)
				hashes = append(hashes, hash)
			}
			if w := mc.wallets[rng.Intn(len(mc.wallets))]; held[w].IsPositive() && rng.Intn(2) == 0 {
				r := ownSale(w, at, 1, 9)
				r.TxHash, r.MessageID = "S"+id, uint(3000+b)
				mc.rows = append(mc.rows, r)
				held[w] = held[w].Sub(d(1))
				hashes = append(hashes, r.TxHash)
			}
		case 1:
			moved := false
			for m := 1 + rng.Intn(2); m > 0; m-- {
				hash, msg, w := "W"+id+strconv.Itoa(m), uint(4000+10*b+m), mc.wallets[rng.Intn(len(mc.wallets))]
				hashes = append(hashes, hash)
				row := func(r Row, sub int) Row {
					r.TxHash, r.MessageID, r.SubIndex, r.hasMessageIndex = hash, msg, sub, true
					return r
				}
				price := 1 + rng.Int63n(5)
				var values []decimal.Decimal
				for k := 1 + rng.Intn(3); k > 0; k-- {
					if rng.Intn(2) == 0 {
						price = 1 + rng.Int63n(5)
					}
					mc.rows = append(mc.rows, row(ownReward(w, at, 1, price, msg), len(values)))
					values = append(values, d(price))
					brought = brought.Add(d(price))
				}
				held[w] = held[w].Add(d(int64(len(values))))
				var pool []decimal.Decimal
				out, sub := 0, len(values)
				for k, v := range values {
					if rng.Intn(3) == 0 {
						pool = append(pool, v)
						continue
					}
					to, detail := ownOutside, anchoredMove(k)
					if rng.Intn(2) == 0 {
						to = other(w)
					}
					if rng.Intn(2) == 0 {
						detail = ""
						mc.unnamed++
					}
					pool = append(pool, v)
					legs := []string{w}
					if to == ownOutside {
						mc.outside++
						out++
					} else {
						mc.setMoves++
						legs = append(legs, to)
						held[to] = held[to].Add(d(1))
					}
					held[w], moved = held[w].Sub(d(1)), true
					for _, leg := range legs {
						r := ownLeg(leg, w, to, hash, at, 1, price)
						r.RewardTrigger, r.Detail = tax.TriggerWithdrawAddress, detail
						mc.rows = append(mc.rows, row(r, sub))
					}
					sub++
				}
				sums = addSubsets(sums, pool, out)
			}
			if rng.Intn(3) == 0 {
				hash := "X" + id
				if transfer(hash, at, moved) && moved {
					for _, h := range append(hashes, hash) {
						mc.walls[h] = true
					}
				}
				hashes = append(hashes, hash)
			}
		default:
			w := mc.wallets[rng.Intn(len(mc.wallets))]
			o, hash, detail := other(w), "C"+id, ""
			if rng.Intn(2) == 0 {
				detail = anchoredMove(0)
			} else {
				mc.unnamed += 2
			}
			hashes = append(hashes, hash)
			mc.cycles++
			for k, side := range [][2]string{{w, o}, {o, w}} {
				msg, price := uint(6000+10*b+2*k), 1+rng.Int63n(5)
				reward := ownReward(side[0], at, 1, price, msg)
				reward.TxHash, reward.MessageIndex, reward.hasMessageIndex = hash, 2*k, true
				mc.rows = append(mc.rows, reward)
				brought = brought.Add(d(price))
				for _, leg := range side {
					r := ownLeg(leg, side[0], side[1], hash, at, 1, price)
					r.MessageID, r.MessageIndex, r.hasMessageIndex, r.SubIndex = msg, 2*k, true, 1
					r.RewardTrigger, r.Detail = tax.TriggerWithdrawAddress, detail
					mc.rows = append(mc.rows, r)
				}
				mc.setMoves++
				if k == 0 {
					sale := ownSale(o, at, 1, 9)
					sale.TxHash, sale.MessageID, sale.MessageIndex, sale.hasMessageIndex = hash, msg+1, 1, true
					mc.rows = append(mc.rows, sale)
				}
			}
			held[w] = held[w].Add(d(1))
		}
		if !open {
			positioned(mc.rows, hashes...)
			continue
		}
		for _, h := range hashes {
			mc.open[h] = true
			delete(mc.paired, h)
			delete(mc.walled, h)
			delete(mc.walls, h)
		}
	}
	mc.basis = map[string]bool{}
	for _, s := range sums {
		mc.basis[brought.Sub(s).String()] = true
	}
	return mc
}

// addSubsets is every sum of one of sums and k of values.
func addSubsets(sums, values []decimal.Decimal, k int) []decimal.Decimal {
	if k == 0 {
		return sums
	}
	var out []decimal.Decimal
	for i, v := range values {
		for _, s := range addSubsets(sums, values[i+1:], k-1) {
			out = append(out, s.Add(v))
		}
	}
	return out
}

// Reward moves between wallets of the set carry their lots and never make
// or lose a coin or basis, and a block with a reward move pairs no own
// transfer. In every read order of each random chain:
//
//	(a) with every block's order given, positions and Form 8949 lines are
//	    the same in every read order;
//	(b) each own transfer of a block with a reward move is not paired and
//	    its legs carry reward_move_in_block, or order_unconfirmed where a
//	    message of the block is marked; each own transfer of a block whose
//	    order is not given carries order_unconfirmed; every other own
//	    transfer is paired. A move between two wallets of the set is not
//	    carried in a block whose order is not given (order_unconfirmed) or
//	    whose own transfer it walled off (either mark), and is otherwise
//	    carried unless a message of its block is marked (order_unconfirmed);
//	    a transfer or move the carry check refuses (order_unconfirmed) is
//	    one listing every order of its component finds ending in more than
//	    one state (checkRefused);
//	(c) each wallet holds exactly what the chain left it;
//	(d) where nothing is paired or carried, each wallet's replay order,
//	    positions and Form 8949 lines equal its own report with own
//	    transfers off;
//	(e) with every block's order given, every move carried and no own
//	    transfer in a block with a reward move, the wallets hold no coin of
//	    unknown basis and spend none, and the known basis held and spent is
//	    what the rows bring in less what moves out of the set, for one
//	    choice of the reward lots of their messages moves out take.
func TestRewardMovesBetweenWalletsConserveBasis(t *testing.T) {
	const cases = 2000
	var conserved, walledRuns, setMoves, outside, unnamed, orders, cycles, openRuns, offRuns, kept, given, refusedRuns atomic.Int64
	runNetBlocks(t, cases, func(seed int64, _ *netStats) string {
		mc := randomMoveChain(rand.New(rand.NewSource(seed)))
		setMoves.Add(int64(mc.setMoves))
		outside.Add(int64(mc.outside))
		unnamed.Add(int64(mc.unnamed))
		cycles.Add(int64(mc.cycles))
		set := map[string]bool{}
		for _, w := range mc.wallets {
			set[w] = true
		}
		var first netReplay
		uncarried := false
		for i, rows := range readOrders(mc.rows, 4, seed) {
			orders.Add(1)
			marked := append([]Row(nil), rows...)
			markOrderUnconfirmed(marked)
			read := append([]Row(nil), marked...)
			marked = MarkOwnTransfers(marked, mc.wallets)
			refused, why := checkRefused(read, marked, mc.wallets)
			if why != "" {
				return fmt.Sprintf("read order %d: %s", i, why)
			}
			if len(refused) > 0 {
				refusedRuns.Add(1)
			}
			unconfirmed := map[execBlock]bool{}
			for _, r := range marked {
				unconfirmed[blockOf(r)] = unconfirmed[blockOf(r)] || r.OrderUnconfirmed
			}
			nothing, doubt := true, orderNotGiven(marked)
			for _, r := range marked {
				nothing = nothing && !r.OwnTransfer && r.movePair == 0
				if r.isRewardMove() && set[r.From] && set[r.To] {
					switch {
					case mc.open[r.TxHash] && (r.movePair != 0 || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed):
						return fmt.Sprintf("%s move in %s, whose block's order is not given: carried %v, mark %q", r.wallet, r.TxHash, r.movePair != 0, r.OwnTransferUnpaired)
					case mc.walls[r.TxHash] && (r.movePair != 0 || r.OwnTransferUnpaired != ownUnpairedRewardMove && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed):
						return fmt.Sprintf("%s move in %s, whose own transfer is walled off: carried %v, mark %q", r.wallet, r.TxHash, r.movePair != 0, r.OwnTransferUnpaired)
					case (r.movePair == 0) != (r.OwnTransferUnpaired != ""):
						return fmt.Sprintf("%s move in %s: carried %v, mark %q", r.wallet, r.TxHash, r.movePair != 0, r.OwnTransferUnpaired)
					case !mc.open[r.TxHash] && !mc.walls[r.TxHash] && r.movePair == 0 && (r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed || !unconfirmed[blockOf(r)] && !doubt && !refused[r.TxHash]):
						return fmt.Sprintf("%s move in %s not carried, mark %q, block order unconfirmed %v, any order not given %v", r.wallet, r.TxHash, r.OwnTransferUnpaired, unconfirmed[blockOf(r)], doubt)
					}
					uncarried = uncarried || r.movePair == 0
				}
				if !ownTransferCandidate(r) {
					continue
				}
				if mc.paired[r.TxHash] {
					given.Add(1)
					if r.OwnTransfer {
						kept.Add(1)
					} else {
						uncarried = true
					}
				}
				switch {
				case mc.paired[r.TxHash] && r.OwnTransfer && r.OwnTransferUnpaired != "":
					return fmt.Sprintf("%s/%s paired, mark %q", r.wallet, r.TxHash, r.OwnTransferUnpaired)
				case mc.paired[r.TxHash] && !r.OwnTransfer && (r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed || !doubt && !refused[r.TxHash]):
					return fmt.Sprintf("%s/%s not paired, mark %q, any order not given %v", r.wallet, r.TxHash, r.OwnTransferUnpaired, doubt)
				case mc.walled[r.TxHash] && (r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedRewardMove && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed):
					return fmt.Sprintf("%s/%s in a block with a reward move: paired %v, mark %q", r.wallet, r.TxHash, r.OwnTransfer, r.OwnTransferUnpaired)
				case mc.open[r.TxHash] && set[r.From] && set[r.To] && (r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed):
					return fmt.Sprintf("%s/%s in a block whose order is not given: paired %v, mark %q", r.wallet, r.TxHash, r.OwnTransfer, r.OwnTransferUnpaired)
				}
			}
			end := ownDay1.AddDate(0, 0, 1)
			for _, w := range mc.wallets {
				if p := ownPositionOf(marked, end, w); !p.Quantity.Equal(mc.held[w]) {
					return fmt.Sprintf("read order %d: %s holds %s, the chain left it %s", i, w, p.Quantity, mc.held[w])
				}
			}
			if nothing {
				offRuns.Add(1)
				if _, _, diff := ownOffDiff(read, mc.wallets); diff != "" {
					return fmt.Sprintf("read order %d, nothing paired or carried: %s", i, diff)
				}
			}
			if len(mc.open) > 0 {
				continue
			}
			got := replayNetBlock(netBlock{wallets: mc.wallets}, rows)
			if i == 0 {
				first = got
			} else if got.text != first.text {
				return fmt.Sprintf("read order %d differs:\n%s\nfirst:\n%s", i, got.text, first.text)
			}
		}
		switch {
		case len(mc.open) > 0:
			openRuns.Add(1)
			return ""
		case len(mc.walled) > 0:
			walledRuns.Add(1)
			return ""
		case uncarried:
			return ""
		}
		conserved.Add(1)
		if u := first.unknown[apiSymbolATOM]; !u.IsZero() {
			return fmt.Sprintf("%s ATOM of unknown basis", u)
		}
		if !mc.basis[first.basis.String()] {
			return fmt.Sprintf("basis held and spent %s, want one of %v", first.basis, mc.basis)
		}
		return ""
	})
	t.Logf("%d chains, %d read orders, %d checked for basis, %d with an own transfer beside a reward move, %d with a block whose order is not given, %d reads with nothing paired or carried checked against own transfers off, %d moves between wallets, %d cycles, %d out of the set, %d naming no reward row, %d of %d legs of transfers in confirmed blocks paired, %d reads with a carry the check refused", cases, orders.Load(), conserved.Load(), walledRuns.Load(), openRuns.Load(), offRuns.Load(), setMoves.Load(), cycles.Load(), outside.Load(), unnamed.Load(), kept.Load(), given.Load(), refusedRuns.Load())
	if conserved.Load() < cases/10 || offRuns.Load() < cases/10 || openRuns.Load() < cases/10 || kept.Load()*3 < given.Load() {
		t.Fatalf("too few chains of a kind: %d checked for basis, %d reads off, %d open, %d of %d legs paired", conserved.Load(), offRuns.Load(), openRuns.Load(), kept.Load(), given.Load())
	}
}

// checkRefused is the transactions whose carries the carry check refused
// in read (rows as read, before marking) marked as marked: each one
// MarkOwnTransfers pairs or carries without the check and not with it. Why
// is not empty when listing every order (bruteReplay) finds the component
// of a refused carry ending in one state with the figures the report
// gives, so the check refused a carry it should have kept.
func checkRefused(read, marked []Row, wallets []string) (map[string]bool, string) {
	without := markOwnTransfers(append([]Row(nil), read...), wallets, func([]Row) {})
	refused := map[string]bool{}
	for i, r := range marked {
		if w := without[i]; w.movePair != 0 && r.movePair == 0 || w.OwnTransfer && !r.OwnTransfer {
			refused[r.TxHash] = true
		}
	}
	if len(refused) == 0 {
		return refused, ""
	}
	o := newOwnOracle(without, assetClasses(without))
	all := map[int]bool{}
	for _, p := range o.pairs {
		all[p] = true
	}
	with := o.withCarries(all)
	for _, c := range o.components(all) {
		hit := false
		for _, p := range c.pairs {
			for _, j := range o.legs[p] {
				hit = hit || refused[o.base[j].TxHash]
			}
		}
		if !hit {
			continue
		}
		if safe, listed, _ := bruteReplay(o, with, c.nodes, bruteLimit); listed && safe {
			return nil, "the check refused a carry whose every order ends in one state"
		}
	}
	return refused, ""
}

// Lots of one date in a wallet's queue go by the place of the row that
// acquired them, not by when they reached the wallet. As in finding 2, but
// the move naming A's third reward, at 3, pays B and the one naming the
// first leaves the set; C's reward at 5 reaches B a block later through a
// paired transfer. C's reward ran before A's third, so B's sale takes it:
// basis 5, gain 4, in every read order and whichever wallet is called A.
func TestNinthReviewLotTiesGoByPlace(t *testing.T) {
	b := ownWalletB
	for _, names := range [][2]string{{ownWalletA, "cosmos1ownc"}, {"cosmos1ownc", ownWalletA}} {
		a, c := names[0], names[1]
		at := ownDay1.Add(time.Minute)
		rows := ninthPrice([]Row{
			ninthReward(a, 0), ninthReward(c, 1), ninthReward(a, 2),
			ninthMove(a, a, b, 3, anchoredMove(2)), ninthMove(b, a, b, 3, anchoredMove(2)), ninthMove(a, a, ownOutside, 4, anchoredMove(0)),
			ninthSend(c, c, b, "NEXT", at), ninthSend(b, c, b, "NEXT", at),
			ninthSale(b, at.Add(time.Hour)),
		}, map[int]string{0: "2", 1: "5", 2: "3", 3: "3", 4: "2"})
		for i, read := range readOrders(rows, 8, 1) {
			markOrderUnconfirmed(read)
			read = MarkOwnTransfers(read, []string{a, b, c})
			f := build8949(read, true)
			if !hasOwnTransfer(read) || len(f) != 1 || !f[0].CostBasis.Equal(d(5)) || !f[0].GainLoss.Equal(d(4)) {
				t.Fatalf("A %s, read order %d: lines %+v, want B's sale at basis 5 with gain 4", a[len(a)-4:], i, f)
			}
		}
	}
}
