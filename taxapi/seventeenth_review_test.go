package taxapi

import (
	"math/rand"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// seventeenthCarry is A's transfer of one ATOM to B an hour after ownDay1
// and B's sale of it for 10 an hour later, the carry the seventeenth
// review's findings keep.
func seventeenthCarry() (out, in, sale Row) {
	a, b := ownWalletA, ownWalletB
	u, v := ownDay1.Add(time.Hour), ownDay1.Add(2*time.Hour)
	return ninthSend(a, a, b, "T", u), ninthSend(b, a, b, "T", u), ownSale(b, v, 1, 10)
}

// seventeenthRefusedAsOff requires the carry at rows[carry] to be unpaired
// and every wallet's Form 8949 lines to be its own report's with own
// transfers off.
func seventeenthRefusedAsOff(t *testing.T, rows []Row, carry int) {
	t.Helper()
	wallets := ownTwoWallets()
	off := map[string]string{}
	for _, w := range wallets {
		off[w] = seventeenthLines(Build8949(rowsOfWallet(rows, w)))
	}
	MarkOwnTransfers(rows, wallets)
	if rows[carry].OwnTransfer || rows[carry].OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
		t.Fatalf("carry kept %t, marked %q; want it unpaired as order_unconfirmed", rows[carry].OwnTransfer, rows[carry].OwnTransferUnpaired)
	}
	for _, w := range wallets {
		if got := seventeenthLines(form8949ForWallet(rows, w, true)); got != off[w] {
			t.Errorf("wallet %s:\n%s\nwant its own report with own transfers off:\n%s", w[len(w)-4:], got, off[w])
		}
	}
}

// seventeenthLines is lines as lineText writes them, with the address left
// out.
func seventeenthLines(lines []Form8949Row) string {
	lines = append([]Form8949Row(nil), lines...)
	for i := range lines {
		lines[i].Address = ""
	}
	return lineText(lines)
}

// Finding 1: A's claim pays two ATOM rewards, valued 2 and 5, that the
// parser reads in log order, and the same message holds a swap in OSMO. The
// swap is a contract row, so the parser wrote the whole message by kind and
// the two rewards have no order; which one B sells decides a gain of 8 or
// 5. The OSMO row is no row of the carry's component, but it unorders the
// message all the same, so the carry is refused.
func TestSeventeenthOtherAssetContractRowUnordersTheMessage(t *testing.T) {
	a := ownWalletA
	out, in, sale := seventeenthCarry()
	x, y := ninthReward(a, 0), ninthReward(a, 1)
	x.PriceUSD, y.PriceUSD, x.PriceUserSupplied, y.PriceUserSupplied = d(2), d(5), true, true
	z := ownReward(a, ownDay1, 1, 2, 7)
	z.Category, z.TxHash, z.SubIndex, z.Denom, z.Symbol = apiSwap, x.TxHash, 2, "uosmo", "OSMO"
	seventeenthRefusedAsOff(t, []Row{x, y, out, in, sale, z}, 2)
}

// Finding 2: an outside delegator's withdrawal pays A two denoms of one lot
// asset, valued 2 and 5, as two withdraw-address moves naming the same
// reward row. Their stored sub indexes are the parser's denomination order,
// not the chain's, so they have no order against each other and the carry
// of one unit on to B is refused.
func TestSeventeenthMovesSharingAnAnchorHaveNoOrder(t *testing.T) {
	a := ownWalletA
	out, in, sale := seventeenthCarry()
	x, y := ninthMove(a, ownOutside, a, 2, anchoredMove(1)), ninthMove(a, ownOutside, a, 3, anchoredMove(1))
	x.Denom = "ibc/VOUCHER"
	x.PriceUSD, y.PriceUSD, x.PriceUserSupplied, y.PriceUserSupplied = d(2), d(5), true, true
	seventeenthRefusedAsOff(t, []Row{x, y, out, in, sale}, 2)
}

// Finding 2 with the delegator in the report: A's withdrawal from two
// validators pays two denoms of one lot asset, valued 2 and 5, in log order,
// and both are moved to B by moves naming the last reward row. B sells one
// unit. The moves' stored order is the parser's denomination order, so
// they are refused unless every order gives the same figures.
func TestSeventeenthOwnWithdrawalMovesSharingAnAnchorHaveNoOrder(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	x, y := ninthReward(a, 0), ninthReward(a, 1)
	x.Denom, x.ValidatorAddress, y.ValidatorAddress = "ibc/VOUCHER", "V1", "V2"
	x.PriceUSD, y.PriceUSD, x.PriceUserSupplied, y.PriceUserSupplied = d(2), d(5), true, true
	wallets := ownTwoWallets()
	figures := map[bool]string{}
	for _, swapped := range []bool{false, true} {
		sx, sy := 2, 3
		if swapped {
			sx, sy = 3, 2
		}
		mx, my := ninthMove(a, a, b, sx, anchoredMove(1)), ninthMove(a, a, b, sy, anchoredMove(1))
		bx, by := ninthMove(b, a, b, sx, anchoredMove(1)), ninthMove(b, a, b, sy, anchoredMove(1))
		mx.Denom, bx.Denom = x.Denom, x.Denom
		rows := []Row{x, y, mx, my, bx, by, ownSale(b, ownDay1.Add(time.Hour), 1, 10)}
		MarkOwnTransfers(rows, wallets)
		if rows[2].carryPair() != 0 || rows[3].carryPair() != 0 {
			figures[swapped] = lineText(form8949ForWallet(rows, b, true))
		}
	}
	if len(figures) > 0 && figures[false] != figures[true] {
		t.Fatalf("moves kept, and B's report follows the stored order of the moves:\n%s\nswapped:\n%s", figures[false], figures[true])
	}
}

// Finding 3: A's reward, worth 5, goes to B and is kept. B sends it back at
// 10 in a block that also holds an unpositioned OSMO transaction, so the
// return is refused. A refused transfer must have exactly the figures of
// own transfers off; B's return then has basis 0 and gain 10, which cannot
// hold beside the kept carry, so the carry is refused too.
func TestSeventeenthRefusedReturnAfterAKeptCarryIsOff(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	out, in, _ := seventeenthCarry()
	v := ownDay1.Add(2 * time.Hour)
	z := ownReward(a, v, 1, 2, 4)
	z.TxHash, z.Denom, z.Symbol = "Z", "uosmo", "OSMO"
	rows := []Row{ownReward(a, ownDay1, 1, 5, 1), out, in, ownLeg(b, b, a, "P", v, 1, 10), ownLeg(a, b, a, "P", v, 1, 10), z}
	seventeenthRefusedAsOff(t, rows, 1)
	if rows[3].OwnTransfer || rows[3].OwnTransferUnpaired == "" {
		t.Fatalf("return kept %t, marked %q", rows[3].OwnTransfer, rows[3].OwnTransferUnpaired)
	}
}

// seventeenthKinds is the histories seventeenthHistory writes, one for each
// of the seventeenth review's findings: claims whose message also holds a
// contract row in another asset, withdraw-address moves of two denoms of
// one lot asset naming one reward row (paid by an outside delegator or by a
// wallet of the set, or only by a wallet of the set), and transfers sent
// back, some in a block with an unpositioned transaction in another asset.
var seventeenthKinds = []string{"contract messages", "shared anchors", "own shared anchors", "returns"}

// seventeenthHistory is days of two wallets' history of kind: each day
// each wallet's events of the kind, and now and then a transfer of one ATOM
// to the other wallet or a sale, each in its own block, with prices from 1
// to 9.
func seventeenthHistory(seed int64, kind string, days int) ([]Row, []string) {
	rng := rand.New(rand.NewSource(seed))
	a, b := ownWalletA, ownWalletB
	var rows []Row
	n, msg := 0, uint(5000)
	next := func() string { n++; return "S" + strconv.Itoa(n) }
	price := func() int64 { return 1 + int64(rng.Intn(9)) }
	move := func(w, from, to, hash string, at time.Time, sub int, denom string, p int64) Row {
		r := ownLeg(w, from, to, hash, at, 1, p)
		r.MessageID, r.SubIndex, r.RewardTrigger, r.Detail, r.Denom = msg, sub, tax.TriggerWithdrawAddress, anchoredMove(1), denom
		return r
	}
	for day := 0; day < days; day++ {
		base := ownDay1.AddDate(0, 0, day)
		slot := 0
		at := func() time.Time { slot++; return base.Add(time.Duration(slot) * time.Hour) }
		for _, w := range []string{a, b} {
			other := b
			if w == b {
				other = a
			}
			switch kind {
			case "contract messages":
				if rng.Float64() < 0.7 {
					h, t := next(), at()
					for k := 0; k < 2; k++ {
						r := ownReward(w, t, 1, price(), msg)
						r.TxHash, r.SubIndex, r.RewardTrigger, r.ValidatorAddress, r.PriceUserSupplied = h, k, "claim", "V"+strconv.Itoa(k), true
						rows = append(rows, r)
					}
					if rng.Float64() < 0.5 {
						z := ownReward(w, t, 1, price(), msg)
						z.TxHash, z.SubIndex, z.Category, z.Denom, z.Symbol = h, 2, apiSwap, "uosmo", "OSMO"
						rows = append(rows, z)
					}
					msg++
					rows = append(rows, ownFee(w, h, t))
				}
			case "shared anchors", "own shared anchors":
				if rng.Float64() < 0.7 {
					h, t := next(), at()
					px, py := price(), price()
					if rng.Intn(2) == 0 || kind == "own shared anchors" {
						for k, denom := range []string{"ibc/VOUCHER", apiUatom} {
							r := ownReward(w, t, 1, []int64{px, py}[k], msg)
							r.TxHash, r.SubIndex, r.RewardTrigger, r.Denom, r.PriceUserSupplied = h, k, "claim", denom, true
							r.ValidatorAddress = "V" + strconv.Itoa(k*rng.Intn(2))
							rows = append(rows, r)
						}
						for k, denom := range []string{"ibc/VOUCHER", apiUatom} {
							p := []int64{px, py}[k]
							rows = append(rows, move(w, w, other, h, t, 2+k, denom, p), move(other, w, other, h, t, 2+k, denom, p))
						}
					} else {
						rows = append(rows, move(w, ownOutside, w, h, t, 2, "ibc/VOUCHER", px), move(w, ownOutside, w, h, t, 3, apiUatom, py))
					}
					msg++
				}
			case "returns":
				if rng.Float64() < 0.6 {
					h, t := next(), at()
					r := ownReward(w, t, 1, price(), msg)
					r.TxHash, r.RewardTrigger = h, "claim"
					msg++
					rows = append(rows, r, ownFee(w, h, t))
				}
			}
			if rng.Float64() < 0.35 {
				h, t, p := next(), at(), price()
				out, in := ownLeg(w, w, other, h, t, 1, p), ownLeg(other, w, other, h, t, 1, p)
				out.MessageID, in.MessageID = msg, msg
				msg++
				rows = append(rows, out, in)
				if kind == "returns" && rng.Float64() < 0.5 {
					z := ownReward(other, t, 1, price(), msg)
					z.TxHash, z.Denom, z.Symbol = next(), "uosmo", "OSMO"
					msg++
					rows = append(rows, z)
				}
			}
			if rng.Float64() < 0.15 {
				h, t := next(), at()
				s := ownSale(w, t, 1, price())
				s.TxHash, s.MessageID = h, msg
				msg++
				rows = append(rows, s, ownFee(w, h, t))
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Time.Before(rows[j].Time) })
	return rows, ownTwoWallets()
}

// The order of withdraw-address moves that name one reward row is the
// parser's, so writing them in the other order is the same chain history:
// when a carry is kept under either order, every wallet's report is the
// same under both.
func TestSeventeenthSharedAnchorOrderGivesOneReport(t *testing.T) {
	wallets := ownTwoWallets()
	kept := 0
	for seed := int64(1); seed <= 240; seed++ {
		kind := []string{"shared anchors", "own shared anchors"}[seed%2]
		base, _ := seventeenthHistory(seed, kind, 8)
		reports := map[bool]map[string]string{}
		carried := false
		for _, swapped := range []bool{false, true} {
			rows := append([]Row(nil), base...)
			if swapped {
				for i := range rows {
					if rows[i].RewardTrigger == tax.TriggerWithdrawAddress {
						rows[i].SubIndex = 5 - rows[i].SubIndex
					}
				}
			}
			MarkOwnTransfers(rows, wallets)
			for _, r := range rows {
				carried = carried || r.carryPair() != 0
			}
			reports[swapped] = map[string]string{}
			for _, w := range wallets {
				reports[swapped][w] = seventeenthLines(form8949ForWallet(rows, w, true))
			}
		}
		if !carried {
			continue
		}
		kept++
		for _, w := range wallets {
			if reports[false][w] != reports[true][w] {
				t.Errorf("seed %d, %s: wallet %s reports differ with the moves of one reward row written in the other order", seed, kind, w[len(w)-4:])
			}
		}
	}
	t.Logf("%d of 240 histories keep a carry", kept)
}
