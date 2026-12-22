package taxapi

import (
	"math/rand"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	"gorm.io/gorm"
)

// eighteenthReward is A's reward of one ATOM valued 5 in message 7.
func eighteenthReward() Row {
	r := ninthReward(ownWalletA, 0)
	r.PriceUSD, r.ValueUSD, r.ValidatorAddress = d(5), d(5), "first"
	return r
}

// eighteenthMove is both legs of A's withdraw-address move to B of the
// reward eighteenthReward pays.
func eighteenthMove() (Row, Row) {
	a, b := ownWalletA, ownWalletB
	return ninthMove(a, a, b, 1, anchoredMove(0)), ninthMove(b, a, b, 1, anchoredMove(0))
}

// eighteenthTransfer is both legs of a transfer of one ATOM from A to B in
// its own transaction, half an hour after the reward.
func eighteenthTransfer() (Row, Row) {
	a, b := ownWalletA, ownWalletB
	at := ownDay1.Add(30 * time.Minute)
	return ownLeg(a, a, b, "E", at, 1, 0), ownLeg(b, a, b, "E", at, 1, 0)
}

// eighteenthBetween reports whether r is a wallet's own row of a transfer
// or reward move between two different wallets of the set, the rows the
// matcher looks at, read here without the matcher.
func eighteenthBetween(r Row, set map[string]bool) bool {
	from, to, wallet := strings.ToLower(strings.TrimSpace(r.From)), strings.ToLower(strings.TrimSpace(r.To)), rowWalletKey(r)
	return r.Category == apiTransfer && from != to && set[from] && set[to] && (wallet == from || wallet == to)
}

// eighteenthUnpairedBeside is the index of a carry MarkOwnTransfers kept in
// the same component as a row between two wallets of the set that it did
// not pair, or -1. The components are joined here without ownSeen: every
// carry and every row eighteenthBetween names joins its sender's and
// receiver's lot nodes.
func eighteenthUnpairedBeside(rows []Row, wallets []string) int {
	set := map[string]bool{}
	for _, w := range wallets {
		set[strings.ToLower(strings.TrimSpace(w))] = true
	}
	class := assetClasses(rows)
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
	node := func(w string, r Row) string { return strings.ToLower(strings.TrimSpace(w)) + walletKeySep + class(r) }
	for _, r := range rows {
		if r.carryPair() != 0 || eighteenthBetween(r, set) {
			if a, b := find(node(r.From, r)), find(node(r.To, r)); a != b {
				parent[b] = a
			}
		}
	}
	open := map[string]bool{}
	for _, r := range rows {
		if eighteenthBetween(r, set) && r.carryPair() == 0 {
			open[find(node(r.wallet, r))] = true
		}
	}
	for i, r := range rows {
		if r.carryPair() != 0 && open[find(node(r.wallet, r))] {
			return i
		}
	}
	return -1
}

// Finding 1: both legs of A's move of a reward worth 5 to B are excluded,
// so the lot engines pass the move by and the matcher marks it
// move_not_carried. A later transfer of one ATOM from A to B, which B sells
// for 10, shares the move's component and is refused, so B's gain is 10, as
// with own transfers off, not 5.
func TestEighteenthExcludedMoveRefusesTheLaterCarry(t *testing.T) {
	x, y := eighteenthMove()
	x.Excluded, y.Excluded = true, true
	out, in, sale := seventeenthCarry()
	rows := []Row{eighteenthReward(), x, y, out, in, sale}
	seventeenthRefusedAsOff(t, rows, 3)
	if !rows[1].ownSeen || !rows[2].ownSeen {
		t.Fatalf("excluded move legs seen %t %t; want both seen", rows[1].ownSeen, rows[2].ownSeen)
	}
}

// Every reason the matcher can look at a transfer or reward move between
// two wallets of the set and leave it unpaired: each leaves the earlier
// event's legs seen, so a later carry from A to B in the same asset is
// refused and every wallet's report is its own with own transfers off.
func TestEighteenthEveryUnpairedReasonIsSeen(t *testing.T) {
	type event func() []Row
	move := func(change func(x, y *Row)) event {
		return func() []Row {
			x, y := eighteenthMove()
			change(&x, &y)
			return []Row{eighteenthReward(), x, y}
		}
	}
	transfer := func(change func(e, f *Row)) event {
		return func() []Row {
			e, f := eighteenthTransfer()
			change(&e, &f)
			return []Row{eighteenthReward(), e, f}
		}
	}
	held := func(r *Row) {
		r.AssetIdentity = &AssetIdentity{RecordID: "id", RawDenom: apiUatom, OfficialAtomMatch: true}
	}
	basis, acquired := d(1), ownDay1
	cases := []struct {
		name  string
		event event
	}{
		{"move, both legs excluded", move(func(x, y *Row) { x.Excluded, y.Excluded = true, true })},
		{"move, sending leg excluded", move(func(x, _ *Row) { x.Excluded = true })},
		{"move, receiving leg excluded", move(func(_, y *Row) { y.Excluded = true })},
		{"move, fee outcome unknown", move(func(x, y *Row) { x.FeeOutcomeUnknown, y.FeeOutcomeUnknown = true, true })},
		{"move, asset held for review", move(func(x, y *Row) { held(x); held(y) })},
		{"move, no message", move(func(x, y *Row) { x.MessageID, y.MessageID = 0, 0 })},
		{"move of nothing", move(func(x, y *Row) { x.Amount, y.Amount = d(0), d(0) })},
		{"move, other asset on the receiving leg", move(func(_, y *Row) { y.Symbol, y.Denom = "OSMO", "uosmo" })},
		{"move, receiving leg not read", func() []Row { x, _ := eighteenthMove(); return []Row{eighteenthReward(), x} }},
		{"move, sending leg not read", func() []Row { _, y := eighteenthMove(); return []Row{eighteenthReward(), y} }},
		{"move of an excluded reward", func() []Row {
			r := eighteenthReward()
			r.Excluded = true
			x, y := eighteenthMove()
			return []Row{r, x, y}
		}},
		{"transfer, both legs excluded", transfer(func(e, f *Row) { e.Excluded, f.Excluded = true, true })},
		{"transfer, sending leg excluded", transfer(func(e, _ *Row) { e.Excluded = true })},
		{"transfer, receiving leg excluded", transfer(func(_, f *Row) { f.Excluded = true })},
		{"transfer, fee outcome unknown", transfer(func(e, _ *Row) { e.FeeOutcomeUnknown = true })},
		{"transfer, asset held for review", transfer(func(e, f *Row) { held(e); held(f) })},
		{"transfer, asset reviewed", transfer(func(e, f *Row) {
			held(e)
			held(f)
			e.AssetDecision = &AssetDecision{Mode: AssetDecisionOverride}
			f.AssetDecision = &AssetDecision{Mode: AssetDecisionOverride}
		})},
		{"transfer, manual basis", transfer(func(_, f *Row) { f.ManualBasisUSD = &basis })},
		{"transfer, manual acquired date", transfer(func(_, f *Row) { f.ManualAcquiredDate = &acquired })},
		{"transfer, classification review", transfer(func(e, f *Row) {
			e.Detail, f.Detail = `{"review_required":"true"}`, `{"review_required":"true"}`
		})},
		{"transfer, no hash", transfer(func(e, f *Row) { e.TxHash, f.TxHash = "", "" })},
		{"transfer of nothing", transfer(func(e, f *Row) { e.Amount, f.Amount = d(0), d(0) })},
		{"transfer, tagged", transfer(func(_, f *Row) { f.UserTag = TagGift })},
		{"transfer, amounts differ", transfer(func(_, f *Row) { f.Amount = d(2) })},
		{"transfer, other asset on the receiving leg", transfer(func(_, f *Row) { f.Symbol, f.Denom = "OSMO", "uosmo" })},
		{"transfer, no message", transfer(func(e, f *Row) { e.MessageID, f.MessageID = 0, 0 })},
		{"transfer, receiving leg not read", func() []Row { e, _ := eighteenthTransfer(); return []Row{eighteenthReward(), e} }},
		{"transfer beside a reward move", func() []Row {
			x, y := eighteenthMove()
			a, b := ownWalletA, ownWalletB
			return []Row{eighteenthReward(), x, y, ninthSend(a, a, b, ninthTx, ownDay1), ninthSend(b, a, b, ninthTx, ownDay1)}
		}},
	}
	set := map[string]bool{strings.ToLower(ownWalletA): true, strings.ToLower(ownWalletB): true}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rows := c.event()
			n := len(rows)
			out, in, sale := seventeenthCarry()
			rows = append(rows, out, in, sale)
			seventeenthRefusedAsOff(t, rows, n)
			for i, r := range rows[:n] {
				if eighteenthBetween(r, set) && !r.ownSeen {
					t.Errorf("row %d of the event not seen (marked %q)", i, r.OwnTransferUnpaired)
				}
			}
		})
	}
}

// eighteenthKinds are the generators of finding 1.
var eighteenthKinds = []string{"excluded moves", "excluded transfer legs"}

// eighteenthHistory is days of two wallets' history of kind: each day each
// wallet now and then claims a reward of one ATOM and, for excluded moves,
// moves it to the other wallet, now and then transfers one ATOM to the
// other wallet, and now and then sells one, each in its own block, with
// prices from 1 to 9. About half the moves (excluded moves) or the
// transfers (excluded transfer legs) have one or both legs excluded.
func eighteenthHistory(seed int64, kind string, days int) ([]Row, []string) {
	rng := rand.New(rand.NewSource(seed))
	a, b := ownWalletA, ownWalletB
	var rows []Row
	n, msg := 0, uint(9000)
	next := func() string { n++; return "X" + strconv.Itoa(n) }
	price := func() int64 { return 1 + int64(rng.Intn(9)) }
	exclude := func(out, in *Row) {
		switch rng.Intn(6) {
		case 0:
			out.Excluded = true
		case 1:
			in.Excluded = true
		case 2:
			out.Excluded, in.Excluded = true, true
		}
	}
	for day := 0; day < days; day++ {
		base := ownDay1.AddDate(0, 0, day)
		slot := 0
		at := func() time.Time { slot++; return base.Add(time.Duration(slot) * time.Hour) }
		for _, w := range []string{a, b} {
			other := b
			if w == b {
				other = a
			}
			if rng.Float64() < 0.6 {
				h, t, p := next(), at(), price()
				r := ownReward(w, t, 1, p, msg)
				r.TxHash, r.RewardTrigger, r.ValidatorAddress = h, "claim", "V"
				rows = append(rows, r, ownFee(w, h, t))
				if kind == "excluded moves" && rng.Float64() < 0.6 {
					out, in := ownLeg(w, w, other, h, t, 1, p), ownLeg(other, w, other, h, t, 1, p)
					for _, m := range []*Row{&out, &in} {
						m.MessageID, m.SubIndex, m.RewardTrigger, m.Detail = msg, 1, tax.TriggerWithdrawAddress, anchoredMove(0)
					}
					exclude(&out, &in)
					rows = append(rows, out, in)
				}
				msg++
			}
			if rng.Float64() < 0.35 {
				h, t, p := next(), at(), price()
				out, in := ownLeg(w, w, other, h, t, 1, p), ownLeg(other, w, other, h, t, 1, p)
				out.MessageID, in.MessageID = msg, msg
				if kind == "excluded transfer legs" {
					exclude(&out, &in)
				}
				msg++
				rows = append(rows, out, in)
			}
			if rng.Float64() < 0.15 {
				h, t := next(), at()
				s := ownSale(w, t, 1, price())
				s.TxHash, s.MessageID = h, msg
				msg++
				rows = append(rows, s, ownFee(w, h, t))
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Time.Before(rows[j].Time) })
	return rows, ownTwoWallets()
}

// Over many histories of the excluded generators, no carry is kept in a
// component that holds a transfer or move between the wallets left
// unpaired, the components read without ownSeen, and the histories do
// hold excluded legs the matcher left unpaired.
func TestEighteenthExcludedHistoriesKeepNoCarryBesideUnpaired(t *testing.T) {
	seen, kept := 0, 0
	for seed := int64(1); seed <= 120; seed++ {
		for _, kind := range eighteenthKinds {
			rows, wallets := eighteenthHistory(seed, kind, 10)
			MarkOwnTransfers(rows, wallets)
			if i := eighteenthUnpairedBeside(rows, wallets); i >= 0 {
				t.Fatalf("%s seed %d: carry at row %d kept beside an unpaired row between the wallets", kind, seed, i)
			}
			for _, r := range rows {
				if r.Excluded && r.Category == apiTransfer && r.ownSeen {
					seen++
				}
				if r.Direction == apiOut && r.carryPair() != 0 {
					kept++
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no excluded leg was seen")
	}
	t.Logf("%d excluded legs seen, %d carries kept", seen, kept)
}

// eighteenthWideClaim is A's one claim message paying an ATOM reward, then
// rewards from validators other validators each in four other denoms, then
// another ATOM reward, and a later transfer of one ATOM from A to B that B
// sells.
func eighteenthWideClaim(validators int) []Row {
	rows := []Row{eighteenthReward()}
	for j := 1; j <= validators; j++ {
		for _, denom := range []string{"ibc/A", "ibc/B", "ibc/C", "ibc/D"} {
			z := ninthReward(ownWalletA, len(rows))
			z.Denom, z.Symbol, z.ValidatorAddress = denom, denom, strconv.Itoa(j)
			rows = append(rows, z)
		}
	}
	z := ninthReward(ownWalletA, len(rows))
	z.ValidatorAddress = "last"
	out, in, sale := seventeenthCarry()
	return append(rows, z, out, in, sale)
}

// eighteenthAlloc is the bytes MarkOwnTransfers allocates marking rows and
// the time it takes.
func eighteenthAlloc(rows []Row) (uint64, time.Duration) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	MarkOwnTransfers(rows, ownTwoWallets())
	took := time.Since(start)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, took
}

// Finding 2: a claim message with many validators paying four other
// denominations each between two ATOM rewards prunes to the ATOM rows in
// memory and time that grow about linearly with the validators: under
// 64 KiB a row at 10, 40 and 160 validators, and at most eight times as
// much at 160 validators as at 40 (four times the rows).
func TestEighteenthWideClaimPrunesInLinearMemory(t *testing.T) {
	alloc := map[int]uint64{}
	for _, n := range []int{10, 40, 160} {
		rows := eighteenthWideClaim(n)
		got, took := eighteenthAlloc(rows)
		alloc[n] = got
		t.Logf("%d validators, %d rows: %d KiB in %s", n, len(rows), got/1024, took.Round(time.Microsecond))
		if limit := uint64(len(rows)) * 64 << 10; got > limit {
			t.Fatalf("%d validators: %d KiB allocated, over %d KiB", n, got/1024, limit/1024)
		}
	}
	if alloc[160] > 8*alloc[40] {
		t.Errorf("160 validators allocate %d KiB, over eight times the %d KiB of 40", alloc[160]/1024, alloc[40]/1024)
	}
}

// Finding 3: a reward and a later own transfer sit in two transactions of
// one block. The review fingerprint reads each wallet transaction's stored
// position in its block, so a backfill of positions, which changes whether
// the carry is kept, changes the fingerprint. The digest is read through a
// mocked database that returns the transaction row with and without its
// position; the query must ask for it.
func TestEighteenthPositionBackfillChangesTheFingerprint(t *testing.T) {
	out, in, sale := seventeenthCarry()
	r := eighteenthReward()
	r.Time = out.Time
	kept := map[bool]bool{}
	for _, placed := range []bool{false, true} {
		rows := []Row{r, out, in, sale}
		for j := range rows {
			rows[j].hasTxSeq = placed
		}
		rows[1].txSeq, rows[2].txSeq = 1, 1
		MarkOwnTransfers(rows, ownTwoWallets())
		kept[placed] = rows[1].OwnTransfer
	}
	if kept[false] == kept[true] {
		t.Fatalf("the carry is kept %t with and without positions; the case does not turn on them", kept[true])
	}
	fingerprint := func(position string) (string, string) {
		s, m := correctionTestSQL(t, nil)
		var classification string
		s.db.Callback().Query().After("gorm:query").Register("eighteenth", func(d *gorm.DB) {
			if q := d.Statement.SQL.String(); strings.Contains(q, "wallet_t") {
				classification = q
			}
		})
		s.db.Callback().Row().After("gorm:row").Register("eighteenth", func(d *gorm.DB) {
			if q := d.Statement.SQL.String(); strings.Contains(q, "wallet_t") {
				classification = q
			}
		})
		// Nine reads before the classification, the slash table check among
		// them, and the check for the fee payer move table, which this mock
		// does not have.
		for j := 0; j < 10; j++ {
			m.ExpectQuery(".*").WillReturnRows(sqlmock.NewRows([]string{"exact", "timestamp"}))
		}
		m.ExpectQuery("wallet_t").WillReturnRows(sqlmock.NewRows([]string{"kind", "exact"}).
			AddRow("transaction", `{"id":1,"hash":"T","code":0,"block_id":1,"block_index":`+position+`,"block_evidence":{"time_stamp":"2025-01-01T01:00:00Z"},"chain_id":"cosmoshub-4"}`))
		fp, err := s.reviewFingerprintInSnapshot(apiMainnet, ownTwoWallets())
		if err != nil {
			t.Fatal(err)
		}
		return fp, classification
	}
	before, q := fingerprint("null")
	after, _ := fingerprint("0")
	if !strings.Contains(q, "tx_block_positions") || !strings.Contains(q, "block_index") {
		t.Fatalf("the classification query does not read stored positions:\n%s", q)
	}
	if before == after {
		t.Fatal("a stored position leaves the fingerprint unchanged")
	}
	journaled := false
	for _, j := range evidenceJournalTables {
		journaled = journaled || j.table == "tx_block_positions"
	}
	if !journaled {
		t.Fatal("tx_block_positions is not in the evidence journal, so a backfill would not stop the fast path")
	}
}

// A block time with more rows than oracleMaxBlockRows fixes no order: the
// same claim and carry, the carry in its own transaction after the claim
// in one block with both positions stored, keep the carry when the claim
// is small and refuse it, as with own transfers off, when the block holds
// more rows than the bound.
func TestEighteenthOversizedBlockRefusesItsCarries(t *testing.T) {
	block := func(validators int) []Row {
		rows := eighteenthWideClaim(validators)
		for i := range rows {
			rows[i].hasTxSeq = true
		}
		n := len(rows)
		rows[n-3].Time, rows[n-2].Time = ownDay1, ownDay1
		rows[n-3].txSeq, rows[n-2].txSeq = 1, 1
		return rows
	}
	small := block(2)
	MarkOwnTransfers(small, ownTwoWallets())
	if !small[len(small)-3].OwnTransfer {
		t.Fatalf("the carry beside a small claim is not kept (marked %q)", small[len(small)-3].OwnTransferUnpaired)
	}
	big := block(oracleMaxBlockRows/4 + 1)
	if len(big)-1 <= oracleMaxBlockRows {
		t.Fatalf("%d rows at the block time, not over the bound", len(big)-1)
	}
	seventeenthRefusedAsOff(t, big, len(big)-3)
}

// The block bound counts every row of the block time: A's reward is carried
// to B beside a claim whose 20,002 rows at one block time are all excluded
// rewards, lot-inert, of A's component. The block fixes no order, so the
// carry is refused and B's sale keeps its gain with own transfers off.
// Round 19 review.
func TestNineteenthOversizedInertBlockRefusesTheComponent(t *testing.T) {
	r := ownReward(ownWalletA, ownDay1.Add(-time.Hour), 1, 5, 42)
	rows := append([]Row{r}, eighteenthWideClaim(5000)...)
	n := len(rows) - 4
	for i := 1; i <= n; i++ {
		rows[i].Excluded = true
	}
	if n <= oracleMaxBlockRows {
		t.Fatalf("%d excluded rows at the block time, not over the bound", n)
	}
	inert := 0
	for i := 1; i <= n; i++ {
		if lotInert(rows[i]) && blockTimeOf(rows[i]) == blockTimeOf(rows[1]) {
			inert++
		}
	}
	if inert != n {
		t.Fatalf("%d of %d claim rows are lot-inert at one block time", inert, n)
	}
	seventeenthRefusedAsOff(t, rows, n+1)
	c, _ := carryComponents(rows)
	if c(rows[1]) == "" || c(rows[1]) != c(rows[n+1]) {
		t.Fatalf("the excluded claim rows are not in the carry's component")
	}
}
