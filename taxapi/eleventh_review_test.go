package taxapi

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// The findings of the eleventh review of OPS-827.

// eleventhLegacy puts rows on an earlier Hub chain with no message.
func eleventhLegacy(rows []Row) []Row {
	for i := range rows {
		rows[i].ChainID, rows[i].MessageID = hub3ChainID, 0
	}
	return rows
}

// Finding 1: a legacy transaction holds A's reward and A's transfer to B,
// neither with a message, so the stored facts give them no execution place.
// The transfer is not paired, both legs carry order_unconfirmed, and each
// wallet comes out as its own report does, whichever row was read first.
func TestEleventhReviewLegacyRowsWithoutMessagePairNothing(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	p := ownReward(a, ownDay1, 1, 4, 0)
	p.TxHash = "T"
	x, y := ownLeg(a, a, b, "T", ownDay1, 1, 4), ownLeg(b, a, b, "T", ownDay1, 1, 4)
	for i, rows := range [][]Row{{p, x, y}, {x, p, y}} {
		rows = eleventhLegacy(rows)
		markOrderUnconfirmed(rows)
		on, unpaired, diff := ownOffDiff(rows, ownTwoWallets())
		if diff != "" {
			t.Fatalf("read order %d: %s", i, diff)
		}
		for _, r := range on {
			if r.Category == apiTransfer && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
				t.Fatalf("read order %d: %s leg marked %q, want %q", i, r.Direction, r.OwnTransferUnpaired, ownUnpairedOrderUnconfirmed)
			}
		}
		if unpaired != 2 {
			t.Fatalf("read order %d: %d rows marked, want the two legs", i, unpaired)
		}
	}
}

// Finding 4: every withdraw-address move between two wallets of the report
// that is not carried is marked. A legacy move from A to B names no
// message, so it changes no lot and both its rows carry order_unconfirmed;
// a move whose rows the engines pass by, or whose other side was not read,
// carries move_not_carried.
func TestEleventhReviewUncarriedMovesBetweenWalletsAreMarked(t *testing.T) {
	a, b := ownWalletA, ownWalletB
	legacy := []Row{tenthMove(a, a, b, 0), tenthMove(b, a, b, 0)}
	for i := range legacy {
		legacy[i].ChainID = hub3ChainID
	}
	reward := ownReward(a, ownDay1, 1, 5, 7)
	reward.TxHash, reward.SubIndex = "A", 0
	excluded := []Row{reward, tenthMove(a, a, b, 7), tenthMove(b, a, b, 7)}
	excluded[1].Excluded, excluded[2].Excluded = true, true
	for _, c := range []struct {
		label string
		rows  []Row
		mark  string
	}{
		{"legacy move with no message", legacy, ownUnpairedOrderUnconfirmed},
		{"excluded move", excluded, ownUnpairedMoveNotCarried},
		{"move read only for A", []Row{reward, tenthMove(a, a, b, 7)}, ownUnpairedMoveNotCarried},
		{"move read only for B", []Row{tenthMove(b, a, b, 7)}, ownUnpairedMoveNotCarried},
	} {
		rows := append([]Row(nil), c.rows...)
		markOrderUnconfirmed(rows)
		rows = MarkOwnTransfers(rows, ownTwoWallets())
		for _, r := range rows {
			if !r.isRewardMove() {
				continue
			}
			if r.movePair != 0 || r.OwnTransferUnpaired != c.mark {
				t.Fatalf("%s: %s row carried %v, marked %q, want not carried and %q", c.label, r.wallet, r.movePair != 0, r.OwnTransferUnpaired, c.mark)
			}
		}
		again := MarkOwnTransfers(append([]Row(nil), rows...), ownTwoWallets())
		for i := range again {
			if again[i].OwnTransferUnpaired != rows[i].OwnTransferUnpaired {
				t.Fatalf("%s: marked again %q, once %q", c.label, again[i].OwnTransferUnpaired, rows[i].OwnTransferUnpaired)
			}
		}
	}
	for _, r := range MarkOwnTransfers([]Row{reward, tenthMove(a, a, b, 7), tenthMove(b, a, b, 7)}, ownTwoWallets()) {
		if r.isRewardMove() && (r.movePair == 0 || r.OwnTransferUnpaired != "") {
			t.Fatalf("a matched move: carried %v, marked %q, want carried and no mark", r.movePair != 0, r.OwnTransferUnpaired)
		}
	}
}

// eleventhTie is finding 3's rows: A receives ATOM worth 2 in transaction
// p, and, unless z is empty, another asset in z; B receives ATOM worth 5 in
// Q, all in one block with no stored positions; a minute later A sends one
// ATOM to B in T, an own transfer, and B sells one. fees names the
// transactions in which c pays a fee in the first block.
func eleventhTie(a, c, p, z string, fees ...string) []Row {
	b, h := ownWalletB, ownDay1
	u := h.Add(time.Minute)
	ra, rb := ownReward(a, h, 1, 2, 1), ownReward(b, h, 1, 5, 2)
	ra.TxHash, rb.TxHash = p, "Q"
	rows := []Row{rb, ra}
	if z != "" {
		rz := ownReward(a, h, 1, 7, 3)
		rz.TxHash, rz.Symbol, rz.Denom = z, "OTHER", "uother"
		rows = append(rows, rz)
	}
	for _, f := range fees {
		rows = append(rows, ownFee(c, f, h))
	}
	return append(rows, ownLeg(a, a, b, "T", u, 1, 4), ownLeg(b, a, b, "T", u, 1, 4), ownSale(b, u.Add(time.Hour), 1, 9))
}

// eleventhSale is B's one Form 8949 line after rows are marked for wallets:
// the transfer in T is not paired, both its legs carry order_unconfirmed,
// and every wallet comes out as on its own.
func eleventhSale(t *testing.T, label string, rows []Row, wallets []string) Form8949Row {
	t.Helper()
	markOrderUnconfirmed(rows)
	on, _, diff := ownOffDiff(rows, wallets)
	if diff != "" {
		t.Fatalf("%s: %s", label, diff)
	}
	for _, r := range on {
		if r.TxHash == "T" && r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
			t.Fatalf("%s: %s leg marked %q, want %q", label, r.Direction, r.OwnTransferUnpaired, ownUnpairedOrderUnconfirmed)
		}
	}
	f := form8949ForWallet(on, ownWalletB, true)
	if len(f) != 1 {
		t.Fatalf("%s: B's lines %+v, want one sale", label, f)
	}
	return f[0]
}

// Finding 3: B's two lots would share a date and the chain gives no order
// between A's transaction and B's Q, so which lot B's sale takes rests on an
// order nobody stored. The transfer is not paired and its legs carry
// order_unconfirmed (twelfth review: a carry only where every order the
// chain allows gives the same result), so B's sale takes its own reward at
// 5, gain 4, with A's reward in P or in R, in every read order, with or
// without A's transaction of another asset in the block, whatever that
// transaction's hash.
func TestEleventhReviewAnotherAssetLeavesTheTieAlone(t *testing.T) {
	wallets := ownTwoWallets()
	for p, want := range map[string][2]int64{"P": {5, 4}, "R": {5, 4}} {
		for _, z := range []string{"Z", "", "A"} {
			for i, rows := range readOrders(eleventhTie(ownWalletA, "", p, z), 12, 3) {
				if f := eleventhSale(t, fmt.Sprintf("A's %s, Z %q, read order %d", p, z, i), rows, wallets); !f.CostBasis.Equal(d(want[0])) || !f.GainLoss.Equal(d(want[1])) {
					t.Fatalf("A's %s, Z %q, read order %d: basis %s gain %s, want %d and %d", p, z, i, f.CostBasis, f.GainLoss, want[0], want[1])
				}
			}
		}
	}
}

// Finding 2: as finding 3, with A's ATOM in transaction R and C paying two
// fees in the first block, in O and Y. The transfer is not paired, so B's
// sale takes its own lot at 5, gain 4, whatever A and C are called and in
// every read order.
func TestEleventhReviewRenamingAWalletKeepsTheBasis(t *testing.T) {
	names := []string{ownWalletA, "cosmos1ownc", "cosmos1ownd", "cosmos1own0"}
	for _, a := range names {
		for _, c := range names {
			if a == c {
				continue
			}
			for i, rows := range readOrders(eleventhTie(a, c, "R", "Z", "O", "Y"), 6, 5) {
				label := fmt.Sprintf("A %s, C %s, read order %d", a, c, i)
				if f := eleventhSale(t, label, rows, []string{a, ownWalletB, c}); !f.CostBasis.Equal(d(5)) || !f.GainLoss.Equal(d(4)) {
					t.Fatalf("%s: basis %s gain %s, want 5 and 4", label, f.CostBasis, f.GainLoss)
				}
			}
		}
	}
}

// jointChain is a moveChain with what the eleventh review added: an earlier
// block with no stored positions in which several wallets acquire ATOM at
// one instant, some beside another asset and one paying two fees; on
// earlier Hub chains a transaction with a reward and an own transfer and a
// withdraw-address move between two wallets, none with a message; and rows
// of another asset in the chain's own blocks. legacy is the transactions
// whose rows the stored facts give no place, whose legs and moves are
// marked order_unconfirmed. unordered says a wallet acquires two lots at
// the earlier instant in rows of no transaction, which keep their read order
// as in that wallet's own report.
type jointChain struct {
	moveChain
	legacy    map[string]bool
	unordered bool
}

func randomJointChain(rng *rand.Rand) jointChain {
	jc := jointChain{moveChain: randomMoveChain(rng), legacy: map[string]bool{}}
	held := jc.held
	early := ownDay1.Add(-100 * time.Hour)
	letters := strings.Split("BCDGHJKMNPQRSUVWXZ", "")
	rng.Shuffle(len(letters), func(i, j int) { letters[i], letters[j] = letters[j], letters[i] })
	hash := func() string {
		h := "E" + letters[0]
		letters = append(letters[1:], letters[0]+"2")
		return h
	}
	other := func(w string, at time.Time, msg uint) Row {
		r := ownReward(w, at, 1, 1+rng.Int63n(9), msg)
		r.TxHash, r.Symbol, r.Denom = hash(), "OTHER", "uother"
		return r
	}
	for n, w := range jc.wallets {
		if rng.Intn(4) == 0 {
			continue
		}
		r := ownReward(w, early, 1+rng.Int63n(2), 1+rng.Int63n(6), uint(7000+n))
		r.TxHash = hash()
		jc.rows = append(jc.rows, r)
		held[w] = held[w].Add(r.Amount)
		if rng.Intn(2) == 0 {
			jc.rows = append(jc.rows, other(w, early, uint(7100+n)))
		}
	}
	if rng.Intn(3) == 0 {
		w := jc.wallets[rng.Intn(len(jc.wallets))]
		for n := 0; n < 2; n++ {
			r := ownReward(w, early, 1+rng.Int63n(2), 1+rng.Int63n(6), 0)
			r.TxHash, r.SubIndex = "", rng.Intn(2)
			jc.rows = append(jc.rows, r)
			held[w] = held[w].Add(r.Amount)
		}
		jc.unordered = true
	}
	if rng.Intn(3) != 0 {
		payer := jc.wallets[rng.Intn(len(jc.wallets))]
		if rng.Intn(2) == 0 {
			payer = "cosmos1ownf"
			jc.wallets = append(append([]string(nil), jc.wallets...), payer)
		}
		start := ownReward(payer, early.Add(-time.Hour), 1, 1+rng.Int63n(6), 7200)
		start.TxHash = "FEESTART"
		jc.rows = append(jc.rows, start, ownFee(payer, hash(), early), ownFee(payer, hash(), early))
		held[payer] = held[payer].Add(start.Amount).Sub(decimal.RequireFromString("0.02"))
	}
	if rng.Intn(2) == 0 {
		from := jc.wallets[rng.Intn(len(jc.wallets))]
		to := jc.wallets[(1+rng.Intn(len(jc.wallets)-1)+indexOf(jc.wallets, from))%len(jc.wallets)]
		at := ownDay1.Add(-200 * time.Hour)
		base := ownReward(from, at.Add(-time.Hour), 2, 1+rng.Int63n(6), 0)
		base.ChainID, base.TxHash = hub2ChainID, "LBASE"
		reward := ownReward(from, at, 1, 1+rng.Int63n(6), 0)
		reward.TxHash = "L1"
		rows := eleventhLegacy([]Row{reward, ownLeg(from, from, to, "L1", at, 1, 4), ownLeg(to, from, to, "L1", at, 1, 4)})
		jc.rows = append(append(jc.rows, base), rows...)
		held[from], held[to] = held[from].Add(d(2)), held[to].Add(d(1))
		jc.legacy["L1"] = true
		if rng.Intn(2) == 0 {
			for _, w := range []string{from, to} {
				m := tenthMove(w, from, to, 0)
				m.ChainID, m.TxHash, m.Time = hub3ChainID, "L2", at.Add(time.Minute)
				jc.rows = append(jc.rows, m)
			}
			jc.legacy["L2"] = true
		}
	}
	times := map[int64]bool{}
	for _, r := range jc.rows {
		if r.Time.Before(ownDay1) {
			continue
		}
		times[r.Time.UnixNano()] = true
	}
	var blocks []int64
	for at := range times {
		blocks = append(blocks, at)
	}
	sort.Slice(blocks, func(i, j int) bool { return blocks[i] < blocks[j] })
	n := 0
	for _, at := range blocks {
		if rng.Intn(3) != 0 {
			continue
		}
		n++
		block := time.Unix(0, at).UTC()
		r := other(jc.wallets[rng.Intn(len(jc.wallets))], block, uint(7300+n))
		for _, o := range jc.rows {
			if o.Time.Equal(block) && o.hasTxSeq {
				r.txSeq, r.hasTxSeq = 900, true
			}
		}
		jc.rows = append(jc.rows, r)
	}
	return jc
}

// atomPositionOf is the wallet's ATOM position after rows are replayed
// jointly up to at.
func atomPositionOf(rows []Row, at time.Time, wallet string) Position {
	return atomPositionIn(positionsAsOf(rows, at, true), wallet)
}

// atomPositionIn is the wallet's ATOM position in e.
func atomPositionIn(e *enginePositions, wallet string) Position {
	for _, p := range e.positions(wallet, func(string) (decimal.Decimal, bool) { return d(10), true }) {
		if p.Asset == apiSymbolATOM {
			return p
		}
	}
	return Position{}
}

func indexOf(xs []string, x string) int {
	for i, y := range xs {
		if y == x {
			return i
		}
	}
	return -1
}

// renamed is rows with each wallet's address replaced by names[address].
func renamed(rows []Row, names map[string]string) []Row {
	out := append([]Row(nil), rows...)
	for i := range out {
		for _, f := range []*string{&out[i].wallet, &out[i].From, &out[i].To} {
			if n, ok := names[*f]; ok {
				*f = n
			}
		}
	}
	return out
}

// The joint calculation replays rows in one order of chain facts. For each
// random jointChain, in every read order and with the wallets' addresses
// given other names in another order:
//
//	(a) positions, Form 8949 lines and the joint replay sequence are the
//	    same under every renaming, up to the renaming, and positions and
//	    lines are the same in every read order where every block of the
//	    moveChain has its order given and no wallet has rows of no
//	    transaction at one instant;
//	(b) legs and moves of the legacy transactions are not paired or
//	    carried and carry order_unconfirmed, and every move between two
//	    wallets of the set is carried or marked;
//	(c) each wallet holds what the chain left it;
//	(d) where nothing is paired or carried, each wallet equals its own
//	    report with own transfers off.
func TestEleventhReviewJointResultIsOneOrder(t *testing.T) {
	const cases = 2000
	var orders, renamings, invariant, offRuns, legacy, earlyTies atomic.Int64
	runNetBlocks(t, cases, func(seed int64, _ *netStats) string {
		rng := rand.New(rand.NewSource(seed))
		jc := randomJointChain(rng)
		set := map[string]bool{}
		for _, w := range jc.wallets {
			set[w] = true
		}
		if len(jc.legacy) > 0 {
			legacy.Add(1)
		}
		pool := []string{"cosmos1own1", "cosmos1own2", "cosmos1own3", "cosmos1own4", "cosmos1own5", "cosmos1own6"}
		first := ""
		for i, rows := range readOrders(jc.rows, 4, seed) {
			orders.Add(1)
			var base string
			for k := 0; k < 3; k++ {
				names, back := map[string]string{}, map[string]string{}
				wallets := append([]string(nil), jc.wallets...)
				if k > 0 {
					rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
					for j, w := range jc.wallets {
						names[w], back[pool[j]], wallets[j] = pool[j], w, pool[j]
					}
					renamings.Add(1)
				}
				marked := renamed(rows, names)
				markOrderUnconfirmed(marked)
				read := append([]Row(nil), marked...)
				marked = MarkOwnTransfers(marked, wallets)
				text := engineText(marked, wallets)
				for _, r := range lotOrder(marked, true) {
					text += fmt.Sprintf("\nreplay %s %s %s %s %d %d %s %s %s %s %s", r.wallet, r.Time.Format(time.RFC3339Nano), r.ChainID, r.TxHash, r.MessageID, r.SubIndex, r.Direction, r.Category, r.Denom, r.Amount, r.PriceUSD)
				}
				for n, w := range back {
					text = strings.ReplaceAll(text, n, w)
				}
				lines := strings.Split(text, "\n")
				sort.SliceStable(lines, func(a, b int) bool {
					return !strings.HasPrefix(lines[a], "replay ") && (strings.HasPrefix(lines[b], "replay ") || lines[a] < lines[b])
				})
				text = strings.Join(lines, "\n")
				if k == 0 {
					base = text
				} else if text != base {
					return fmt.Sprintf("read order %d, renamed %v:\n%s\nas named:\n%s", i, names, text, base)
				}
				if k > 0 {
					continue
				}
				nothing := true
				for _, r := range marked {
					nothing = nothing && !r.OwnTransfer && r.movePair == 0
					if jc.legacy[r.TxHash] && (ownTransferCandidate(r) || r.isRewardMove()) && (r.OwnTransfer || r.movePair != 0 || r.OwnTransferUnpaired != ownUnpairedOrderUnconfirmed) {
						return fmt.Sprintf("read order %d: %s %s in legacy %s: paired %v, carried %v, mark %q", i, r.wallet, r.Category, r.TxHash, r.OwnTransfer, r.movePair != 0, r.OwnTransferUnpaired)
					}
					if r.isRewardMove() && set[r.From] && set[r.To] && (r.movePair == 0) == (r.OwnTransferUnpaired == "") {
						return fmt.Sprintf("read order %d: %s move in %s: carried %v, mark %q", i, r.wallet, r.TxHash, r.movePair != 0, r.OwnTransferUnpaired)
					}
				}
				held := positionsAsOf(marked, ownDay1.AddDate(0, 0, 1), true)
				for _, w := range jc.wallets {
					if p := atomPositionIn(held, w); !p.Quantity.Equal(jc.held[w]) {
						return fmt.Sprintf("read order %d: %s holds %s, the chain left it %s", i, w, p.Quantity, jc.held[w])
					}
				}
				if nothing {
					offRuns.Add(1)
					if _, _, diff := ownOffDiff(read, jc.wallets); diff != "" {
						return fmt.Sprintf("read order %d, nothing paired or carried: %s", i, diff)
					}
				}
			}
			if len(jc.open) > 0 || jc.unordered {
				continue
			}
			figures := base
			if at := strings.Index(base, "\nreplay "); at >= 0 {
				figures = base[:at]
			}
			if i == 0 {
				first = figures
				invariant.Add(1)
			} else if figures != first {
				return fmt.Sprintf("read order %d differs:\n%s\nfirst:\n%s", i, base, first)
			}
		}
		for _, r := range jc.rows {
			if r.Time.Equal(ownDay1.Add(-100*time.Hour)) && r.Category == apiReward && r.Symbol == apiSymbolATOM {
				earlyTies.Add(1)
				break
			}
		}
		return ""
	})
	t.Logf("%d chains, %d read orders, %d renamings, %d chains checked across read orders, %d with legacy rows, %d with an earlier unpositioned block, %d reads off", cases, orders.Load(), renamings.Load(), invariant.Load(), legacy.Load(), earlyTies.Load(), offRuns.Load())
	if invariant.Load() < cases/3 || legacy.Load() < cases/4 || earlyTies.Load() < cases/2 || offRuns.Load() < cases/20 {
		t.Fatalf("too few chains of a kind")
	}
}

// strictWeak checks that before is a strict weak ordering over xs: it is
// irreflexive, asymmetric and transitive, and incomparability is
// transitive. It returns the first triple that breaks it.
func strictWeak[T any](xs []T, before func(a, b T) bool) string {
	inc := func(a, b T) bool { return !before(a, b) && !before(b, a) }
	for i, a := range xs {
		if before(a, a) {
			return fmt.Sprintf("%d before itself", i)
		}
		for j, b := range xs {
			if before(a, b) && before(b, a) {
				return fmt.Sprintf("%d and %d each before the other", i, j)
			}
			for k, c := range xs {
				if before(a, b) && before(b, c) && !before(a, c) {
					return fmt.Sprintf("%d before %d before %d, but not %d before %d", i, j, k, i, k)
				}
				if inc(a, b) && inc(b, c) && !inc(a, c) {
					return fmt.Sprintf("%d ties %d ties %d, but %d does not tie %d", i, j, k, i, k)
				}
			}
		}
	}
	return ""
}

// The joint merge's order and the lot tie are strict weak orderings, built
// from chain facts alone. Over random jointChains, with a row read for two
// wallets with the same facts so that ties occur, under shuffled read orders
// and renamed wallets: (a) places and lot orders of sampled rows of all the
// wallets, and the facts of sampled rows, are strict weak orderings; (b)
// places rise strictly along each wallet's sequence and lot ties along the
// rows of each asset class that acquire a lot; (c) each row's place and lot
// unit, and with them the order between any two wallets' rows, are the same
// in every read order and under every renaming, up to the renaming.
func TestEleventhReviewJointOrderIsStrictWeak(t *testing.T) {
	const cases = 1000
	var ties, triples atomic.Int64
	runNetBlocks(t, cases, func(seed int64, _ *netStats) string {
		rng := rand.New(rand.NewSource(seed))
		jc := randomJointChain(rng)
		for _, r := range jc.rows {
			if r.Time.Equal(ownDay1.Add(-100*time.Hour)) && r.Category == apiReward {
				twin := r
				twin.wallet = jc.wallets[(indexOf(jc.wallets, r.wallet)+1)%len(jc.wallets)]
				jc.rows = append(jc.rows, twin)
				break
			}
		}
		pool := []string{"cosmos1own1", "cosmos1own2", "cosmos1own3", "cosmos1own4", "cosmos1own5", "cosmos1own6"}
		first := ""
		for i, rows := range readOrders(jc.rows, 3, seed) {
			for k := 0; k < 2; k++ {
				names, back := map[string]string{}, map[string]string{}
				wallets := append([]string(nil), jc.wallets...)
				if k > 0 {
					rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
					for j, w := range jc.wallets {
						names[w], back[pool[j]], wallets[j] = pool[j], w, pool[j]
					}
				}
				marked := renamed(rows, names)
				markOrderUnconfirmed(marked)
				marked = MarkOwnTransfers(marked, wallets)
				joint := jointWallets(marked, lotPicks(marked))
				type sample struct {
					wallet string
					place  jointPlace
					lot    lot
				}
				var all []sample
				var places []string
				for w, jw := range joint {
					for n := 1; n < len(jw.rows); n++ {
						if !jw.places[n-1].before(jw.places[n]) {
							return fmt.Sprintf("read order %d: %s places %d and %d do not rise", i, w, n-1, n)
						}
					}
					for _, class := range lotClasses(jw.rows) {
						for n := 1; n < len(class); n++ {
							if !jw.rows[class[n-1]].tie.before(jw.rows[class[n]].tie) {
								return fmt.Sprintf("read order %d: %s lot ties at %d and %d do not rise", i, w, class[n-1], class[n])
							}
						}
					}
					name := w
					if b, ok := back[w]; ok {
						name = b
					}
					for n, r := range jw.rows {
						all = append(all, sample{name, jw.places[n], lot{date: r.Time, tie: r.tie}})
						places = append(places, fmt.Sprintf("%s %v %d %d %v %d", name, jw.places[n].facts, jw.places[n].tie.unit, r.tie.unit, r.Direction == apiOut, r.Time.Unix()))
					}
				}
				sort.Strings(places)
				got := strings.Join(places, "\n")
				if i == 0 && k == 0 {
					first = got
				} else if got != first {
					return fmt.Sprintf("read order %d, renaming %d: places differ", i, k)
				}
				rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
				if len(all) > 24 {
					all = all[:24]
				}
				for _, a := range all {
					for _, b := range all {
						if a.wallet != b.wallet && !a.place.before(b.place) && !b.place.before(a.place) {
							ties.Add(1)
						}
					}
				}
				triples.Add(int64(len(all) * len(all) * len(all)))
				if bad := strictWeak(all, func(a, b sample) bool { return a.place.before(b.place) }); bad != "" {
					return "joint places: " + bad
				}
				if bad := strictWeak(all, func(a, b sample) bool { return lotBefore(a.lot, b.lot) }); bad != "" {
					return "lot order: " + bad
				}
				if bad := strictWeak(all, func(a, b sample) bool { return a.place.facts.compare(b.place.facts) < 0 }); bad != "" {
					return "row facts: " + bad
				}
				for _, a := range all {
					for _, b := range all {
						if a.place.facts.compare(b.place.facts) != -b.place.facts.compare(a.place.facts) {
							return "row facts compare is not antisymmetric"
						}
					}
				}
			}
		}
		return ""
	})
	t.Logf("%d chains, %d triples, %d tied pairs of two wallets' rows", cases, triples.Load(), ties.Load())
	if ties.Load() == 0 {
		t.Fatalf("no ties between two wallets' rows sampled")
	}
}
