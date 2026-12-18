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
	wallets, err := ownTransferWallets(r.URL.Query(), addr)
	if err != nil {
		return nil, false, err
	}
	if wallets == nil {
		rows, err = s.rowsForRequest(r, chain, []string{addr}, start, end)
		return rows, false, err
	}
	rows, err = s.rowsForRequest(r, chain, wallets, start, end)
	if err != nil {
		return nil, false, err
	}
	return MarkOwnTransfers(rows, wallets), true, nil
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
// is not paired. Rows are changed in place and returned.
func MarkOwnTransfers(rows []Row, wallets []string) []Row {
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
			pair++
			for _, leg := range []*Row{sent, got} {
				leg.UserTag, leg.OwnTransfer, leg.ownPair = TagInternalTransfer, true, pair
			}
		}
	}
	return rows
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
// total order of execBefore, with each row's place in it stamped as replay.
// With perWallet each wallet's rows are ordered on their own, exactly as in
// its single-wallet report, and the wallets merge by the same order. Where
// it cannot compare two wallets' rows (two transactions the index gives no
// position, or none of an earlier chain), the wallets take turns in address
// order, rows of unconfirmed groups by orderRank, and a receiving leg of an
// own transfer first runs the sending wallet up to and including the sending
// leg, so the coins arrive before a later row of the receiving wallet spends
// them. A block with an own transfer whose transaction order is unconfirmed
// then takes the order ownBlockOrder gives it, by assetOf, the engine's lot
// asset.
func lotOrder(rows []Row, perWallet bool, assetOf func(Row) string) []Row {
	sorted := make([]Row, len(rows))
	copy(sorted, rows)
	if !perWallet {
		sortExecution(sorted)
		for i := range sorted {
			sorted[i].replay = i
		}
		return sorted
	}
	seqs := map[string][]Row{}
	for _, r := range sorted {
		w := strings.ToLower(strings.TrimSpace(r.wallet))
		seqs[w] = append(seqs[w], r)
	}
	wallets := make([]string, 0, len(seqs))
	keys := map[string][]execKey{}
	for w := range seqs {
		wallets = append(wallets, w)
		sortExecution(seqs[w])
		keys[w] = execKeys(seqs[w])
	}
	sort.Strings(wallets)
	m := jointMerge{seqs: seqs, next: map[string]int{}, sender: map[int]string{}, sent: map[int]bool{}, busy: map[string]bool{}, out: sorted[:0]}
	for _, w := range wallets {
		for _, r := range seqs[w] {
			if r.ownPair != 0 && r.Direction == apiOut {
				m.sender[r.ownPair] = w
			}
		}
	}
	for {
		pick := ""
		for _, w := range wallets {
			if m.next[w] >= len(seqs[w]) {
				continue
			}
			if pick == "" || walletRowBefore(seqs[w][m.next[w]], keys[w][m.next[w]], seqs[pick][m.next[pick]], keys[pick][m.next[pick]]) {
				pick = w
			}
		}
		if pick == "" {
			orderOpenOwnBlocks(m.out, assetOf)
			for i := range m.out {
				m.out[i].replay = i
			}
			return m.out
		}
		m.step(pick)
	}
}

// walletRowBefore compares the next rows of two wallets by the total order,
// leaving out what only orders one wallet's own rows: the read place of a
// transaction the index gives no position, unless both rows belong to that
// one transaction, and the read place of a row of an unconfirmed group,
// where only orderRank compares.
func walletRowBefore(a Row, ka execKey, b Row, kb execKey) bool {
	if ka.unplaced != 0 && kb.unplaced != 0 && ka.era == kb.era && ka.time.Equal(kb.time) && ka.phase == kb.phase {
		if ka.unplaced == 2 && kb.unplaced == 2 {
			return ka.rank < kb.rank
		}
		if ka.unplaced != kb.unplaced || a.TxHash == "" || a.TxHash != b.TxHash || a.ChainID != b.ChainID {
			return false
		}
		ka.firstAt, kb.firstAt = 0, 0
	}
	if ka.same(kb) {
		return false
	}
	return ka.placeBefore(kb)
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
// block whose order is unconfirmed lets transfers cross, and
// orderOpenOwnBlocks orders such a block again.
func (m *jointMerge) step(w string) {
	r := m.seqs[w][m.next[w]]
	if r.ownPair != 0 && r.Direction != apiOut && !m.sent[r.ownPair] {
		if from, ok := m.sender[r.ownPair]; ok && !m.busy[from] {
			m.busy[w] = true
			for !m.sent[r.ownPair] && m.next[from] < len(m.seqs[from]) {
				m.step(from)
			}
			m.busy[w] = false
		}
	}
	m.out = append(m.out, r)
	m.next[w]++
	if r.ownPair != 0 && r.Direction == apiOut {
		m.sent[r.ownPair] = true
	}
}

// orderOpenOwnBlocks gives the rows of each block that holds an own transfer
// and whose transaction order is unconfirmed among all the rows (the block
// rule of orderGroupsOf: the rows name two or more transactions of it, one
// without a stored position) the order ownBlockOrder gives them, in the
// places the merge gave the block's transaction rows. Every other row keeps
// its place.
func orderOpenOwnBlocks(rows []Row, assetOf func(Row) string) {
	type blockID struct {
		chain string
		at    int64
	}
	type block struct {
		hashes   map[string]bool
		unplaced bool
		slots    []int
	}
	blocks := map[blockID]*block{}
	var ids []blockID
	for _, r := range rows {
		if id := (blockID{r.ChainID, r.Time.UnixNano()}); r.ownPair != 0 && blocks[id] == nil {
			blocks[id] = &block{hashes: map[string]bool{}}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	for i, r := range rows {
		b := blocks[blockID{r.ChainID, r.Time.UnixNano()}]
		if b == nil || r.TxHash == "" {
			continue
		}
		b.hashes[r.TxHash] = true
		b.unplaced = b.unplaced || !r.hasTxSeq
		b.slots = append(b.slots, i)
	}
	for _, id := range ids {
		b := blocks[id]
		if len(b.hashes) < 2 || !b.unplaced {
			continue
		}
		in := make([]Row, len(b.slots))
		for j, s := range b.slots {
			in[j] = rows[s]
		}
		in = ownBlockOrder(in, assetOf)
		for j, s := range b.slots {
			rows[s] = in[j]
		}
	}
}

// ownEdge is an own transfer of one asset inside a block: from sends amount
// to to, by the sending leg out and the receiving leg in.
type ownEdge struct {
	from, to string
	amount   decimal.Decimal
	out, in  int
}

// ownBlockOrder orders the rows of one block whose transaction order is
// unconfirmed, with own transfers in it, so that the lots every wallet ends
// with depend on the rows alone, never on the order they were read in, and
// no wallet makes up a coin its own net flow in the block funds.
//
// The chain ran the block in an order in which no balance went below zero,
// but which one is not stored. What every order shares is each wallet's net
// flow of each asset: what it held, plus what it received, minus what it
// sent, spent and paid in fees. So the block is replayed in an order in
// which each wallet, asset by asset, first receives everything and then
// spends, and every sending leg runs before its receiving leg:
//
//  1. coins that go round a cycle of own transfers (A to B and B back to A,
//     or round three wallets) never leave: around each cycle, found in a
//     fixed order, every transfer carries that much less (the copies'
//     Amount on both legs), until no cycle is left;
//  2. what is left of the transfers orders the wallets of each asset, every
//     sender before its receivers, wallets by address where nothing orders
//     them;
//  3. each wallet's rows go receipts first, then withdraw-address moves,
//     then spends (orderRank), and by transaction, message, row and content
//     inside each.
//
// A sending leg then has every coin its wallet gets in the block, so what it
// cannot take was never there in our view and arrives at the receiver as a
// receipt from outside it; a spend that finds too few lots is short for the
// same reason. Each wallet ends the block holding its net flow, or nothing
// where that is negative, and exactly the negative part of it is made up,
// once. Which lots a transfer that partly went round carries is a choice,
// the same one in every read order, and the block's rows are all marked
// OrderUnconfirmed for review.
func ownBlockOrder(rows []Row, assetOf func(Row) string) []Row {
	sort.SliceStable(rows, func(i, j int) bool { return ownRowBefore(rows[i], rows[j]) })
	wallet := func(r Row) string { return strings.ToLower(strings.TrimSpace(r.wallet)) }
	inAt := map[int]int{}
	for i, r := range rows {
		if r.ownPair != 0 && r.Direction != apiOut {
			inAt[r.ownPair] = i
		}
	}
	edges := map[string][]ownEdge{}
	for i, r := range rows {
		if r.ownPair == 0 || r.Direction != apiOut {
			continue
		}
		in, ok := inAt[r.ownPair]
		if !ok {
			continue
		}
		a := assetOf(r)
		edges[a] = append(edges[a], ownEdge{from: wallet(r), to: wallet(rows[in]), amount: r.Amount, out: i, in: in})
	}
	for _, es := range edges {
		cancelOwnCycles(es)
		for _, e := range es {
			rows[e.out].Amount, rows[e.in].Amount = e.amount, e.amount
		}
	}
	byAsset := map[string]map[string][]Row{}
	for _, r := range rows {
		a, w := assetOf(r), wallet(r)
		if byAsset[a] == nil {
			byAsset[a] = map[string][]Row{}
		}
		byAsset[a][w] = append(byAsset[a][w], r)
	}
	assets := make([]string, 0, len(byAsset))
	for a := range byAsset {
		assets = append(assets, a)
	}
	sort.Strings(assets)
	out := make([]Row, 0, len(rows))
	for _, a := range assets {
		for _, w := range ownWalletOrder(byAsset[a], edges[a]) {
			out = append(out, byAsset[a][w]...)
		}
	}
	return out
}

// ownWalletOrder orders the wallets of one asset's rows so that every
// sender of a transfer with an amount left comes before its receiver, the
// first wallet by address of those free to go each time.
func ownWalletOrder(rows map[string][]Row, edges []ownEdge) []string {
	wallets := make([]string, 0, len(rows))
	for w := range rows {
		wallets = append(wallets, w)
	}
	sort.Strings(wallets)
	waits := map[string]int{}
	for _, e := range edges {
		if e.amount.IsPositive() {
			waits[e.to]++
		}
	}
	done := map[string]bool{}
	order := make([]string, 0, len(wallets))
	for len(order) < len(wallets) {
		next := ""
		for _, w := range wallets {
			if !done[w] && waits[w] == 0 {
				next = w
				break
			}
		}
		if next == "" {
			for _, w := range wallets {
				if !done[w] {
					next = w
					break
				}
			}
		}
		done[next] = true
		order = append(order, next)
		for _, e := range edges {
			if e.from == next && e.amount.IsPositive() {
				waits[e.to]--
			}
		}
	}
	return order
}

// cancelOwnCycles takes from each cycle of transfers, the first that
// ownCycle finds each time, the least amount any transfer of it carries,
// until no cycle is left. Each pass empties a transfer, so it ends, and
// every wallet on a cycle sends what it receives around it, so no wallet's
// net flow changes.
func cancelOwnCycles(edges []ownEdge) {
	for {
		cycle := ownCycle(edges)
		if cycle == nil {
			return
		}
		least := edges[cycle[0]].amount
		for _, i := range cycle[1:] {
			least = decimal.Min(least, edges[i].amount)
		}
		for _, i := range cycle {
			edges[i].amount = edges[i].amount.Sub(least)
		}
	}
}

// ownCycle finds a cycle of transfers with an amount left by a depth-first
// search from the wallets in address order, along each wallet's transfers in
// their order, and returns its transfers.
func ownCycle(edges []ownEdge) []int {
	from := map[string][]int{}
	var wallets []string
	for i, e := range edges {
		if !e.amount.IsPositive() {
			continue
		}
		if len(from[e.from]) == 0 {
			wallets = append(wallets, e.from)
		}
		from[e.from] = append(from[e.from], i)
	}
	sort.Strings(wallets)
	const onPath, finished = 1, 2
	state := map[string]int{}
	var path []int
	var visit func(w string) []int
	visit = func(w string) []int {
		state[w] = onPath
		for _, i := range from[w] {
			to := edges[i].to
			switch state[to] {
			case onPath:
				for j := range path {
					if edges[path[j]].from == to {
						return append(append([]int(nil), path[j:]...), i)
					}
				}
				return []int{i}
			case 0:
				path = append(path, i)
				if c := visit(to); c != nil {
					return c
				}
				path = path[:len(path)-1]
			}
		}
		state[w] = finished
		return nil
	}
	for _, w := range wallets {
		if state[w] == 0 {
			if c := visit(w); c != nil {
				return c
			}
		}
	}
	return nil
}

// ownRowBefore orders the rows of a block whose order is unconfirmed by
// what they are, never by where they were read: orderRank, then the
// transaction, its fee before its messages, the message, the row, and the
// rest of the row's content.
func ownRowBefore(a, b Row) bool {
	part := func(r Row) int {
		switch {
		case r.MessageID == 0 && r.Category == apiFee:
			return 0
		case r.MessageID == 0:
			return 2
		}
		return 1
	}
	indexed := func(r Row) int {
		if r.hasMessageIndex {
			return 0
		}
		return 1
	}
	if ra, rb := orderRank(a), orderRank(b); ra != rb {
		return ra < rb
	}
	for _, c := range [][2]string{{a.ChainID, b.ChainID}, {a.TxHash, b.TxHash}} {
		if c[0] != c[1] {
			return c[0] < c[1]
		}
	}
	for _, c := range [][2]int{{part(a), part(b)}, {indexed(a), indexed(b)}, {a.MessageIndex, b.MessageIndex}, {int(a.MessageID), int(b.MessageID)}, {a.SubIndex, b.SubIndex}} {
		if c[0] != c[1] {
			return c[0] < c[1]
		}
	}
	for _, c := range [][2]string{{a.Direction, b.Direction}, {a.Category, b.Category}, {a.Denom, b.Denom}, {a.Symbol, b.Symbol}, {strings.ToLower(a.wallet), strings.ToLower(b.wallet)}, {a.From, b.From}, {a.To, b.To}} {
		if c[0] != c[1] {
			return c[0] < c[1]
		}
	}
	for _, c := range [][2]decimal.Decimal{{a.Amount, b.Amount}, {a.PriceUSD, b.PriceUSD}, {a.ValueUSD, b.ValueUSD}} {
		if n := c[0].Cmp(c[1]); n != 0 {
			return n < 0
		}
	}
	return false
}

// ownTransferCarry moves lots across own transfers inside one engine run.
// The two legs of a transfer share a time, so either can come first: the
// sending leg takes the lots and holds them for the receiving leg, or the
// receiving leg waits for the sending leg. In a block whose order is
// unconfirmed every sending leg with coins to carry runs before its
// receiving leg (ownBlockOrder), so what a sending leg cannot take is
// short for good and arrives as a receipt from outside the wallet's view. A
// receiving leg still waiting when its block ends is booked the same way,
// as it would be without own transfers.
type ownTransferCarry struct {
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
}

func newOwnTransferCarry() *ownTransferCarry {
	return &ownTransferCarry{sent: map[int]ownTransferSent{}, waiting: map[int]Row{}}
}

// apply runs one own-transfer leg against lots. k is the leg's own lot key
// and receiverKey gives the receiving leg's.
func (c *ownTransferCarry) apply(lots map[string][]lot, r Row, k string, receiverKey func(Row) string) {
	c.before(lots, r, receiverKey)
	c.block.chain, c.block.at = r.ChainID, r.Time
	if r.Direction == apiOut {
		kept, taken, short := takeLotsFIFO(lots[k], r.Amount)
		lots[k] = kept
		sent := ownTransferSent{lots: taken, short: short}
		if in, ok := c.waiting[r.ownPair]; ok {
			delete(c.waiting, r.ownPair)
			rk := receiverKey(in)
			lots[rk] = receiveOwnLots(lots[rk], sent, in)
			return
		}
		c.sent[r.ownPair] = sent
		return
	}
	if sent, ok := c.sent[r.ownPair]; ok {
		delete(c.sent, r.ownPair)
		lots[k] = receiveOwnLots(lots[k], sent, r)
		return
	}
	c.waiting[r.ownPair] = r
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
		lots[rk] = receiveOwnLots(lots[rk], ownTransferSent{short: in.Amount}, in)
	}
	c.waiting = map[int]Row{}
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
// unknown basis.
func receiveOwnLots(q []lot, sent ownTransferSent, in Row) []lot {
	q = append(q, sent.lots...)
	if sent.short.IsPositive() {
		q = append(q, lot{qty: sent.short, cost: in.PriceUSD, date: in.Time, basisUnknown: true, userPriced: in.PriceUserSupplied, denom: in.Denom, seq: in.replay})
	}
	sortLots(q)
	return q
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
