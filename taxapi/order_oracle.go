package taxapi

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// The carry check decides whether a carry, an own transfer or a
// withdraw-address move whose lots go from one wallet of a report to
// another, is kept, by computing, not by rules. MarkOwnTransfers first
// refuses the carries whose legs sit where the stored facts give no order
// (orderScopes, a block with a reward move of the class): a fast refusal
// only. Every carry left is then judged by replay:
//
//   - The report's own figures: the lot engines exactly as a report runs
//     them (lotOrder), once with the carries under test paired and once with
//     none, give each row its Form 8949 figures and each lot queue its
//     position.
//   - The chain's figures: the same engines replay the rows of the lot
//     queues the carries join (a component: each wallet and asset class
//     a carry touches, and every other one a carry of the set joins to
//     them) under every order of execution the stored facts allow
//     (chainOrders), with the carries paired (on) and with none (off).
//   - A carry set passes when, under every such order and for every row's
//     Form 8949 figures and every queue's position, the paired replay gives
//     the report's paired figure, or the carries do not touch that figure
//     under that order (paired and unpaired replays agree) and the report
//     gives it as it would with nothing paired.
//
// Figures are whole outputs, not sums: a row's Form 8949 lines, each with
// every field the report writes, in order (lineText), and a queue's
// position, every field, its pricing denom included, with its exact basis
// (positionText). A replay in which the engines could not carry a carry
// whole (a mark the report would show) fails too.
//
// The replay walks the blocks in order. Inside a block it keeps every state
// the lot engines can be in after each set of pieces the order model allows
// to have run (a downset of its partial order), merging equal states, so it
// enumerates orders without listing them. Where that takes more than
// oracleMaxStates states at one point, oracleMaxDownsets sets of pieces in
// one block, oracleMaxChoices placings of one message's moves, or more than
// oracleMaxSteps row steps beyond one pass (with oracleCutters, since the
// last block after which every order reached one state), the carries are
// not judged safe: a bound never samples.
//
// MarkOwnTransfers (decideCarries) first judges every carry at once, and
// keeps each component that passes. In one that fails it tries the carries
// one at a time, in the order of their chain facts, keeping each one that
// passes together with those kept before it, so the result depends on no
// wallet address or read order; a carry that fails is unpaired with
// order_unconfirmed, or with move_not_carried where the engines could not
// carry it whole (ownTransferCarry.failed).
const (
	oracleMaxStates   = 64
	oracleMaxDownsets = 4096
	oracleMaxChoices  = 64
	oracleMaxSteps    = 2_000_000
)

// oracleStats counts the carry check's replays and the ones a bound
// stopped, for the tests' cost report.
var oracleStats struct {
	replays, trips atomic.Int64
	// outside counts the components refused because the report's own
	// figures are not the ones every order gives: its read order is not one
	// the model allows. The tests require it to stay 0.
	outside atomic.Int64
	// by is the trips by bound: states, downsets, choices, steps.
	by [4]atomic.Int64
	// resumed counts the replays that started from the memo (oracleMemo).
	resumed atomic.Int64
}

const (
	tripStates = iota
	tripDownsets
	tripChoices
	tripSteps
)

// orderNode is one piece of the order model (chainOrders). A leaf runs its
// rows, one chain event read for one or more wallets, in the order given:
// the sending side first. Otherwise kids each run whole, one after another,
// in every order in which each kid runs after the kids its after entry
// lists, or alts are the pieces any one of which may be the order. tooMany
// says the piece has more placings than the check replays.
type orderNode struct {
	rows    []int
	kids    []*orderNode
	after   [][]int
	alts    []*orderNode
	tooMany bool
}

// rankedNode runs the groups in order, the kids of one group in any order,
// and the free kids anywhere among them.
func rankedNode(groups [][]*orderNode, free []*orderNode) *orderNode {
	var kids []*orderNode
	var after [][]int
	var prev []int
	for _, g := range groups {
		var cur []int
		for _, k := range g {
			if k == nil {
				continue
			}
			cur = append(cur, len(kids))
			kids = append(kids, k)
			after = append(after, prev)
		}
		if len(cur) > 0 {
			prev = cur
		}
	}
	for _, k := range free {
		if k != nil {
			kids = append(kids, k)
			after = append(after, nil)
		}
	}
	switch len(kids) {
	case 0:
		return nil
	case 1:
		return kids[0]
	}
	return &orderNode{kids: kids, after: after}
}

func chainNode(kids ...*orderNode) *orderNode {
	groups := make([][]*orderNode, len(kids))
	for i, k := range kids {
		groups[i] = []*orderNode{k}
	}
	return rankedNode(groups, nil)
}

func freeNode(kids []*orderNode) *orderNode { return rankedNode(nil, kids) }

// isChain reports whether n's kids run in exactly one order, as listed.
func (n *orderNode) isChain() bool {
	for i, a := range n.after {
		if (i == 0 && len(a) != 0) || (i > 0 && (len(a) != 1 || a[0] != i-1)) {
			return false
		}
	}
	return true
}

// chainOrders is the order model of the carry check: the one definition of
// the orders of execution the chain allows for rows, used by the check and
// by its tests. It gives one piece per block, in the order execBefore runs
// blocks (chain era, then block time), and every order of a block's pieces
// it allows is a possible order of the chain. It allows some orders the
// chain could not have run, never leaves one out that it could:
//
//   - a block runs its begin-block rows, then its transactions, then its
//     end-block rows; rows of one phase of no transaction run in any order;
//   - each transaction runs whole. Transactions with a stored position keep
//     their order, and every other one, a row of no transaction among the
//     transactions and the rows of a message of no transaction, runs
//     anywhere among them;
//   - inside a transaction its fee runs first. Messages whose rows all carry
//     one stored index keep the order of their indexes and every other
//     message runs anywhere among them. A transaction with two or more rows
//     that name no message besides its fee, or one beside messages, runs
//     every row other than its fee in any order;
//   - inside a message the staking rewards the parser reads in log order
//     (logOrdered) run by their stored row index, the rewards of one coin set
//     (one wallet, validator and trigger, no denom twice) at one place in any
//     order, and a withdraw-address move right after the reward row it
//     names. Every other row of the message runs anywhere among them: the
//     parser writes no other kind of row in the order the chain ran it
//     (tokenized-share rewards sorted by validator, a coin set's rows sorted
//     by denom, commission and burns by map, packets and made-up legs). A
//     message's rows never leave the message: the messages of a transaction
//     run in their stored order. A move that names no reward row runs
//     right after the last reward row of its withdrawal: a reward row of the
//     sending wallet and denom where the run of its rewards back from it
//     sums exactly to the move, with no other of its rows inside, each move
//     of one wallet and denom after a different one. A move no reward row
//     can end runs anywhere in its message;
//   - a message with a row of a contract message (contractWritten) runs all
//     its rows in any order: the parser does not write them in the order the
//     chain ran them.
//
// The rows of one chain event read for two wallets (the two legs of a
// transfer, the two sides of a move) are one leaf. The model says nothing of
// which reward lots a move takes when its rows do not identify them
// (rewardSpans): that is not an order, and MarkOwnTransfers pairs nothing in
// such a block.
func chainOrders(rows []Row) []*orderNode {
	type blockID struct {
		era   int
		at    int64
		chain string
	}
	byBlock := map[blockID][]int{}
	var ids []blockID
	for i, r := range rows {
		id := blockID{eraRank(r.ChainID), r.Time.UnixNano(), r.ChainID}
		if byBlock[id] == nil {
			ids = append(ids, id)
		}
		byBlock[id] = append(byBlock[id], i)
	}
	sort.Slice(ids, func(a, b int) bool {
		x, y := ids[a], ids[b]
		switch {
		case x.era != y.era:
			return x.era < y.era
		case x.at != y.at:
			return x.at < y.at
		}
		return x.chain < y.chain
	})
	out := make([]*orderNode, 0, len(ids))
	for _, id := range ids {
		if n := blockOrder(rows, byBlock[id]); n != nil {
			out = append(out, n)
		}
	}
	return out
}

// blockOrder is the piece of one block's rows (chainOrders).
func blockOrder(rows []Row, idx []int) *orderNode {
	var begin, end, loose []int
	txs := map[string][]int{}
	var hashOrder []string
	msgs := map[uint][]int{}
	var msgOrder []uint
	for _, i := range idx {
		r := rows[i]
		switch {
		case r.TxHash != "":
			h := strings.ToUpper(r.TxHash)
			if txs[h] == nil {
				hashOrder = append(hashOrder, h)
			}
			txs[h] = append(txs[h], i)
		case r.MessageID != 0:
			if msgs[r.MessageID] == nil {
				msgOrder = append(msgOrder, r.MessageID)
			}
			msgs[r.MessageID] = append(msgs[r.MessageID], i)
		default:
			switch rowPhase(r) {
			case execBeginBlock:
				begin = append(begin, i)
			case execEndBlock:
				end = append(end, i)
			default:
				loose = append(loose, i)
			}
		}
	}
	type placed struct {
		seq  uint64
		node *orderNode
	}
	var positioned []placed
	var free []*orderNode
	for _, h := range hashOrder {
		n := txOrder(rows, txs[h])
		seq, ok := uint64(0), false
		for _, i := range txs[h] {
			if rows[i].hasTxSeq {
				seq, ok = rows[i].txSeq, true
				break
			}
		}
		if ok {
			positioned = append(positioned, placed{seq, n})
		} else {
			free = append(free, n)
		}
	}
	sort.SliceStable(positioned, func(a, b int) bool { return positioned[a].seq < positioned[b].seq })
	var groups [][]*orderNode
	for j, p := range positioned {
		if j > 0 && positioned[j-1].seq == p.seq {
			groups[len(groups)-1] = append(groups[len(groups)-1], p.node)
			continue
		}
		groups = append(groups, []*orderNode{p.node})
	}
	for _, id := range msgOrder {
		free = append(free, messageOrder(rows, msgs[id]))
	}
	free = append(free, events(rows, loose)...)
	return chainNode(freeNode(events(rows, begin)), rankedNode(groups, free), freeNode(events(rows, end)))
}

// txOrder is the piece of one transaction's rows (chainOrders).
func txOrder(rows []Row, idx []int) *orderNode {
	var fees, zero, others []int
	msgs := map[uint][]int{}
	var ids []uint
	for _, i := range idx {
		r := rows[i]
		switch {
		case r.MessageID == 0 && r.Category == apiFee:
			fees = append(fees, i)
			continue
		case r.MessageID == 0:
			zero = append(zero, i)
		default:
			if msgs[r.MessageID] == nil {
				ids = append(ids, r.MessageID)
			}
			msgs[r.MessageID] = append(msgs[r.MessageID], i)
		}
		others = append(others, i)
	}
	var rest *orderNode
	switch {
	case len(zero) > 1 || (len(zero) == 1 && len(ids) > 0):
		rest = freeNode(events(rows, others))
	case len(zero) == 1:
		rest = freeNode(events(rows, zero))
	default:
		type placed struct {
			at   int
			node *orderNode
		}
		var indexed []placed
		var free []*orderNode
		for _, id := range ids {
			n := messageOrder(rows, msgs[id])
			if at, ok := messageIndexOf(rows, msgs[id]); ok {
				indexed = append(indexed, placed{at, n})
			} else {
				free = append(free, n)
			}
		}
		sort.SliceStable(indexed, func(a, b int) bool { return indexed[a].at < indexed[b].at })
		var groups [][]*orderNode
		for j, p := range indexed {
			if j > 0 && indexed[j-1].at == p.at {
				groups[len(groups)-1] = append(groups[len(groups)-1], p.node)
				continue
			}
			groups = append(groups, []*orderNode{p.node})
		}
		rest = rankedNode(groups, free)
	}
	return chainNode(freeNode(events(rows, fees)), rest)
}

// messageIndexOf is the stored index of a message's rows, when every row
// carries the same one.
func messageIndexOf(rows []Row, idx []int) (int, bool) {
	for _, i := range idx {
		if !rows[i].hasMessageIndex || rows[i].MessageIndex != rows[idx[0]].MessageIndex {
			return 0, false
		}
	}
	return rows[idx[0]].MessageIndex, len(idx) > 0
}

// execPlace is a row's execution position inside its message, as execKeys
// gives it to a placed row: position, tier, sub index and leg.
func execPlace(r Row) [4]int {
	if r.SubIndex < 0 {
		host, nth := legHost(r.SubIndex)
		return [4]int{host, 0, host, 1 + nth}
	}
	if a, ok := r.moveRewardSub(); ok {
		return [4]int{a, 1, r.SubIndex, 0}
	}
	return [4]int{r.SubIndex, 0, r.SubIndex, 0}
}

func placeBefore(a, b [4]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// contractWritten reports a row of a contract message. The parser writes a
// contract message's rows by kind (sales, swaps, mints, protocol actions,
// NFT transfers), not in the order the contract ran them, and its
// supplement rows after every other row of the top-level message, the later
// inner messages of a MsgExec included (tax/parser.go, wasmEvents), so the
// stored sub indexes of such a message are no execution order. Every row a
// contract message gets is a supplement row (tax.SupplementRow), names its
// contract in its detail, or is a swap, NFT sale or NFT mint.
func contractWritten(r Row) bool {
	if s, _ := tax.SupplementRow(tax.TaxableEvent{Category: r.Category, RewardTrigger: r.RewardTrigger, Detail: r.Detail}); s {
		return true
	}
	switch r.Category {
	case apiSwap, apiNFTSale, apiNFTMint:
		return true
	}
	return detailValue(r.Detail, "contract") != ""
}

// logOrdered reports a reward row the parser writes in the order the chain
// paid it: a staking reward of a withdrawal, delegation, undelegation,
// redelegation, cancelled unbonding or tokenization, which the parser reads
// from the withdraw_rewards events in log order (tax/parser.go,
// delegatorRewardEvents and stakingRewardEvents). Every other row of a
// message (tokenized-share rewards, sorted by validator; redemption rewards
// and settlements; commission, burns and fees paid by map; a coin set's rows,
// sorted by denom; receives, ICA and ICS-721 packets; made-up legs) has no
// stored order the check relies on.
func logOrdered(r Row) bool {
	if r.Category != apiReward || r.Direction != "in" || r.SubIndex < 0 {
		return false
	}
	switch r.RewardTrigger {
	case "claim", "delegate", "undelegate", "redelegate", "cancel_unbonding", "tokenize":
		return true
	}
	return false
}

// messageOrder is the piece of one message's rows (chainOrders).
func messageOrder(rows []Row, idx []int) *orderNode {
	for _, i := range idx {
		if contractWritten(rows[i]) {
			return freeNode(events(rows, idx))
		}
	}
	type keyed struct {
		place [4]int
		node  *orderNode
	}
	var fixed []keyed
	type move struct {
		node    *orderNode
		group   string
		sub     int
		anchors []int
	}
	var moves []move
	var loose, paid []*orderNode
	var named []*orderNode
	// rewards is the place in loose of each reward row with no stored order,
	// by its wallet, denom and sub index: a move that follows it runs right
	// after it, wherever it runs.
	rewards := map[string]int{}
	rewardOf := func(wallet, denom string, sub int) string {
		return wallet + walletKeySep + denom + walletKeySep + strconv.Itoa(sub)
	}
	sender := func(r Row) string {
		if r.Direction == apiOut {
			return rowWalletKey(r)
		}
		return strings.ToLower(strings.TrimSpace(r.From))
	}
	for _, e := range events(rows, idx) {
		r := rows[e.rows[0]]
		_, anchored := r.moveRewardSub()
		switch {
		case r.isRewardMove() && !anchored:
			moves = append(moves, move{node: e, group: sender(r) + walletKeySep + r.Denom, sub: r.SubIndex, anchors: moveAnchors(rows, idx, r, sender(r))})
		case anchored:
			named = append(named, e)
		case logOrdered(r):
			paid = append(paid, e)
		default:
			if r.Category == apiReward && r.Direction == "in" {
				rewards[rewardOf(rowWalletKey(r), r.Denom, r.SubIndex)] = len(loose)
			}
			loose = append(loose, e)
		}
	}
	glued := func(free []*orderNode, wallet, denom string, sub int, m *orderNode) bool {
		j, ok := rewards[rewardOf(wallet, denom, sub)]
		if ok {
			free[j] = chainNode(free[j], m)
		}
		return ok
	}
	for _, e := range named {
		r := rows[e.rows[0]]
		if a, _ := r.moveRewardSub(); !glued(loose, sender(r), r.Denom, a, e) {
			fixed = append(fixed, keyed{execPlace(r), e})
		}
	}
	sort.SliceStable(paid, func(a, b int) bool { return rows[paid[a].rows[0]].SubIndex < rows[paid[b].rows[0]].SubIndex })
	start := 0
	denoms := map[string]bool{}
	for j, e := range paid {
		r := rows[e.rows[0]]
		if j > 0 {
			p := rows[paid[j-1].rows[0]]
			if denoms[r.Denom] || p.To != r.To || p.ValidatorAddress != r.ValidatorAddress || p.RewardTrigger != r.RewardTrigger {
				start, denoms = r.SubIndex, map[string]bool{}
			}
		} else {
			start = r.SubIndex
		}
		denoms[r.Denom] = true
		fixed = append(fixed, keyed{[4]int{start, 0, start, 0}, e})
	}
	build := func(anchor []int) *orderNode {
		all := append([]keyed(nil), fixed...)
		free := append([]*orderNode(nil), loose...)
		for k, m := range moves {
			if anchor[k] < 0 {
				free = append(free, m.node)
				continue
			}
			wallet, denom, _ := strings.Cut(m.group, walletKeySep)
			if !glued(free, wallet, denom, anchor[k], m.node) {
				all = append(all, keyed{[4]int{anchor[k], 1, m.sub, 0}, m.node})
			}
		}
		sort.SliceStable(all, func(a, b int) bool { return placeBefore(all[a].place, all[b].place) })
		var groups [][]*orderNode
		for j, k := range all {
			if j > 0 && all[j-1].place == k.place {
				groups[len(groups)-1] = append(groups[len(groups)-1], k.node)
				continue
			}
			groups = append(groups, []*orderNode{k.node})
		}
		return rankedNode(groups, free)
	}
	var alts []*orderNode
	anchor := make([]int, len(moves))
	used := map[string]bool{}
	tooMany := false
	var place func(k int)
	place = func(k int) {
		if tooMany {
			return
		}
		if k == len(moves) {
			if len(alts) == oracleMaxChoices {
				tooMany = true
				return
			}
			alts = append(alts, build(append([]int(nil), anchor...)))
			return
		}
		m := moves[k]
		if len(m.anchors) == 0 {
			anchor[k] = -1
			place(k + 1)
			return
		}
		for _, a := range m.anchors {
			u := m.group + walletKeySep + strconv.Itoa(a)
			if used[u] {
				continue
			}
			used[u], anchor[k] = true, a
			place(k + 1)
			used[u] = false
		}
	}
	place(0)
	switch {
	case tooMany:
		return &orderNode{tooMany: true}
	case len(alts) == 0:
		for k := range anchor {
			anchor[k] = -1
		}
		return build(anchor)
	case len(alts) == 1:
		return alts[0]
	}
	return &orderNode{alts: alts}
}

// moveAnchors is the sub indexes of the reward rows a move m that names no
// reward row may follow (chainOrders): rewards of the sending wallet and
// m's denom in the message, the run of which back from the row sums
// exactly to m's amount, with no other row of the wallet in the message
// inside it, as rewardSpans finds a named row's run.
func moveAnchors(rows []Row, idx []int, m Row, sender string) []int {
	type reward struct {
		sub    int
		amount decimal.Decimal
	}
	var q []reward
	var others []int
	for _, i := range idx {
		r := rows[i]
		if rowWalletKey(r) != sender {
			continue
		}
		switch {
		case r.Category == apiReward && r.Direction == "in" && r.Denom == m.Denom:
			q = append(q, reward{r.SubIndex, r.Amount})
		case r.Category != apiReward:
			others = append(others, r.SubIndex)
		}
	}
	sort.SliceStable(q, func(a, b int) bool { return q[a].sub < q[b].sub })
	var out []int
	for j := range q {
		if len(out) > 0 && out[len(out)-1] == q[j].sub {
			continue
		}
		sum := decimal.Zero
		for i := j; i >= 0; i-- {
			sum = sum.Add(q[i].amount)
			if sum.LessThan(m.Amount) {
				continue
			}
			inside := false
			for _, s := range others {
				inside = inside || (s >= q[i].sub && s <= q[j].sub)
			}
			if sum.Equal(m.Amount) && m.Amount.IsPositive() && !inside {
				out = append(out, q[j].sub)
			}
			break
		}
	}
	return out
}

// events gives each chain event among the rows its leaf: rows read for
// different wallets of one transaction, message, sub index, category,
// denom, amount, sender and receiver are one event, sending side first.
func events(rows []Row, idx []int) []*orderNode {
	type key struct {
		hash                                  string
		msg                                   uint
		sub                                   int
		denom, amount, from, to, cat, trigger string
	}
	at := map[key][]int{}
	var groups [][]int
	for _, i := range idx {
		r := rows[i]
		k := key{
			strings.ToUpper(r.TxHash), r.MessageID, r.SubIndex, r.Denom, r.Amount.String(),
			strings.ToLower(strings.TrimSpace(r.From)), strings.ToLower(strings.TrimSpace(r.To)), r.Category, r.RewardTrigger,
		}
		joined := false
		for _, g := range at[k] {
			free := true
			for _, j := range groups[g] {
				free = free && rowWalletKey(rows[j]) != rowWalletKey(r)
			}
			if free {
				groups[g] = append(groups[g], i)
				joined = true
				break
			}
		}
		if !joined {
			at[k] = append(at[k], len(groups))
			groups = append(groups, []int{i})
		}
	}
	out := make([]*orderNode, 0, len(groups))
	for _, g := range groups {
		sort.SliceStable(g, func(a, b int) bool { return rows[g[a]].Direction == apiOut && rows[g[b]].Direction != apiOut })
		out = append(out, &orderNode{rows: g})
	}
	return out
}

// pruneNode drops from n the rows live does not keep, and every piece left
// with none, keeping the order of the rest.
func pruneNode(n *orderNode, live func(int) bool) *orderNode {
	switch {
	case n == nil:
		return nil
	case n.tooMany:
		return n
	case len(n.alts) > 0:
		var alts []*orderNode
		for _, a := range n.alts {
			if p := pruneNode(a, live); p != nil {
				alts = append(alts, p)
			}
		}
		switch len(alts) {
		case 0:
			return nil
		case 1:
			return alts[0]
		}
		return &orderNode{alts: alts}
	case len(n.kids) > 0:
		kept := make([]*orderNode, len(n.kids))
		for i, k := range n.kids {
			kept[i] = pruneNode(k, live)
		}
		memo := map[int][]int{}
		var preds func(i int) []int
		preds = func(i int) []int {
			if p, ok := memo[i]; ok {
				return p
			}
			var out []int
			for _, p := range n.after[i] {
				if kept[p] != nil {
					out = append(out, p)
				} else {
					out = append(out, preds(p)...)
				}
			}
			memo[i] = out
			return out
		}
		at := make([]int, len(kept))
		var kids []*orderNode
		for i, k := range kept {
			at[i] = len(kids)
			if k != nil {
				kids = append(kids, k)
			}
		}
		after := make([][]int, 0, len(kids))
		for i, k := range kept {
			if k == nil {
				continue
			}
			seen := map[int]bool{}
			var a []int
			for _, p := range preds(i) {
				if !seen[at[p]] {
					seen[at[p]] = true
					a = append(a, at[p])
				}
			}
			sort.Ints(a)
			after = append(after, a)
		}
		switch len(kids) {
		case 0:
			return nil
		case 1:
			return kids[0]
		}
		return &orderNode{kids: kids, after: after}
	}
	var rows []int
	for _, i := range n.rows {
		if live(i) {
			rows = append(rows, i)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return &orderNode{rows: rows}
}

// lotInert reports whether the fungible lot engines leave a row's lots as
// they are: a row they pass by, a record-only or tagged row, an NFT row.
func lotInert(r Row) bool {
	switch {
	case engineSkips(r):
		return true
	case r.isRewardMove(), r.carryPair() != 0:
		return false
	case r.Category == apiNFTTransfer || r.Category == apiNFTSale || r.Category == apiNFTMint:
		return true
	}
	return !r.isTaxable() || r.UserTag == TagInternalTransfer || r.UserTag == TagProtocolDeposit || r.UserTag == TagSpam
}

// lineText is one row's Form 8949 lines as the report writes them: every
// field of every line (oracleLineFields), in the order the engine wrote
// them, so two lines of one ATOM are not one line of two.
func lineText(lines []Form8949Row) string {
	if len(lines) == 0 {
		return ""
	}
	var b []byte
	for _, l := range lines {
		for _, f := range []string{l.Address, l.Description, l.DateAcquired, l.DateSold, l.Proceeds.String(), l.CostBasis.String(), l.GainLoss.String(), strconv.FormatBool(l.LongTerm), strconv.FormatBool(l.BasisUnknown), strconv.FormatBool(l.ProceedsUnknown), l.ChainID} {
			b = append(b, f...)
			b = append(b, 0)
		}
		b = append(b, '\n')
	}
	return string(b)
}

// takeLines is the lines e wrote for the row it just ran, stamped with the
// row's chain and wallet as the report stamps them, and clears them. It
// clears the row's chain and wallet too: only stamp reads them, and step
// sets them again, so two states that hold the same lots are one state
// (oracleState.key).
func takeLines(e *engine8949) string {
	e.stamp()
	t := lineText(e.out)
	e.out, e.stamped, e.rowChain, e.rowWallet = e.out[:0], 0, "", ""
	return t
}

// noPrice prices nothing.
func noPrice(string) (decimal.Decimal, bool) { return decimal.Zero, false }

// positionText is one open position as the report computes it, every field
// (positionOf), unpriced, and the exact basis it rounds. With any price the
// position's market fields follow from its denom, quantity, quantity of
// unknown basis and exact basis, which the text holds
// (oraclePositionFields).
func positionText(asset, denom string, q []lot) string {
	if len(q) == 0 {
		return ""
	}
	basis := decimal.Zero
	for _, l := range q {
		if !l.basisUnknown {
			basis = basis.Add(l.qty.Mul(l.cost))
		}
	}
	return fmt.Sprintf("%+v|%s", positionOf(asset, denom, q, noPrice), basis)
}

// oracleActual runs the lot engines over rows as a report does: each row's
// Form 8949 lines by oracleID, each queue's position, and the carries the
// engines could not carry whole.
func oracleActual(rows []Row) (lines map[int]string, pos map[string]string, failed map[int]string) {
	e, p := newEngine8949(true), newEnginePositions(true)
	lines = map[int]string{}
	for _, r := range lotOrder(rows, true) {
		e.step(r)
		if t := takeLines(e); t != "" {
			lines[r.oracleID] = t
		}
		p.step(r)
	}
	e.close()
	p.close()
	pos = map[string]string{}
	for k, q := range p.lots {
		if f := positionText(k, p.denoms[k], q); f != "" {
			pos[k] = f
		}
	}
	failed = e.carry.failed
	for k, reason := range p.carry.failed {
		if _, ok := failed[k]; !ok {
			failed[k] = reason
		}
	}
	return lines, pos, failed
}

// unpairCarry clears a row's carry, restoring the person's tag, and marks
// it with reason.
func unpairCarry(r *Row, reason string) {
	if r.OwnTransfer {
		r.UserTag = r.ownTag
	}
	r.OwnTransfer, r.ownPair, r.movePair, r.ownTag, r.OwnTransferUnpaired = false, 0, 0, "", reason
}

// checkCarries is the carry check MarkOwnTransfers runs last; the tests
// swap it to see what the fast refusals alone would pair.
var checkCarries = decideCarries

// reportDay is the UTC day t falls on, as the Unix time of its midnight.
func reportDay(t time.Time) int64 { return utcDay(t).Unix() }

// decideCarries runs the carry check over the carries MarkOwnTransfers
// paired (see above) and unpairs every one it does not keep, in place. It
// decides them one UTC day at a time, in time order: a day's carries are
// judged on the rows up to the end of that day, with the carries of every
// earlier day as already decided, so rows of a later day never change a
// carry, or any figure or mark it gives, of an earlier one. The UTC day is
// the finest period a report or a period close can end on: their dates are
// UTC days (dateParam), and a report reads the rows before its end date, so
// any report holds the rows that decided each carry it shows.
//
// A later block whose order is not given and that takes a carried lot runs
// as every other lot of such a block runs with own transfers off: its
// transactions in the order they were read, and its rows marked
// order_unconfirmed (markOrderUnconfirmed). Only inside one transaction do
// the rows of a carried asset go by their stored facts (txOrdered), which a
// later block's read order cannot change.
func decideCarries(rows []Row) {
	days := map[int64]bool{}
	dayOf := map[int]int64{}
	for _, r := range rows {
		if p := r.carryPair(); p != 0 {
			if d, seen := dayOf[p]; !seen || reportDay(r.Time) > d {
				dayOf[p] = reportDay(r.Time)
			}
		}
	}
	for _, d := range dayOf {
		days[d] = true
	}
	order := make([]int64, 0, len(days))
	for d := range days {
		order = append(order, d)
	}
	sort.Slice(order, func(a, b int) bool { return order[a] < order[b] })
	memo := map[string][]*oracleMemo{}
	for _, day := range order {
		end := time.Unix(day, 0).UTC().AddDate(0, 0, 1)
		var idx []int
		for i := range rows {
			if rows[i].Time.Before(end) {
				idx = append(idx, i)
			}
		}
		sub := make([]Row, len(idx))
		for n, i := range idx {
			sub[n] = rows[i]
		}
		o := newOwnOracle(sub, assetClasses(sub))
		if len(o.pairs) == 0 {
			continue
		}
		if oracleCutters {
			for n, i := range idx {
				o.base[n].oracleID, o.off[n].oracleID = i, i
			}
			o.memo = memo
		}
		o.fixed = map[int]bool{}
		for _, p := range o.pairs {
			if dayOf[p] < day {
				o.fixed[p] = true
			}
		}
		reasons := o.decide()
		for _, i := range idx {
			if reason, ok := reasons[rows[i].carryPair()]; ok && rows[i].carryPair() != 0 {
				unpairCarry(&rows[i], reason)
			}
		}
	}
}

// ownOracle is the carry check over one set of rows.
type ownOracle struct {
	// base is a copy of the rows, each with its oracleID and rewardSpan,
	// and off the same with no carry paired.
	base, off []Row
	// node is each row's lot node: its wallet and asset class.
	node []string
	legs map[int][]int
	// pairs is the carries, in the order of their chain facts.
	pairs         []int
	componentsRun int
	// fixed is the carries an earlier day decided: they stay paired, and
	// only a component that holds an undecided carry is judged.
	fixed map[int]bool
	// memo is where earlier replays of each set of lot nodes ended, over
	// every day decideCarries judges (oracleMemo), by nodeSetKey; nil runs
	// every replay from its first block.
	memo map[string][]*oracleMemo
}

func newOwnOracle(rows []Row, class func(Row) string) *ownOracle {
	o := &ownOracle{legs: map[int][]int{}}
	for i, r := range rows {
		if p := r.carryPair(); p != 0 {
			if len(o.legs[p]) == 0 {
				o.pairs = append(o.pairs, p)
			}
			o.legs[p] = append(o.legs[p], i)
		}
	}
	if len(o.pairs) == 0 {
		return o
	}
	o.base = append([]Row(nil), rows...)
	spans := rewardSpans(o.base)
	o.node = make([]string, len(rows))
	for i := range o.base {
		o.base[i].oracleID, o.base[i].rewardSpan = i, spans[i]
		o.node[i] = rowWalletKey(o.base[i]) + walletKeySep + class(o.base[i])
	}
	o.off = append([]Row(nil), o.base...)
	for i := range o.off {
		if o.off[i].carryPair() != 0 {
			unpairCarry(&o.off[i], "")
		}
	}
	sort.SliceStable(o.pairs, func(a, b int) bool { return o.carryBefore(o.pairs[a], o.pairs[b]) })
	return o
}

// carryBefore orders two carries by the chain facts of their sending legs,
// then of their receiving legs, then by sender and receiver.
func (o *ownOracle) carryBefore(p, q int) bool {
	leg := func(pair int, out bool) Row {
		for _, i := range o.legs[pair] {
			if (o.base[i].Direction == apiOut) == out {
				return o.base[i]
			}
		}
		return o.base[o.legs[pair][0]]
	}
	for _, out := range []bool{true, false} {
		if c := factsOf(leg(p, out)).compare(factsOf(leg(q, out))); c != 0 {
			return c < 0
		}
	}
	a, b := leg(p, true), leg(q, true)
	if x, y := strings.ToLower(a.From)+" "+strings.ToLower(a.To), strings.ToLower(b.From)+" "+strings.ToLower(b.To); x != y {
		return x < y
	}
	return p < q
}

// oracleVerdict is the check's verdict on one component of a carry set.
type oracleVerdict struct {
	pairs []int
	ok    bool
	// failed is the carries the engines could not carry whole.
	failed map[int]string
}

func (v oracleVerdict) reason(p int) string {
	if r := v.failed[p]; r != "" {
		return r
	}
	return ownUnpairedOrderUnconfirmed
}

// decide judges the carries not fixed (see above) and gives each one it
// does not keep its reason.
func (o *ownOracle) decide() map[int]string {
	reasons := map[int]string{}
	kept := map[int]bool{}
	all := map[int]bool{}
	for _, p := range o.pairs {
		all[p] = true
		if o.fixed[p] {
			kept[p] = true
		}
	}
	var retry []oracleVerdict
	for _, v := range o.judge(all, 0) {
		if !v.ok {
			retry = append(retry, v)
			continue
		}
		for _, p := range v.pairs {
			kept[p] = true
		}
	}
	if len(retry) == 0 {
		return reasons
	}
	for _, v := range retry {
		for _, p := range v.pairs {
			if o.fixed[p] {
				continue
			}
			set := map[int]bool{p: true}
			for q := range kept {
				set[q] = true
			}
			if w := o.judge(set, p); len(w) == 1 && w[0].ok {
				kept[p] = true
			} else if len(w) == 1 {
				reasons[p] = w[0].reason(p)
			} else {
				reasons[p] = ownUnpairedOrderUnconfirmed
			}
		}
	}
	for {
		again := false
		for _, v := range o.judge(kept, 0) {
			if v.ok {
				continue
			}
			for _, p := range v.pairs {
				if !o.fixed[p] {
					again = true
					delete(kept, p)
					reasons[p] = v.reason(p)
				}
			}
		}
		if !again {
			return reasons
		}
	}
}

// withCarries is the rows with only the carries of set paired.
func (o *ownOracle) withCarries(set map[int]bool) []Row {
	rows := append([]Row(nil), o.base...)
	for i := range rows {
		if p := rows[i].carryPair(); p != 0 && !set[p] {
			unpairCarry(&rows[i], "")
		}
	}
	return rows
}

// components splits set by the lot nodes its carries join, each with its
// carries in chain-fact order.
func (o *ownOracle) components(set map[int]bool) []struct {
	pairs []int
	nodes map[string]bool
} {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		p, ok := parent[x]
		if !ok || p == x {
			parent[x] = x
			return x
		}
		root := find(p)
		parent[x] = root
		return root
	}
	for _, p := range o.pairs {
		if !set[p] {
			continue
		}
		legs := o.legs[p]
		for _, i := range legs[1:] {
			if a, b := find(o.node[legs[0]]), find(o.node[i]); a != b {
				parent[b] = a
			}
		}
	}
	at := map[string]int{}
	var out []struct {
		pairs []int
		nodes map[string]bool
	}
	for _, p := range o.pairs {
		if !set[p] {
			continue
		}
		root := find(o.node[o.legs[p][0]])
		n, ok := at[root]
		if !ok {
			n = len(out)
			at[root] = n
			out = append(out, struct {
				pairs []int
				nodes map[string]bool
			}{nodes: map[string]bool{}})
		}
		out[n].pairs = append(out[n].pairs, p)
	}
	for x := range parent {
		if n, ok := at[find(x)]; ok {
			out[n].nodes[x] = true
		}
	}
	return out
}

// judge gives the verdict on each component of set that holds a carry not
// fixed, or on only the one that holds carry only when it is not 0.
func (o *ownOracle) judge(set map[int]bool, only int) []oracleVerdict {
	rows := o.withCarries(set)
	lines, pos, failed := oracleActual(rows)
	var offLines map[int]string
	var offPos map[string]string
	var out []oracleVerdict
	for _, c := range o.components(set) {
		if only != 0 && !containsInt(c.pairs, only) {
			continue
		}
		open := false
		for _, p := range c.pairs {
			open = open || !o.fixed[p]
		}
		if !open {
			continue
		}
		v := oracleVerdict{pairs: c.pairs, ok: true, failed: failed}
		for _, p := range c.pairs {
			v.ok = v.ok && failed[p] == ""
		}
		if v.ok {
			if offLines == nil {
				offLines, offPos, _ = oracleActual(o.offRows(rows))
			}
			v.ok, _ = o.replay(rows, c.nodes, lines, pos, offLines, offPos)
		}
		out = append(out, v)
	}
	return out
}

func containsInt(xs []int, x int) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// oracleState is the four lot engines of one replay: Form 8949 and
// positions, with the carries paired (on) and with none (off), and the next
// tie.
type oracleState struct {
	on, off       *engine8949
	onPos, offPos *enginePositions
	seq           int
}

func (s *oracleState) clone() *oracleState {
	return &oracleState{on: s.on.clone(), off: s.off.clone(), onPos: s.onPos.clone(), offPos: s.offPos.clone(), seq: s.seq}
}

// key is one canonical text of the state's every field (oracleKeyFields),
// every tie by its rank among the state's ties, so two states the engines
// cannot tell apart from here on are one. text writes a decimal
// (oracleRun.text).
func (s *oracleState) key(text func(decimal.Decimal) string) string {
	return stateText(text, s.seq, []*engine8949{s.on, s.off}, []*enginePositions{s.onPos, s.offPos}, true)
}

// carriedKey is key of the engines with the carries paired alone, without
// what only the row just run sets (its lines and the row's chain and
// wallet): two states of one key give every later row the same figures
// with the carries paired.
func (s *oracleState) carriedKey(text func(decimal.Decimal) string) string {
	return stateText(text, 0, []*engine8949{s.on}, []*enginePositions{s.onPos}, false)
}

// stateText writes key over the engines given; row says to write what the
// row just run set.
func stateText(text func(decimal.Decimal) string, seq int, lines []*engine8949, positions []*enginePositions, row bool) string {
	k := stateKey{text: text, rank: map[int]int{}}
	var ties []int
	eachTie(lines, positions, func(t lotTie) { ties = append(ties, t.seq) })
	sort.Ints(ties)
	for _, t := range ties {
		if _, ok := k.rank[t]; !ok {
			k.rank[t] = len(k.rank)
		}
	}
	k.int(seq)
	for _, e := range lines {
		k.bool(e.perWallet)
		k.queues(e.lots)
		k.queues(e.nftLots)
		k.carry(e.carry)
		if row {
			k.str(lineText(e.out))
			k.int(e.stamped)
			k.str(e.rowChain)
			k.str(e.rowWallet)
		}
	}
	for _, e := range positions {
		k.bool(e.perWallet)
		k.queues(e.lots)
		names := make([]string, 0, len(e.denoms))
		for n := range e.denoms {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			k.str(n)
			k.str(e.denoms[n])
		}
		k.sep('#')
		k.carry(e.carry)
	}
	return string(k.b)
}

// eachTie calls f with the tie of every lot and waiting leg of s.
func (s *oracleState) eachTie(f func(lotTie)) {
	eachTie([]*engine8949{s.on, s.off}, []*enginePositions{s.onPos, s.offPos}, f)
}

// eachTie calls f with the tie of every lot and waiting leg of the engines.
func eachTie(lines []*engine8949, positions []*enginePositions, f func(lotTie)) {
	queues := func(m map[string][]lot) {
		for _, q := range m {
			for _, l := range q {
				f(l.tie)
			}
		}
	}
	carry := func(c *ownTransferCarry) {
		for _, sent := range c.sent {
			for _, l := range sent.lots {
				f(l.tie)
			}
		}
		for _, r := range c.waiting {
			f(r.tie)
		}
	}
	for _, e := range lines {
		queues(e.lots)
		queues(e.nftLots)
		carry(e.carry)
	}
	for _, e := range positions {
		queues(e.lots)
		carry(e.carry)
	}
}

// stateKey writes oracleState.key.
type stateKey struct {
	b    []byte
	text func(decimal.Decimal) string
	rank map[int]int
}

func (k *stateKey) sep(c byte) { k.b = append(k.b, c) }

func (k *stateKey) str(s string) {
	k.b = append(k.b, s...)
	k.b = append(k.b, 0)
}

func (k *stateKey) int(n int) {
	k.b = strconv.AppendInt(k.b, int64(n), 10)
	k.b = append(k.b, ',')
}

func (k *stateKey) bool(v bool) {
	k.b = strconv.AppendBool(k.b, v)
	k.b = append(k.b, ',')
}

func (k *stateKey) tie(t lotTie) {
	k.int(t.unit)
	k.int(k.rank[t.seq])
}

func (k *stateKey) lot(l lot) {
	k.str(k.text(l.qty))
	k.str(k.text(l.cost))
	k.b = strconv.AppendInt(k.b, l.date.UnixNano(), 10)
	k.sep(',')
	k.bool(l.manual)
	k.bool(l.basisUnknown)
	k.bool(l.userPriced)
	k.int(int(l.msgID))
	k.str(l.rewardWallet)
	k.int(l.rewardSub)
	k.str(l.denom)
	k.tie(l.tie)
	k.bool(l.carried)
	k.sep(';')
}

// queues writes every queue that holds a lot: an empty queue and none are
// the same to the engines.
func (k *stateKey) queues(m map[string][]lot) {
	names := make([]string, 0, len(m))
	for n, q := range m {
		if len(q) > 0 {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		k.str(n)
		k.sep('{')
		for _, l := range m[n] {
			k.lot(l)
		}
		k.sep('}')
	}
	k.sep('#')
}

// carry writes a carry's marks, the lots sent and the legs waiting. A
// waiting leg is its row, which oracleID names, with its tie.
func (k *stateKey) carry(c *ownTransferCarry) {
	pairs := func(n int, each func(func(int))) []int {
		out := make([]int, 0, n)
		each(func(p int) { out = append(out, p) })
		sort.Ints(out)
		return out
	}
	for _, p := range pairs(len(c.failed), func(f func(int)) {
		for p := range c.failed {
			f(p)
		}
	}) {
		k.int(p)
		k.str(c.failed[p])
	}
	k.sep('<')
	for _, p := range pairs(len(c.sent), func(f func(int)) {
		for p := range c.sent {
			f(p)
		}
	}) {
		sent := c.sent[p]
		k.int(p)
		for _, l := range sent.lots {
			k.lot(l)
		}
		k.str(k.text(sent.short))
		k.str(sent.from)
	}
	k.sep('>')
	for _, p := range pairs(len(c.waiting), func(f func(int)) {
		for p := range c.waiting {
			f(p)
		}
	}) {
		k.int(p)
		k.int(c.waiting[p].oracleID)
		k.tie(c.waiting[p].tie)
	}
	k.str(c.block.chain)
	k.b = strconv.AppendInt(k.b, c.block.at.UnixNano(), 10)
	k.sep('#')
}

// oracleRun is one replay of a component's rows under the order model.
type oracleRun struct {
	on, off      []Row
	steps, limit int
	failed, trip bool
	texts        map[decimal.Decimal]string
	// seen is each row's figures, by oracleID, over every order run so far.
	seen map[int]*oracleSeen
}

// oracleSeen is what one row's or queue's figures were over the orders run:
// those of the first order, whether another order gave others (varies), and
// whether every order gave the same with the carries paired as with none
// (same).
type oracleSeen struct {
	text         string
	varies, same bool
}

// see records one order's figures on and off and reports whether they still
// leave the row or queue judged alike: the same figures in every order, or
// in every order the same with the carries paired as with none.
func see(seen map[int]*oracleSeen, id int, on, off string) bool {
	v := seen[id]
	if v == nil {
		v = &oracleSeen{text: on, same: true}
		seen[id] = v
	}
	v.varies = v.varies || v.text != on
	v.same = v.same && on == off
	return !v.varies || v.same
}

// stop ends the replay at bound kind.
func (o *oracleRun) stop(kind int) {
	o.failed, o.trip = true, true
	oracleStats.by[kind].Add(1)
}

// step runs row i in s and checks its Form 8949 figures.
func (o *oracleRun) step(s *oracleState, i int) bool {
	if o.steps++; o.steps > o.limit {
		o.stop(tripSteps)
		return false
	}
	on, off := o.on[i], o.off[i]
	on.tie, off.tie = lotTie{seq: s.seq}, lotTie{seq: s.seq}
	s.seq++
	s.on.step(on)
	s.onPos.step(on)
	s.off.step(off)
	s.offPos.step(off)
	if !see(o.seen, on.oracleID, takeLines(s.on), takeLines(s.off)) {
		o.failed = true
		return false
	}
	return true
}

// text is d.String(), kept for the replay: a Decimal never changes and
// lots copied between states share theirs, so most are written once.
func (o *oracleRun) text(d decimal.Decimal) string {
	if t, ok := o.texts[d]; ok {
		return t
	}
	if o.texts == nil {
		o.texts = map[decimal.Decimal]string{}
	}
	t := d.String()
	o.texts[d] = t
	return t
}

// dedup merges equal states.
func (o *oracleRun) dedup(states []*oracleState) []*oracleState {
	if len(states) > 1 {
		seen := map[string]bool{}
		out := states[:0]
		for _, s := range states {
			if k := s.key(o.text); !seen[k] {
				seen[k] = true
				out = append(out, s)
			}
		}
		states = out
	}
	if len(states) > oracleMaxStates {
		o.stop(tripStates)
	}
	return states
}

// run replays piece n from each of the states in. It owns in when owned,
// and leaves it as it is otherwise.
func (o *oracleRun) run(n *orderNode, in []*oracleState, owned bool) []*oracleState {
	if o.failed {
		return nil
	}
	switch {
	case n.tooMany:
		o.stop(tripChoices)
		return nil
	case len(n.alts) > 0:
		var out []*oracleState
		for j, a := range n.alts {
			out = append(out, o.run(a, in, owned && j == len(n.alts)-1)...)
			if o.failed {
				return nil
			}
		}
		return o.dedup(out)
	case len(n.kids) > 0:
		return o.poset(n, in, owned)
	}
	states := in
	if !owned {
		states = make([]*oracleState, len(in))
		for j, s := range in {
			states[j] = s.clone()
		}
	}
	for _, s := range states {
		for _, i := range n.rows {
			if !o.step(s, i) {
				return nil
			}
		}
	}
	return states
}

// poset replays n's kids in every order n allows, keeping the states after
// each downset of kids.
func (o *oracleRun) poset(n *orderNode, in []*oracleState, owned bool) []*oracleState {
	if n.isChain() {
		cur, own := in, owned
		for _, k := range n.kids {
			if cur = o.run(k, cur, own); o.failed {
				return nil
			}
			own = true
		}
		return cur
	}
	k := len(n.kids)
	words := (k + 63) / 64
	keyOf := func(m []uint64) string {
		b := make([]byte, 0, 8*len(m))
		for _, w := range m {
			b = strconv.AppendUint(b, w, 36)
			b = append(b, '.')
		}
		return string(b)
	}
	has := func(m []uint64, j int) bool { return m[j/64]&(1<<(j%64)) != 0 }
	type entry struct {
		mask   []uint64
		states []*oracleState
		owned  bool
	}
	level := []*entry{{mask: make([]uint64, words), states: in, owned: owned}}
	downsets := 1
	for size := 0; size < k; size++ {
		next := map[string]*entry{}
		var order []*entry
		for _, e := range level {
			var add []int
			for j := 0; j < k; j++ {
				if has(e.mask, j) {
					continue
				}
				ready := true
				for _, p := range n.after[j] {
					ready = ready && has(e.mask, p)
				}
				if ready {
					add = append(add, j)
				}
			}
			for x, j := range add {
				res := o.run(n.kids[j], e.states, e.owned && x == len(add)-1)
				if o.failed {
					return nil
				}
				m := append([]uint64(nil), e.mask...)
				m[j/64] |= 1 << (j % 64)
				key := keyOf(m)
				ne := next[key]
				if ne == nil {
					if downsets++; downsets > oracleMaxDownsets {
						o.stop(tripDownsets)
						return nil
					}
					ne = &entry{mask: m, owned: true}
					next[key] = ne
					order = append(order, ne)
				}
				ne.states = append(ne.states, res...)
			}
		}
		for _, ne := range order {
			if ne.states = o.dedup(ne.states); o.failed {
				return nil
			}
		}
		level = order
	}
	if len(level) != 1 {
		o.failed = true
		return nil
	}
	return level[0].states
}

// offRows is the rows with no carry paired, each row of a transaction in
// the place the same row takes with the carries of rows paired
// (livePicks), so the report's figures from the two differ only by the
// carries.
func (o *ownOracle) offRows(rows []Row) []Row {
	off := append([]Row(nil), o.off...)
	for i, picked := range lotPicks(rows) {
		off[i].txFacts = picked
	}
	return off
}

// oracleCutters says replays start from the memo (oracleMemo) and cut at
// every block after which all orders have reached one state: what follows
// runs from that state alone, so the replay remembers it (a later day's
// replay starts there) and counts the steps bound from it, the rows before
// it out of the bound. Off, every replay runs from its first block and
// counts every step, as the check did before; the verdicts are the same
// either way wherever no bound stopped the replay without them, which a
// test holds.
var oracleCutters = true

// oracleMemos is how many replay ends the memo keeps for one set of lot
// nodes.
const oracleMemos = 4

// oracleMemo is where one replay ended before it closed its engines: the
// blocks it ran, each by its text (nodeText), its rows by oracleID, with the
// carries paired (on) and with none (off), and the states, the figures seen
// and the steps after them. A replay's states, figures and steps after a run
// of blocks are a function of those blocks, their rows and the states it
// started from, so a later replay of the same lot nodes whose first blocks
// are these, with the same rows, would reach exactly these at the end of
// them, and starts there instead. decideCarries judges each day on every row
// up to its end, so each day's replay of a component runs the blocks of the
// days before it again: the memo runs only the new ones.
type oracleMemo struct {
	blocks  []string
	on, off map[int]Row
	states  []*oracleState
	seen    map[int]*oracleSeen
	steps   int
}

// nodeSetKey names a set of lot nodes.
func nodeSetKey(nodes map[string]bool) string {
	names := make([]string, 0, len(nodes))
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, "\x00")
}

// nodeText is the whole of piece n, its rows by oracleID, so two pieces of
// one text run the same rows under the same orders.
func nodeText(n *orderNode, rows []Row) string {
	var b []byte
	var write func(n *orderNode)
	write = func(n *orderNode) {
		switch {
		case n.tooMany:
			b = append(b, 'T')
		case len(n.alts) > 0:
			b = append(b, 'a', '{')
			for _, a := range n.alts {
				write(a)
			}
			b = append(b, '}')
		case len(n.kids) > 0:
			b = append(b, 'k', '{')
			for j, k := range n.kids {
				write(k)
				b = append(b, '<')
				for _, p := range n.after[j] {
					b = strconv.AppendInt(b, int64(p), 10)
					b = append(b, ',')
				}
				b = append(b, '>')
			}
			b = append(b, '}')
		default:
			b = append(b, 'r', '{')
			for _, i := range n.rows {
				b = strconv.AppendInt(b, int64(rows[i].oracleID), 10)
				b = append(b, ',')
			}
			b = append(b, '}')
		}
	}
	write(n)
	return string(b)
}

// nodeRows calls f with each row of piece n.
func nodeRows(n *orderNode, f func(int)) {
	for _, i := range n.rows {
		f(i)
	}
	for _, k := range n.kids {
		nodeRows(k, f)
	}
	for _, a := range n.alts {
		nodeRows(a, f)
	}
}

// resume is the memo of key that the most of blocks, of texts, start with,
// with the same rows (r.on and r.off), or nil.
func (o *ownOracle) resume(key string, texts []string, blocks []*orderNode, r *oracleRun) *oracleMemo {
	var best *oracleMemo
	for _, m := range o.memo[key] {
		if len(m.blocks) > len(texts) || best != nil && len(m.blocks) <= len(best.blocks) {
			continue
		}
		same := true
		for j := range m.blocks {
			same = same && m.blocks[j] == texts[j]
		}
		for j := 0; same && j < len(m.blocks); j++ {
			nodeRows(blocks[j], func(i int) {
				id := r.on[i].oracleID
				same = same && reflect.DeepEqual(m.on[id], r.on[i]) && reflect.DeepEqual(m.off[id], r.off[i])
			})
		}
		if same {
			best = m
		}
	}
	return best
}

// snapshot is the memo entry of replay r after blocks, of texts, with
// states and steps as they were then: it shares nothing with r. A row runs
// only in its own block, so its figures seen (r.seen) are final once its
// block has run, and those of the rows of blocks are as they were then.
func snapshot(texts []string, blocks []*orderNode, r *oracleRun, states []*oracleState, steps int) *oracleMemo {
	m := &oracleMemo{blocks: texts, on: map[int]Row{}, off: map[int]Row{}, seen: map[int]*oracleSeen{}, steps: steps}
	for _, b := range blocks {
		nodeRows(b, func(i int) {
			id := r.on[i].oracleID
			m.on[id], m.off[id] = r.on[i], r.off[i]
			if v := r.seen[id]; v != nil {
				c := *v
				m.seen[id] = &c
			}
		})
	}
	for _, s := range states {
		m.states = append(m.states, s.clone())
	}
	return m
}

// remember adds m to the memo of key.
func (o *ownOracle) remember(key string, m *oracleMemo) {
	ms := append(o.memo[key], m)
	if len(ms) > oracleMemos {
		ms = ms[len(ms)-oracleMemos:]
	}
	o.memo[key] = ms
}

// replay judges one component: the rows of its lot nodes, replayed under
// every order chainOrders allows, with the carries paired in rows and with
// none (o.off). The verdict is a function of those outcomes alone: every row
// gives the same Form 8949 figures in every order, or in every order the
// same with the carries paired as with none, and so does every queue's
// position; and every order ends in one state of the engines with the
// carries paired (carriedKey), so no later row's figures depend on which
// order ran. The report's own figures, lines and pos with the carries and
// offLines and offPos with none (offRows), must then be those figures, or
// the same with the carries as with none where every order gives them so:
// a report whose read order is not one the model allows (the ranked order
// of a block whose order is not given) and whose figures that breaks is
// refused and counted (oracleStats.outside). trip says a bound stopped it.
func (o *ownOracle) replay(rows []Row, nodes map[string]bool, lines map[int]string, pos map[string]string, offLines map[int]string, offPos map[string]string) (ok, trip bool) {
	oracleStats.replays.Add(1)
	o.componentsRun++
	r := &oracleRun{seen: map[int]*oracleSeen{}}
	keys := map[string]bool{}
	for i := range rows {
		if nodes[o.node[i]] {
			r.on, r.off = append(r.on, rows[i]), append(r.off, o.off[i])
			keys[strings.ToLower(rows[i].wallet)+walletKeySep+positionAsset(rows[i])] = true
		}
	}
	r.limit = len(r.on) + oracleMaxSteps
	live := func(i int) bool { return !lotInert(r.on[i]) || !lotInert(r.off[i]) }
	states := []*oracleState{{on: newEngine8949(true), off: newEngine8949(true), onPos: newEnginePositions(true), offPos: newEnginePositions(true)}}
	var blocks []*orderNode
	for _, b := range chainOrders(r.on) {
		if b = pruneNode(b, live); b != nil {
			blocks = append(blocks, b)
		}
	}
	key, from := "", 0
	var texts []string
	if oracleCutters && o.memo != nil {
		key = nodeSetKey(nodes)
		texts = make([]string, len(blocks))
		for j, b := range blocks {
			texts[j] = nodeText(b, r.on)
		}
		if m := o.resume(key, texts, blocks, r); m != nil {
			states = make([]*oracleState, len(m.states))
			for j, s := range m.states {
				states[j] = s.clone()
			}
			for id, v := range m.seen {
				c := *v
				r.seen[id] = &c
			}
			r.steps, from = m.steps, len(m.blocks)
			oracleStats.resumed.Add(1)
		}
	}
	converged, convergedSteps := 0, 0
	var one *oracleState
	for j := from; j < len(blocks); j++ {
		if states = r.run(blocks[j], states, true); r.failed {
			break
		}
		if oracleCutters && len(states) == 1 {
			r.steps = 0
			if key != "" && j+1 < len(blocks) {
				converged, convergedSteps, one = j+1, r.steps, states[0].clone()
			}
		}
	}
	if one != nil {
		o.remember(key, snapshot(texts[:converged], blocks[:converged], r, []*oracleState{one}, convergedSteps))
	}
	if key != "" && !r.failed && from < len(blocks) {
		o.remember(key, snapshot(texts, blocks, r, states, r.steps))
	}
	if r.failed {
		if r.trip {
			oracleStats.trips.Add(1)
		}
		return false, r.trip
	}
	end := ""
	for n, s := range states {
		if k := s.carriedKey(r.text); n == 0 {
			end = k
		} else if k != end {
			return false, false
		}
	}
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	held := map[int]*oracleSeen{}
	for _, s := range states {
		s.on.close()
		s.off.close()
		s.onPos.close()
		s.offPos.close()
		if len(s.on.carry.failed) > 0 || len(s.onPos.carry.failed) > 0 {
			return false, false
		}
		for n, k := range names {
			if !see(held, n, positionText(k, s.onPos.denoms[k], s.onPos.lots[k]), positionText(k, s.offPos.denoms[k], s.offPos.lots[k])) {
				return false, false
			}
		}
	}
	reported := func(v *oracleSeen, on, off string) bool {
		return !v.varies && on == v.text || v.same && on == off
	}
	for id, v := range r.seen {
		if !reported(v, lines[id], offLines[id]) {
			oracleStats.outside.Add(1)
			return false, false
		}
	}
	for n, k := range names {
		if v := held[n]; v != nil && !reported(v, pos[k], offPos[k]) {
			oracleStats.outside.Add(1)
			return false, false
		}
	}
	return true, false
}
