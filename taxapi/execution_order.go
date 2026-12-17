package taxapi

import (
	"math"
	"sort"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// The lot engines replay one transaction's rows in the order the chain ran
// them. The read order (timestamp, then row id) is not that order in two
// cases: a repair deletes and reinserts an earlier message's rows with
// higher ids, and the parser writes a message's withdraw-address moves after
// every other row of the message, while the chain paid them where the reward
// was withdrawn. An authz MsgExec that withdraws a reward to wallet A and
// then sends it from A to B must give A the coins before it sends them.

// eventAt names one stored row: its message and its index in the message.
type eventAt struct {
	message uint
	sub     int
}

// anchorEvent is what rewardMoveAnchors needs of one row of a message: a
// reward row (paid to delegator) or a withdraw-address move (from it).
type anchorEvent struct {
	sub       int
	reward    bool
	move      bool
	delegator string
	denom     string
}

// rewardMoveAnchors gives, for each withdraw-address move of one message,
// keyed by the move's index, the index of the last reward row of the
// withdrawal it moves. One withdrawal's reward rows sit next to each other,
// and each withdrawal books one move per denom in the order the
// withdrawals ran, so the k-th move of a delegator and denom belongs to the
// k-th run of that delegator's reward rows holding the denom. A move with
// more moves than runs goes after the last run. Rows given twice (both legs
// of a move in one report) count once.
func rewardMoveAnchors(events []anchorEvent) map[int]int {
	sorted := append([]anchorEvent(nil), events...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].sub < sorted[j].sub })
	type run struct {
		end    int
		denoms map[string]bool
	}
	runs := map[string][]run{}
	for i, e := range sorted {
		if !e.reward || (i > 0 && sorted[i-1].reward && sorted[i-1].sub == e.sub) {
			continue
		}
		rs := runs[e.delegator]
		if n := len(rs); n > 0 && rs[n-1].end == e.sub-1 {
			rs[n-1].end = e.sub
			rs[n-1].denoms[e.denom] = true
		} else {
			rs = append(rs, run{end: e.sub, denoms: map[string]bool{e.denom: true}})
		}
		runs[e.delegator] = rs
	}
	out := map[int]int{}
	counted := map[[2]string]int{}
	for _, e := range sorted {
		if !e.move {
			continue
		}
		if _, done := out[e.sub]; done {
			continue
		}
		var ends []int
		for _, r := range runs[e.delegator] {
			if r.denoms[e.denom] {
				ends = append(ends, r.end)
			}
		}
		if len(ends) == 0 {
			continue
		}
		k := [2]string{e.delegator, e.denom}
		out[e.sub] = ends[min(counted[k], len(ends)-1)]
		counted[k]++
	}
	return out
}

// orderTransactions puts the rows of each transaction of one instant in
// execution order, in the places the transaction's rows were read in, so
// rows of other transactions, fees and block events keep their places. The
// order is by message (its index in the transaction when loaded, otherwise
// its id, which the indexer assigns in message order in one insert and keeps
// on a reindex), then by position in the message, with a withdraw-address
// move right after the reward rows it moves. When read order already is
// execution order, nothing moves.
func orderTransactions(group []Row) {
	if len(group) < 2 {
		return
	}
	type txKey struct{ chain, hash string }
	slots := map[txKey][]int{}
	var keys []txKey
	for i, r := range group {
		if r.MessageID == 0 || r.TxHash == "" || r.Category == apiFee {
			continue
		}
		k := txKey{r.ChainID, r.TxHash}
		if _, ok := slots[k]; !ok {
			keys = append(keys, k)
		}
		slots[k] = append(slots[k], i)
	}
	for _, k := range keys {
		at := slots[k]
		if len(at) < 2 {
			continue
		}
		tx := make([]Row, len(at))
		byIndex := true
		for j, i := range at {
			tx[j] = group[i]
			byIndex = byIndex && tx[j].hasMessageIndex
		}
		exec := make([]execKey, len(tx))
		host := execKey{index: math.MinInt}
		for j, r := range tx {
			if r.SubIndex < 0 {
				exec[j] = host
				exec[j].read = j
				continue
			}
			k := execKey{pos: r.SubIndex, sub: r.SubIndex, read: j}
			if byIndex {
				k.index = r.MessageIndex
			} else {
				k.id = r.MessageID
			}
			if r.isRewardMove() && r.hasMoveAnchor {
				k.pos, k.tier = r.moveAnchor, 1
			}
			exec[j], host = k, k
		}
		order := make([]int, len(tx))
		for j := range order {
			order[j] = j
		}
		sort.SliceStable(order, func(a, b int) bool { return exec[order[a]].before(exec[order[b]]) })
		sorted := make([]Row, len(tx))
		for j, o := range order {
			sorted[j] = tx[o]
		}
		for j, i := range at {
			group[i] = sorted[j]
		}
	}
}

// execKey is a row's execution position in its transaction: its message's
// index, or its message's id when the indexes are not loaded (the other of
// the two is then zero for every row), and its place in the message. A row
// the reader made up after a stored row (a limit-order or stream-exit leg,
// whose index is negative) shares that row's position and follows it.
type execKey struct {
	index int
	id    uint
	pos   int
	tier  int
	sub   int
	read  int
}

func (k execKey) before(o execKey) bool {
	switch {
	case k.index != o.index:
		return k.index < o.index
	case k.id != o.id:
		return k.id < o.id
	case k.pos != o.pos:
		return k.pos < o.pos
	case k.tier != o.tier:
		return k.tier < o.tier
	case k.sub != o.sub:
		return k.sub < o.sub
	}
	return k.read < o.read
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
			byMessage[m] = append(byMessage[m], anchorEvent{sub: r.SubIndex, move: true, delegator: r.From, denom: r.Denom})
		case r.Category == apiReward && r.Direction == "in" && r.MessageID != 0:
			byMessage[m] = append(byMessage[m], anchorEvent{sub: r.SubIndex, reward: true, delegator: r.To, denom: r.Denom})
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
			RewardTrigger string
		}
		if err := s.db.Table(apiTaxableEvents).
			Select("message_id, sub_index, category, from_addr, to_addr, denom, reward_trigger").
			Where("message_id IN ? AND (category = ? OR (category = ? AND reward_trigger = ?))", chunk, string(tax.CategoryReward), string(tax.CategoryTransfer), tax.TriggerWithdrawAddress).
			Order("message_id, sub_index").Scan(&got).Error; err != nil {
			return err
		}
		byMessage := map[uint][]anchorEvent{}
		for _, g := range got {
			e := anchorEvent{sub: g.SubIndex, denom: g.Denom}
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
