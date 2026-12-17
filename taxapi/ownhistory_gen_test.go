package taxapi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// historyGen builds small random histories for the property tests: rewards,
// receipts, sales with fees, withdraw-address moves and, across wallets of
// the set, own transfers. It never spends more than a wallet holds, so the
// holdings it tracks are what the lot engines must end with.
type historyGen struct {
	rng      *rand.Rand
	wallets  []string
	at       time.Time
	msg      uint
	events   map[string][]Row
	fees     map[string][]Row
	hold     map[string]decimal.Decimal
	unpriced bool
	manual   bool
	// shared lets two actions share one block. The single-wallet digest
	// keeps it off for withdraw-address moves, whose place in a block
	// changed on purpose.
	shared bool
}

func newHistoryGen(seed int64, wallets []string) *historyGen {
	return &historyGen{
		rng: rand.New(rand.NewSource(seed)), wallets: wallets, at: time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC),
		events: map[string][]Row{}, fees: map[string][]Row{}, hold: map[string]decimal.Decimal{},
	}
}

const genOutside = "cosmos1genoutside"

func (g *historyGen) tick() { g.at = g.at.Add(time.Duration(1+g.rng.Intn(72)) * time.Hour) }

func (g *historyGen) row(w, category, dir string, amount decimal.Decimal, price int64, from, to string) Row {
	g.msg++
	r := Row{
		Time: g.at, Category: category, Direction: dir, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: amount,
		PriceUSD: d(price), ValueUSD: amount.Mul(d(price)), From: from, To: to,
		TxHash: fmt.Sprintf("GEN%06d", g.msg), MessageID: g.msg,
	}
	setRowWallet(&r, w)
	return r
}

func (g *historyGen) add(w string, r Row) { g.events[w] = append(g.events[w], r) }

func (g *historyGen) fee(w, hash string) {
	f := Row{
		Time: g.at, Direction: apiOut, Category: apiFee, Symbol: apiSymbolATOM, Denom: apiUatom,
		Amount: decimal.RequireFromString("0.01"), PriceUSD: d(3), ValueUSD: decimal.RequireFromString("0.03"), From: w, TxHash: hash,
	}
	setRowWallet(&f, w)
	g.fees[w] = append(g.fees[w], f)
	g.hold[w] = g.hold[w].Sub(f.Amount)
}

func (g *historyGen) pick() string { return g.wallets[g.rng.Intn(len(g.wallets))] }

func (g *historyGen) other(w string) string {
	if len(g.wallets) < 2 {
		return genOutside
	}
	for {
		if o := g.pick(); o != w {
			return o
		}
	}
}

// spendable is a whole amount w can send and still pay a fee.
func (g *historyGen) spendable(w string) int64 {
	return g.hold[w].Sub(decimal.RequireFromString("0.01")).Floor().IntPart()
}

func (g *historyGen) reward(w string) {
	amount, price := d(int64(1+g.rng.Intn(5))), int64(1+g.rng.Intn(9))
	r := g.row(w, apiReward, "in", amount, price, "", w)
	if g.unpriced && g.rng.Intn(5) == 0 {
		r.PriceUSD, r.ValueUSD, r.PriceMissing = decimal.Zero, decimal.Zero, true
	}
	g.add(w, r)
	g.hold[w] = g.hold[w].Add(amount)
}

func (g *historyGen) receipt(w string) {
	amount := d(int64(1 + g.rng.Intn(5)))
	r := g.row(w, apiTransfer, "in", amount, int64(1+g.rng.Intn(9)), genOutside, w)
	if g.manual && g.rng.Intn(4) == 0 {
		basis := amount.Mul(d(int64(1 + g.rng.Intn(9))))
		acquired := g.at.AddDate(0, 0, -g.rng.Intn(400))
		r.ManualBasisUSD, r.ManualAcquiredDate = &basis, &acquired
	}
	g.add(w, r)
	g.hold[w] = g.hold[w].Add(amount)
}

func (g *historyGen) sale(w string) {
	n := g.spendable(w)
	if n < 1 {
		g.reward(w)
		return
	}
	amount := d(int64(1 + g.rng.Intn(int(n))))
	r := g.row(w, apiSwap, apiOut, amount, int64(1+g.rng.Intn(12)), w, "")
	g.add(w, r)
	g.hold[w] = g.hold[w].Sub(amount)
	g.fee(w, r.TxHash)
}

// own sends whole coins from w to another wallet of the set; the receiver
// sometimes spends them later in the same block.
func (g *historyGen) own(w string) {
	to := g.other(w)
	n := g.spendable(w)
	if to == genOutside || n < 1 {
		g.reward(w)
		return
	}
	amount := d(int64(1 + g.rng.Intn(int(n))))
	out := g.row(w, apiTransfer, apiOut, amount, int64(1+g.rng.Intn(9)), w, to)
	in := out
	in.Direction = "in"
	setRowWallet(&in, to)
	g.add(w, out)
	g.add(to, in)
	g.hold[w], g.hold[to] = g.hold[w].Sub(amount), g.hold[to].Add(amount)
	g.fee(w, out.TxHash)
	if g.shared && g.rng.Intn(2) == 0 {
		g.sale(to)
	}
}

// move pays a reward to w whose withdraw address is another wallet (or an
// outside one), or, from an outside delegator, to w as withdraw address. In
// the same block the receiver sometimes sends the coins on.
func (g *historyGen) move(w string) {
	amount, price := d(int64(1+g.rng.Intn(5))), int64(1+g.rng.Intn(9))
	dest := g.other(w)
	if g.rng.Intn(3) == 0 {
		dest, w = w, genOutside
	}
	reward := g.row(w, apiReward, "in", amount, price, "", w)
	moveRow := func(owner, dir string) Row {
		r := reward
		r.Category, r.Direction, r.From, r.To, r.SubIndex, r.RewardTrigger = apiTransfer, dir, w, dest, 1, tax.TriggerWithdrawAddress
		setRowWallet(&r, owner)
		return r
	}
	if w != genOutside {
		g.add(w, reward)
		g.add(w, moveRow(w, apiOut))
	}
	if dest != genOutside {
		g.add(dest, moveRow(dest, "in"))
		g.hold[dest] = g.hold[dest].Add(amount)
		if g.shared && g.rng.Intn(2) == 0 {
			g.own(dest)
		}
	}
}

// knownBasis is the known basis the engines hold or have disposed of:
// every priced reward and manual basis, where a moved reward counts once,
// at the wallet it ends in.
func (g *historyGen) knownBasis() decimal.Decimal {
	total := decimal.Zero
	for _, w := range g.wallets {
		for _, r := range g.events[w] {
			switch {
			case r.isRewardMove() && r.Direction == apiOut:
				total = total.Sub(r.ValueUSD)
			case r.isRewardMove():
				total = total.Add(r.ValueUSD)
			case r.Category == apiReward && !r.PriceMissing:
				total = total.Add(r.ValueUSD)
			case r.ManualBasisUSD != nil:
				total = total.Add(*r.ManualBasisUSD)
			}
		}
	}
	return total
}

// history runs n actions and returns each wallet's rows as the reader
// gives them: events in index order, then fees.
func (g *historyGen) history(n int) map[string][]Row {
	for range n {
		g.tick()
		w := g.pick()
		switch k := g.rng.Intn(10); {
		case k < 3:
			g.reward(w)
		case k < 5:
			g.receipt(w)
		case k < 7:
			g.sale(w)
		case k < 9:
			g.own(w)
		default:
			g.move(w)
		}
	}
	out := map[string][]Row{}
	for _, w := range g.wallets {
		out[w] = append(append([]Row(nil), g.events[w]...), g.fees[w]...)
	}
	return out
}

// singleWalletDigest hashes the Form 8949, positions and preview of many
// random one-wallet histories. The same generator run on the code before own
// transfers gives singleWalletDigestBase, so a one-wallet report keeps its
// bytes. Positions are hashed only for histories without unpriced or
// backdated receipts, whose positions were corrected on purpose.
func singleWalletDigest() string {
	h := sha256.New()
	price := func(string) (decimal.Decimal, bool) { return d(10), true }
	for seed := int64(1); seed <= 300; seed++ {
		g := newHistoryGen(seed, []string{"cosmos1genone"})
		g.unpriced, g.manual = seed%3 == 0, seed%4 == 0
		rows := g.history(25)["cosmos1genone"]
		fmt.Fprintf(h, "%d|%+v\n", seed, Build8949(rows))
		if !g.unpriced && !g.manual {
			fmt.Fprintf(h, "%+v\n", BuildPositions(rows, g.at.AddDate(0, 0, 1), price))
		}
		var csv strings.Builder
		if err := WritePreviewCSV(&csv, apiSumm, rows); err != nil {
			fmt.Fprintf(h, "error %v\n", err)
		}
		h.Write([]byte(csv.String()))
	}
	return hex.EncodeToString(h.Sum(nil))
}
