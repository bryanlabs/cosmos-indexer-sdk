package taxapi

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// The carry rule decides which carries MarkOwnTransfers keeps. A carry is an
// own transfer or a withdraw-address move whose lots go from one wallet of a
// report to another. There is no search over orders. MarkOwnTransfers first
// refuses the carries whose legs sit where the stored facts give no order
// (orderScopes, a block with a reward move of the class), then
// keepCarries keeps a carry only when both of these hold:
//
//  1. Its component holds no own transfer or reward move left unpaired, and
//     the component's order is fixed by the chain data. A lot node is a
//     wallet and an asset class (assetClasses). Every own transfer and
//     reward move MarkOwnTransfers reads between two wallets of the set
//     (ownSeen), kept or not, joins the lot nodes of its two legs, and a
//     carry's component is every lot node they join to its legs,
//     transitively, over the whole history: a transfer between A and B and
//     one between B and C make one component of A, B and C. A component is
//     kept or refused whole, so a component holding one transfer or move
//     that is refused for any reason refuses all of its carries, marked
//     order_unconfirmed. The component's order is fixed when, in every
//     block, the rows of its lot nodes that move a lot (every row lotInert
//     does not pass) have exactly one order the order model of the complete
//     history allows, pruned to them (chainOrders, pruneNode, singleOrder):
//     a row of another wallet or asset can take a message's order away.
//     When any block of a component allows two orders, every
//     carry of the component is unpaired and marked order_unconfirmed. The
//     report must also run the component to the figures of that one order
//     (sameAsChain): the joint calculation orders each wallet's rows as its
//     own report does and merges wallets by facts and lot ties, which can
//     differ from the chain's one order, for instance when a transaction
//     with no stored position in another asset puts a block's rows in read
//     order. Where the Form 8949 lines of any row, or the lots any queue
//     holds at the end, differ from those of the chain's order, every carry
//     of the component is unpaired and marked order_unconfirmed.
//  2. The lot engines carry it whole (ownTransferCarry.failed). A carry they
//     cannot carry whole is unpaired with that reason.
//
// The two steps repeat until nothing changes, since an unpaired carry can
// split a component. Unpairing only ever removes carries, and a block whose
// rows have one order keeps one order when rows are dropped from it, so the
// repeat ends.
//
// When in doubt a carry is unpaired. An unpaired carry's rows run exactly as
// with own transfers off. The joint calculation orders each wallet's rows as
// its own report does (jointWallets) and moves none of them for a carry, so
// a wallet with no carry, every row of a wallet before its first carry,
// every row of a lot node whose component keeps no carry, and every leg of
// a transfer or move not paired, wherever it lies, gets the figures of its
// own report. offMismatchWallets checks this on every call, cheaply, and
// unpairs every carry of a wallet where it fails. It is an assertion: no
// test history has ever made it fire.
//
// # What counts as an order not fixed by the chain data
//
// This definition is the whole safety argument. Blocks run in the order of
// their chain era and block time (chainOrders), which is a chain fact.
// chainOrders lists more than one order in these cases, and in no other:
//
//   - Blocks of two chains of one era at one block time. Nothing on chain
//     orders them, so they run in either order.
//   - Unpositioned blocks. The transactions of a block keep their order only
//     when each one has a stored position in the block (hasTxSeq). A
//     transaction with no stored position, or two with the same position,
//     run anywhere among the others. Rows of no transaction run anywhere
//     among the transactions, and the begin-block and end-block rows of one
//     phase run in any order among themselves, but for the withdrawals of the
//     Gaia v11 upgrade, whose order their pool, message and attempt give
//     (beginBlockOrder).
//   - Same-time rows across wallets. Rows of every wallet of a component at
//     one block time and chain are one block, whichever wallet read them.
//     Their order against each other is fixed only by the stored positions
//     and indexes above and below, never by the wallet or by the order the
//     rows were read in.
//   - Messages without stored order. Inside a transaction the fee runs
//     first and messages run by their stored message index. A message with
//     no stored index, or rows of one message that carry different indexes,
//     run anywhere among the others. A transaction with two or more non-fee
//     rows that name no message, or one beside named messages, runs every
//     non-fee row in any order.
//   - Rows of one message that the parser emits sorted or grouped. Inside a
//     message only the staking reward rows the parser reads in log order
//     (logOrdered) are placed, by their stored row index. The rewards of one
//     coin set (one wallet, validator and trigger, no denom twice) take one
//     place in any order among themselves, because the parser sorts a coin
//     set by denom. A withdraw-address move runs right after the reward row
//     it names when the sending wallet's rows confirm it (anchorConfirmed),
//     or after a reward row its amount can end (moveAnchors). Two or more
//     such reward rows give one alternative order each. Moves that follow
//     one reward row run in any order among themselves, since the parser
//     writes them by denom. A move that names a row its sender's rows do not
//     confirm (an outside delegator's, or one paying several reward groups
//     with other rows between) is free. Every other row of a message is
//     free: it runs anywhere in its message.
//   - Same-message free rows. Rows of a contract message (contractWritten)
//     run in any order, since the parser writes them by kind, not in the
//     order the contract ran.
//
// A message with more alternatives than oracleMaxChoices, and a block time
// with more rows than oracleMaxBlockRows, is treated as not fixed. Any row
// the list above does not place counts as unordered. The parser sources and
// how each is classed are in the design notes for this rule (rounds 16 and
// 17); in short, only the rewards of
// delegatorRewardEvents and stakingRewardEvents (tax/parser.go) are placed,
// the moves of withdrawAddressEvents only after a confirmed reward and not
// among themselves, and every other source is free.
//
// Two rows of one chain event read for two wallets (the two legs of a
// transfer, the two sides of a move) are one leaf and run together. Which
// reward lots a move takes when its rows do not identify them
// (rewardSpans) is not an order. orderGroups marks such a block, and
// MarkOwnTransfers pairs nothing there.
//
// A carry's verdict depends on the whole history of its component. So a
// report that ends later, with rows an earlier report did not hold, can
// refuse a carry the earlier report kept.

// oracleMaxChoices is how many placings of one message's moves the order
// model lists before it calls the message not fixed (messageOrder).
const oracleMaxChoices = 64

// oracleMaxBlockRows is the most rows at one block time the order model is
// built for (componentOrders). A component with a row at a block time
// holding more is not fixed, so its carries are refused: this bounds the
// model's memory and time.
const oracleMaxBlockRows = 20000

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

// chainOrders is the order model of the carry rule: the one definition of
// the orders of execution the chain allows for rows, used by the rule and
// by its tests. It gives one piece per block time, in the order execBefore
// runs blocks (chain era, then block time), and every order of a piece it
// allows is a possible order of the chain. It allows some orders the chain
// could not have run, never leaves one out that it could:
//
//   - blocks of two chains of one era at one block time run in either
//     order: no chain fact orders them;
//   - a block runs its begin-block rows, then its transactions, then its
//     end-block rows; rows of one phase of no transaction run in any order,
//     but for the Gaia v11 upgrade's withdrawals (beginBlockOrder);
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
//     names, when the sending wallet's rows confirm it (anchorConfirmed).
//     Moves that follow one reward row run in any order among themselves:
//     the parser writes them by denom. Every other row of the message runs
//     anywhere among them: the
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
// such a block. The model of a part of the rows is the model of all of them
// pruned to that part (pruneNode), never the model of the part alone: a row
// outside the part can take a message's order away (contractWritten).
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
	for k := 0; k < len(ids); {
		var same []*orderNode
		j := k
		for ; j < len(ids) && ids[j].era == ids[k].era && ids[j].at == ids[k].at; j++ {
			same = append(same, blockOrder(rows, byBlock[ids[j]]))
		}
		if n := freeNode(same); n != nil {
			out = append(out, n)
		}
		k = j
	}
	return out
}

// blockTime is the piece of chainOrders a row runs in: its chain era and
// block time.
type blockTime struct {
	era int
	at  int64
}

func blockTimeOf(r Row) blockTime { return blockTime{eraRank(r.ChainID), r.Time.UnixNano()} }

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
	return chainNode(beginBlockOrder(rows, begin), rankedNode(groups, free), freeNode(events(rows, end)))
}

// beginBlockOrder is the piece of a block's begin-block rows (chainOrders).
// The withdrawals of the Gaia v11 upgrade keep the order the liquidity module
// paid them in: every pool's first batch by pool, then the batches of its
// second attempt, each by message. The rows of one withdrawal are one payment
// and run in any order, and every other row runs anywhere among them.
func beginBlockOrder(rows []Row, idx []int) *orderNode {
	type placed struct {
		place [4]int
		node  *orderNode
	}
	var paid []placed
	var free []*orderNode
	for _, e := range events(rows, idx) {
		if place, ok := forcedWithdrawalPlace(rows[e.rows[0]]); ok {
			paid = append(paid, placed{place, e})
		} else {
			free = append(free, e)
		}
	}
	sort.SliceStable(paid, func(a, b int) bool { return placeBefore(paid[a].place, paid[b].place) })
	var groups [][]*orderNode
	for j, p := range paid {
		if j > 0 && paid[j-1].place == p.place {
			groups[len(groups)-1] = append(groups[len(groups)-1], p.node)
			continue
		}
		groups = append(groups, []*orderNode{p.node})
	}
	return rankedNode(groups, free)
}

// forcedWithdrawalPlace is where among the upgrade's withdrawals r's ran:
// attempt, pool and message.
func forcedWithdrawalPlace(r Row) (place [4]int, ok bool) {
	if r.RewardTrigger != tax.TriggerGravityDEXForcedWithdraw {
		return place, false
	}
	for i, key := range []string{tax.AttributeAttempt, "pool_id", attrMsgIndex} {
		v := detailValue(r.Detail, key)
		if key == tax.AttributeAttempt && v == "" {
			v = "1"
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return place, false
		}
		place[i] = n
	}
	return place, true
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
			moves = append(moves, move{node: e, group: sender(r) + walletKeySep + r.Denom, anchors: moveAnchors(rows, idx, r, sender(r))})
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
	// glue is the moves that follow each reward row of loose, by its place
	// there: they run right after it, in any order among themselves. A
	// move placed after a placed reward row has the place of its reward
	// and the moves' tier, so moves after one reward run in any order too.
	glue := map[int][]*orderNode{}
	for _, e := range named {
		r := rows[e.rows[0]]
		a, _ := r.moveRewardSub()
		if !anchorConfirmed(rows, idx, r, sender(r), a) {
			loose = append(loose, e)
			continue
		}
		if j, ok := rewards[rewardOf(sender(r), r.Denom, a)]; ok {
			glue[j] = append(glue[j], e)
			continue
		}
		fixed = append(fixed, keyed{[4]int{a, 1, 0, 0}, e})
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
		after := map[int][]*orderNode{}
		for j, ms := range glue {
			after[j] = append([]*orderNode(nil), ms...)
		}
		for k, m := range moves {
			if anchor[k] < 0 {
				free = append(free, m.node)
				continue
			}
			wallet, denom, _ := strings.Cut(m.group, walletKeySep)
			if j, ok := rewards[rewardOf(wallet, denom, anchor[k])]; ok {
				after[j] = append(after[j], m.node)
				continue
			}
			all = append(all, keyed{[4]int{anchor[k], 1, 0, 0}, m.node})
		}
		for j, ms := range after {
			free[j] = chainNode(free[j], freeNode(ms))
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
		return &orderNode{tooMany: true, rows: append([]int(nil), idx...)}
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

// anchorConfirmed reports whether the sending wallet's rows of a message
// confirm that a withdraw-address move m runs right after the reward row a
// it names: the run of the sender's rewards of m's denom back from a sums
// exactly to m's amount, with no other row of the sender in the message
// inside it, as moveAnchors asks of a move that names no row. The parser
// names the last reward row of the whole withdrawal and books one move per
// denom for it; when the withdrawal paid several reward groups with other
// rows of the sender between them, or the sender's rows are not read, that
// place is the parser's, not the chain's, and the move runs anywhere in its
// message.
func anchorConfirmed(rows []Row, idx []int, m Row, sender string, a int) bool {
	if !m.Amount.IsPositive() {
		return false
	}
	var q []int
	amount := map[int]decimal.Decimal{}
	var others []int
	for _, i := range idx {
		r := rows[i]
		if rowWalletKey(r) != sender {
			continue
		}
		switch {
		case r.Category == apiReward && r.Direction == "in":
			if r.Denom == m.Denom && r.SubIndex <= a {
				if _, seen := amount[r.SubIndex]; !seen {
					q = append(q, r.SubIndex)
				}
				amount[r.SubIndex] = amount[r.SubIndex].Add(r.Amount)
			}
		default:
			others = append(others, r.SubIndex)
		}
	}
	sort.Ints(q)
	sum := decimal.Zero
	for k := len(q) - 1; k >= 0; k-- {
		sum = sum.Add(amount[q[k]])
		if sum.LessThan(m.Amount) {
			continue
		}
		if !sum.Equal(m.Amount) {
			return false
		}
		for _, s := range others {
			if s >= q[k] && s <= a {
				return false
			}
		}
		return true
	}
	return false
}

// events gives each chain event among the rows its leaf: rows read for
// different wallets of one transaction, message, sub index, category,
// denom, amount, sender and receiver are one event, sending side first. The
// two sides of an NFT sale hold what each paid or received, so their amounts
// can differ.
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
		if isNFTTrade(r.Category) {
			k.denom, k.amount = "", ""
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
		for _, i := range n.rows {
			if live(i) {
				return n
			}
		}
		return nil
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
		at := make([]int, len(kept))
		var kids []*orderNode
		for i, k := range kept {
			at[i] = len(kids)
			if k != nil {
				kids = append(kids, k)
			}
		}
		memo := make([][]int, len(kept))
		done := make([]bool, len(kept))
		mark := make([]int, len(kids))
		stamp := 0
		var preds func(i int) []int
		preds = func(i int) []int {
			if done[i] {
				return memo[i]
			}
			if i > 0 && sameSlice(n.after[i], n.after[i-1]) {
				memo[i], done[i] = preds(i-1), true
				return memo[i]
			}
			for _, p := range n.after[i] {
				if kept[p] == nil {
					preds(p)
				}
			}
			stamp++
			var out []int
			add := func(q int) {
				if mark[q] != stamp {
					mark[q] = stamp
					out = append(out, q)
				}
			}
			for _, p := range n.after[i] {
				if kept[p] != nil {
					add(at[p])
					continue
				}
				for _, q := range memo[p] {
					add(q)
				}
			}
			sort.Ints(out)
			memo[i], done[i] = out, true
			return out
		}
		after := make([][]int, 0, len(kids))
		for i, k := range kept {
			if k != nil {
				after = append(after, preds(i))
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
// they are: a row they pass by, a record-only or tagged row, an NFT row that
// moved none of the wallet's coins.
func lotInert(r Row) bool {
	switch {
	case engineSkips(r):
		return true
	case r.isRewardMove(), r.carryPair() != 0:
		return false
	case r.Category == apiNFTTransfer, isNFTTrade(r.Category) && nftCoinDirection(r) == "":
		return true
	}
	return (!r.isTaxable() && r.Category != genesisAllocation) || r.UserTag == TagInternalTransfer || r.UserTag == TagProtocolDeposit || r.UserTag == TagSpam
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
		if l.LotMethod != "" {
			b = append(b, l.LotMethod...)
			b = append(b, 0)
		}
		if l.SlashLoss {
			b = append(b, apiSlashLoss...)
			b = append(b, 0)
		}
		if g := l.Gift; g != nil {
			for _, f := range []string{TagGift, g.TxHash, g.To, g.Asset, g.Amount} {
				b = append(b, f...)
				b = append(b, 0)
			}
		}
		b = append(b, '\n')
	}
	return string(b)
}

// takeLines is the lines e wrote for the row it just ran, stamped with the
// row's chain and wallet as the report stamps them, and clears them. It
// clears the row's chain and wallet too: only stamp reads them, and step
// sets them again.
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
func oracleActual(rows []Row, sel lotSelection) (lines map[int]string, pos map[string]string, failed map[int]string) {
	e, p := newEngine8949(true), newEnginePositions(true)
	e.sel, p.sel = sel, sel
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

// checkCarries is the carry rule MarkOwnTransfers runs last. The tests swap
// it to see what the early refusals alone would pair.
var checkCarries = func(rows []Row) { keepCarries(rows, true) }

// keepCarries applies the carry rule (see the top of this file) to the
// carries MarkOwnTransfers paired and unpairs, in place, every carry it does
// not keep. With guard, it last runs the check against own transfers off
// (offMismatchWallets) and starts again if that unpairs anything.
func keepCarries(rows []Row, guard bool) { keepCarriesWith(rows, guard, lotSelection{}) }

// keepCarriesWith is keepCarries for a report identified by sel: every run
// of the lot engines the rule compares takes the lots the report takes.
func keepCarriesWith(rows []Row, guard bool, sel lotSelection) {
	for {
		for {
			unordered := refuseUnorderedComponents(rows, sel)
			uncarried := refuseUncarried(rows, sel)
			if !unordered && !uncarried {
				break
			}
		}
		if !guard || !refuseOffMismatch(rows, sel) {
			return
		}
	}
}

// carryComponents gives each row's lot node its component (see the top of
// this file), as the root of the node's set; a row whose lot node no own
// transfer touches gets "". Every own transfer and reward move
// MarkOwnTransfers read between two wallets of the set (ownSeen) joins the
// lot nodes of its sender and receiver, paired or not. It also reports
// whether any row joins two nodes.
func carryComponents(rows []Row) (func(Row) string, bool) {
	class := assetClasses(rows)
	node := func(wallet string, r Row) string {
		return strings.ToLower(strings.TrimSpace(wallet)) + walletKeySep + class(r)
	}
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
	some := false
	for _, r := range rows {
		if r.carryPair() == 0 && !r.ownSeen {
			continue
		}
		some = true
		if a, b := find(node(r.From, r)), find(node(r.To, r)); a != b {
			parent[b] = a
		}
		find(node(r.wallet, r))
	}
	return func(r Row) string {
		k := node(r.wallet, r)
		if _, ok := parent[k]; !ok {
			return ""
		}
		return find(k)
	}, some
}

// refuseUnorderedComponents unpairs, with order_unconfirmed, every carry of
// a component unorderedComponents names, and reports whether it unpaired
// any.
func refuseUnorderedComponents(rows []Row, sel lotSelection) bool {
	component, refused := unorderedComponents(rows, sel)
	changed := false
	for i := range rows {
		if rows[i].carryPair() != 0 && refused[component(rows[i])] {
			unpairCarry(&rows[i], ownUnpairedOrderUnconfirmed)
			changed = true
		}
	}
	return changed
}

// unorderedComponents gives each row's component (carryComponents) and the
// components the rule refuses: those holding an own transfer or reward move
// that is not paired, since a component is kept or refused whole; those
// whose order the chain data does not fix (componentOrders); and those whose
// rows the report runs to other figures than the chain's one order gives
// (sameAsChain).
func unorderedComponents(rows []Row, sel lotSelection) (func(Row) string, map[string]bool) {
	component, some := carryComponents(rows)
	if !some {
		return component, nil
	}
	marked := append([]Row(nil), rows...)
	refused := map[string]bool{}
	for i := range marked {
		marked[i].oracleID = i
		if c := component(marked[i]); c != "" {
			refused[c] = refused[c] || marked[i].ownSeen && marked[i].carryPair() == 0
		}
	}
	orders, unfixed := componentOrders(marked, component)
	report := map[string][]Row{}
	for _, r := range lotOrder(marked, true) {
		if c := component(r); c != "" && !lotInert(r) {
			report[c] = append(report[c], r)
		}
	}
	for c := range refused {
		refused[c] = refused[c] || unfixed[c] || !sameAsChain(report[c], orders[c], sel)
	}
	return component, refused
}

// componentOrders is, for each component, the one order the order model of
// all of rows allows for the component's rows that move a lot (every row
// lotInert does not pass), block by block in the order blocks run, and the
// components for which some block allows more than one. The model is built
// over every row of each block that holds such a row, whatever its wallet
// or asset, and then pruned to the component's rows. A block time holding
// more than oracleMaxBlockRows rows, of any wallet or asset, fixes no order:
// every component with a row there, lot-inert or not, is not fixed.
func componentOrders(rows []Row, component func(Row) string) (map[string][]Row, map[string]bool) {
	size := map[blockTime]int{}
	for _, r := range rows {
		size[blockTimeOf(r)]++
	}
	orders, unfixed := map[string][]Row{}, map[string]bool{}
	of := make([]string, len(rows))
	held := map[blockTime]bool{}
	for i, r := range rows {
		c := component(r)
		switch at := blockTimeOf(r); {
		case c == "":
		case size[at] > oracleMaxBlockRows:
			unfixed[c] = true
		case !lotInert(r):
			of[i] = c
			held[at] = true
		}
	}
	var block []Row
	var back []int
	for i, r := range rows {
		if held[blockTimeOf(r)] {
			block = append(block, r)
			back = append(back, i)
		}
	}
	for _, n := range chainOrders(block) {
		present := map[string]bool{}
		var cs []string
		for _, i := range nodeRows(n) {
			if c := of[back[i]]; c != "" && !present[c] {
				present[c] = true
				cs = append(cs, c)
			}
		}
		sort.Strings(cs)
		for _, c := range cs {
			if unfixed[c] {
				continue
			}
			p := pruneNode(n, func(i int) bool { return of[back[i]] == c })
			if p == nil {
				continue
			}
			idx, ok := singleOrder(p)
			if !ok {
				unfixed[c] = true
				delete(orders, c)
				continue
			}
			for _, i := range idx {
				orders[c] = append(orders[c], block[i])
			}
		}
	}
	return orders, unfixed
}

// sameSlice reports whether a and b are one slice: the kids of one group of
// rankedNode share their after entry.
func sameSlice(a, b []int) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// nodeRows is every row of n's pieces.
func nodeRows(n *orderNode) []int {
	if n == nil {
		return nil
	}
	out := append([]int(nil), n.rows...)
	for _, k := range n.kids {
		out = append(out, nodeRows(k)...)
	}
	for _, a := range n.alts {
		out = append(out, nodeRows(a)...)
	}
	return out
}

// singleOrder is the one order n allows of its rows; ok is false when it
// allows more than one. A piece with more placings than the model lists,
// or with two alternatives, allows more than one, even when the
// alternatives give the same rows in the same order.
func singleOrder(n *orderNode) (order []int, ok bool) {
	switch {
	case n.tooMany:
		return nil, false
	case len(n.alts) > 0:
		if len(n.alts) != 1 {
			return nil, false
		}
		return singleOrder(n.alts[0])
	case len(n.kids) == 0:
		return append([]int(nil), n.rows...), true
	}
	done := make([]bool, len(n.kids))
	for left := len(n.kids); left > 0; left-- {
		next := -1
		for j := range n.kids {
			if done[j] {
				continue
			}
			ready := true
			for _, p := range n.after[j] {
				ready = ready && done[p]
			}
			if !ready {
				continue
			}
			if next >= 0 {
				return nil, false
			}
			next = j
		}
		if next < 0 {
			return nil, false
		}
		done[next] = true
		kid, fine := singleOrder(n.kids[next])
		if !fine {
			return nil, false
		}
		order = append(order, kid...)
	}
	return order, true
}

// sameAsChain reports whether report, a component's rows that move a lot in
// the report's own order with the report's lot ties, gives every row the
// Form 8949 lines and every queue the lots at the end that the chain's one
// order of the same rows gives, run with ties in that order. Both runs use
// the report's rows (with their reward spans), matched by oracleID. Lots of one
// date go by tie, and the report's ties are its joint calculation's, so
// they need not follow the chain's order across wallets.
func sameAsChain(report, chain []Row, sel lotSelection) bool {
	if len(report) != len(chain) {
		return false
	}
	byID := map[int]Row{}
	for _, r := range report {
		byID[r.oracleID] = r
	}
	ordered := make([]Row, len(chain))
	for k, c := range chain {
		r, ok := byID[c.oracleID]
		if !ok {
			return false
		}
		r.tie = lotTie{seq: k}
		ordered[k] = r
	}
	lines, end := runFigures(report, sel)
	chainLines, chainEnd := runFigures(ordered, sel)
	if end != chainEnd || len(lines) != len(chainLines) {
		return false
	}
	for id, l := range lines {
		if chainLines[id] != l {
			return false
		}
	}
	return true
}

// runFigures runs fresh lot engines over order and gives each row's Form
// 8949 lines by oracleID and the lots the engines hold at the end
// (queueText).
func runFigures(order []Row, sel lotSelection) (map[int]string, string) {
	e, p := newEngine8949(true), newEnginePositions(true)
	e.sel, p.sel = sel, sel
	lines := map[int]string{}
	for _, r := range order {
		n := len(e.out)
		e.step(r)
		e.stamp()
		if len(e.out) > n {
			lines[r.oracleID] = lineText(e.out[n:])
		}
		p.step(r)
	}
	end := queueText(e, p)
	e.close()
	p.close()
	return lines, end
}

// queueText is every lot the two engines hold, queue by queue in queue
// order, every field but the tie, each position queue's pricing denom, and
// the carries they could not carry whole or still wait on.
func queueText(e *engine8949, p *enginePositions) string {
	var out []string
	lots := func(name string, m map[string][]lot) {
		for k, q := range m {
			if len(q) == 0 {
				continue
			}
			var b strings.Builder
			b.WriteString(name + " " + k)
			for _, l := range q {
				fmt.Fprintf(&b, " [%s %s %d %t %t %t %t %t %d %q %d %q %q]", l.qty, l.cost, l.date.UnixNano(), l.manual, l.basisUnknown, l.dateUnknown, l.genesis, l.userPriced, l.msgID, l.rewardWallet, l.rewardSub, l.denom, l.note)
			}
			out = append(out, b.String())
		}
	}
	lots("lots", e.lots)
	lots("nft", e.nftLots)
	lots("positions", p.lots)
	for k, d := range p.denoms {
		out = append(out, "denom "+k+" "+d)
	}
	for name, c := range map[string]*ownTransferCarry{"8949": e.carry, "positions": p.carry} {
		for pair, reason := range c.failed {
			out = append(out, fmt.Sprintf("%s failed %d %s", name, pair, reason))
		}
		for pair, w := range c.waiting {
			out = append(out, fmt.Sprintf("%s waiting %d %d", name, pair, w.oracleID))
		}
		for pair, s := range c.sent {
			out = append(out, fmt.Sprintf("%s sent %d %d %s %s", name, pair, len(s.lots), s.short, s.from))
		}
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// refuseUncarried runs the lot engines over rows as the report does and
// unpairs, with its reason, every carry they could not carry whole. It
// reports whether it unpaired any.
func refuseUncarried(rows []Row, sel lotSelection) bool {
	if !hasCarry(rows) {
		return false
	}
	_, _, failed := oracleActual(rows, sel)
	changed := false
	for i := range rows {
		if reason, ok := failed[rows[i].carryPair()]; ok && rows[i].carryPair() != 0 {
			unpairCarry(&rows[i], reason)
			changed = true
		}
	}
	return changed
}

// hasCarry reports whether any row is a carry's leg.
func hasCarry(rows []Row) bool {
	for _, r := range rows {
		if r.carryPair() != 0 {
			return true
		}
	}
	return false
}

// refuseOffMismatch unpairs, with order_unconfirmed, every carry with a leg
// in a wallet offMismatchWallets names, or every carry when no carry has a
// leg there, and reports whether it unpaired any.
func refuseOffMismatch(rows []Row, sel lotSelection) bool {
	bad := offMismatchWallets(rows, sel)
	if len(bad) == 0 {
		return false
	}
	pairs := map[int]bool{}
	for _, r := range rows {
		if p := r.carryPair(); p != 0 && bad[rowWalletKey(r)] {
			pairs[p] = true
		}
	}
	for i := range rows {
		if p := rows[i].carryPair(); p != 0 && (pairs[p] || len(pairs) == 0) {
			unpairCarry(&rows[i], ownUnpairedOrderUnconfirmed)
		}
	}
	return true
}

// offMismatchWallets is the wallets of rows where the report, with the
// carries kept, gives a row other Form 8949 lines than the wallet's own
// report with own transfers off gives it. Every row is compared but the
// rows that a kept carry may rightly change: rows of a lot node whose
// component keeps a carry, from the wallet's first carry leg on. An own
// transfer or reward move that is not paired is compared wherever it
// lies: it must have exactly the figures of own transfers off. Both are the
// lot engines over lotOrder: the report's joint replay, and each wallet's
// rows alone with every carry unpaired.
func offMismatchWallets(rows []Row, sel lotSelection) map[string]bool {
	if !hasCarry(rows) {
		return nil
	}
	component, _ := carryComponents(rows)
	keeps := map[string]bool{}
	marked := append([]Row(nil), rows...)
	firstCarry := map[string]time.Time{}
	byWallet := map[string][]Row{}
	var wallets []string
	for i := range marked {
		marked[i].oracleID = i
		w := rowWalletKey(marked[i])
		if marked[i].carryPair() != 0 {
			keeps[component(marked[i])] = true
			if t, ok := firstCarry[w]; !ok || marked[i].Time.Before(t) {
				firstCarry[w] = marked[i].Time
			}
		}
		if byWallet[w] == nil {
			wallets = append(wallets, w)
		}
		off := marked[i]
		if off.carryPair() != 0 {
			unpairCarry(&off, "")
		}
		byWallet[w] = append(byWallet[w], off)
	}
	report := rowLines(lotOrder(marked, true), true, sel)
	bad := map[string]bool{}
	for _, w := range wallets {
		own := byWallet[w]
		off := rowLines(lotOrder(own, false), false, sel)
		cut, carried := firstCarry[w]
		for _, r := range own {
			k := marked[r.oracleID]
			refused := k.OwnTransferUnpaired != "" || k.ownSeen && k.carryPair() == 0
			if carried && !r.Time.Before(cut) && keeps[component(k)] && !refused {
				continue
			}
			if report[r.oracleID] != off[r.oracleID] {
				bad[w] = true
				break
			}
		}
	}
	return bad
}

// rowLines is each row's Form 8949 lines, by oracleID, from one lot engine
// over order, with the address left out.
func rowLines(order []Row, perWallet bool, sel lotSelection) map[int]string {
	e := newEngine8949(perWallet)
	e.sel = sel
	lines := map[int]string{}
	for _, r := range order {
		n := len(e.out)
		e.step(r)
		e.stamp()
		if len(e.out) > n {
			got := append([]Form8949Row(nil), e.out[n:]...)
			for i := range got {
				got[i].Address = ""
			}
			lines[r.oracleID] = lineText(got)
		}
	}
	e.close()
	return lines
}
