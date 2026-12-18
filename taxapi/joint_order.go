package taxapi

import (
	"cmp"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// The joint calculation of several wallets replays each wallet's rows in the
// order of its own report (sortExecution) and merges the wallets by one
// strict order built from chain facts alone, never from a wallet's address
// or the order rows were read in.
//
// A row's facts (rowFacts) are its chain era, block time, phase, chain, the
// transaction's stored position or else its hash, fee before messages, the
// message's index or else its id, the row's position (a withdraw-address
// move at the reward row it follows, a made-up leg after its stored row),
// then sending before receiving, category, denomination, amount and price.
//
// Inside one wallet's sequence some rows have no order the chain gives: rows
// whose place the stored facts leave equal, the transactions of a block
// without stored positions, which keep their read order, and the rows of a
// block whose order is unconfirmed. Each such run is a read group
// (readGroups). Before it sorts a wallet's rows, the joint calculation puts
// the rows of each transaction that hold a carried asset in the order of
// their facts, each taking a place one of them was read in (txOrdered), so a
// transaction's stored message order holds even inside a read group, and a
// wallet's sequence is its own report's sequence for that read order. A row
// holds a carried asset (carriedRows) when its asset class, as of the end of
// its UTC day, holds a leg of a carry of its wallet on that day or before:
// every other row keeps its read place, exactly as in the wallet's own
// report, so a wallet whose transfers are all unpaired gives its own
// report's figures, and rows of a later day never change an earlier day's.
// Cutting a wallet's sequence only where every row before the cut has
// smaller facts than every row after it, and never inside a read group,
// gives tie units (tieUnits): sets of rows that do not depend on the read
// order, in an order their facts give. Every unit of every wallet is
// ranked by its sorted facts, so a unit's rank is a chain fact, and a row's
// tie (lotTie) is its unit's rank and its place inside the unit. Along a
// wallet's sequence the ties rise strictly, so each wallet keeps exactly the
// order of its own report on those rows.
//
// Lots use tie units of their own, made only of the rows that acquire a lot,
// one set per asset class (lotClasses), so rows of another asset never join
// an asset's units. A lot keeps the tie of the row that acquired it when an
// own transfer or a withdraw-address move carries it to another wallet:
// lots of one date in a queue go by tie, so a carried lot and a receiver's
// own lot of one date are ordered by the chain facts of the rows that
// acquired them, in every read order and whatever the wallets are called.

// lotTie orders lots of one acquisition date: unit is the rank of the tie
// unit of the row that acquired the lot and seq its place in that unit. A
// single-wallet replay stamps unit 0 and the row's replay place.
type lotTie struct{ unit, seq int }

func (t lotTie) before(o lotTie) bool {
	if t.unit != o.unit {
		return t.unit < o.unit
	}
	return t.seq < o.seq
}

// rowFacts is what the chain says of a row's place, without its wallet or
// read place (see above).
type rowFacts struct {
	era                   int
	time                  time.Time
	phase                 int
	chain                 string
	txKind                int
	tx                    uint64
	hash                  string
	rest                  int
	msgKind               int
	msg                   int
	msgID                 uint
	pos, tier, sub, after int
	in                    bool
	category, denom       string
	amount, price         decimal.Decimal
}

func factsOf(r Row) rowFacts {
	f := rowFacts{
		era: eraRank(r.ChainID), time: r.Time, phase: rowPhase(r), chain: r.ChainID,
		hash: strings.ToUpper(r.TxHash), in: r.Direction != apiOut,
		category: r.Category, denom: r.Denom, amount: r.Amount, price: r.PriceUSD,
	}
	switch {
	case r.hasTxSeq:
		f.tx = r.txSeq
	case r.TxHash != "":
		f.txKind = 1
	default:
		f.txKind = 2
	}
	switch {
	case r.MessageID == 0 && r.Category == apiFee:
	case r.MessageID != 0:
		f.rest = 1
	default:
		f.rest = 2
	}
	if r.hasMessageIndex {
		f.msg = r.MessageIndex
	} else {
		f.msgKind, f.msgID = 1, r.MessageID
	}
	if r.SubIndex < 0 {
		host, nth := legHost(r.SubIndex)
		f.pos, f.sub, f.after = host, host, 1+nth
		return f
	}
	f.pos, f.sub = r.SubIndex, r.SubIndex
	if a, ok := r.moveRewardSub(); ok {
		f.pos, f.tier = a, 1
	}
	return f
}

// compare orders two rows' facts lexicographically, field by field.
func (f rowFacts) compare(o rowFacts) int {
	for _, c := range []int{
		cmp.Compare(f.era, o.era), f.time.Compare(o.time), cmp.Compare(f.phase, o.phase),
		strings.Compare(f.chain, o.chain), cmp.Compare(f.txKind, o.txKind), cmp.Compare(f.tx, o.tx),
		strings.Compare(f.hash, o.hash), cmp.Compare(f.rest, o.rest), cmp.Compare(f.msgKind, o.msgKind),
		cmp.Compare(f.msg, o.msg), cmp.Compare(f.msgID, o.msgID), cmp.Compare(f.pos, o.pos),
		cmp.Compare(f.tier, o.tier), cmp.Compare(f.sub, o.sub), cmp.Compare(f.after, o.after),
		boolCompare(f.in, o.in), strings.Compare(f.category, o.category), strings.Compare(f.denom, o.denom),
		f.amount.Cmp(o.amount), f.price.Cmp(o.price),
	} {
		if c != 0 {
			return c
		}
	}
	return 0
}

func boolCompare(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// readGroups numbers the read groups of a wallet's sorted rows (see above):
// consecutive rows whose keys differ only in read place, where all the rows
// of a block's transactions without a stored position count as one, since
// they keep the order they were read in.
func readGroups(keys []execKey) []int {
	type span struct {
		era   int
		at    int64
		phase int
	}
	spanOf := func(k execKey) span { return span{k.era, k.time.UnixNano(), k.phase} }
	firsts := map[span]map[int]bool{}
	for _, k := range keys {
		if k.unplaced != 1 {
			continue
		}
		if firsts[spanOf(k)] == nil {
			firsts[spanOf(k)] = map[int]bool{}
		}
		firsts[spanOf(k)][k.firstAt] = true
	}
	reduced := func(k execKey) execKey {
		if k.unplaced == 1 && len(firsts[spanOf(k)]) > 1 {
			return execKey{era: k.era, time: k.time, phase: k.phase, unplaced: 1}
		}
		k.read = 0
		return k
	}
	out := make([]int, len(keys))
	for i := 1; i < len(keys); i++ {
		out[i] = out[i-1]
		if !reduced(keys[i-1]).same(reduced(keys[i])) {
			out[i]++
		}
	}
	return out
}

// txOrdered puts the rows each wallet read for one transaction that pick
// selects in the order of their facts, each such row taking a place one of
// them was read in, and leaves every other row where it is. Rows read in
// orders that differ only inside transactions come out the same on the
// selected rows, but for the order of rows whose facts are equal.
func txOrdered(rows []Row, pick []bool) {
	type txKey struct{ wallet, chain, hash string }
	places := map[txKey][]int{}
	var keys []txKey
	for i, r := range rows {
		if r.TxHash == "" || !pick[i] {
			continue
		}
		k := txKey{strings.ToLower(strings.TrimSpace(r.wallet)), r.ChainID, strings.ToUpper(r.TxHash)}
		if places[k] == nil {
			keys = append(keys, k)
		}
		places[k] = append(places[k], i)
	}
	for _, k := range keys {
		at := places[k]
		if len(at) < 2 {
			continue
		}
		tx := make([]Row, len(at))
		facts := make([]rowFacts, len(at))
		for n, i := range at {
			tx[n], facts[n] = rows[i], factsOf(rows[i])
		}
		order := make([]int, len(at))
		for n := range order {
			order[n] = n
		}
		sort.SliceStable(order, func(a, b int) bool { return facts[order[a]].compare(facts[order[b]]) < 0 })
		for n, i := range at {
			rows[i] = tx[order[n]]
		}
	}
}

// tieUnits splits members, indexes of a wallet's sorted rows in their order,
// into tie units: a cut falls between two read groups, and only where every
// member before it has smaller facts than every member after it.
func tieUnits(facts []rowFacts, group []int, members []int) [][]int {
	var elems [][]int
	for n, i := range members {
		if n > 0 && group[members[n-1]] == group[i] {
			elems[len(elems)-1] = append(elems[len(elems)-1], i)
			continue
		}
		elems = append(elems, []int{i})
	}
	if len(elems) == 0 {
		return nil
	}
	low := make([]int, len(elems))
	for e := len(elems) - 1; e >= 0; e-- {
		low[e] = elems[e][0]
		for _, i := range elems[e] {
			if facts[i].compare(facts[low[e]]) < 0 {
				low[e] = i
			}
		}
		if e+1 < len(elems) && facts[low[e+1]].compare(facts[low[e]]) < 0 {
			low[e] = low[e+1]
		}
	}
	var units [][]int
	var unit []int
	high := -1
	for e, el := range elems {
		unit = append(unit, el...)
		for _, i := range el {
			if high < 0 || facts[i].compare(facts[high]) > 0 {
				high = i
			}
		}
		if e+1 == len(elems) || facts[high].compare(facts[low[e+1]]) < 0 {
			units = append(units, unit)
			unit, high = nil, -1
		}
	}
	return units
}

// tieUnit is one wallet's tie unit with its signature, the facts of its
// rows in order.
type tieUnit struct {
	sig    []rowFacts
	wallet *jointWallet
	rows   []int
}

func newTieUnit(w *jointWallet, facts []rowFacts, rows []int) *tieUnit {
	sig := make([]rowFacts, len(rows))
	for n, i := range rows {
		sig[n] = facts[i]
	}
	sort.SliceStable(sig, func(a, b int) bool { return sig[a].compare(sig[b]) < 0 })
	return &tieUnit{sig: sig, wallet: w, rows: rows}
}

func compareSigs(a, b []rowFacts) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := a[i].compare(b[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a), len(b))
}

// rankUnits gives each unit its rank among units, by signature; units of
// equal signatures share one.
func rankUnits(units []*tieUnit) []int {
	order := make([]int, len(units))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return compareSigs(units[order[a]].sig, units[order[b]].sig) < 0 })
	ranks := make([]int, len(units))
	rank := 0
	for n, u := range order {
		if n > 0 && compareSigs(units[order[n-1]].sig, units[u].sig) != 0 {
			rank++
		}
		ranks[u] = rank
	}
	return ranks
}

// lotClasses gives, for a wallet's sorted rows, the indexes of the rows that
// acquire a lot, one list per asset class in their order. A class joins
// every asset a lot engine keys such a row by (lotAsset for Form 8949,
// positionAsset for positions), so no two classes share a queue.
func lotClasses(rows []Row) [][]int {
	parent := map[string]string{}
	var find func(string) string
	find = func(a string) string {
		p, ok := parent[a]
		if !ok || p == a {
			parent[a] = a
			return a
		}
		root := find(p)
		parent[a] = root
		return root
	}
	acquires := func(r Row) bool { return r.Direction == "in" && r.Category != apiFee }
	for _, r := range rows {
		if acquires(r) {
			if a, b := find(lotAsset(r)), find(positionAsset(r)); a != b {
				parent[b] = a
			}
		}
	}
	index := map[string]int{}
	var classes [][]int
	for i, r := range rows {
		if !acquires(r) {
			continue
		}
		root := find(lotAsset(r))
		n, ok := index[root]
		if !ok {
			n = len(classes)
			index[root] = n
			classes = append(classes, nil)
		}
		classes[n] = append(classes[n], i)
	}
	return classes
}

// jointPlace is a row's place in the joint merge: its tie among all the
// wallets' rows, then its facts.
type jointPlace struct {
	tie   lotTie
	facts rowFacts
}

func (p jointPlace) before(o jointPlace) bool {
	if p.tie != o.tie {
		return p.tie.before(o.tie)
	}
	return p.facts.compare(o.facts) < 0
}

// jointWallet is one wallet's rows in the order of its own report, each
// stamped with its lot tie, and their places in the joint merge.
type jointWallet struct {
	rows   []Row
	places []jointPlace
}

// jointWallets sorts rows into each wallet's sequence, by the wallet the row
// was read for, and gives every row its lot tie and joint place (see
// above).
func jointWallets(rows []Row) map[string]*jointWallet {
	ws := map[string]*jointWallet{}
	picks := map[string][]bool{}
	carried := carriedRows(rows)
	for i, r := range rows {
		w := strings.ToLower(strings.TrimSpace(r.wallet))
		if ws[w] == nil {
			ws[w] = &jointWallet{}
		}
		ws[w].rows = append(ws[w].rows, r)
		picks[w] = append(picks[w], carried[i] || r.txFacts)
	}
	var lots, merge []*tieUnit
	for k, w := range ws {
		txOrdered(w.rows, picks[k])
		sortExecution(w.rows)
		group := readGroups(execKeys(w.rows))
		facts := make([]rowFacts, len(w.rows))
		all := make([]int, len(w.rows))
		for i, r := range w.rows {
			facts[i], all[i] = factsOf(r), i
		}
		w.places = make([]jointPlace, len(w.rows))
		for i := range w.places {
			w.places[i].facts = facts[i]
		}
		for _, class := range lotClasses(w.rows) {
			for _, u := range tieUnits(facts, group, class) {
				lots = append(lots, newTieUnit(w, facts, u))
			}
		}
		for _, u := range tieUnits(facts, group, all) {
			merge = append(merge, newTieUnit(w, facts, u))
		}
	}
	for n, rank := range rankUnits(lots) {
		for j, i := range lots[n].rows {
			lots[n].wallet.rows[i].tie = lotTie{rank, j}
		}
	}
	for n, rank := range rankUnits(merge) {
		for j, i := range merge[n].rows {
			merge[n].wallet.places[i].tie = lotTie{rank, j}
		}
	}
	return ws
}

// carriedRows marks each row whose asset class holds a leg of a carry of
// the row's wallet: a class joins every asset the rows through the end of
// the row's UTC day key a lot by (lotAsset, positionAsset), and the carry's
// leg is on that day or an earlier one.
func carriedRows(rows []Row) []bool {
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
	legs := map[string][]string{}
	out := make([]bool, len(rows))
	for start := 0; start < len(order); {
		day, end := reportDay(rows[order[start]].Time), start
		for ; end < len(order) && reportDay(rows[order[end]].Time) == day; end++ {
			r := rows[order[end]]
			if a, b := find("l "+lotAsset(r)), find("p "+positionAsset(r)); a != b {
				parent[b] = a
			}
		}
		for _, i := range order[start:end] {
			if rows[i].carryPair() != 0 {
				w := rowWalletKey(rows[i])
				legs[w] = append(legs[w], "l "+lotAsset(rows[i]))
			}
		}
		for _, i := range order[start:end] {
			root := find("l " + lotAsset(rows[i]))
			for _, a := range legs[rowWalletKey(rows[i])] {
				if find(a) == root {
					out[i] = true
					break
				}
			}
		}
		start = end
	}
	return out
}
