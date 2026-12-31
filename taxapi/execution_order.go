package taxapi

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// The lot engines and the journal replay rows in one total order, the order
// the chain ran them in, and execBefore is the only place it is decided:
//
//  1. chain era, then block (its time; one chain's block times rise with
//     height);
//  2. within a block, begin-block rows, then the transactions, then
//     end-block rows;
//  3. transactions by their index in the block, each transaction whole;
//  4. within a transaction, its fee first, as the chain takes it before it
//     runs any message, then messages by index;
//  5. within a message, rows by their execution position: the stored row
//     index, a withdraw-address move right after the last reward row of the
//     withdrawal it moves, and a leg the reader made up right after its
//     stored row.
//
// No row id is a key: a repair that deletes and reinserts a message's rows
// gives them higher ids, and the parser writes a message's withdraw-address
// moves after its other rows while the chain paid each one at its
// withdrawal.
//
// The places are stored facts, never inferred: a transaction's index in its
// block (tx_block_positions, written by the indexer and filled for earlier
// blocks from the chain's own block data), a message's index in its
// transaction, and on each withdraw-address move the reward row it follows
// (tax.MoveRewardSub, written by the parser from the inner message the
// event log names). Where one is missing and the order matters, the rows
// keep the order they were read in (the order of the indexer's writes), with
// one change so that no replay holds a coin the chain did not: inside the
// group, receipts first, then withdraw-address moves, then spends (orderRank),
// and last the sale of an NFT the wallet bought in the same block.
// Each such row is marked OrderUnconfirmed for review. The groups are:
//
//   - a block in which the rows name two or more transactions, one of them
//     without a stored position: all its transaction rows;
//   - a message with a withdraw-address move that names no reward row and
//     other rows than rewards and moves, or in which a wallet receives such
//     a move beside another acquisition of the same asset: that message's
//     rows, in every wallet. Otherwise a message of only rewards and moves
//     needs no mark: each move goes after every reward, and a receiving
//     wallet acquires nothing else of the asset in the message whose place
//     before or after the move would change which lot a later spend takes
//     first.
//
// Those are the marks of every report of one wallet, and of every report
// with own transfers off, as they have always been. The joint calculation
// of a wallet set, which may carry a move's lots to another wallet, also
// treats as unordered (orderGroups with strict), and marks:
//
//   - a message in which a wallet sends a move that names no reward row
//     beside two or more rewards of the asset, unless the moves send every
//     reward of the asset to one receiver and the wallet acquires nothing
//     else of it there, or beside a move that names its reward row. Rewards
//     that book alike lots are no exception: which of them stays behind
//     sets where the other lands among another wallet's lots;
//   - a message with a withdraw-address move whose named reward row does not
//     identify the rewards it moves (rewardSpans): where every move of it
//     names its reward row its rows keep the places the stored facts give.
//
// The asset is the lot asset, so the marks are made again once the asset
// review's decisions have set it (applyReviewedRows): two flagged denoms
// the person maps to one token become one asset whose lots compete.
//
// A block where the rows name one transaction needs no stored position.
//
// Inside one wallet's queue, lots go by acquisition date, and lots of the
// same date in the order the replay ran the rows that acquired them, as a
// single-wallet report has always taken them. The joint calculation keeps
// each wallet's own rows in that wallet's single-wallet order and gives
// each row a tie (joint_order.go) that rises along it, so where nothing is
// carried each wallet's ties fall exactly as in its report on its own. A
// lot an own transfer or a withdraw-address move carries to another wallet
// keeps the tie of the row that first acquired it, which orders it against
// the receiving wallet's lots of the same date by chain facts alone.
//
// A withdraw-address move between two wallets of the report carries the
// reward lots it takes, with their basis, date and reward, to the receiving
// wallet. In a block that holds such a move, or a withdraw-address move into
// or out of a wallet of the report, no own transfer of the same asset class
// is paired: each leg is marked OwnTransferUnpaired with
// reward_move_in_block. Where that walls off an own transfer, the block's
// moves of that class between two wallets are not carried either and carry
// the same mark. A move with no message, or in a block, transaction or
// message whose order is not given, is not carried and is marked
// order_unconfirmed, and any other move between two wallets of the report
// that is not carried, its reward lot included where the sending wallet
// holds none, is marked move_not_carried. Those rules only refuse early. A
// carry they leave is kept only where the lot engines, replayed under every
// order the stored facts allow (chainOrders, order_oracle.go), give the lots
// it touches the report's own figures.

// Phases of a block, in execution order.
const (
	execBeginBlock = iota
	execTransactions
	execEndBlock
)

// execKey is a row's place in the total order.
type execKey struct {
	era   int
	time  time.Time
	phase int
	// unplaced is 1 for a transaction the index gives no position, which
	// then has its first read place as read, and 2 for a row of a block
	// whose transaction order is unconfirmed, which then goes by rank and
	// read place alone.
	unplaced int
	tx       uint64
	firstAt  int
	// rest is 0 for a transaction's fee, 1 for its messages' rows and 2
	// for its rows of no message.
	rest  int
	msg   int
	msgID uint
	// rank is orderRank, set only on the rows of an unconfirmed group and of
	// a message with a move that names no reward row.
	rank  int
	pos   int
	tier  int
	sub   int
	after int
	read  int
}

// execBefore is the total order (see above). read, the row's place in the
// rows given, decides only between rows the order cannot tell apart.
func execBefore(k, o execKey) bool {
	if k.same(o) {
		return k.read < o.read
	}
	return k.placeBefore(o)
}

// placeBefore is execBefore without read.
func (k execKey) placeBefore(o execKey) bool {
	switch {
	case k.era != o.era:
		return k.era < o.era
	case !k.time.Equal(o.time):
		return k.time.Before(o.time)
	case k.phase != o.phase:
		return k.phase < o.phase
	case k.unplaced != o.unplaced:
		return k.unplaced < o.unplaced
	case k.tx != o.tx:
		return k.tx < o.tx
	case k.firstAt != o.firstAt:
		return k.firstAt < o.firstAt
	case k.rest != o.rest:
		return k.rest < o.rest
	case k.msg != o.msg:
		return k.msg < o.msg
	case k.msgID != o.msgID:
		return k.msgID < o.msgID
	case k.rank != o.rank:
		return k.rank < o.rank
	case k.pos != o.pos:
		return k.pos < o.pos
	case k.tier != o.tier:
		return k.tier < o.tier
	case k.sub != o.sub:
		return k.sub < o.sub
	}
	return k.after < o.after
}

func (k execKey) same(o execKey) bool {
	return !k.placeBefore(o) && !o.placeBefore(k)
}

// execKeys gives each row its key. A key depends only on rows of the same
// block, so one wallet's rows get the same keys wherever only its own rows
// are ordered together (each wallet's own report, and each wallet's sequence
// of a report of several).
func execKeys(rows []Row) []execKey {
	type txID struct{ chain, hash string }
	seq := map[txID]uint64{}
	firstRead := map[txID]int{}
	byIndex := map[txID]bool{}
	for i, r := range rows {
		if r.TxHash == "" {
			continue
		}
		t := txID{r.ChainID, r.TxHash}
		if _, ok := firstRead[t]; !ok {
			firstRead[t] = i
			byIndex[t] = true
		}
		if r.hasTxSeq {
			seq[t] = r.txSeq
		}
		if r.MessageID != 0 && !r.hasMessageIndex {
			byIndex[t] = false
		}
	}
	groups := orderGroups(rows, false)
	resold := nftResales(rows)
	keys := make([]execKey, len(rows))
	for i, r := range rows {
		k := execKey{era: eraRank(r.ChainID), time: r.Time, phase: execTransactions, read: i}
		t := txID{r.ChainID, r.TxHash}
		switch {
		case groups[i] == orderBlockOpen:
			k.unplaced, k.rank = 2, orderRank(r)
			if resold[i] {
				k.rank = orderRankResale
			}
			keys[i] = k
			continue
		case r.TxHash == "" && r.MessageID == 0:
			if k.phase = rowPhase(r); k.phase == execTransactions {
				k.unplaced, k.firstAt = 1, i
			}
			k.pos = r.SubIndex
			keys[i] = k
			continue
		case r.TxHash == "":
			k.unplaced, k.firstAt = 1, i
		default:
			if s, ok := seq[t]; ok {
				k.tx = s
			} else {
				k.unplaced, k.firstAt = 1, firstRead[t]
			}
		}
		switch {
		case r.MessageID == 0 && r.Category == apiFee:
			keys[i] = k
			continue
		case r.MessageID == 0:
			k.rest = 2
			keys[i] = k
			continue
		case r.TxHash != "" && byIndex[t]:
			k.msg = r.MessageIndex
		default:
			k.msgID = r.MessageID
		}
		k.rest = 1
		if groups[i] != orderPlaced && groups[i] != orderMessageMarked {
			k.rank = orderRank(r)
			if resold[i] {
				k.rank = orderRankResale
			}
		}
		if r.SubIndex < 0 {
			host, nth := legHost(r.SubIndex)
			k.pos, k.sub, k.after = host, host, 1+nth
			keys[i] = k
			continue
		}
		k.pos, k.sub = r.SubIndex, r.SubIndex
		if a, ok := r.moveRewardSub(); ok && (groups[i] == orderPlaced || groups[i] == orderMessageMarked) {
			k.pos, k.tier = a, 1
		}
		keys[i] = k
	}
	return keys
}

// rowPhase is the phase of the block a row ran in: a block event of no
// transaction and no message in its begin or end phase, and any other row
// among the transactions.
func rowPhase(r Row) int {
	if r.TxHash == "" && r.MessageID == 0 && detailValue(r.Detail, "source") == "block_event" {
		switch detailValue(r.Detail, "phase") {
		case tax.BlockPhaseBegin:
			return execBeginBlock
		case tax.BlockPhaseEnd:
			return execEndBlock
		}
	}
	return execTransactions
}

// How orderGroups places a row.
const (
	// orderPlaced: the stored facts give the row's place.
	orderPlaced = iota
	// orderBlockOpen: a row of a block whose transaction order is
	// unconfirmed.
	orderBlockOpen
	// orderMessageOpen: a row of a message with a move that names no reward
	// row and rows other than rewards and moves, or with a wallet that
	// receives such a move and acquires the same asset again in the message,
	// or sends one and has two or more rewards of the asset in it that differ
	// in look (rewardLook), of which the moves leave some behind, sit beside
	// another acquisition of it or reach two receivers, or sends one beside a
	// move naming a reward row, and a message of such moves with a move whose
	// named reward row does not identify the rewards it moves (rewardSpans).
	orderMessageOpen
	// orderMessageRanked: a row of a message of only rewards and moves, one
	// of which names no reward row, where no wallet receives such a move
	// beside another acquisition of its asset or sends one where the choice
	// of reward lot could change a figure. Ranking it is exact.
	orderMessageRanked
	// orderMessageMarked: a row of a message whose moves all name their
	// reward rows, one of which does not identify the rewards it moves
	// (rewardSpans). The row is replayed as a placed row, exactly as a
	// single-wallet report always replayed it, but which reward lot a move
	// takes is not given, so it is marked like an open one, and its block
	// carries no lot between wallets.
	orderMessageMarked
)

// orderGroups gives each row its group (see the order above). Without
// strict it gives the groups every single-wallet report has always used, so
// a report with own transfers off replays and marks its rows exactly as it
// did; with strict it gives the groups the joint calculation of a wallet set
// pairs by, which also open the messages a carry could not take a lot from
// in one way only (messageGroups).
func orderGroups(rows []Row, strict bool) []int {
	out := messageGroups(rows, strict)
	open := unconfirmedBlocks(rows)
	for i, r := range rows {
		if open[blockOf(r)] {
			out[i] = orderBlockOpen
		}
	}
	return out
}

// messageGroups is each row's group by its message alone, as if its block's
// order were given.
//
// Without strict, a message with a move that names no reward row is open
// when it holds other rows than rewards and moves, or a wallet receives such
// a move beside another acquisition of its asset, and ranked otherwise.
//
// With strict, it is also open when a wallet sends such a move beside two or
// more rewards of the asset unless the moves send every reward of the asset
// to one receiver, none of them names a reward row and the wallet acquires
// nothing else of it in the message, so that every lot of the message
// reaches the same place whichever lot each move takes. Two rewards that
// book alike lots are no exception: which of them stays behind sets where
// the other lands among another wallet's lots of the same instant. A message
// with a move whose named reward row does not identify the rewards it moves
// (rewardSpans) is open when a move of it names no reward row, and marked
// otherwise.
func messageGroups(rows []Row, strict bool) []int {
	type msgID struct {
		chain string
		id    uint
	}
	// ins counts a message's acquisitions by wallet and asset and rewards its
	// rewards, with rewarded and movedOut their amounts and the amounts its
	// moves send; unanchoredIn holds the wallets and assets that receive a
	// move naming no reward row, and unanchoredOut those that send one.
	// unidentified says a move names a reward row that does not identify the
	// rewards it moves; dest holds the receivers of the wallet's moves of the
	// asset, and anchoredOut the wallets and assets that send a move naming a
	// reward row.
	type message struct {
		unanchored, other, unidentified bool
		ins, rewards                    map[string]int
		rewarded, movedOut              map[string]decimal.Decimal
		unanchoredIn, unanchoredOut     map[string]bool
		anchoredOut                     map[string]bool
		dest                            map[string]map[string]bool
	}
	var spans []rewardSpan
	if strict {
		spans = rewardSpans(rows)
	}
	messages := map[msgID]*message{}
	for i, r := range rows {
		if r.MessageID == 0 {
			continue
		}
		id := msgID{r.ChainID, r.MessageID}
		m := messages[id]
		if m == nil {
			m = &message{
				ins: map[string]int{}, rewards: map[string]int{},
				rewarded: map[string]decimal.Decimal{}, movedOut: map[string]decimal.Decimal{},
				unanchoredIn: map[string]bool{}, unanchoredOut: map[string]bool{},
				anchoredOut: map[string]bool{}, dest: map[string]map[string]bool{},
			}
			messages[id] = m
		}
		_, anchored := r.moveRewardSub()
		switch {
		case r.isRewardMove():
			m.unanchored = m.unanchored || !anchored
			m.unidentified = m.unidentified || (strict && spans[i].anchored && !spans[i].known)
		case r.Category != apiReward:
			m.other = true
		}
		k := strings.ToLower(strings.TrimSpace(r.wallet)) + walletKeySep + lotAsset(r)
		switch {
		case nftCoinDirection(r) == "in":
			m.ins[k]++
			if r.Category == apiReward {
				m.rewards[k]++
				m.rewarded[k] = m.rewarded[k].Add(r.Amount)
			}
			if r.isRewardMove() && !anchored {
				m.unanchoredIn[k] = true
			}
		case r.isRewardMove():
			m.movedOut[k] = m.movedOut[k].Add(r.Amount)
			if m.dest[k] == nil {
				m.dest[k] = map[string]bool{}
			}
			m.dest[k][strings.ToLower(strings.TrimSpace(r.To))] = true
			if anchored {
				m.anchoredOut[k] = true
			} else {
				m.unanchoredOut[k] = true
			}
		}
	}
	competes := func(m *message) bool {
		for k := range m.unanchoredIn {
			if m.ins[k] > 1 {
				return true
			}
		}
		if !strict {
			return false
		}
		for k := range m.unanchoredOut {
			switch {
			case m.rewards[k] < 2:
			case m.anchoredOut[k]:
				return true
			case m.ins[k] != m.rewards[k] || !m.movedOut[k].Equal(m.rewarded[k]) || len(m.dest[k]) > 1:
				return true
			}
		}
		return false
	}
	out := make([]int, len(rows))
	for i, r := range rows {
		if r.MessageID == 0 {
			continue
		}
		switch m := messages[msgID{r.ChainID, r.MessageID}]; {
		case m.unanchored && (m.other || m.unidentified || competes(m)):
			out[i] = orderMessageOpen
		case m.unanchored:
			out[i] = orderMessageRanked
		case m.unidentified:
			out[i] = orderMessageMarked
		}
	}
	return out
}

// rewardSpan is the reward rows an outgoing withdraw-address move that names
// a reward row takes: its wallet's rewards of its denom in its message with
// a sub index from from to to. anchored says the move names a reward row,
// and known that the rows identify its rewards.
type rewardSpan struct {
	from, to        int
	anchored, known bool
}

// rewardSpans gives each outgoing withdraw-address move that names a reward
// row (moveRewardSub) the rewards of its own withdrawal, and every other row
// the zero span. The named row is the last reward row of the withdrawal,
// and the chain pays a withdrawal's rewards of one denom in one move, so
// they are the latest rewards of the move's wallet and denom in its message
// at or before the named row whose amounts sum to the move's, with only
// reward rows of the message between them. Where no such run sums to the
// move's amount exactly, or another row of the message read for the move's
// wallet sits inside it, the
// rows do not say which rewards the move takes, and the span is anchored
// but not known.
func rewardSpans(rows []Row) []rewardSpan {
	type rewardKey struct {
		chain         string
		msg           uint
		wallet, denom string
	}
	type reward struct {
		sub    int
		amount decimal.Decimal
	}
	type msgKey struct {
		chain  string
		msg    uint
		wallet string
	}
	rewards := map[rewardKey][]reward{}
	others := map[msgKey][]int{}
	for _, r := range rows {
		switch {
		case r.MessageID == 0:
		case r.Category == apiReward && r.Direction == "in":
			k := rewardKey{r.ChainID, r.MessageID, rowWalletKey(r), r.Denom}
			rewards[k] = append(rewards[k], reward{r.SubIndex, r.Amount})
		case r.Category != apiReward:
			k := msgKey{r.ChainID, r.MessageID, rowWalletKey(r)}
			others[k] = append(others[k], r.SubIndex)
		}
	}
	for _, q := range rewards {
		sort.SliceStable(q, func(i, j int) bool { return q[i].sub < q[j].sub })
	}
	out := make([]rewardSpan, len(rows))
	for i, r := range rows {
		if r.Direction != apiOut || r.MessageID == 0 {
			continue
		}
		anchor, ok := r.moveRewardSub()
		if !ok {
			continue
		}
		out[i] = rewardSpan{to: anchor, anchored: true}
		q := rewards[rewardKey{r.ChainID, r.MessageID, rowWalletKey(r), r.Denom}]
		sum := decimal.Zero
		for j := len(q) - 1; j >= 0; j-- {
			if q[j].sub > anchor {
				continue
			}
			sum = sum.Add(q[j].amount)
			if sum.GreaterThanOrEqual(r.Amount) {
				if sum.Equal(r.Amount) && r.Amount.IsPositive() {
					out[i].from, out[i].known = q[j].sub, true
				}
				break
			}
		}
		for _, sub := range others[msgKey{r.ChainID, r.MessageID, rowWalletKey(r)}] {
			if out[i].known && sub >= out[i].from && sub <= anchor {
				out[i].from, out[i].known = 0, false
			}
		}
	}
	return out
}

// execBlock is a block of one chain, by its time.
type execBlock struct {
	chain string
	at    int64
}

// blockOf is the block of a row with a transaction, and the zero block for
// a row without one.
func blockOf(r Row) execBlock {
	if r.TxHash == "" {
		return execBlock{}
	}
	return execBlock{r.ChainID, r.Time.UnixNano()}
}

// unconfirmedBlocks is the blocks whose transaction order the stored facts
// do not give: the rows name two or more of a block's transactions and one
// of them has no stored position.
func unconfirmedBlocks(rows []Row) map[execBlock]bool {
	type block struct {
		hashes   map[string]bool
		unplaced bool
	}
	blocks := map[execBlock]*block{}
	for _, r := range rows {
		if r.TxHash == "" {
			continue
		}
		id := blockOf(r)
		b := blocks[id]
		if b == nil {
			b = &block{hashes: map[string]bool{}}
			blocks[id] = b
		}
		b.hashes[r.TxHash] = true
		b.unplaced = b.unplaced || !r.hasTxSeq
	}
	open := map[execBlock]bool{}
	for id, b := range blocks {
		if len(b.hashes) > 1 && b.unplaced {
			open[id] = true
		}
	}
	return open
}

// orderRankResale is after every orderRank: the place, in a group whose order
// is unconfirmed, of the sale of an NFT the wallet also bought in the block.
// The purchase must come first for the sale to find the NFT's basis, and the
// purchase itself waits for the coins the group received.
const orderRankResale = 3

// nftResales marks the sales of an NFT the same wallet bought or minted in the
// same block.
func nftResales(rows []Row) map[int]bool {
	type key struct {
		block         execBlock
		wallet, asset string
	}
	at := func(r Row) key { return key{blockOf(r), rowWalletKey(r), r.Asset} }
	bought, out := map[key]bool{}, map[int]bool{}
	for _, r := range rows {
		if isNFTTrade(r.Category) && nftBought(r) {
			bought[at(r)] = true
		}
	}
	if len(bought) == 0 {
		return out
	}
	for i, r := range rows {
		if isNFTTrade(r.Category) && !nftBought(r) && r.TxHash != "" && bought[at(r)] {
			out[i] = true
		}
	}
	return out
}

// orderRank orders the rows of a group whose order is unconfirmed: receipts,
// then withdraw-address moves, then spends. A spend then finds every coin
// the group received, a move finds the reward lots of its own message
// before a spend can take them, and each wallet ends the group holding
// exactly what the chain left it; only which lot a spend took can differ. An
// NFT trade is placed by its coins: a sale receives, a purchase spends.
func orderRank(r Row) int {
	switch {
	case r.isRewardMove():
		return 1
	case nftCoinDirection(r) == apiOut:
		return 2
	}
	return 0
}

// markOrderUnconfirmed marks the rows whose place the stored facts do not
// give, among rows ordered together, by the groups every single-wallet
// report has always used (orderGroups without strict): a block whose order
// is unconfirmed and an open message. It only adds marks.
func markOrderUnconfirmed(rows []Row) {
	for i, g := range orderGroups(rows, false) {
		if g == orderBlockOpen || g == orderMessageOpen {
			rows[i].OrderUnconfirmed = true
		}
	}
}

// orderMarked reports whether rows of a group orderGroups gives with strict
// leave an own transfer or a reward move of their block unpaired.
func orderMarked(g int) bool {
	return g == orderBlockOpen || g == orderMessageOpen || g == orderMessageMarked
}

// hasOrderUnconfirmed reports whether any row is OrderUnconfirmed.
func hasOrderUnconfirmed(rows []Row) bool {
	for _, r := range rows {
		if r.OrderUnconfirmed {
			return true
		}
	}
	return false
}

// legHost decodes the index of a leg the reader made up after a stored row
// (withLimitMakerLegs, withStreamExitLegs): the stored row's index and the
// leg's place among that row's legs.
func legHost(sub int) (host, nth int) {
	if sub <= limitLegBase {
		n := limitLegBase - sub
		return n / limitLegSpan, n % limitLegSpan
	}
	return streamLegBase - sub, 0
}

// sortExecution sorts rows into the total order.
func sortExecution(rows []Row) {
	keys := execKeys(rows)
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return execBefore(keys[order[a]], keys[order[b]]) })
	sorted := make([]Row, len(rows))
	for i, o := range order {
		sorted[i] = rows[o]
	}
	copy(rows, sorted)
}

// idArray is ids as a Postgres array literal, for unnest(?::bigint[]).
func idArray(ids []uint) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatUint(uint64(id), 10)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// textArray writes strings as a Postgres text array literal, each element
// quoted.
func textArray(xs []string) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(x) + `"`
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// execPositions is what the reader loads for the total order: each
// transaction's stored index in its block, by hash, and each message's index
// in its transaction.
type execPositions struct {
	txSeq    map[string]uint64
	msgIndex map[uint]int
}

// loadExecPositions reads, in the report's snapshot, the positions of the
// cosmoshub-4 rows of a block that holds rows of two transactions, or of
// two messages of one; any other row's place follows from its block alone.
// A transaction with no stored position stays without one.
func (s *Server) loadExecPositions(events []tax.TaxableEvent, fees []feeRec) (execPositions, error) {
	type block struct {
		hashes   map[string]bool
		messages map[string]map[uint]bool
	}
	blocks := map[time.Time]*block{}
	at := func(t time.Time) *block {
		t = t.UTC()
		b, ok := blocks[t]
		if !ok {
			b = &block{hashes: map[string]bool{}, messages: map[string]map[uint]bool{}}
			blocks[t] = b
		}
		return b
	}
	hashOf := map[uint]string{}
	for _, e := range events {
		if e.ChainID != "" || e.TxHash == "" {
			continue
		}
		b := at(e.Timestamp)
		b.hashes[e.TxHash] = true
		if e.MessageID != 0 {
			if b.messages[e.TxHash] == nil {
				b.messages[e.TxHash] = map[uint]bool{}
			}
			b.messages[e.TxHash][e.MessageID] = true
			hashOf[e.MessageID] = e.TxHash
		}
	}
	for _, f := range fees {
		if f.ChainID == "" && f.Hash != "" {
			at(f.Ts).hashes[f.Hash] = true
		}
	}
	var messageIDs []uint
	var feeHashes []string
	for _, b := range blocks {
		multi := len(b.hashes) > 1
		for h := range b.hashes {
			ms := b.messages[h]
			if !multi && len(ms) < 2 {
				continue
			}
			if len(ms) == 0 {
				feeHashes = append(feeHashes, h)
			}
			for id := range ms {
				messageIDs = append(messageIDs, id)
			}
		}
	}
	out := execPositions{txSeq: map[string]uint64{}, msgIndex: map[uint]int{}}
	if len(messageIDs) == 0 && len(feeHashes) == 0 {
		return out, nil
	}
	sort.Slice(messageIDs, func(i, j int) bool { return messageIDs[i] < messageIDs[j] })
	sort.Strings(feeHashes)
	// Each id and hash is one probe of an index: a long IN list on these
	// tables is planned as a scan of the whole table.
	txHash := map[uint64]string{}
	if err := inChunks(messageIDs, func(chunk []uint) error {
		var got []struct {
			ID           uint
			TxID         uint64
			MessageIndex int
		}
		if err := s.db.Raw(`SELECT m.id, m.tx_id, m.message_index FROM unnest(?::bigint[]) AS u(id) JOIN messages m ON m.id = u.id`, idArray(chunk)).Scan(&got).Error; err != nil {
			return err
		}
		for _, g := range got {
			txHash[g.TxID] = hashOf[g.ID]
			out.msgIndex[g.ID] = g.MessageIndex
		}
		return nil
	}); err != nil {
		return execPositions{}, err
	}
	if err := inChunks(feeHashes, func(chunk []string) error {
		var got []struct {
			ID   uint64
			Hash string
		}
		if err := s.db.Raw(`SELECT t.id, t.hash FROM unnest(?::text[]) AS u(hash) JOIN txes t ON t.hash = u.hash`, textArray(chunk)).Scan(&got).Error; err != nil {
			return err
		}
		for _, g := range got {
			txHash[g.ID] = g.Hash
		}
		return nil
	}); err != nil {
		return execPositions{}, err
	}
	txIDs := make([]uint, 0, len(txHash))
	for id := range txHash {
		txIDs = append(txIDs, uint(id))
	}
	sort.Slice(txIDs, func(i, j int) bool { return txIDs[i] < txIDs[j] })
	err := inChunks(txIDs, func(chunk []uint) error {
		var got []struct {
			TxID       uint64
			BlockIndex uint64
		}
		if err := s.db.Raw(`SELECT p.tx_id, p.block_index FROM unnest(?::bigint[]) AS u(id) JOIN tx_block_positions p ON p.tx_id = u.id`, idArray(chunk)).Scan(&got).Error; err != nil {
			return err
		}
		for _, g := range got {
			out.txSeq[txHash[g.TxID]] = g.BlockIndex
		}
		return nil
	})
	return out, err
}
