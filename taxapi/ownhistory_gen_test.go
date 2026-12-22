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
	// exec adds transactions of more than one row and blocks of more than
	// one transaction: an authz MsgExec that withdraws a reward to a wallet
	// and sends it on, one that withdraws three times around a send, two
	// messages (a receipt then a sale), two transactions of one block read
	// in reverse, and a reward the chain paid at the start of a block that a
	// transaction of the block spends. The single-wallet digest keeps it
	// off, so its histories stay the ones 216fdf3 hashed.
	exec bool
	seq  uint64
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

// fee charges w a transaction's network fee. The chain takes it before the
// transaction's messages run, so a caller charges it only when w held it
// before the transaction.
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

// txRow is a row of transaction hash, message msg, at index sub.
func (g *historyGen) txRow(hash string, msg uint, sub int, w, category, dir string, amount decimal.Decimal, price int64, from, to string) Row {
	r := Row{
		Time: g.at, Category: category, Direction: dir, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: amount,
		PriceUSD: d(price), ValueUSD: amount.Mul(d(price)), From: from, To: to,
		TxHash: hash, MessageID: msg, SubIndex: sub,
	}
	setRowWallet(&r, w)
	return r
}

// authz is one MsgExec, as the parser writes it: a delegator's reward
// withdrawn to w (index 0), w sending those coins to another wallet of the
// set (index 1), and the withdraw-address move last (index 2), although
// the chain paid it before the send. The parser stores the move's reward row
// (tax.MoveRewardSub); a move stored before it did has none, and the
// message's rows replay receipts first.
func (g *historyGen) authz(w string) {
	to := g.other(w)
	if to == genOutside {
		g.reward(w)
		return
	}
	delegator := genOutside
	if g.rng.Intn(2) == 0 {
		delegator = g.other(w)
	}
	amount, price := d(int64(1+g.rng.Intn(5))), int64(1+g.rng.Intn(9))
	g.msg++
	hash, msg := fmt.Sprintf("GEN%06d", g.msg), g.msg
	anchored := delegator == genOutside || g.rng.Intn(2) == 0
	move := func(owner, dir string) Row {
		r := g.txRow(hash, msg, 2, owner, apiTransfer, dir, amount, price, delegator, w)
		r.RewardTrigger = tax.TriggerWithdrawAddress
		if anchored {
			r.Detail = anchoredMove(0)
		}
		return r
	}
	if delegator != genOutside {
		g.add(delegator, g.txRow(hash, msg, 0, delegator, apiReward, "in", amount, price, "", delegator))
		g.add(delegator, move(delegator, apiOut))
	}
	g.add(w, g.txRow(hash, msg, 1, w, apiTransfer, apiOut, amount, price, w, to))
	g.add(w, move(w, "in"))
	g.add(to, g.txRow(hash, msg, 1, to, apiTransfer, "in", amount, price, w, to))
	g.hold[to] = g.hold[to].Add(amount)
	if g.hold[w].GreaterThanOrEqual(decimal.RequireFromString("0.01")) {
		g.fee(w, hash)
	}
}

// multi is one transaction of two messages: coins received from outside,
// then a sale that may spend them.
func (g *historyGen) multi(w string) {
	paid := g.hold[w].GreaterThanOrEqual(decimal.RequireFromString("0.01"))
	amount := d(int64(1 + g.rng.Intn(5)))
	g.msg++
	hash, first := fmt.Sprintf("GEN%06d", g.msg), g.msg
	g.msg++
	r := g.txRow(hash, first, 0, w, apiTransfer, "in", amount, int64(1+g.rng.Intn(9)), genOutside, w)
	if g.manual && g.rng.Intn(4) == 0 {
		basis := amount.Mul(d(int64(1 + g.rng.Intn(9))))
		acquired := g.at.AddDate(0, 0, -g.rng.Intn(400))
		r.ManualBasisUSD, r.ManualAcquiredDate = &basis, &acquired
	}
	g.add(w, r)
	g.hold[w] = g.hold[w].Add(amount)
	n := g.spendable(w)
	if n < 1 {
		return
	}
	sold := d(int64(1 + g.rng.Intn(int(n))))
	g.add(w, g.txRow(hash, g.msg, 0, w, apiSwap, apiOut, sold, int64(1+g.rng.Intn(12)), w, ""))
	g.hold[w] = g.hold[w].Sub(sold)
	if paid {
		g.fee(w, hash)
	}
}

// placed gives rows the position the reader loads for a transaction.
func placed(rows []Row, seq uint64) {
	for i := range rows {
		rows[i].txSeq, rows[i].hasTxSeq = seq, true
	}
}

// twoTransactions is one block of two transactions of w: a reward, then a
// sale that may spend it, read sale first.
func (g *historyGen) twoTransactions(w string) {
	g.seq += 2
	amount, price := d(int64(1+g.rng.Intn(5))), int64(1+g.rng.Intn(9))
	reward := []Row{g.row(w, apiReward, "in", amount, price, "", w)}
	placed(reward, g.seq-1)
	g.hold[w] = g.hold[w].Add(amount)
	n := g.spendable(w)
	if n < 1 {
		g.add(w, reward[0])
		return
	}
	sold := d(int64(1 + g.rng.Intn(int(n))))
	sale := []Row{g.row(w, apiSwap, apiOut, sold, int64(1+g.rng.Intn(12)), w, "")}
	placed(sale, g.seq)
	g.add(w, sale[0])
	g.add(w, reward[0])
	g.hold[w] = g.hold[w].Sub(sold)
	g.fee(w, sale[0].TxHash)
	placed(g.fees[w][len(g.fees[w])-1:], g.seq)
}

// authzBatch is one MsgExec that withdraws a delegator's reward to w three
// times, as the parser writes it: rewards at indexes 0, 1 and 3, w sending
// two coins to another wallet at index 2, and the three moves last.
func (g *historyGen) authzBatch(w string) {
	to := g.other(w)
	if to == genOutside {
		g.reward(w)
		return
	}
	delegator := genOutside
	if g.rng.Intn(2) == 0 {
		delegator = g.other(w)
	}
	price := int64(1 + g.rng.Intn(9))
	paid := g.hold[w].GreaterThanOrEqual(decimal.RequireFromString("0.01"))
	g.msg++
	hash, msg := fmt.Sprintf("GEN%06d", g.msg), g.msg
	anchored := delegator == genOutside || g.rng.Intn(2) == 0
	for i, sub := range []int{0, 1, 3} {
		move := func(owner, dir string) Row {
			r := g.txRow(hash, msg, 4+i, owner, apiTransfer, dir, d(1), price, delegator, w)
			r.RewardTrigger = tax.TriggerWithdrawAddress
			if anchored {
				r.Detail = anchoredMove(sub)
			}
			return r
		}
		if delegator != genOutside {
			g.add(delegator, g.txRow(hash, msg, sub, delegator, apiReward, "in", d(1), price, "", delegator))
			g.add(delegator, move(delegator, apiOut))
		}
		g.add(w, move(w, "in"))
	}
	g.add(w, g.txRow(hash, msg, 2, w, apiTransfer, apiOut, d(2), price, w, to))
	g.add(to, g.txRow(hash, msg, 2, to, apiTransfer, "in", d(2), price, w, to))
	g.hold[w] = g.hold[w].Add(d(1))
	g.hold[to] = g.hold[to].Add(d(2))
	if paid {
		g.fee(w, hash)
	}
}

// blockReward is a reward the chain paid w at the start of a block, read
// after a sale of the same block that may spend it.
func (g *historyGen) blockReward(w string) {
	amount, price := d(int64(1+g.rng.Intn(5))), int64(1+g.rng.Intn(9))
	g.msg++
	reward := Row{
		Time: g.at, Category: apiReward, Direction: "in", Symbol: apiSymbolATOM, Denom: apiUatom, Amount: amount,
		PriceUSD: d(price), ValueUSD: amount.Mul(d(price)), To: w, SubIndex: int(g.msg),
		Detail: `{"phase":"` + tax.BlockPhaseBegin + `","source":"block_event"}`,
	}
	setRowWallet(&reward, w)
	g.hold[w] = g.hold[w].Add(amount)
	if n := g.spendable(w); n >= 1 {
		g.sale(w)
	}
	g.add(w, reward)
}

// reinserted is rows with each transaction's rows shuffled among the
// places they hold, as a repair that deletes and reinserts a message's
// rows reorders them in the read. Fees stay where they are.
func reinserted(rows []Row, rng *rand.Rand) []Row {
	out := append([]Row(nil), rows...)
	at := map[string][]int{}
	var hashes []string
	for i, r := range out {
		if r.Category == apiFee || r.TxHash == "" {
			continue
		}
		if _, ok := at[r.TxHash]; !ok {
			hashes = append(hashes, r.TxHash)
		}
		at[r.TxHash] = append(at[r.TxHash], i)
	}
	for _, h := range hashes {
		places := at[h]
		tx := make([]Row, len(places))
		for j, i := range places {
			tx[j] = out[i]
		}
		rng.Shuffle(len(tx), func(a, b int) { tx[a], tx[b] = tx[b], tx[a] })
		for j, i := range places {
			out[i] = tx[j]
		}
	}
	return out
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
		if g.exec && g.rng.Intn(4) == 0 {
			switch g.rng.Intn(5) {
			case 0:
				g.authz(w)
			case 1:
				g.multi(w)
			case 2:
				g.twoTransactions(w)
			case 3:
				g.authzBatch(w)
			default:
				g.blockReward(w)
			}
			continue
		}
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
// random one-wallet histories (see singleWalletDigestBase). Positions are
// hashed only for histories without unpriced or backdated receipts, whose
// positions were corrected on purpose.
func singleWalletDigest() string {
	h := sha256.New()
	price := func(string) (decimal.Decimal, bool) { return d(10), true }
	for seed := int64(1); seed <= 300; seed++ {
		g := newHistoryGen(seed, []string{"cosmos1genone"})
		g.unpriced, g.manual = seed%3 == 0, seed%4 == 0
		rows := g.history(25)["cosmos1genone"]
		fmt.Fprintf(h, "%d|%s\n", seed, linesPrintedBeforeLotMethods(Build8949(rows)))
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
