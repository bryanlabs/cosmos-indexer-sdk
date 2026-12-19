package taxapi

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// The findings of the twelfth review of OPS-827. The governing rule: a
// transfer or reward move is carried only where the result is the same
// under every order of execution the stored facts allow, and every other
// one is left unpaired and marked.

// twelfthSale is B's one Form 8949 line, the transfer from A to B in
// transaction T a minute after ownDay1 and B's sale for 9 after it, read
// with the given rows before them and T and the transactions P and A
// positioned in that order. It returns the marked rows and B's line.
func twelfthSale(t *testing.T, label string, rows ...Row) ([]Row, Form8949Row) {
	t.Helper()
	a, b, u := ownWalletA, ownWalletB, ownDay1.Add(time.Minute)
	rows = append(append([]Row(nil), rows...), ownLeg(a, a, b, "T", u, 1, 4), ownLeg(b, a, b, "T", u, 1, 4), ownSale(b, u.Add(time.Second), 1, 9))
	positioned(rows, "P", "T", "A")
	markOrderUnconfirmed(rows)
	rows = MarkOwnTransfers(rows, ownTwoWallets())
	lines := form8949ForWallet(rows, b, true)
	if len(lines) != 1 {
		t.Fatalf("%s: B's lines %+v", label, lines)
	}
	return rows, lines[0]
}

// Finding 1: A's reward at 5 in message 1 and a receipt of unknown basis in
// message 2 of transaction P, the next minute A's transfer of one ATOM to
// B, which sells it. P's messages are ordered, so the chain spends the
// reward: wherever the transfer is paired B's sale has basis 5 and gain 4.
// Read alone, P's rows run in message order and the transfer is paired. Add
// a reward of asset Z in transaction Z, which has no stored position, and
// the report runs the block's rows in read order: read q first, that is no
// order the chain allows, so the carry rule unpairs the transfer, marks it
// order_unconfirmed, and B's lines are those of its own report.
func TestTwelfthReviewStoredMessageOrderHoldsInAnUnorderedBlock(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	p, q, z := ownReward(a, h, 1, 5, 1), ownLeg(a, ownOutside, a, "P", h, 1, 5), ownReward(a, h, 1, 5, 3)
	p.TxHash, p.hasMessageIndex = "P", true
	q.MessageID, q.MessageIndex, q.hasMessageIndex = 2, 1, true
	z.Symbol, z.Denom, z.TxHash = "Z", "uz", "Z"
	for n, read := range [][]Row{{p, q}, {q, p}, {p, q, z}, {q, p, z}, {z, q, p}, {q, z, p}} {
		label := fmt.Sprintf("read %d", n)
		rows, f := twelfthSale(t, label, read...)
		if hasOwnTransfer(rows) {
			if !f.CostBasis.Equal(d(5)) || !f.GainLoss.Equal(d(4)) || f.BasisUnknown {
				t.Fatalf("%s: B's sale %+v, want basis 5 and gain 4", label, f)
			}
			continue
		}
		if len(read) == 2 {
			t.Fatalf("%s: the transfer should be paired", label)
		}
		for _, r := range rows {
			if r.TxHash == "T" && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
				t.Fatalf("%s: %s marked %q", label, r.Direction, r.OwnTransferUnpaired)
			}
		}
		raw := append(append([]Row(nil), read...), ownLeg(a, a, b, "T", h.Add(time.Minute), 1, 4), ownLeg(b, a, b, "T", h.Add(time.Minute), 1, 4), ownSale(b, h.Add(time.Minute+time.Second), 1, 9))
		positioned(raw, "P", "T", "A")
		markOrderUnconfirmed(raw)
		if c, o := walletText(rows, b, true), walletText(rowsOfWallet(raw, b), b, false); c != o {
			t.Fatalf("%s: unpaired, B with own transfers on:\n%s\non its own:\n%s", label, c, o)
		}
	}
}

// txShuffled is rows with the rows each wallet read for one transaction
// shuffled among the places they were read in, and rows of no transaction
// left where they are: a read order that keeps the order of each wallet's
// transactions and changes only the order inside them.
func txShuffled(rows []Row, rng *rand.Rand) []Row {
	out := append([]Row(nil), rows...)
	places := map[string][]int{}
	var keys []string
	for i, r := range out {
		if r.TxHash == "" {
			continue
		}
		k := r.wallet + " " + r.ChainID + " " + r.TxHash
		if places[k] == nil {
			keys = append(keys, k)
		}
		places[k] = append(places[k], i)
	}
	for _, k := range keys {
		at := places[k]
		moved := make([]Row, len(at))
		for n, i := range at {
			moved[n] = out[i]
		}
		rng.Shuffle(len(moved), func(i, j int) { moved[i], moved[j] = moved[j], moved[i] })
		for n, i := range at {
			out[i] = moved[n]
		}
	}
	return out
}

// markText is the own-transfer and order marks of rows, one line each and
// sorted, to compare runs by.
func markText(rows []Row) string {
	var lines []string
	for _, r := range rows {
		lines = append(lines, strings.Join([]string{r.wallet, r.TxHash, r.Direction, r.Category, r.Symbol, r.Amount.String(), strconv.Itoa(int(r.MessageID)), strconv.Itoa(r.SubIndex), r.OwnTransferUnpaired, strconv.FormatBool(r.OwnTransfer), strconv.FormatBool(r.OrderUnconfirmed)}, " "))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// twelfthHistories is random histories for the read order properties: a
// run of blocks with reward moves (randomMoveChain) and a block of own
// transfers, MsgExec and crossing messages (randomNetBlock), with or without
// stored positions. One in two gets a reward of an unrelated asset in a
// transaction of its own, without a stored position, at the time of a
// random row, so that row's block has no given order.
func twelfthHistories(seed int64) ([]Row, []string) {
	rng := rand.New(rand.NewSource(seed))
	var rows []Row
	var wallets []string
	switch rng.Intn(3) {
	case 0:
		mc := randomMoveChain(rng)
		rows, wallets = append([]Row(nil), mc.rows...), mc.wallets
	default:
		nb := randomNetBlock(rng, rng.Intn(2) == 0)
		rows, wallets = append(append([]Row(nil), nb.start...), nb.block...), nb.wallets
	}
	if len(rows) > 0 && rng.Intn(2) == 0 {
		at := rows[rng.Intn(len(rows))]
		z := ownReward(wallets[rng.Intn(len(wallets))], at.Time, 1, 3, 9000)
		z.ChainID, z.Symbol, z.Denom, z.TxHash = at.ChainID, "Z", "uz", "ZU"
		rows = append(rows, z)
	}
	return rows, wallets
}

// Finding 1 as a property: wherever the rows of each transaction keep their
// stored facts, the marks of a report with own transfers on, and the figures
// of every asset class that holds a carry, are the same in every read order
// that changes only the order inside transactions, whether or not the block
// as a whole has a given order. A class that holds no carry gives exactly
// what the wallet's report with own transfers off gives
// (TestFourteenthUnpairedEqualsOff), which in a block whose order is not
// given follows the read order and marks the rows order_unconfirmed.
func TestTwelfthReviewReadOrderInsideTransactionsKeepsFigures(t *testing.T) {
	const cases = 1500
	var unordered, paired int
	for seed := int64(1); seed <= cases; seed++ {
		rows, wallets := twelfthHistories(seed)
		rng := rand.New(rand.NewSource(seed))
		var first string
		for i := 0; i < 4; i++ {
			read := rows
			if i > 0 {
				read = txShuffled(rows, rng)
			}
			read = append([]Row(nil), read...)
			markOrderUnconfirmed(read)
			on := MarkOwnTransfers(read, wallets)
			text := carriedText(on, wallets) + "\n" + markText(on)
			if i == 0 {
				first = text
				if hasOrderUnconfirmed(on) {
					unordered++
				}
				if hasOwnTransfer(on) {
					paired++
				}
			} else if text != first {
				t.Fatalf("seed %d, read order %d differs:\n%s\nfirst:\n%s", seed, i, text, first)
			}
		}
	}
	t.Logf("%d histories, %d with rows of no given order, %d with a paired transfer", cases, unordered, paired)
	if unordered < cases/10 || paired < cases/10 {
		t.Fatalf("too few histories of a kind: %d unordered, %d paired", unordered, paired)
	}
}

// Finding 2: A sends one ATOM bought at 2 to B, and a positioned
// transaction of the same block moves A's reward of asset Z out of the set.
// The move takes only from A's Z lots, so it changes nothing the transfer
// carries: the transfer is paired, B's sale has basis 2 and gain 7, and A
// has no line. A move of an ATOM reward in the same block walls the
// transfer off: both legs carry reward_move_in_block and every wallet comes
// out as on its own.
func TestTwelfthReviewRewardMoveOfAnotherAssetLeavesTheTransfer(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u := h.Add(time.Minute)
	old := ownReward(a, h, 1, 2, 1)
	z := ownReward(a, u, 1, 5, 3)
	z.Symbol, z.Denom, z.TxHash = "Z", "uz", "A"
	m := tenthMove(a, a, ownOutside, 3)
	m.Symbol, m.Denom, m.Time = "Z", "uz", u
	rows, f := twelfthSale(t, "Z", old, z, m)
	if !hasOwnTransfer(rows) || !f.CostBasis.Equal(d(2)) || !f.GainLoss.Equal(d(7)) {
		t.Fatalf("Z move: paired %v, B's sale %+v, want basis 2 and gain 7", hasOwnTransfer(rows), f)
	}
	if lines := form8949ForWallet(rows, a, true); len(lines) != 0 {
		t.Fatalf("Z move: A's lines %+v", lines)
	}
	z.Symbol, z.Denom, m.Symbol, m.Denom = apiSymbolATOM, apiUatom, apiSymbolATOM, apiUatom
	read := []Row{old, z, m, ownLeg(a, a, b, "T", u, 1, 4), ownLeg(b, a, b, "T", u, 1, 4), ownSale(b, u.Add(time.Second), 1, 9)}
	positioned(read, "P", "T", "A")
	markOrderUnconfirmed(read)
	on := walledOff(t, "ATOM move", read, ownTwoWallets())
	for _, r := range on {
		if r.TxHash == "T" && r.OwnTransferUnpaired != ownUnpairedRewardMove {
			t.Fatalf("ATOM move: %s %s marked %q", r.wallet, r.Direction, r.OwnTransferUnpaired)
		}
	}
}

// Finding 3: one message pays A a reward at 2, C one at 5 and A another at
// 2; A moves one reward to B, and C sends one X to B the next minute, where
// B sells one. Naming A's first reward, B's sale takes it at 2; naming the
// second, C's lot of the same instant runs first and the sale takes it at
// 5. Naming none, the possible anchors give B different figures though A's
// two lots are alike, so the move is not carried and both its rows carry
// order_unconfirmed, in every read order and whichever wallet is called A.
func TestTwelfthReviewUnanchoredMoveBetweenAlikeRewardsIsMarked(t *testing.T) {
	b, u := ownWalletB, ownDay1.Add(time.Minute)
	for _, names := range [][2]string{{ownWalletA, "cosmos1ownc"}, {"cosmos1ownc", ownWalletA}} {
		a, c := names[0], names[1]
		for k, detail := range []string{anchoredMove(0), anchoredMove(2), ""} {
			label := []string{"naming the first reward", "naming the second reward", "naming none"}[k]
			rows := ninthPrice([]Row{ninthReward(a, 0), ninthReward(c, 1), ninthReward(a, 2), ninthMove(a, a, b, 3, detail), ninthMove(b, a, b, 3, detail), ninthSend(c, c, b, "T", u), ninthSend(b, c, b, "T", u)}, map[int]string{0: "2", 1: "5", 2: "2"})
			rows = append(rows, ninthSale(b, u.Add(time.Second)))
			var first string
			for i, read := range readOrders(rows, 3, int64(k)) {
				markOrderUnconfirmed(read)
				on := MarkOwnTransfers(read, []string{a, b, c})
				var basis []string
				for _, f := range form8949ForWallet(on, b, true) {
					basis = append(basis, f.CostBasis.String()+"/"+f.GainLoss.String())
				}
				for _, r := range on {
					if !r.isRewardMove() {
						continue
					}
					if carried := r.movePair != 0; carried != (detail != "") || (!carried && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed) {
						t.Fatalf("%s, read order %d: %s %s carried %v, marked %q", label, i, r.wallet, r.Direction, carried, r.OwnTransferUnpaired)
					}
				}
				want := map[int]string{0: "2/7", 1: "5/4"}[k]
				if got := strings.Join(basis, ","); want != "" && got != want {
					t.Fatalf("%s, read order %d: B's sale %s, want %s", label, i, got, want)
				}
				text := engineText(on, []string{a, b, c})
				if i == 0 {
					first = text
				} else if text != first {
					t.Fatalf("%s, read order %d differs:\n%s\nfirst:\n%s", label, i, text, first)
				}
			}
		}
	}
}

// Finding 4: a plain transfer from A to B on an earlier Hub chain names no
// message, so the stored facts give its legs no place among the other rows
// of their transaction. It is not paired even when each wallet has no other
// row there but its fee: both legs carry order_unconfirmed and each wallet
// comes out as its own report does.
func TestTwelfthReviewLegacyTransferWithoutMessageIsNotPaired(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	x, y := ownLeg(a, a, b, "T", ownDay1, 1, 4), ownLeg(b, a, b, "T", ownDay1, 1, 4)
	for _, rows := range [][]Row{{x, y}, {y, x}, {ownFee(a, "T", ownDay1), x, y}} {
		rows = eleventhLegacy(append([]Row(nil), rows...))
		markOrderUnconfirmed(rows)
		on := sameAsOwnOff(t, "legacy", rows, ownTwoWallets())
		for _, r := range on {
			if r.Category == apiTransfer && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
				t.Fatalf("%s %s marked %q", r.wallet, r.Direction, r.OwnTransferUnpaired)
			}
		}
	}
}

// twelfthMovedReward is A's reward at 5 in message 7 of transaction A and
// the anchored move of it to B, both legs, after change.
func twelfthMovedReward(change func([]Row) []Row) []Row {
	a, b := ownWalletA, ownWalletB
	p := ownReward(a, ownDay1, 1, 5, 7)
	p.TxHash = "A"
	return change([]Row{p, tenthMove(a, a, b, 7), tenthMove(b, a, b, 7)})
}

// Finding 5: a reward move carries the reward lot only where the sending
// wallet holds that lot. When the reward is tagged spam, protocol_deposit or
// internal_transfer, excluded, held for asset review, or booked under
// another asset by its review, A books no lot the move can take, so the move
// is not carried: both rows carry move_not_carried and every wallet comes
// out as on its own. Untouched, the move carries A's lot at 5 to B.
func TestTwelfthReviewMoveWithoutItsRewardLotIsNotCarried(t *testing.T) {
	ibc := "ibc/" + strings.Repeat("A", 64)
	changes := map[string]func([]Row) []Row{
		"spam":              func(r []Row) []Row { return ApplyTags(r, UserTags{"A": TagSpam}) },
		"protocol_deposit":  func(r []Row) []Row { return ApplyTags(r, UserTags{"A": TagProtocolDeposit}) },
		"internal_transfer": func(r []Row) []Row { return ApplyTags(r, UserTags{"A": TagInternalTransfer}) },
		"row tag": func(r []Row) []Row {
			for i := range r {
				r[i].hasMessageIndex = true
			}
			return ApplyTags(r, UserTags{r[0].rowKey(): TagSpam})
		},
		"excluded": func(r []Row) []Row { r[0].Excluded = true; return r },
		"held for review": func(r []Row) []Row {
			r[0].AssetIdentity = &AssetIdentity{RawDenom: ibc}
			return r
		},
		"another asset": func(r []Row) []Row {
			r[0].AssetIdentity, r[0].AssetDecision = &AssetIdentity{RawDenom: ibc}, &AssetDecision{ValueUSD: "5"}
			return r
		},
	}
	rows := twelfthMovedReward(func(r []Row) []Row { return r })
	on := MarkOwnTransfers(rows, ownTwoWallets())
	if on[1].movePair == 0 || on[1].OwnTransferUnpaired != "" {
		t.Fatalf("untouched: carried %v, marked %q", on[1].movePair != 0, on[1].OwnTransferUnpaired)
	}
	if p := ownPositionOf(on, ownDay1.Add(time.Hour), ownWalletB); !p.Quantity.Equal(d(1)) || !p.CostBasisUSD.Equal(d(5)) {
		t.Fatalf("untouched: B holds %+v", p)
	}
	for name, change := range changes {
		rows := twelfthMovedReward(change)
		markOrderUnconfirmed(rows)
		on := sameAsOwnOff(t, name, rows, ownTwoWallets())
		for _, r := range on[1:] {
			if r.OwnTransferUnpaired != ownUnpairedMoveNotCarried {
				t.Fatalf("%s: %s %s marked %q", name, r.wallet, r.Direction, r.OwnTransferUnpaired)
			}
		}
	}
}

// Finding 5, the engines' side: MarkOwnTransfers never pairs a leg the lot
// engines pass by, but a carry one of whose legs they pass by all the same
// is unpaired by the check, whichever leg it is: a reward move with
// move_not_carried, a plain transfer with order_unconfirmed.
func TestTwelfthReviewCarryWithAPassedByLegIsUnpaired(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	cases := map[string]struct {
		rows []Row
		leg  int
		want string
	}{
		"move, sending leg":       {twelfthMovedReward(func(r []Row) []Row { return r }), 1, ownUnpairedMoveNotCarried},
		"move, receiving leg":     {twelfthMovedReward(func(r []Row) []Row { return r }), 2, ownUnpairedMoveNotCarried},
		"transfer, sending leg":   {[]Row{ownLeg(a, a, b, "T", ownDay1, 1, 4), ownLeg(b, a, b, "T", ownDay1, 1, 4)}, 0, ownUnpairedOrderUnconfirmed},
		"transfer, receiving leg": {[]Row{ownLeg(a, a, b, "T", ownDay1, 1, 4), ownLeg(b, a, b, "T", ownDay1, 1, 4)}, 1, ownUnpairedOrderUnconfirmed},
	}
	for name, c := range cases {
		rows := MarkOwnTransfers(c.rows, ownTwoWallets())
		if rows[c.leg].carryPair() == 0 {
			t.Fatalf("%s: not carried to begin with", name)
		}
		rows[c.leg].Excluded = true
		checkCarries(rows)
		for _, r := range rows {
			if r.Category == apiReward {
				continue
			}
			if r.carryPair() != 0 || r.OwnTransferUnpaired != c.want {
				t.Fatalf("%s: %s %s carried %v, marked %q", name, r.wallet, r.Direction, r.carryPair() != 0, r.OwnTransferUnpaired)
			}
		}
	}
}

// basisAndQuantity is the quantity of each asset the wallets hold together
// the day after ownDay1, and the known basis they hold then and have spent
// on Form 8949 lines, in all.
func basisAndQuantity(rows []Row, wallets []string, joint bool) (map[string]decimal.Decimal, decimal.Decimal) {
	end := ownDay1.AddDate(0, 0, 1)
	price := func(string) (decimal.Decimal, bool) { return d(10), true }
	qty, basis := map[string]decimal.Decimal{}, decimal.Zero
	for _, w := range wallets {
		positions := buildPositions(rows, end, price, joint, w)
		lines := form8949ForWallet(rows, w, joint)
		if !joint {
			mine := rowsOfWallet(rows, w)
			positions, lines = BuildPositions(mine, end, price), build8949(mine, false)
		}
		for _, p := range positions {
			qty[p.Asset] = qty[p.Asset].Add(p.Quantity)
			basis = basis.Add(p.CostBasisUSD)
		}
		for _, f := range lines {
			basis = basis.Add(f.CostBasis)
		}
	}
	return qty, basis
}

// Finding 5 as a property: with random tags, exclusions and review holds on
// the rows that bring lots in, a carry moves what the sending wallet held
// and makes nothing: the wallets with own transfers on hold no more of any
// asset than they hold on their own (on its own a wallet that sends coins it
// does not hold sends nothing, and one that spends coins its report never
// received spends nothing), besides what reaches them by a transfer the
// person tagged internal_transfer, which on their own moves nothing and with
// own transfers on brings the sender's lots or, past them, a receipt of
// unknown basis. The known basis the set holds and spends is at most the
// basis of the lots the rows book other than by a carry. A carried move
// takes a reward row the engines book, of its own asset.
func TestTwelfthReviewCarriesConserveWithTagsApplied(t *testing.T) {
	const cases = 1500
	var tagged, carried, paired int
	ibc := "ibc/" + strings.Repeat("B", 64)
	for seed := int64(1); seed <= cases; seed++ {
		rows, wallets := twelfthHistories(seed)
		rng := rand.New(rand.NewSource(seed))
		tags := UserTags{}
		for i := range rows {
			r := &rows[i]
			if r.Direction != "in" || r.isRewardMove() || r.Category == apiFee || rng.Intn(5) != 0 {
				continue
			}
			tagged++
			switch rng.Intn(5) {
			case 0:
				if k := r.rowKey(); k != "" {
					tags[k] = []string{TagSpam, TagProtocolDeposit, TagInternalTransfer}[rng.Intn(3)]
					break
				}
				fallthrough
			case 1:
				tags[strings.ToUpper(r.TxHash)] = []string{TagSpam, TagProtocolDeposit, TagInternalTransfer}[rng.Intn(3)]
			case 2:
				r.Excluded = true
			case 3:
				r.AssetIdentity = &AssetIdentity{RawDenom: ibc, ExportLabel: ibc}
			default:
				r.AssetIdentity, r.AssetDecision = &AssetIdentity{RawDenom: ibc, ExportLabel: ibc}, &AssetDecision{ValueUSD: "1"}
			}
		}
		rows = ApplyTags(rows, tags)
		markOrderUnconfirmed(rows)
		type leg struct {
			wallet, hash string
			msg          uint
			sub          int
		}
		ignored := map[leg]bool{}
		for _, r := range rows {
			if r.UserTag == TagInternalTransfer && r.Direction == "in" {
				ignored[leg{r.wallet, r.TxHash, r.MessageID, r.SubIndex}] = true
			}
		}
		on := MarkOwnTransfers(append([]Row(nil), rows...), wallets)
		offQty, _ := basisAndQuantity(rows, wallets, false)
		onQty, onBasis := basisAndQuantity(on, wallets, true)
		received := map[string]decimal.Decimal{}
		for _, r := range on {
			if r.OwnTransfer && r.Direction == "in" && ignored[leg{r.wallet, r.TxHash, r.MessageID, r.SubIndex}] {
				received[positionAsset(r)] = received[positionAsset(r)].Add(r.Amount)
			}
		}
		for _, q := range []map[string]decimal.Decimal{offQty, onQty} {
			for k := range q {
				if onQty[k].GreaterThan(offQty[k].Add(received[k])) {
					t.Fatalf("seed %d: the wallets hold %s %s with own transfers on, %s on their own", seed, onQty[k], k, offQty[k])
				}
			}
		}
		brought := decimal.Zero
		for _, r := range on {
			if _, ok := checkAcquisition(r); ok {
				switch {
				case r.isRewardMove():
					l := moveLot(r)
					brought = brought.Add(l.cost.Mul(l.qty))
				case r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil:
					brought = brought.Add(*r.ManualBasisUSD)
				default:
					brought = brought.Add(r.ValueUSD)
				}
			}
			if r.OwnTransfer && r.Direction == "in" {
				paired++
			}
			if r.isRewardMove() && r.movePair != 0 && r.Direction == apiOut {
				carried++
				found := false
				for _, x := range on {
					found = found || x.Category == apiReward && x.TxHash == r.TxHash && x.MessageID == r.MessageID && x.wallet == r.wallet && !engineSkips(x) && x.UserTag == "" && lotAsset(x) == lotAsset(r)
				}
				if !found {
					t.Fatalf("seed %d: %s's move in %s carried without a reward row the engines book", seed, r.wallet, r.TxHash)
				}
			}
		}
		if onBasis.GreaterThan(brought) {
			t.Fatalf("seed %d: known basis %s with own transfers on, more than the %s the rows book", seed, onBasis, brought)
		}
	}
	t.Logf("%d histories, %d rows tagged, excluded or held, %d moves carried, %d own transfers paired", cases, tagged, carried, paired)
	if carried < cases/10 || paired < cases/10 {
		t.Fatalf("too few carries: %d moves, %d transfers", carried, paired)
	}
}

// The check's own rules, one history each. Block one, at ownDay1, holds two
// transactions without stored positions, so its order is not given; a
// transfer of one ATOM from A to B follows two minutes later in a block of
// its own, and B sells one a minute after that. The transfer is not paired
// and both wallets come out as on their own:
//
//   - taint: A receives rewards at 2 and at 5 in block one and sells one in
//     a block between: which reward lot is left to send is the replay's
//     choice;
//   - doubt at a take: A receives a reward and sells one in block one, so A
//     may or may not hold a lot to send;
//   - doubt at a receipt: B receives a reward and sells one in block one,
//     and A sends B a lot acquired after it, so whether B's later sale
//     takes the carried lot or B's own reward depends on block one.
func TestTwelfthReviewCarryBesideAnUnorderedBlockIsNotPaired(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	reward := func(w, hash string, at time.Time, price int64) Row {
		r := ownReward(w, at, 1, price, 1)
		r.TxHash = hash
		return r
	}
	sale := func(w, hash string, at time.Time) Row {
		r := ownSale(w, at, 1, 9)
		r.TxHash = hash
		return r
	}
	cases := map[string][]Row{
		"taint":              {reward(a, "X", h, 2), reward(a, "Y", h, 5), sale(a, "S", h.Add(time.Minute))},
		"doubt at a take":    {reward(a, "X", h, 5), sale(a, "Y", h)},
		"doubt at a receipt": {reward(b, "X", h, 5), sale(b, "Y", h), reward(a, "Z", h.Add(30*time.Second), 2)},
	}
	for name, rows := range cases {
		u := h.Add(2 * time.Minute)
		rows = append(append([]Row(nil), rows...), ownLeg(a, a, b, "T", u, 1, 4), ownLeg(b, a, b, "T", u, 1, 4), sale(b, "B", u.Add(time.Minute)))
		markOrderUnconfirmed(rows)
		on := sameAsOwnOff(t, name, rows, ownTwoWallets())
		for _, r := range on {
			if r.TxHash == "T" && (r.OwnTransfer || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed) {
				t.Fatalf("%s: %s %s paired %v, marked %q", name, r.wallet, r.Direction, r.OwnTransfer, r.OwnTransferUnpaired)
			}
		}
	}
}

// The check as a property: MarkOwnTransfers leaves no carry the check would
// still unpair. Unpairing one carry changes the lots another one meets, so
// in some histories a carry is found unproven only once an earlier culprit
// is unpaired; marking checks again until nothing is left, and checking the
// marked rows once more unpairs nothing.
func TestTwelfthReviewMarkingLeavesNoUnprovenCarry(t *testing.T) {
	cases, carried := 0, 0
	for seed := int64(0); seed < 2000; seed++ {
		rng := rand.New(rand.NewSource(seed))
		c, j := randomMoveChain(rng), randomJointChain(rng)
		b, h := randomNetBlock(rng, rng.Intn(2) == 0), randomNetBlock(rng, true)
		sets := [][]Row{c.rows, j.rows, append(append([]Row(nil), b.start...), b.block...), append(append([]Row(nil), h.start...), h.block...)}
		wallets := [][]string{c.wallets, j.wallets, b.wallets, h.wallets}
		for i, rows := range sets {
			rows = append([]Row(nil), rows...)
			markOrderUnconfirmed(rows)
			MarkOwnTransfers(rows, wallets[i])
			cases++
			for _, r := range rows {
				if r.carryPair() != 0 {
					carried++
					break
				}
			}
			again := append([]Row(nil), rows...)
			checkCarries(again)
			for k := range rows {
				if again[k].carryPair() != rows[k].carryPair() || again[k].OwnTransferUnpaired != rows[k].OwnTransferUnpaired {
					t.Fatalf("seed %d set %d: row %d carried %d marked %q, checked again carried %d marked %q", seed, i, k, rows[k].carryPair(), rows[k].OwnTransferUnpaired, again[k].carryPair(), again[k].OwnTransferUnpaired)
				}
			}
		}
	}
	t.Logf("%d histories, %d with a carry", cases, carried)
	if carried < cases/8 {
		t.Fatalf("too few carries: %d of %d", carried, cases)
	}
}

// Finding 6: a wallet's own report, and a report with own transfers off,
// marks what 762a031 marked. One message pays A a reward the person values
// at 5 and an unpriced one, and an outgoing move names neither: 762a031 did
// not mark the message, so A's preview has no Order Unconfirmed column and
// its readiness counts no such row. With own transfers on for A and B the
// joint calculation marks the message, since which reward left sets the
// basis A keeps.
func TestTwelfthReviewOwnReportMarksAs762a031(t *testing.T) {
	a, h := ownWalletA, ownDay1
	rows := []Row{ownReward(a, h, 1, 5, 7), ownReward(a, h, 1, 0, 7), ownLeg(a, a, ownOutside, "T", h, 1, 0)}
	for i := range rows {
		rows[i].TxHash, rows[i].SubIndex, rows[i].PriceMissing = "T", i, i != 0
	}
	rows[0].PriceUserSupplied, rows[2].RewardTrigger = true, tax.TriggerWithdrawAddress
	markOrderUnconfirmed(rows)
	var buf bytes.Buffer
	if err := WritePreviewCSV(&buf, apiSumm, rows); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(buf.Bytes(), []byte("Order Unconfirmed")) || readinessForRows(rows).OrderUnconfirmed != 0 {
		t.Fatalf("A's own report marks rows 762a031 did not: column %v, readiness %d", bytes.Contains(buf.Bytes(), []byte("Order Unconfirmed")), readinessForRows(rows).OrderUnconfirmed)
	}
	if !hasOrderUnconfirmed(MarkOwnTransfers(append([]Row(nil), rows...), ownTwoWallets())) {
		t.Fatal("with own transfers on the message should be marked")
	}
}

// checkAcquisition is the acquisition date of the lot a row adds to its
// queue in the lot engines, other than by a carry.
func checkAcquisition(r Row) (time.Time, bool) {
	switch {
	case engineSkips(r) || r.ownPair != 0 || r.movePair != 0:
	case r.isRewardMove():
		if r.Direction != apiOut && r.MessageID != 0 {
			return moveLot(r).date, true
		}
	case !r.isTaxable() || r.UserTag == TagInternalTransfer || r.UserTag == TagProtocolDeposit || r.UserTag == TagSpam:
	case r.Category == apiNFTSale || r.Category == apiNFTMint || r.Category == apiNFTTransfer:
	case r.Direction == "in" && r.Category != apiFee:
		if r.ManualBasisUSD != nil && r.ManualAcquiredDate != nil {
			return *r.ManualAcquiredDate, true
		}
		return r.Time, true
	}
	return time.Time{}, false
}
