package taxapi

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Own transfers (OPS-827). A transfer between two wallets of the same report
// is the owner moving coins between their own accounts, not a disposal and
// not a receipt of new coins. With own_transfers=auto both legs are tagged
// internal_transfer and the FIFO lots move from the sending wallet to the
// receiving one with their acquisition dates and basis, so cost basis stays
// wallet by wallet (Rev. Proc. 2024-28) and follows the coins. The network
// fee of the transaction is its own row and stays a fee disposal.

const (
	apiOwnTransfers  = "own_transfers"
	apiWallets       = "wallets"
	ownTransfersAuto = "auto"
	ownTransfersOff  = "off"
	// walletKeySep joins a wallet and an asset into one lot key.
	walletKeySep = "\x00"
	// ownUnpairedOrderUnconfirmed is why the legs of an own transfer were not
	// paired: its block's transaction order is not stored yet.
	ownUnpairedOrderUnconfirmed = "order_unconfirmed"
	// ownUnpairedRewardMove is why the legs of an own transfer were not
	// paired: a wallet of the set moves a reward to a withdraw address in
	// its block.
	ownUnpairedRewardMove = "reward_move_in_block"
	// ownUnpairedMoveNotCarried is why a withdraw-address move between two
	// wallets of the set was not carried although its block's order is
	// given: the engines pass its rows by, its other side was not read, or
	// the sending wallet holds no lot of the reward it moves.
	ownUnpairedMoveNotCarried = "move_not_carried"
)

// ownTransfersFromQuery reads own_transfers: auto or off, and off when absent.
func ownTransfersFromQuery(q url.Values) (bool, error) {
	if len(q[apiOwnTransfers]) > 1 {
		return false, assetReviewInputError{fmt.Errorf("own_transfers must be supplied once")}
	}
	switch q.Get(apiOwnTransfers) {
	case "", ownTransfersOff:
		return false, nil
	case ownTransfersAuto:
		return true, nil
	}
	return false, assetReviewInputError{fmt.Errorf("own_transfers must be auto or off")}
}

// ownTransferWallets is the wallet set a single-wallet endpoint pairs own
// transfers across: the wallets parameter, which must name the address. It
// is nil when own transfers are off or the set holds only the address, so
// the endpoint reads and computes exactly as it does without the parameter.
func ownTransferWallets(q url.Values, addr string) ([]string, error) {
	on, err := ownTransfersFromQuery(q)
	if err != nil || !on {
		return nil, err
	}
	wallets := normalizedWalletScope(splitNonEmpty(q.Get(apiWallets), ","))
	if len(wallets) == 0 {
		return nil, assetReviewInputError{fmt.Errorf("own_transfers=auto needs wallets, the report's wallet set")}
	}
	named := false
	for _, w := range wallets {
		named = named || strings.EqualFold(w, strings.TrimSpace(addr))
	}
	if !named {
		return nil, assetReviewInputError{fmt.Errorf("wallets must include address")}
	}
	if len(wallets) < 2 {
		return nil, nil
	}
	return wallets, nil
}

// walletRowsForRequest is rowsForRequest for one wallet of a report. With
// own_transfers=auto and a wallets set it reads every wallet in the set and
// marks the own transfers between them, and joint is true: rows then holds
// the whole set, which the lot engines need to carry lots across, and
// rowsOfWallet picks the address's own rows.
func (s *Server) walletRowsForRequest(r *http.Request, chain, addr string, start, end time.Time) (rows []Row, joint bool, err error) {
	rows, wallets, err := s.reportWalletRows(r, chain, addr, start, end)
	if err != nil || wallets == nil {
		return rows, false, err
	}
	return MarkOwnTransfers(rows, wallets), true, nil
}

// reportWalletRows is walletRowsForRequest without the marking: the rows of
// addr, or with own_transfers=auto and a wallets set the rows of every
// wallet in the set, and the set.
func (s *Server) reportWalletRows(r *http.Request, chain, addr string, start, end time.Time) (rows []Row, wallets []string, err error) {
	wallets, err = ownTransferWallets(r.URL.Query(), addr)
	if err != nil {
		return nil, nil, err
	}
	if wallets == nil {
		rows, err = s.rowsForRequest(r, chain, []string{addr}, start, end)
		return rows, nil, err
	}
	rows, err = s.rowsForRequest(r, chain, wallets, start, end)
	if err != nil {
		return nil, nil, err
	}
	return rows, wallets, nil
}

// rowsOfWallet is the rows read for addr.
func rowsOfWallet(rows []Row, addr string) []Row {
	addr = strings.TrimSpace(addr)
	out := make([]Row, 0, len(rows))
	for _, r := range rows {
		if strings.EqualFold(r.wallet, addr) {
			out = append(out, r)
		}
	}
	return out
}

// form8949ForWallet is addr's Form 8949. Joint rows run one engine over the
// whole wallet set, so own transfers carry their lots, and keep addr's lines.
func form8949ForWallet(rows []Row, addr string, joint bool) []Form8949Row {
	if !joint {
		form := Build8949(rows)
		for i := range form {
			form[i].Address = addr
		}
		return form
	}
	var form []Form8949Row
	for _, line := range build8949(rows, true) {
		if strings.EqualFold(line.Address, strings.TrimSpace(addr)) {
			line.Address = addr
			form = append(form, line)
		}
	}
	return form
}

// MarkOwnTransfers tags as internal_transfer both legs of every plain
// transfer from one wallet of the set to another and pairs them, so the lot
// engines move the sender's lots to the receiver. A leg pairs only with the
// other wallet's view of the same transfer: the same transaction, message,
// position, denomination, amount, sender and receiver, each wallet's row read
// for its own side. Reward moves to a withdraw address, IBC transfers, fees,
// rows the asset review flagged or the person gave a basis, excluded rows
// and rows with an unknown fee outcome are left as they are. A row the person
// tagged with anything but internal_transfer keeps its tag, and its transfer
// is not paired.
//
// A carry is kept only where the check can show its result is the same
// under every order of execution the stored facts allow; every other one
// is left unpaired and marked, which comes out exactly as with own
// transfers off.
//
// A transfer is not paired, and both legs carry OwnTransferUnpaired,
// ownUnpairedOrderUnconfirmed, when a leg names no message (rows of an
// earlier Hub chain), sits in a block whose order is not given at every
// level, or sits in a stretch of rows whose order the facts do not give
// (scopesOf). A block's order is not given when its rows name two or more
// transactions one of which has no stored position, when a row of it is
// order unconfirmed in the joint calculation (orderGroups with strict,
// which marks those rows here and only here, so a single wallet's report is
// unchanged), or when a wallet's rows of one transaction include two or
// more that name no message besides the fee (unplacedRowBlocks).
//
// A transfer in a block where a wallet of the set moves a reward to a
// withdraw address in the same asset class (assetClasses) is not paired
// either, however its order is given: which reward lots a move takes and
// which lots a transfer beside it carries meet in one queue, so both legs
// carry ownUnpairedRewardMove. A move of another asset class never shares
// a queue with the transfer and does not stop it.
//
// Then it pairs the withdraw-address moves from one wallet of the set to
// another (pairRewardMoves), whose reward lots the lot engines then carry to
// the receiving wallet. A move with no message, or in a block or stretch
// whose order is not given, carries nothing and its rows are marked
// ownUnpairedOrderUnconfirmed; a move of a class and block where an own
// transfer was left unpaired for a reward move carries nothing either and
// its rows are marked ownUnpairedRewardMove. Every other row of a move
// between two wallets of the set that is not carried, one the lot engines
// pass by or whose other side was not read, is marked
// ownUnpairedMoveNotCarried.
//
// Last the carry check (decideCarries, order_oracle.go) computes, for the
// lot queues the carries touch, the lot engines' figures under every order
// of execution the stored facts allow (chainOrders), and keeps a carry only
// where they all agree with the report's own; it unpairs every other carry,
// every carry the check cannot replay within its bounds, and every move
// whose reward the sending wallet holds no lot for (the reward was tagged,
// excluded or held, or booked under another asset).
//
// Marking again gives what marking once gives: every pairing and mark an
// earlier call made is cleared first and the tag a paired leg had before is
// restored, so a leg is never both paired and marked unpaired. Rows are
// changed in place and returned.
func MarkOwnTransfers(rows []Row, wallets []string) []Row {
	return markOwnTransfers(rows, wallets, checkCarries)
}

// markOwnTransfers is MarkOwnTransfers with check as its carry check, so a
// test running in parallel can mark without the check and leave
// checkCarries alone.
func markOwnTransfers(rows []Row, wallets []string, check func([]Row)) []Row {
	for i := range rows {
		r := &rows[i]
		if r.OwnTransfer {
			r.UserTag = r.ownTag
		}
		r.OwnTransfer, r.ownPair, r.movePair, r.ownTag, r.OwnTransferUnpaired = false, 0, 0, "", ""
	}
	set := map[string]bool{}
	for _, w := range wallets {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
			set[w] = true
		}
	}
	if len(set) < 2 {
		return rows
	}
	type legKey struct {
		hash          string
		msg           uint
		sub           int
		denom, amount string
		from, to      string
	}
	outs, ins := map[legKey][]int{}, map[legKey][]int{}
	var order []legKey
	for i, r := range rows {
		from, to, wallet := strings.ToLower(r.From), strings.ToLower(r.To), strings.ToLower(r.wallet)
		if !ownTransferCandidate(r) || from == to || !set[from] || !set[to] {
			continue
		}
		k := legKey{strings.ToUpper(r.TxHash), r.MessageID, r.SubIndex, r.Denom, r.Amount.String(), from, to}
		switch {
		case r.Direction == apiOut && wallet == from:
			if len(outs[k]) == 0 && len(ins[k]) == 0 {
				order = append(order, k)
			}
			outs[k] = append(outs[k], i)
		case r.Direction == "in" && wallet == to:
			if len(outs[k]) == 0 && len(ins[k]) == 0 {
				order = append(order, k)
			}
			ins[k] = append(ins[k], i)
		}
	}
	scopes, class := scopesOf(rows), dayClasses(rows)
	open, moves := unplacedRowBlocks(rows), map[classBlock]bool{}
	for i, g := range orderGroups(rows, true) {
		if orderMarked(g) {
			rows[i].OrderUnconfirmed = true
		}
		if rows[i].OrderUnconfirmed {
			open[instantOf(rows[i])] = true
		}
		if rows[i].isRewardMove() && set[strings.ToLower(strings.TrimSpace(rows[i].wallet))] {
			moves[classBlock{instantOf(rows[i]), class(rows[i])}] = true
		}
	}
	unclear := func(r Row) bool { return r.MessageID == 0 || open[instantOf(r)] || len(scopes.of(r)) > 0 }
	walled := map[classBlock]bool{}
	hit := func(m map[classBlock]bool, r Row) bool { return m[classBlock{instantOf(r), class(r)}] }
	pair := 0
	for _, k := range order {
		o, in := outs[k], ins[k]
		if len(o) == 0 || len(o) != len(in) {
			continue
		}
		for j := range o {
			sent, got := &rows[o[j]], &rows[in[j]]
			if lotAsset(*sent) != lotAsset(*got) || sent.exportSymbol() != got.exportSymbol() {
				continue
			}
			if !autoTaggable(*sent) || !autoTaggable(*got) {
				continue
			}
			if unclear(*sent) || unclear(*got) {
				sent.OwnTransferUnpaired, got.OwnTransferUnpaired = ownUnpairedOrderUnconfirmed, ownUnpairedOrderUnconfirmed
				continue
			}
			if moves[classBlock{instantOf(*sent), class(*sent)}] || moves[classBlock{instantOf(*got), class(*got)}] {
				sent.OwnTransferUnpaired, got.OwnTransferUnpaired = ownUnpairedRewardMove, ownUnpairedRewardMove
				walled[classBlock{instantOf(*sent), class(*sent)}], walled[classBlock{instantOf(*got), class(*got)}] = true, true
				continue
			}
			pair++
			for _, leg := range []*Row{sent, got} {
				leg.ownTag, leg.UserTag, leg.OwnTransfer, leg.ownPair = leg.UserTag, TagInternalTransfer, true, pair
			}
		}
	}
	pairRewardMoves(rows, set, func(sent, got *Row) bool {
		switch {
		case unclear(*sent) || unclear(*got):
			sent.OwnTransferUnpaired, got.OwnTransferUnpaired = ownUnpairedOrderUnconfirmed, ownUnpairedOrderUnconfirmed
		case hit(walled, *sent) || hit(walled, *got):
			sent.OwnTransferUnpaired, got.OwnTransferUnpaired = ownUnpairedRewardMove, ownUnpairedRewardMove
		default:
			return true
		}
		return false
	})
	for i := range rows {
		r := &rows[i]
		from, to := strings.ToLower(r.From), strings.ToLower(r.To)
		if !r.isRewardMove() || from == to || !set[from] || !set[to] || r.movePair != 0 || r.OwnTransferUnpaired != "" {
			continue
		}
		switch {
		case unclear(*r):
			r.OwnTransferUnpaired = ownUnpairedOrderUnconfirmed
		case hit(walled, *r):
			r.OwnTransferUnpaired = ownUnpairedRewardMove
		default:
			r.OwnTransferUnpaired = ownUnpairedMoveNotCarried
		}
	}
	check(rows)
	return rows
}

// classBlock is a block and an asset class.
type classBlock struct {
	block execBlock
	class string
}

// instantOf is the block a row's chain ran it in, for a row of no
// transaction too (blockOf gives every such row one zero block), so an
// unordered block or a reward move refuses only the carries of its own
// block, never those of a block before or after it.
func instantOf(r Row) execBlock { return execBlock{r.ChainID, r.Time.UnixNano()} }

// assetClasses gives each row its asset class: assets the lot engines key
// a row's lots by (lotAsset for Form 8949, positionAsset for positions) are
// of one class where any row joins them, so lots of two classes never
// share a queue in either engine.
func assetClasses(rows []Row) func(Row) string {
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
	for _, r := range rows {
		a, b := find("l "+lotAsset(r)), find("p "+positionAsset(r))
		if a != b {
			parent[b] = a
		}
	}
	return func(r Row) string { return find("l " + lotAsset(r)) }
}

// dayClasses is assetClasses as of each row's UTC day: a row's class joins
// the assets the rows up to the end of its day join, so rows of a later day
// never change it (see decideCarries).
func dayClasses(rows []Row) func(Row) string {
	type dayAsset struct {
		day   int64
		asset string
	}
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return reportDay(rows[order[a]].Time) < reportDay(rows[order[b]].Time) })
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
	roots := map[dayAsset]string{}
	for start := 0; start < len(order); {
		day, end := reportDay(rows[order[start]].Time), start
		for ; end < len(order) && reportDay(rows[order[end]].Time) == day; end++ {
			r := rows[order[end]]
			if a, b := find("l "+lotAsset(r)), find("p "+positionAsset(r)); a != b {
				parent[b] = a
			}
		}
		for _, i := range order[start:end] {
			roots[dayAsset{day, lotAsset(rows[i])}] = find("l " + lotAsset(rows[i]))
		}
		start = end
	}
	return func(r Row) string {
		if c, ok := roots[dayAsset{reportDay(r.Time), lotAsset(r)}]; ok {
			return c
		}
		return find("l " + lotAsset(r))
	}
}

// unplacedRowBlocks is the blocks in which a wallet's rows of one
// transaction include two or more that name no message and are not its fee,
// as on rows of an earlier Hub chain: the stored facts give those rows no
// place against each other, so which lots an own transfer among them
// carries is not given. Rows the lot engines pass by do not count.
func unplacedRowBlocks(rows []Row) map[execBlock]bool {
	type view struct{ wallet, chain, hash string }
	count := map[view]int{}
	open := map[execBlock]bool{}
	for _, r := range rows {
		if r.TxHash == "" || r.MessageID != 0 || r.Category == apiFee || engineSkips(r) {
			continue
		}
		v := view{rowWalletKey(r), r.ChainID, strings.ToUpper(r.TxHash)}
		if count[v]++; count[v] > 1 {
			open[blockOf(r)] = true
		}
	}
	return open
}

// ownTransferCandidate reports whether a row can be one leg of an own
// transfer. A row waiting on a classification review is left alone until
// the person classifies it, as a row the asset review holds is.
func ownTransferCandidate(r Row) bool {
	return r.Category == apiTransfer && !r.isRewardMove() && r.wallet != "" && r.TxHash != "" &&
		r.Amount.IsPositive() && !r.Excluded && !r.FeeOutcomeUnknown && r.AssetIdentity == nil &&
		r.ManualBasisUSD == nil && r.ManualAcquiredDate == nil && semanticReviewReason(r) == ""
}

// autoTaggable reports whether the person's own tag leaves the row to the
// automatic one: no tag, or internal_transfer itself.
func autoTaggable(r Row) bool {
	return r.UserTag == "" || r.UserTag == TagInternalTransfer
}

// lotOrder is the order the lot engines replay rows in, a sorted copy: the
// total order of execBefore, with each row's lot tie stamped (its replay
// place in a single replay) and each move's rewards as rewardSpan.
// With perWallet each wallet's rows are ordered on their own, exactly as in
// its single-wallet report, and the wallets merge by one strict order of
// chain facts (jointWallets, joint_order.go), never by wallet address or
// read order, and a receiving leg of an own transfer or of a reward move
// between two wallets of the rows (MarkOwnTransfers) first runs the sending
// wallet up to and including the sending leg, so the coins arrive before a
// later row of the receiving wallet spends them.
func lotOrder(rows []Row, perWallet bool) []Row {
	sorted := make([]Row, len(rows))
	copy(sorted, rows)
	for i, s := range rewardSpans(sorted) {
		sorted[i].rewardSpan = s
	}
	if !perWallet {
		sortExecution(sorted)
		for i := range sorted {
			sorted[i].tie = lotTie{seq: i}
		}
		return sorted
	}
	order, _ := livePicks(sorted)
	return order
}

// lotPicks is the rows livePicks puts among their transaction's rows by
// their facts, in the order of rows.
func lotPicks(rows []Row) []bool {
	sorted := make([]Row, len(rows))
	copy(sorted, rows)
	for i, s := range rewardSpans(sorted) {
		sorted[i].rewardSpan = s
	}
	_, picks := livePicks(sorted)
	return picks
}

// livePicks is lotOrder with perWallet, and the rows it put among their
// transaction's rows by their facts (jointWallets): each row txFacts marks,
// and each row of a block whose order is unconfirmed (unconfirmedBlocks)
// that, as the block starts, has a carried lot in a queue its lots go to,
// or whose lots go to a queue a carry's sending leg takes lots from at or
// after the block, since which of the queue's lots the carry takes can
// hang on the order of the block's rows. Which lots a queue holds as a
// block starts depends only on the rows of earlier blocks, and which
// queues a carry sends from depends on no order, so each pass over the
// rows settles at least one more block, and the passes stop when the picks
// give themselves again.
func livePicks(rows []Row) ([]Row, []bool) {
	picks := make([]bool, len(rows))
	carries := false
	for i, r := range rows {
		picks[i] = r.txFacts
		carries = carries || r.carryPair() != 0
	}
	order := jointOrder(rows, picks)
	open := unconfirmedBlocks(rows)
	if !carries || len(open) == 0 {
		return order, picks
	}
	byBlock := map[execBlock][]Row{}
	for _, r := range rows {
		if b := blockOf(r); open[b] {
			byBlock[b] = append(byBlock[b], r)
		}
	}
	e, p := newEngine8949(true), newEnginePositions(true)
	for pass := 0; pass <= len(open); pass++ {
		live := liveQueues(order, byBlock)
		next, same := make([]bool, len(rows)), true
		for i, r := range rows {
			b := blockOf(r)
			next[i] = r.txFacts || open[b] && (live[liveQueue{b, "l" + e.key(r, lotAsset(r))}] || live[liveQueue{b, "p" + p.key(r)}])
			same = same && next[i] == picks[i]
		}
		if same {
			break
		}
		picks = next
		order = jointOrder(rows, picks)
	}
	return order, picks
}

// liveQueue is a queue, by engine and key, as a block starts.
type liveQueue struct {
	block execBlock
	queue string
}

// liveQueues runs the lot engines over order and gives each queue of a row
// of byBlock that holds a carried lot as the row's block starts, or that a
// carry's sending leg at or after the block's first row takes lots from.
func liveQueues(order []Row, byBlock map[execBlock][]Row) map[liveQueue]bool {
	e, p := newEngine8949(true), newEnginePositions(true)
	lastSend := map[string]int{}
	for i, r := range order {
		if r.carryPair() != 0 && r.Direction == apiOut {
			lastSend["l"+e.key(r, lotAsset(r))] = i + 1
			lastSend["p"+p.key(r)] = i + 1
		}
	}
	carried := func(q []lot) bool {
		for _, l := range q {
			if l.carried {
				return true
			}
		}
		return false
	}
	live := map[liveQueue]bool{}
	started := map[execBlock]bool{}
	for i, r := range order {
		if b := blockOf(r); len(byBlock[b]) > 0 && !started[b] {
			started[b] = true
			e.carry.before(e.lots, r, e.receiverKey)
			p.carry.before(p.lots, r, p.receiverKey)
			for _, x := range byBlock[b] {
				if k := e.key(x, lotAsset(x)); carried(e.lots[k]) || lastSend["l"+k] > i {
					live[liveQueue{b, "l" + k}] = true
				}
				if k := p.key(x); carried(p.lots[k]) || lastSend["p"+k] > i {
					live[liveQueue{b, "p" + k}] = true
				}
			}
		}
		e.step(r)
		p.step(r)
	}
	return live
}

// jointOrder merges the wallets' sequences of a copy of rows, pick as in
// jointWallets (see lotOrder).
func jointOrder(rows []Row, pick []bool) []Row {
	sorted := append([]Row(nil), rows...)
	joint := jointWallets(sorted, pick)
	seqs := map[string][]Row{}
	wallets := make([]string, 0, len(joint))
	for w, jw := range joint {
		wallets = append(wallets, w)
		seqs[w] = jw.rows
	}
	sort.Strings(wallets)
	m := jointMerge{seqs: seqs, next: map[string]int{}, sender: map[int]string{}, sent: map[int]bool{}, busy: map[string]bool{}, out: sorted[:0]}
	for _, w := range wallets {
		for _, r := range seqs[w] {
			if r.carryPair() != 0 && r.Direction == apiOut {
				m.sender[r.carryPair()] = w
			}
		}
	}
	for {
		pick := ""
		for _, w := range wallets {
			if m.next[w] >= len(seqs[w]) {
				continue
			}
			if pick == "" || joint[w].places[m.next[w]].before(joint[pick].places[m.next[pick]]) {
				pick = w
			}
		}
		if pick == "" {
			return m.out
		}
		m.step(pick)
	}
}

// pairRewardMoves pairs the two rows of each withdraw-address move from one
// wallet of the rows to another, each wallet's row read for its own side:
// the same transaction, message, position, denomination, amount, sender
// and receiver. The lot engines then carry the reward lots the sending side
// takes (takeRewardLots) to the receiving wallet with their basis, dates
// and reward identity, as an own transfer carries lots, instead of
// booking the receiver a new lot at the move's own price. Both wallets are of
// set, and carry says whether a matched move is paired. A move with no
// message changes no lot (moveRewardLots) and is not paired.
func pairRewardMoves(rows []Row, set map[string]bool, carry func(sent, got *Row) bool) {
	type moveKey struct {
		chain, hash   string
		msg           uint
		sub           int
		denom, amount string
		from, to      string
	}
	outs, ins := map[moveKey][]int{}, map[moveKey][]int{}
	var order []moveKey
	for i, r := range rows {
		from, to, wallet := strings.ToLower(r.From), strings.ToLower(r.To), strings.ToLower(strings.TrimSpace(r.wallet))
		if !r.isRewardMove() || r.MessageID == 0 || from == to || !set[from] || !set[to] || engineSkips(r) || !r.Amount.IsPositive() {
			continue
		}
		k := moveKey{r.ChainID, strings.ToUpper(r.TxHash), r.MessageID, r.SubIndex, r.Denom, r.Amount.String(), from, to}
		if len(outs[k]) == 0 && len(ins[k]) == 0 {
			order = append(order, k)
		}
		switch {
		case r.Direction == apiOut && wallet == from:
			outs[k] = append(outs[k], i)
		case r.Direction == "in" && wallet == to:
			ins[k] = append(ins[k], i)
		}
	}
	pair := 0
	for _, k := range order {
		o, in := outs[k], ins[k]
		if len(o) == 0 || len(o) != len(in) {
			continue
		}
		for j := range o {
			sent, got := &rows[o[j]], &rows[in[j]]
			if lotAsset(*sent) != lotAsset(*got) || sent.exportSymbol() != got.exportSymbol() || !carry(sent, got) {
				continue
			}
			pair++
			sent.movePair, got.movePair = pair, pair
		}
	}
}

// carryPair numbers the carry a row is one leg of: its own transfer, or,
// below zero, its reward move between two wallets of the rows.
func (r Row) carryPair() int {
	if r.ownPair != 0 {
		return r.ownPair
	}
	return -r.movePair
}

// engineSkips reports whether the lot engines pass a row by: excluded, a
// fee of unknown outcome, or an asset the review still holds.
func engineSkips(r Row) bool {
	return r.Excluded || r.FeeOutcomeUnknown || (r.AssetIdentity != nil && r.AssetDecision == nil)
}

// jointMerge interleaves the wallets' row sequences for lotOrder.
type jointMerge struct {
	seqs   map[string][]Row
	next   map[string]int
	sender map[int]string
	sent   map[int]bool
	busy   map[string]bool
	out    []Row
}

// step emits wallet w's next row. A receiving leg whose sending leg has not
// run first runs the sending wallet up to that leg. When the sending wallet
// is itself waiting on w (two own transfers crossing in one block), the leg
// goes as it is and ownTransferCarry holds it until its lots arrive. Only a
// block whose order is unconfirmed lets transfers cross, and MarkOwnTransfers
// pairs none there.
func (m *jointMerge) step(w string) {
	r := m.seqs[w][m.next[w]]
	pair := r.carryPair()
	if pair != 0 && r.Direction != apiOut && !m.sent[pair] {
		if from, ok := m.sender[pair]; ok && !m.busy[from] {
			m.busy[w] = true
			for !m.sent[pair] && m.next[from] < len(m.seqs[from]) {
				m.step(from)
			}
			m.busy[w] = false
		}
	}
	m.out = append(m.out, r)
	m.next[w]++
	if pair != 0 && r.Direction == apiOut {
		m.sent[pair] = true
	}
}

// ownTransferCarry moves lots across own transfers inside one engine run.
// The two legs of a transfer share a time, so either can come first: the
// sending leg takes the lots and holds them for the receiving leg, or the
// receiving leg waits for the sending leg. Own transfers pair only in
// blocks whose order is given (MarkOwnTransfers), where lotOrder runs every
// sending leg before its receiving leg, so what a sending leg cannot take
// arrives as a receipt from outside the wallet's view. A receiving leg still
// waiting when its block ends is booked the same way, as it would be without
// own transfers.
//
// A reward move between two wallets of the rows (pairRewardMoves) is carried
// the same way: its sending leg takes the reward lots of its withdrawal
// (takeRewardLots) and the receiving wallet holds those lots, with their
// basis, acquisition dates and reward identity. What the sending side has no
// reward lot for, and a receiving leg whose sending leg never ran, is booked
// as a move to a wallet outside the rows is (moveLot).
type ownTransferCarry struct {
	// failed is the carries the run could not carry whole, with the reason
	// the carry check (order_oracle.go) unpairs them by: a move whose reward
	// the sending wallet holds no lot for, and a carry one of whose legs
	// never ran.
	failed  map[int]string
	sent    map[int]ownTransferSent
	waiting map[int]Row
	// block is the chain and time of the receiving legs waiting, which all
	// come from one block.
	block struct {
		chain string
		at    time.Time
	}
}

type ownTransferSent struct {
	lots  []lot
	short decimal.Decimal
	// from is the sending leg's lot key.
	from string
}

func newOwnTransferCarry() *ownTransferCarry {
	return &ownTransferCarry{failed: map[int]string{}, sent: map[int]ownTransferSent{}, waiting: map[int]Row{}}
}

// clone is a copy of c that shares no lot with it.
func (c *ownTransferCarry) clone() *ownTransferCarry {
	out := &ownTransferCarry{failed: map[int]string{}, sent: map[int]ownTransferSent{}, waiting: map[int]Row{}, block: c.block}
	for p, reason := range c.failed {
		out.failed[p] = reason
	}
	for p, s := range c.sent {
		s.lots = append([]lot(nil), s.lots...)
		out.sent[p] = s
	}
	for p, r := range c.waiting {
		out.waiting[p] = r
	}
	return out
}

// fail records the first reason carry pair could not be carried whole.
func (c *ownTransferCarry) fail(pair int, reason string) {
	if _, ok := c.failed[pair]; !ok {
		c.failed[pair] = reason
	}
}

// apply runs one leg of an own transfer or of a paired reward move against
// lots. k is the leg's own lot key and receiverKey gives the receiving
// leg's.
func (c *ownTransferCarry) apply(lots map[string][]lot, r Row, k string, receiverKey func(Row) string) {
	c.before(lots, r, receiverKey)
	c.block.chain, c.block.at = r.ChainID, r.Time
	defer c.clearBlock()
	pair := r.carryPair()
	if r.Direction == apiOut {
		var kept, taken []lot
		var short decimal.Decimal
		if r.isRewardMove() {
			kept, taken = takeRewardLots(lots[k], r, true)
			short = r.Amount
			for _, l := range taken {
				short = short.Sub(l.qty)
			}
			if short.IsPositive() {
				c.fail(pair, ownUnpairedMoveNotCarried)
			}
		} else {
			kept, taken, short = takeLotsFIFO(lots[k], r.Amount)
		}
		lots[k] = kept
		sent := ownTransferSent{lots: taken, short: short, from: k}
		if in, ok := c.waiting[pair]; ok {
			delete(c.waiting, pair)
			rk := receiverKey(in)
			lots[rk] = receiveOwnLots(lots[rk], sent, in)
			return
		}
		c.sent[pair] = sent
		return
	}
	if sent, ok := c.sent[pair]; ok {
		delete(c.sent, pair)
		lots[k] = receiveOwnLots(lots[k], sent, r)
		return
	}
	c.waiting[pair] = r
}

// unmatched is the reason a carry one of whose legs never ran is unpaired.
func unmatched(pair int) string {
	if pair < 0 {
		return ownUnpairedMoveNotCarried
	}
	return ownUnpairedOrderUnconfirmed
}

// close ends an engine run: it books the receiving legs still waiting and
// records each carry one of whose legs never ran.
func (c *ownTransferCarry) close(lots map[string][]lot, receiverKey func(Row) string) {
	c.finish(lots, receiverKey)
	for p := range c.sent {
		c.fail(p, unmatched(p))
	}
}

// before closes the block of the receiving legs waiting when r is a row of
// a later block. The engines call it ahead of every row, so a waiting leg is
// booked before any row of the next block runs.
func (c *ownTransferCarry) before(lots map[string][]lot, r Row, receiverKey func(Row) string) {
	if len(c.waiting) == 0 {
		return
	}
	if r.ChainID != c.block.chain || !r.Time.Equal(c.block.at) {
		c.finish(lots, receiverKey)
	}
}

// finish books each receiving leg whose sending leg never ran, in pair
// order, as a receipt from outside the wallet's view, as it would be
// without own transfers.
func (c *ownTransferCarry) finish(lots map[string][]lot, receiverKey func(Row) string) {
	pairs := make([]int, 0, len(c.waiting))
	for p := range c.waiting {
		pairs = append(pairs, p)
	}
	sort.Ints(pairs)
	for _, p := range pairs {
		in := c.waiting[p]
		rk := receiverKey(in)
		c.fail(p, unmatched(p))
		lots[rk] = receiveOwnLots(lots[rk], ownTransferSent{short: in.Amount}, in)
	}
	c.waiting = map[int]Row{}
	c.clearBlock()
}

// clearBlock forgets the block of the waiting legs once none is left. Only
// a waiting leg reads it, and the next carried leg sets it again, so this
// changes no figure; it keeps two runs that hold the same lots in one
// state for the carry check's merge key.
func (c *ownTransferCarry) clearBlock() {
	if len(c.waiting) == 0 {
		c.block.chain, c.block.at = "", time.Time{}
	}
}

// takeLotsFIFO takes amount from the front of q, splitting the last lot it
// touches. It returns the lots left, the lots taken with their dates, basis
// and flags, and the part of amount no lot covered.
func takeLotsFIFO(q []lot, amount decimal.Decimal) (kept, taken []lot, short decimal.Decimal) {
	remaining := amount
	for remaining.IsPositive() && len(q) > 0 {
		l := q[0]
		take := decimal.Min(remaining, l.qty)
		t := l
		t.qty = take
		taken = append(taken, t)
		remaining = remaining.Sub(take)
		if take.Equal(l.qty) {
			q = q[1:]
		} else {
			q[0].qty = l.qty.Sub(take)
		}
	}
	return q, taken, remaining
}

// receiveOwnLots adds an own transfer's lots to the receiving wallet's queue
// in acquisition order (sortLots), each keeping the place it was acquired
// at. The part the sender had no lot for arrives as a
// receipt does without own transfers: at the transfer's time and price, with
// unknown basis. On a reward move it arrives as the move's own lot
// (moveLot), as without the carry.
func receiveOwnLots(q []lot, sent ownTransferSent, in Row) []lot {
	for _, l := range sent.lots {
		l.carried = true
		q = append(q, l)
	}
	switch {
	case !sent.short.IsPositive():
	case in.isRewardMove():
		l := moveLot(in)
		l.qty = sent.short
		q = append(q, l)
	default:
		q = append(q, lot{qty: sent.short, cost: in.PriceUSD, date: in.Time, basisUnknown: true, userPriced: in.PriceUserSupplied, denom: in.Denom, tie: in.tie})
	}
	sortLots(q)
	return q
}

// hasOwnTransferUnpaired reports whether any row is a leg of an own transfer
// left unpaired.
func hasOwnTransferUnpaired(rows []Row) bool {
	for _, r := range rows {
		if r.OwnTransferUnpaired != "" {
			return true
		}
	}
	return false
}

// hasOwnTransfer reports whether any row is a leg of an own transfer.
func hasOwnTransfer(rows []Row) bool {
	for _, r := range rows {
		if r.OwnTransfer {
			return true
		}
	}
	return false
}

// ownTransferText is a row's Own Transfer preview cell.
func ownTransferText(r Row) string {
	if r.OwnTransfer {
		return ownTransfersAuto
	}
	return ""
}
