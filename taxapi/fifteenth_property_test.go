package taxapi

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
)

// fifteenthHists is every random history of thirteenthGenerated and of
// fourteenthSpread for seed, by name.
func fifteenthHists(seed int64) map[string]fourteenthHist {
	hists := map[string]fourteenthHist{}
	for name, h := range thirteenthGenerated(seed) {
		hists[name] = fourteenthHist{h.rows, h.wallets}
	}
	for name, h := range fourteenthSpread(seed) {
		hists["spread "+name] = h
	}
	return hists
}

// fifteenthReadOrders is the orders to read n rows in: every one for up to six rows,
// and otherwise the stored one and 20 random ones.
func fifteenthReadOrders(n int, rng *rand.Rand) [][]int {
	if n <= 6 {
		var out [][]int
		var walk func(prefix []int, used []bool)
		walk = func(prefix []int, used []bool) {
			if len(prefix) == n {
				out = append(out, append([]int(nil), prefix...))
				return
			}
			for i := 0; i < n; i++ {
				if !used[i] {
					used[i] = true
					walk(append(prefix, i), used)
					used[i] = false
				}
			}
		}
		walk(nil, make([]bool, n))
		return out
	}
	out := [][]int{make([]int, n)}
	for i := range out[0] {
		out[0][i] = i
	}
	for k := 0; k < 20; k++ {
		out = append(out, rng.Perm(n))
	}
	return out
}

// readFigure is one row's Form 8949 lines, or one queue's position, with
// the carries paired (on) and in its wallet's own report with own transfers
// off (off), wallet addresses left out.
type readFigure struct{ on, off string }

// readView is what the rows read in one order give, each part keyed by the
// stored place of the row (oracleID): every row's verdict and marks; the
// figures of each row of a wallet's class that holds a kept carry, up to
// the first row of that wallet and class marked order_unconfirmed, and the
// open positions of those classes with no such row; and, for every wallet,
// whether its classes with no kept carry give exactly what its own report
// gives with own transfers off for the same read order.
func readView(read []Row, wallets []string) (verdicts string, carried map[string]readFigure, off string, paired bool) {
	on := MarkOwnTransfers(append([]Row(nil), read...), wallets)
	class, posClass, kept := carriedClasses(on)
	type mark struct {
		id   int
		text string
	}
	var marks []mark
	firstOpen := map[string]int64{}
	openClass := map[string]bool{}
	for _, r := range on {
		marks = append(marks, mark{r.oracleID, fmt.Sprintf("%t %q %t %q", r.OwnTransfer, r.OwnTransferUnpaired, r.OrderUnconfirmed, r.UserTag)})
		if r.OrderUnconfirmed {
			k := rowWalletKey(r) + " " + class(r)
			if t, ok := firstOpen[k]; !ok || r.Time.UnixNano() < t {
				firstOpen[k] = r.Time.UnixNano()
			}
			openClass[k] = true
		}
	}
	sort.Slice(marks, func(a, b int) bool { return marks[a].id < marks[b].id })
	var v []string
	for _, m := range marks {
		v = append(v, fmt.Sprintf("%d %s", m.id, m.text))
	}
	carried = map[string]readFigure{}
	lines := func(e *engine8949) string {
		for i := range e.out {
			e.out[i].Address = ""
		}
		return takeLines(e)
	}
	positions := func(p *enginePositions, set func(k, text string)) {
		for k, q := range p.lots {
			wallet, asset, joint := strings.Cut(k, walletKeySep)
			if !joint {
				asset = k
			}
			set(wallet+" "+asset, positionText(asset, p.denoms[k], q))
		}
	}
	e, p := newEngine8949(true), newEnginePositions(true)
	for _, r := range lotOrder(on, true) {
		e.step(r)
		e.stamp()
		if t := lines(e); t != "" {
			k := rowWalletKey(r) + " " + class(r)
			if t0, open := firstOpen[k]; kept[k] && (!open || r.Time.UnixNano() < t0) {
				carried[fmt.Sprint(r.oracleID)] = readFigure{on: t}
			}
		}
		p.step(r)
	}
	e.close()
	p.close()
	positions(p, func(k, text string) {
		wallet, asset, _ := strings.Cut(k, " ")
		if ck := wallet + " " + posClass(asset); kept[ck] && !openClass[ck] {
			carried[k] = readFigure{on: text}
		}
	})
	var diff []string
	for _, w := range wallets {
		w = strings.ToLower(strings.TrimSpace(w))
		mine := rowsOfWallet(read, w)
		e, p := newEngine8949(false), newEnginePositions(false)
		for _, r := range lotOrder(mine, false) {
			e.step(r)
			e.stamp()
			t := lines(e)
			if f, ok := carried[fmt.Sprint(r.oracleID)]; ok && rowWalletKey(r) == w {
				f.off = t
				carried[fmt.Sprint(r.oracleID)] = f
			}
			p.step(r)
		}
		e.close()
		p.close()
		positions(p, func(k, text string) {
			_, asset, _ := strings.Cut(k, " ")
			if f, ok := carried[w+" "+asset]; ok {
				f.off = text
				carried[w+" "+asset] = f
			}
		})
		keep := func(r Row) bool { return !kept[w+" "+class(r)] }
		keepPos := func(asset string) bool { return !kept[w+" "+posClass(asset)] }
		if a, b := unpairedView(on, w, true, keep, keepPos), unpairedView(mine, w, false, keep, keepPos); a != b {
			diff = append(diff, fmt.Sprintf("%s with own transfers on\n%s\noff\n%s", w, a, b))
		}
	}
	return strings.Join(v, "\n"), carried, strings.Join(diff, "\n"), hasOwnTransfer(on)
}

// Finding 2 as a property: the verdict is a function of the history, not of
// the order its rows were read in. Over every random history, read in every
// order for up to six rows and in 20 random orders otherwise, every row's
// verdict and marks are the same; in a class that holds a kept carry, each
// row up to the class's first row marked order_unconfirmed gives the same
// Form 8949 lines, and each open position of a class with no such row is
// the same, or else, in both read orders, gives exactly what its wallet's
// own report gives with own transfers off for that read order (a figure the
// carries do not touch, which may rest on the read order as it does with
// own transfers off); and every class that holds no kept carry gives
// exactly what own transfers off gives for that same read order. No report is refused for a read order the model does not
// allow (oracleStats.outside).
func TestFifteenthReadOrderProperty(t *testing.T) {
	outside := oracleStats.outside.Load()
	var histories, orders, paired atomic.Int64
	runNetBlocks(t, thirteenthSeeds(60), func(seed int64, _ *netStats) string {
		rng := rand.New(rand.NewSource(seed))
		hists := fifteenthHists(seed)
		names := make([]string, 0, len(hists))
		for name := range hists {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			h := hists[name]
			base := append([]Row(nil), h.rows...)
			for i := range base {
				base[i].oracleID = i
			}
			markOrderUnconfirmed(base)
			var v0 string
			var c0 map[string]readFigure
			for n, perm := range fifteenthReadOrders(len(base), rng) {
				read := make([]Row, len(base))
				for i, j := range perm {
					read[i] = base[j]
				}
				v, c, off, kept := readView(read, h.wallets)
				if off != "" {
					return fmt.Sprintf("%s read order %v: %s", name, perm, off)
				}
				if n == 0 {
					v0, c0 = v, c
					if kept {
						paired.Add(1)
					}
					continue
				}
				orders.Add(1)
				if v != v0 {
					return fmt.Sprintf("%s read order %v: verdicts\n%s\nstored order\n%s", name, perm, v, v0)
				}
				if len(c) != len(c0) {
					return fmt.Sprintf("%s read order %v: %d figures of carried classes, stored order %d", name, perm, len(c), len(c0))
				}
				for k, f := range c {
					if f0, ok := c0[k]; !ok || f.on != f0.on && (f.on != f.off || f0.on != f0.off) {
						return fmt.Sprintf("%s read order %v: %s\n%+v\nstored order\n%+v", name, perm, k, f, f0)
					}
				}
			}
			histories.Add(1)
		}
		return ""
	})
	t.Logf("%d histories, %d other read orders, %d histories with a kept carry", histories.Load(), orders.Load(), paired.Load())
	if d := oracleStats.outside.Load() - outside; d != 0 {
		t.Fatalf("%d reports refused for a read order the model does not allow", d)
	}
	if paired.Load() == 0 {
		t.Fatal("no history keeps a carry")
	}
}

// blockRun is one wallet's replay seen at each block whose order is
// unconfirmed: each queue's lots as the block starts, by Form 8949 asset and
// by position asset, every field but the tie and the carried mark; whether
// it holds a carried lot then; the order of the block's rows of each Form
// 8949 asset; and each row's Form 8949 lines.
type blockRun struct {
	queues map[execBlock]map[string]string
	live   map[execBlock]map[string]bool
	order  map[execBlock]map[string][]int
	lines  map[int]string
}

func runBlocks(order []Row, w string, joint bool, open map[execBlock]bool) blockRun {
	e, p := newEngine8949(joint), newEnginePositions(joint)
	out := blockRun{queues: map[execBlock]map[string]string{}, live: map[execBlock]map[string]bool{}, order: map[execBlock]map[string][]int{}, lines: map[int]string{}}
	text := func(q []lot) (string, bool) {
		var b strings.Builder
		carried := false
		for _, l := range q {
			fmt.Fprintf(&b, "[%s %s %d %t %t %t %d %q %d %q]", l.qty, l.cost, l.date.UnixNano(), l.manual, l.basisUnknown, l.userPriced, l.msgID, l.rewardWallet, l.rewardSub, l.denom)
			carried = carried || l.carried
		}
		return b.String(), carried
	}
	for _, r := range order {
		b := blockOf(r)
		if rowWalletKey(r) == w && open[b] {
			if out.queues[b] == nil {
				e.carry.before(e.lots, r, e.receiverKey)
				p.carry.before(p.lots, r, p.receiverKey)
				out.queues[b], out.live[b], out.order[b] = map[string]string{}, map[string]bool{}, map[string][]int{}
				for k, q := range e.lots {
					if wallet, asset, ok := strings.Cut(k, walletKeySep); !joint || ok && strings.ToLower(wallet) == w {
						if !joint {
							asset = k
						}
						t, c := text(q)
						out.queues[b]["l "+asset], out.live[b]["l "+asset] = t, c
					}
				}
				for k, q := range p.lots {
					if wallet, asset, ok := strings.Cut(k, walletKeySep); !joint || ok && wallet == w {
						if !joint {
							asset = k
						}
						t, c := text(q)
						out.queues[b]["p "+asset], out.live[b]["p "+asset] = t, c
					}
				}
			}
			out.order[b][lotAsset(r)] = append(out.order[b][lotAsset(r)], r.oracleID)
		}
		e.step(r)
		e.stamp()
		for i := range e.out {
			e.out[i].Address = ""
		}
		if t := takeLines(e); t != "" && rowWalletKey(r) == w {
			out.lines[r.oracleID] = t
		}
		p.step(r)
	}
	return out
}

// Finding 4 as a property: in every random history, a block whose order is
// unconfirmed that starts with no carried lot in a wallet's queue runs that
// queue's rows of the wallet in exactly the order its own report runs them
// with own transfers off, and where the queues the rows' lots go to also
// hold the same lots as in that report, the rows give the same Form 8949
// lines, byte for byte. It must hold for queues whose class held a kept
// carry earlier, whose carried lots are gone.
func TestFifteenthExhaustedClassIsOff(t *testing.T) {
	var checked, exhausted, same atomic.Int64
	runNetBlocks(t, thirteenthSeeds(300), func(seed int64, _ *netStats) string {
		for name, h := range fifteenthHists(seed) {
			rows := append([]Row(nil), h.rows...)
			for i := range rows {
				rows[i].oracleID = i
			}
			markOrderUnconfirmed(rows)
			on := MarkOwnTransfers(append([]Row(nil), rows...), h.wallets)
			class, _, kept := carriedClasses(on)
			for _, w := range h.wallets {
				w = strings.ToLower(strings.TrimSpace(w))
				mine := rowsOfWallet(rows, w)
				open := unconfirmedBlocks(mine)
				if len(open) == 0 {
					continue
				}
				a := runBlocks(lotOrder(on, true), w, true, open)
				b := runBlocks(lotOrder(mine, false), w, false, open)
				classOf := map[string]string{}
				for _, r := range on {
					classOf[lotAsset(r)] = class(r)
				}
				for blk, assets := range a.order {
					for asset, ids := range assets {
						var posAssets []string
						for _, r := range mine {
							if blockOf(r) == blk && lotAsset(r) == asset {
								posAssets = append(posAssets, positionAsset(r))
							}
						}
						live := a.live[blk]["l "+asset]
						for _, pa := range posAssets {
							live = live || a.live[blk]["p "+pa]
						}
						if live {
							continue
						}
						checked.Add(1)
						if kept[w+" "+classOf[asset]] {
							exhausted.Add(1)
						}
						if fmt.Sprint(ids) != fmt.Sprint(b.order[blk][asset]) {
							return fmt.Sprintf("%s: %s block %v asset %s runs %v, own report %v", name, w, blk, asset, ids, b.order[blk][asset])
						}
						alike := a.queues[blk]["l "+asset] == b.queues[blk]["l "+asset]
						for _, pa := range posAssets {
							alike = alike && a.queues[blk]["p "+pa] == b.queues[blk]["p "+pa]
						}
						if !alike {
							continue
						}
						same.Add(1)
						for _, id := range ids {
							if a.lines[id] != b.lines[id] {
								return fmt.Sprintf("%s: %s row %d lines\n%s\nown report\n%s", name, w, id, a.lines[id], b.lines[id])
							}
						}
					}
				}
			}
		}
		return ""
	})
	t.Logf("%d queues of a block whose order is unconfirmed with no carried lot, %d of a class that held a kept carry, %d holding the same lots as the own report", checked.Load(), exhausted.Load(), same.Load())
	if exhausted.Load() == 0 {
		t.Fatal("no queue of a class that held a kept carry")
	}
}
