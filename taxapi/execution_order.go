package taxapi

import (
	"sort"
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
//  4. within a transaction, messages by index;
//  5. within a message, rows by their execution position: the stored row
//     index, a withdraw-address move right after the last reward row of the
//     withdrawal it moves, and a leg the reader made up right after its
//     stored row;
//  6. the transaction's fee after its messages.
//
// No row id is a key: a repair that deletes and reinserts a message's rows
// gives them higher ids, and the parser writes a message's withdraw-address
// moves after its other rows while the chain paid each one at its
// withdrawal.
//
// The index stores no transaction index. The first stored message id of a
// transaction stands in for it: the indexer writes a block's messages
// transaction by transaction in block order and keeps a message's id when it
// writes the block again, and on 292 sampled blocks of the live index this
// order was the chain's for every transaction. A transaction with no stored
// message (a failed one, which only paid its fee), and rows read without
// that position (an earlier Hub chain's), come after the block's positioned
// transactions, in read order and each transaction whole. Messages without a
// loaded index replay by message id, the order the indexer wrote them in.

// eventAt names one stored row: its message and its index in the message.
type eventAt struct {
	message uint
	sub     int
}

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
	// then has its first read place as read.
	unplaced int
	tx       uint64
	firstAt  int
	// rest is 1 for a transaction's rows of no message and 2 for its fee.
	rest  int
	msg   int
	msgID uint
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

// execKeys gives each row its key. A key that depends on other rows (the
// read order of an unplaced transaction, whether a transaction's message
// indexes are loaded) depends only on rows of the same transaction, so one
// wallet's rows get the same keys in its own report and in a report of
// several wallets.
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
	keys := make([]execKey, len(rows))
	for i, r := range rows {
		k := execKey{era: eraRank(r.ChainID), time: r.Time, phase: execTransactions, read: i}
		t := txID{r.ChainID, r.TxHash}
		switch {
		case r.TxHash == "" && r.MessageID == 0:
			if detailValue(r.Detail, "source") == "block_event" {
				switch detailValue(r.Detail, "phase") {
				case tax.BlockPhaseBegin:
					k.phase = execBeginBlock
				case tax.BlockPhaseEnd:
					k.phase = execEndBlock
				}
			}
			if k.phase == execTransactions {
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
			k.rest = 2
			keys[i] = k
			continue
		case r.MessageID == 0:
			k.rest = 1
			keys[i] = k
			continue
		case r.TxHash != "" && byIndex[t]:
			k.msg = r.MessageIndex
		default:
			k.msgID = r.MessageID
		}
		if r.SubIndex < 0 {
			host, nth := legHost(r.SubIndex)
			k.pos, k.sub, k.after = host, host, 1+nth
			keys[i] = k
			continue
		}
		k.pos, k.sub = r.SubIndex, r.SubIndex
		if r.isRewardMove() && r.hasMoveAnchor {
			k.pos, k.tier = r.moveAnchor, 1
		}
		keys[i] = k
	}
	return keys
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

// anchorEvent is what rewardMoveAnchors needs of one row of a message: a
// reward row (paid to delegator) or a withdraw-address move (from it).
type anchorEvent struct {
	sub       int
	reward    bool
	move      bool
	delegator string
	denom     string
	amount    decimal.Decimal
}

// rewardMoveAnchors gives, for each withdraw-address move of one message,
// keyed by the move's index, the index of the last reward row of the
// withdrawal it moves. The stored rows do not say which inner message wrote
// them, so the withdrawals are found from the parser's layout: each
// withdrawal writes its reward rows and queues one move per denom, in the
// order its denoms first appear, of the coins the distribution module paid
// to the withdraw address, which is the reward unless the payment was
// smaller. A delegator's moves are matched in order. A move whose denom the
// current withdrawal already moved starts the next withdrawal after the
// rows matched so far. A move belongs to the first run of the delegator's
// reward rows of its denom, from the current withdrawal on, whose amounts
// sum to exactly the moved amount, so a withdrawal paid to the delegator
// itself, which has no move, is passed over. When no run sums exactly (a
// smaller payment), the move goes after the first row by which the rewards
// cover it, else after the delegator's last reward row of the denom. Rows
// given twice (both legs of a move in one report) count once.
func rewardMoveAnchors(events []anchorEvent) map[int]int {
	sorted := append([]anchorEvent(nil), events...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].sub < sorted[j].sub })
	rewards := map[string][]anchorEvent{}
	moves := map[string][]anchorEvent{}
	var delegators []string
	known := map[string]bool{}
	type row struct {
		sub    int
		reward bool
	}
	seen := map[row]bool{}
	for _, e := range sorted {
		if (!e.reward && !e.move) || seen[row{e.sub, e.reward}] {
			continue
		}
		seen[row{e.sub, e.reward}] = true
		if !known[e.delegator] {
			known[e.delegator] = true
			delegators = append(delegators, e.delegator)
		}
		if e.reward {
			rewards[e.delegator] = append(rewards[e.delegator], e)
		} else {
			moves[e.delegator] = append(moves[e.delegator], e)
		}
	}
	out := map[int]int{}
	for _, del := range delegators {
		rs := rewards[del]
		start, extent := 0, -1
		used := map[string]bool{}
		for _, m := range moves[del] {
			if used[m.denom] {
				start, used = extent+1, map[string]bool{}
			}
			from, at, ok := matchWithdrawal(rs, start, m)
			if !ok {
				continue
			}
			out[m.sub] = rs[at].sub
			start, used[m.denom] = from, true
			extent = max(extent, at)
		}
	}
	return out
}

// matchWithdrawal finds the reward rows of rs, from index start on, that
// move m pays on: the run that begins at from and ends at at.
func matchWithdrawal(rs []anchorEvent, start int, m anchorEvent) (from, at int, ok bool) {
	for s := start; s < len(rs); s++ {
		if rs[s].denom != m.denom {
			continue
		}
		sum := decimal.Zero
		for j := s; j < len(rs); j++ {
			if rs[j].denom != m.denom {
				continue
			}
			sum = sum.Add(rs[j].amount)
			if sum.Equal(m.amount) {
				return s, j, true
			}
			if sum.GreaterThan(m.amount) {
				break
			}
		}
	}
	sum, last := decimal.Zero, -1
	for j := start; j < len(rs); j++ {
		if rs[j].denom != m.denom {
			continue
		}
		sum, last = sum.Add(rs[j].amount), j
		if !sum.LessThan(m.amount) {
			return start, j, true
		}
	}
	if last >= 0 {
		return start, last, true
	}
	for j := len(rs) - 1; j >= 0; j-- {
		if rs[j].denom == m.denom {
			return start, j, true
		}
	}
	return 0, 0, false
}

// anchorRowMoves sets the anchor of each withdraw-address move the reader
// gave none (rows not read from the index, such as an earlier chain's) from
// the rows at hand, all wallets of the report together: it is found when
// the delegator's reward rows are among them.
func anchorRowMoves(rows []Row) {
	type message struct {
		chain string
		id    uint
	}
	byMessage := map[message][]anchorEvent{}
	need := false
	for _, r := range rows {
		m := message{r.ChainID, r.MessageID}
		switch {
		case r.isRewardMove():
			need = need || !r.hasMoveAnchor
			byMessage[m] = append(byMessage[m], anchorEvent{sub: r.SubIndex, move: true, delegator: r.From, denom: r.Denom, amount: r.Amount})
		case r.Category == apiReward && r.Direction == "in" && r.MessageID != 0:
			byMessage[m] = append(byMessage[m], anchorEvent{sub: r.SubIndex, reward: true, delegator: r.To, denom: r.Denom, amount: r.Amount})
		}
	}
	if !need {
		return
	}
	anchors := map[message]map[int]int{}
	for i := range rows {
		r := &rows[i]
		if !r.isRewardMove() || r.hasMoveAnchor {
			continue
		}
		m := message{r.ChainID, r.MessageID}
		if _, done := anchors[m]; !done {
			anchors[m] = rewardMoveAnchors(byMessage[m])
		}
		if a, ok := anchors[m][r.SubIndex]; ok {
			r.moveAnchor, r.hasMoveAnchor = a, true
		}
	}
}

// loadRewardMoveAnchors reads, in the report's snapshot, the anchor of each
// withdraw-address move among events: every reward row and move of the
// move's message, whoever they name, so the withdraw address's report places
// the move where the reward was withdrawn even when the delegator is outside
// the report. Only cosmoshub-4 rows are read from this index.
func (s *Server) loadRewardMoveAnchors(events []tax.TaxableEvent) (map[eventAt]int, error) {
	seen := map[uint]bool{}
	var ids []uint
	for _, e := range events {
		if e.ChainID == "" && e.MessageID != 0 && e.RewardTrigger == tax.TriggerWithdrawAddress && e.Category == string(tax.CategoryTransfer) && !seen[e.MessageID] {
			seen[e.MessageID] = true
			ids = append(ids, e.MessageID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := map[eventAt]int{}
	err := inChunks(ids, func(chunk []uint) error {
		var got []struct {
			MessageID     uint
			SubIndex      int
			Category      string
			FromAddr      string
			ToAddr        string
			Denom         string
			Amount        string
			RewardTrigger string
		}
		if err := s.db.Table(apiTaxableEvents).
			Select("message_id, sub_index, category, from_addr, to_addr, denom, amount::text AS amount, reward_trigger").
			Where("message_id IN ? AND (category = ? OR (category = ? AND reward_trigger = ?))", chunk, string(tax.CategoryReward), string(tax.CategoryTransfer), tax.TriggerWithdrawAddress).
			Order("message_id, sub_index").Scan(&got).Error; err != nil {
			return err
		}
		byMessage := map[uint][]anchorEvent{}
		for _, g := range got {
			amount, err := decimal.NewFromString(g.Amount)
			if err != nil {
				return err
			}
			e := anchorEvent{sub: g.SubIndex, denom: g.Denom, amount: amount}
			if g.Category == string(tax.CategoryReward) {
				e.reward, e.delegator = true, g.ToAddr
			} else {
				e.move, e.delegator = true, g.FromAddr
			}
			byMessage[g.MessageID] = append(byMessage[g.MessageID], e)
		}
		for id, evs := range byMessage {
			for sub, a := range rewardMoveAnchors(evs) {
				out[eventAt{id, sub}] = a
			}
		}
		return nil
	})
	return out, err
}

// execPositions is what the reader loads for the total order: each
// positioned transaction's first stored message id, by hash, and each
// message's index in its transaction.
type execPositions struct {
	txSeq    map[string]uint64
	msgIndex map[uint]int
}

// loadExecPositions reads, in the report's snapshot, the positions of the
// cosmoshub-4 rows of a block that holds rows of two transactions, or of
// two messages of one; any other row's place follows from its block alone.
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
	txHash := map[uint64]string{}
	if err := inChunks(messageIDs, func(chunk []uint) error {
		var got []struct {
			ID           uint
			MessageIndex int
			TxID         uint64
		}
		if err := s.db.Table("messages").Select("id, message_index, tx_id").Where("id IN ?", chunk).Scan(&got).Error; err != nil {
			return err
		}
		for _, g := range got {
			out.msgIndex[g.ID] = g.MessageIndex
			txHash[g.TxID] = hashOf[g.ID]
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
		if err := s.db.Table("txes").Select("id, hash").Where("hash IN ?", chunk).Scan(&got).Error; err != nil {
			return err
		}
		for _, g := range got {
			txHash[g.ID] = g.Hash
		}
		return nil
	}); err != nil {
		return execPositions{}, err
	}
	txIDs := make([]uint64, 0, len(txHash))
	for id := range txHash {
		txIDs = append(txIDs, id)
	}
	sort.Slice(txIDs, func(i, j int) bool { return txIDs[i] < txIDs[j] })
	err := inChunks(txIDs, func(chunk []uint64) error {
		var got []struct {
			TxID  uint64
			First uint64
		}
		if err := s.db.Table("messages").Select("tx_id, min(id) AS first").Where("tx_id IN ?", chunk).Group("tx_id").Scan(&got).Error; err != nil {
			return err
		}
		for _, g := range got {
			out.txSeq[txHash[g.TxID]] = g.First
		}
		return nil
	})
	return out, err
}
