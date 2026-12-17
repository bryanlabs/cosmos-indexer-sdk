package taxapi

import (
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

const (
	ownFlaggedDenom = "ibc/OWNFLAGGED"
	ownDay1US       = "01/01/2025"
	ownWalletA      = "cosmos1owna"
	ownWalletB      = "cosmos1ownb"
	ownOutside      = "cosmos1outside"
)

var ownDay1 = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

// ownLeg is one wallet's view of a transfer from one address to another.
func ownLeg(wallet, from, to, hash string, at time.Time, amount, price int64) Row {
	dir := "in"
	if strings.EqualFold(wallet, from) {
		dir = apiOut
	}
	return Row{
		Time: at, Direction: dir, Category: apiTransfer, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: d(amount), PriceUSD: d(price),
		ValueUSD: d(amount * price), From: from, To: to, TxHash: hash, MessageID: 7, wallet: wallet,
	}
}

func ownReward(wallet string, at time.Time, amount, price int64, msg uint) Row {
	return Row{
		Time: at, Direction: "in", Category: apiReward, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: d(amount), PriceUSD: d(price),
		ValueUSD: d(amount * price), To: wallet, TxHash: "REWARD" + wallet, MessageID: msg, wallet: wallet,
	}
}

func ownSale(wallet string, at time.Time, amount, price int64) Row {
	return Row{
		Time: at, Direction: apiOut, Category: apiSwap, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: d(amount), PriceUSD: d(price),
		ValueUSD: d(amount * price), From: wallet, TxHash: "SALE" + wallet, MessageID: 9, wallet: wallet,
	}
}

func ownFee(wallet, hash string, at time.Time) Row {
	return Row{
		Time: at, Direction: apiOut, Category: apiFee, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: decimal.RequireFromString("0.01"),
		PriceUSD: d(3), ValueUSD: decimal.RequireFromString("0.03"), From: wallet, TxHash: hash, wallet: wallet,
	}
}

func ownTwoWallets() []string { return []string{ownWalletA, ownWalletB} }

func linesOf(form []Form8949Row, addr string) []Form8949Row {
	var out []Form8949Row
	for _, l := range form {
		if l.Address == addr {
			out = append(out, l)
		}
	}
	return out
}

// A transfer between two wallets of the report is no disposal, and the cost
// basis and acquisition date follow the coins to the receiving wallet. The
// network fee stays a fee disposal.
func TestOwnTransferMovesBasisAndKeepsFee(t *testing.T) {
	transfer := ownDay1.AddDate(0, 0, 10)
	sale := ownDay1.AddDate(0, 0, 400)
	rows := MarkOwnTransfers([]Row{
		ownReward(ownWalletA, ownDay1, 10, 5, 1),
		ownLeg(ownWalletA, ownWalletA, ownWalletB, "OWNTX", transfer, 4, 3),
		ownFee(ownWalletA, "OWNTX", transfer),
		ownLeg(ownWalletB, ownWalletA, ownWalletB, "OWNTX", transfer, 4, 3),
		ownSale(ownWalletB, sale, 4, 20),
	}, ownTwoWallets())

	for _, i := range []int{1, 3} {
		if !rows[i].OwnTransfer || rows[i].UserTag != TagInternalTransfer || rows[i].ownPair != 1 {
			t.Fatalf("leg %d not marked: %+v", i, rows[i])
		}
	}
	if rows[2].OwnTransfer || rows[2].UserTag != "" {
		t.Fatalf("fee must stay a fee: %+v", rows[2])
	}

	a := form8949ForWallet(rows, ownWalletA, true)
	if len(a) != 1 || !strings.Contains(a[0].Description, "0.01 ATOM") || !a[0].CostBasis.Equal(decimal.RequireFromString("0.05")) {
		t.Fatalf("wallet A should have only the fee disposal at reward basis: %+v", a)
	}
	b := form8949ForWallet(rows, ownWalletB, true)
	if len(b) != 1 {
		t.Fatalf("wallet B should have one sale line: %+v", b)
	}
	got := b[0]
	if got.Address != ownWalletB || got.DateAcquired != ownDay1US || !got.CostBasis.Equal(d(20)) || !got.Proceeds.Equal(d(80)) ||
		!got.GainLoss.Equal(d(60)) || !got.LongTerm || got.BasisUnknown {
		t.Fatalf("moved lot lost its date or basis: %+v", got)
	}

	// Without pairing, wallet A disposes of 4 ATOM and wallet B's sale has
	// unknown basis.
	plainA := Build8949(rowsOfWallet(stripOwn(rows), ownWalletA))
	plainB := Build8949(rowsOfWallet(stripOwn(rows), ownWalletB))
	if len(plainA) != 2 || len(plainB) != 1 || !plainB[0].BasisUnknown {
		t.Fatalf("baseline changed: A %+v B %+v", plainA, plainB)
	}
}

// stripOwn undoes MarkOwnTransfers on a copy.
func stripOwn(rows []Row) []Row {
	out := make([]Row, len(rows))
	copy(out, rows)
	for i := range out {
		if out[i].OwnTransfer {
			out[i].OwnTransfer, out[i].ownPair, out[i].UserTag = false, 0, ""
		}
	}
	return out
}

// A transfer that takes part of a lot splits it: the receiver gets the
// older lot whole and part of the next, each with its own date and basis, and
// the sender keeps the rest of the second lot.
func TestOwnTransferSplitsPartialLots(t *testing.T) {
	day2 := ownDay1.AddDate(0, 0, 1)
	transfer := ownDay1.AddDate(0, 0, 5)
	sale := ownDay1.AddDate(0, 0, 30)
	rows := MarkOwnTransfers([]Row{
		ownReward(ownWalletA, ownDay1, 3, 2, 1),
		ownReward(ownWalletA, day2, 5, 4, 2),
		ownLeg(ownWalletA, ownWalletA, ownWalletB, "SPLIT", transfer, 4, 6),
		ownLeg(ownWalletB, ownWalletA, ownWalletB, "SPLIT", transfer, 4, 6),
		ownSale(ownWalletB, sale, 4, 10),
		ownSale(ownWalletA, sale, 4, 10),
	}, ownTwoWallets())
	form := build8949(rows, true)

	b := linesOf(form, ownWalletB)
	if len(b) != 2 {
		t.Fatalf("receiver should sell two lots: %+v", b)
	}
	if b[0].DateAcquired != ownDay1US || !b[0].CostBasis.Equal(d(6)) || !strings.HasPrefix(b[0].Description, "3 ATOM") {
		t.Fatalf("first moved lot wrong: %+v", b[0])
	}
	if b[1].DateAcquired != "01/02/2025" || !b[1].CostBasis.Equal(d(4)) || !strings.HasPrefix(b[1].Description, "1 ATOM") {
		t.Fatalf("split lot wrong: %+v", b[1])
	}
	a := linesOf(form, ownWalletA)
	if len(a) != 1 || a[0].DateAcquired != "01/02/2025" || !a[0].CostBasis.Equal(d(16)) || !strings.HasPrefix(a[0].Description, "4 ATOM") {
		t.Fatalf("sender should keep 4 of the second lot: %+v", a)
	}
}

// The part of a transfer the sender has no lot for arrives as it would
// without pairing: basis unknown, dated at the transfer.
func TestOwnTransferShortfallArrivesWithUnknownBasis(t *testing.T) {
	transfer := ownDay1.AddDate(0, 0, 5)
	sale := ownDay1.AddDate(0, 0, 30)
	rows := MarkOwnTransfers([]Row{
		ownReward(ownWalletA, ownDay1, 1, 2, 1),
		ownLeg(ownWalletA, ownWalletA, ownWalletB, "SHORT", transfer, 3, 6),
		ownLeg(ownWalletB, ownWalletA, ownWalletB, "SHORT", transfer, 3, 6),
		ownSale(ownWalletB, sale, 3, 10),
	}, ownTwoWallets())
	b := linesOf(build8949(rows, true), ownWalletB)
	if len(b) != 2 {
		t.Fatalf("want a known and an unknown lot: %+v", b)
	}
	if b[0].BasisUnknown || !b[0].CostBasis.Equal(d(2)) || b[0].DateAcquired != ownDay1US {
		t.Fatalf("known part wrong: %+v", b[0])
	}
	if !b[1].BasisUnknown || b[1].DateAcquired != "01/06/2025" || !strings.HasPrefix(b[1].Description, "2 ATOM") {
		t.Fatalf("unknown part wrong: %+v", b[1])
	}
}

// Either leg can come first in the rows: the result is the same.
func TestOwnTransferLegOrder(t *testing.T) {
	transfer := ownDay1.AddDate(0, 0, 5)
	sale := ownDay1.AddDate(0, 0, 30)
	build := func(receiverFirst bool) []Form8949Row {
		out := ownLeg(ownWalletA, ownWalletA, ownWalletB, "ORDER", transfer, 4, 6)
		in := ownLeg(ownWalletB, ownWalletA, ownWalletB, "ORDER", transfer, 4, 6)
		legs := []Row{out, in}
		if receiverFirst {
			legs = []Row{in, out}
		}
		rows := append([]Row{ownReward(ownWalletA, ownDay1, 10, 2, 1)}, legs...)
		rows = append(rows, ownSale(ownWalletB, sale, 4, 10))
		return build8949(MarkOwnTransfers(rows, ownTwoWallets()), true)
	}
	first, second := build(false), build(true)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("leg order changed the result:\n%+v\n%+v", first, second)
	}
	if b := linesOf(first, ownWalletB); len(b) != 1 || !b[0].CostBasis.Equal(d(8)) {
		t.Fatalf("receiver basis wrong: %+v", b)
	}
}

// A transfer to a wallet outside the report stays a disposal, and its
// receiving side is never paired.
func TestOwnTransferOutsideSetUnchanged(t *testing.T) {
	transfer := ownDay1.AddDate(0, 0, 5)
	rows := []Row{
		ownReward(ownWalletA, ownDay1, 10, 2, 1),
		ownLeg(ownWalletA, ownWalletA, ownOutside, "AWAY", transfer, 4, 6),
		ownLeg(ownWalletB, ownOutside, ownWalletB, "HOME", transfer, 2, 6),
	}
	before := Build8949(rowsOfWallet(rows, ownWalletA))
	marked := MarkOwnTransfers(append([]Row(nil), rows...), ownTwoWallets())
	for _, r := range marked {
		if r.OwnTransfer || r.UserTag != "" {
			t.Fatalf("outside transfer was paired: %+v", r)
		}
	}
	after := form8949ForWallet(marked, ownWalletA, true)
	for i := range before {
		before[i].Address = ownWalletA
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("outside transfer changed:\n%+v\n%+v", before, after)
	}
}

// A tag the person set on either leg wins over the automatic one; the
// transfer is not paired and both legs keep their own treatment.
func TestOwnTransferManualTagWins(t *testing.T) {
	transfer := ownDay1.AddDate(0, 0, 5)
	rows := []Row{
		ownReward(ownWalletA, ownDay1, 10, 2, 1),
		ownLeg(ownWalletA, ownWalletA, ownWalletB, "GIFTED", transfer, 4, 6),
		ownLeg(ownWalletB, ownWalletA, ownWalletB, "GIFTED", transfer, 4, 6),
	}
	rows = ApplyTags(rows, UserTags{"GIFTED": TagGift})
	want := Build8949(rowsOfWallet(rows, ownWalletA))
	marked := MarkOwnTransfers(rows, ownTwoWallets())
	for _, r := range marked[1:] {
		if r.OwnTransfer || r.UserTag != TagGift {
			t.Fatalf("manual tag lost: %+v", r)
		}
	}
	got := form8949ForWallet(marked, ownWalletA, true)
	for i := range want {
		want[i].Address = ownWalletA
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("manual tag treatment changed:\n%+v\n%+v", want, got)
	}

	// A manual internal_transfer tag agrees with the automatic one, so the
	// transfer pairs and its lots move.
	again := ApplyTags([]Row{
		ownReward(ownWalletA, ownDay1, 10, 2, 1),
		ownLeg(ownWalletA, ownWalletA, ownWalletB, "MINE", transfer, 4, 6),
		ownLeg(ownWalletB, ownWalletA, ownWalletB, "MINE", transfer, 4, 6),
	}, UserTags{"MINE": TagInternalTransfer})
	again = MarkOwnTransfers(again, ownTwoWallets())
	if !again[1].OwnTransfer || !again[2].OwnTransfer {
		t.Fatalf("internal_transfer tag should pair: %+v", again)
	}
}

// Rows that are never paired: IBC, reward moves, flagged tokens, rows with a
// person's own basis, excluded rows, and a leg whose other side is missing.
func TestOwnTransferSkipsIneligibleRows(t *testing.T) {
	transfer := ownDay1.AddDate(0, 0, 5)
	basis := d(1)
	mk := func(hash string, edit func(*Row)) []Row {
		out := ownLeg(ownWalletA, ownWalletA, ownWalletB, hash, transfer, 4, 6)
		in := ownLeg(ownWalletB, ownWalletA, ownWalletB, hash, transfer, 4, 6)
		edit(&out)
		edit(&in)
		return []Row{out, in}
	}
	cases := map[string][]Row{
		"ibc":          mk("IBC", func(r *Row) { r.Category = flowIBCOut }),
		"reward move":  mk("MOVE", func(r *Row) { r.RewardTrigger = tax.TriggerWithdrawAddress }),
		"flagged":      mk("FLAG", func(r *Row) { r.AssetIdentity = &AssetIdentity{RawDenom: ownFlaggedDenom} }),
		"manual basis": mk("BASIS", func(r *Row) { r.ManualBasisUSD = &basis }),
		"excluded":     mk("EXCL", func(r *Row) { r.Excluded = true }),
		"one leg":      mk("ONE", func(*Row) {})[:1],
		"amounts":      append(mk("AMT", func(*Row) {})[:1], ownLeg(ownWalletB, ownWalletA, ownWalletB, "AMT", transfer, 3, 6)),
		"same wallet":  {ownLeg(ownWalletA, ownWalletA, ownWalletA, "SELF", transfer, 4, 6)},
		"no wallet":    mk("NOWALLET", func(r *Row) { r.wallet = "" }),
		"other wallet": mk("WRONG", func(r *Row) { r.wallet = ownOutside }),
	}
	for name, rows := range cases {
		for _, r := range MarkOwnTransfers(rows, ownTwoWallets()) {
			if r.OwnTransfer || r.ownPair != 0 {
				t.Fatalf("%s: paired %+v", name, r)
			}
		}
	}
}

// A single-wallet report reads and computes exactly as before.
func TestOwnTransferSingleWalletIdentical(t *testing.T) {
	q := url.Values{apiOwnTransfers: {ownTransfersAuto}, apiWallets: {ownWalletA}}
	wallets, err := ownTransferWallets(q, ownWalletA)
	if err != nil || wallets != nil {
		t.Fatalf("one wallet should read alone: %v %v", wallets, err)
	}
	if got := (reportJobOptions{ownTransfers: true}).keySuffix([]string{ownWalletA}); got != "" {
		t.Fatalf("single-wallet report key changed: %q", got)
	}
	if got := (reportJobOptions{}).keySuffix(ownTwoWallets()); got != "" {
		t.Fatalf("default report key changed: %q", got)
	}
	if got := (reportJobOptions{ownTransfers: true}).keySuffix(ownTwoWallets()); got != "|own:auto" {
		t.Fatalf("own transfer key: %q", got)
	}

	rows := ownSingleWalletFixture()
	before := Build8949(rows)
	for i := range before {
		before[i].Address = ownWalletA
	}
	marked := MarkOwnTransfers(append([]Row(nil), rows...), []string{ownWalletA})
	if !reflect.DeepEqual(marked, rows) {
		t.Fatal("one wallet must mark nothing")
	}
	if got := build8949(rows, true); !reflect.DeepEqual(before, got) {
		t.Fatalf("per-wallet engine differs for one wallet:\n%+v\n%+v", before, got)
	}
	if got := form8949ForWallet(rows, ownWalletA, false); !reflect.DeepEqual(before, got) {
		t.Fatalf("single-wallet path differs:\n%+v\n%+v", before, got)
	}
	price := func(string) (decimal.Decimal, bool) { return d(10), true }
	asOf := ownDay1.AddDate(1, 0, 0)
	if p, j := BuildPositions(rows, asOf, price), buildPositions(rows, asOf, price, true, ownWalletA); !reflect.DeepEqual(p, j) {
		t.Fatalf("positions differ for one wallet:\n%+v\n%+v", p, j)
	}

	var plain, again strings.Builder
	if err := WritePreviewCSV(&plain, apiSumm, rows); err != nil {
		t.Fatal(err)
	}
	if err := WritePreviewCSV(&again, apiSumm, marked); err != nil {
		t.Fatal(err)
	}
	if plain.String() != again.String() || strings.Contains(plain.String(), "Own Transfer") {
		t.Fatal("single-wallet preview changed")
	}
}

// Two wallets with no transfer between them give each wallet the lines it
// has alone.
func TestOwnTransferTwoWalletsWithoutTransfersIdentical(t *testing.T) {
	a := ownSingleWalletFixture()
	b := []Row{ownReward(ownWalletB, ownDay1, 6, 3, 41), ownSale(ownWalletB, ownDay1.AddDate(0, 2, 0), 2, 9)}
	rows := MarkOwnTransfers(append(append([]Row(nil), a...), b...), ownTwoWallets())
	for addr, own := range map[string][]Row{ownWalletA: a, ownWalletB: b} {
		want := Build8949(own)
		for i := range want {
			want[i].Address = addr
		}
		if got := form8949ForWallet(rows, addr, true); !reflect.DeepEqual(want, got) {
			t.Fatalf("%s differs:\n%+v\n%+v", addr, want, got)
		}
	}
}

// ownSingleWalletFixture covers the row kinds the lot engines treat
// differently: rewards, a reward move, receipts, sales, a fee, a gift tag
// and NFTs.
func ownSingleWalletFixture() []Row {
	day := func(n int) time.Time { return ownDay1.AddDate(0, 0, n) }
	gift := ownLeg(ownWalletA, ownWalletA, ownOutside, "GIFT", day(20), 1, 7)
	gift.UserTag = TagGift
	move := ownReward(ownWalletA, day(3), 2, 4, 3)
	move.Direction, move.Category, move.RewardTrigger, move.From, move.To = apiOut, apiTransfer, tax.TriggerWithdrawAddress, ownWalletA, ownOutside
	return []Row{
		ownReward(ownWalletA, day(0), 10, 2, 1),
		ownReward(ownWalletA, day(3), 2, 4, 3),
		move,
		ownLeg(ownWalletA, ownOutside, ownWalletA, "IN", day(5), 5, 3),
		ownFee(ownWalletA, "OUT", day(6)),
		ownLeg(ownWalletA, ownWalletA, ownOutside, "OUT", day(6), 4, 5),
		gift,
		{Time: day(8), Direction: "in", Category: apiNFTSale, Asset: "coll/1", ValueUSD: d(2), wallet: ownWalletA},
		{Time: day(9), Direction: apiOut, Category: apiNFTSale, Asset: "coll/1", ValueUSD: d(3), wallet: ownWalletA},
		ownSale(ownWalletA, day(400), 9, 11),
	}
}

// Positions carry the same lots: the receiver holds the moved basis and the
// sender holds what is left.
func TestOwnTransferPositions(t *testing.T) {
	transfer := ownDay1.AddDate(0, 0, 10)
	rows := MarkOwnTransfers([]Row{
		ownReward(ownWalletA, ownDay1, 10, 5, 1),
		ownLeg(ownWalletB, ownWalletA, ownWalletB, "POS", transfer, 4, 3),
		ownLeg(ownWalletA, ownWalletA, ownWalletB, "POS", transfer, 4, 3),
	}, ownTwoWallets())
	price := func(string) (decimal.Decimal, bool) { return d(10), true }
	asOf := ownDay1.AddDate(0, 1, 0)
	b := buildPositions(rows, asOf, price, true, ownWalletB)
	if len(b) != 1 || !b[0].Quantity.Equal(d(4)) || !b[0].CostBasisUSD.Equal(d(20)) || !b[0].BasisUnknownQty.IsZero() || b[0].OldestLot != ownDay1.Format(apiDateLayout) {
		t.Fatalf("receiver position wrong: %+v", b)
	}
	a := buildPositions(rows, asOf, price, true, ownWalletA)
	if len(a) != 1 || !a[0].Quantity.Equal(d(6)) || !a[0].CostBasisUSD.Equal(d(30)) {
		t.Fatalf("sender position wrong: %+v", a)
	}
}

// The preview names a paired leg in its own column, added only then.
func TestOwnTransferPreviewColumn(t *testing.T) {
	transfer := ownDay1.AddDate(0, 0, 10)
	rows := MarkOwnTransfers([]Row{
		ownReward(ownWalletA, ownDay1, 10, 5, 1),
		ownLeg(ownWalletA, ownWalletA, ownWalletB, "COL", transfer, 4, 3),
		ownLeg(ownWalletB, ownWalletA, ownWalletB, "COL", transfer, 4, 3),
	}, ownTwoWallets())
	var out strings.Builder
	if err := WritePreviewCSV(&out, apiSumm, rows); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if !strings.HasSuffix(lines[0], ",Own Transfer") || !strings.HasSuffix(lines[1], ",") || !strings.HasSuffix(lines[2], ",auto") || !strings.HasSuffix(lines[3], ",auto") {
		t.Fatalf("own transfer column wrong:\n%s", out.String())
	}
	if !strings.Contains(lines[2], ",internal_transfer,") {
		t.Fatalf("leg should carry the internal_transfer tag:\n%s", lines[2])
	}
}

// A wallet of the set with no own transfer still carries the column when
// another wallet's rows do, so the site can join the wallets' previews.
func TestOwnTransferPreviewColumnSharedAcrossWallets(t *testing.T) {
	rows := []Row{ownReward(ownOutside, ownDay1, 10, 5, 1)}
	var plain, shared strings.Builder
	if err := writePreviewCSV(&plain, apiSumm, rows, false); err != nil {
		t.Fatal(err)
	}
	if err := writePreviewCSV(&shared, apiSumm, rows, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain.String(), "Own Transfer") {
		t.Fatalf("column should be absent:\n%s", plain.String())
	}
	lines := strings.Split(strings.TrimSpace(shared.String()), "\n")
	if !strings.HasSuffix(lines[0], ",Own Transfer") || !strings.HasSuffix(lines[1], ",") {
		t.Fatalf("shared column wrong:\n%s", shared.String())
	}
}

func TestOwnTransferParams(t *testing.T) {
	for name, tc := range map[string]struct {
		q    url.Values
		want []string
		bad  bool
	}{
		"no parameter":   {q: url.Values{}},
		"off":            {q: url.Values{apiOwnTransfers: {ownTransfersOff}, apiWallets: {ownWalletA + "," + ownWalletB}}},
		"auto":           {q: url.Values{apiOwnTransfers: {ownTransfersAuto}, apiWallets: {" " + ownWalletA + "," + ownWalletB + "," + ownWalletA}}, want: ownTwoWallets()},
		"unknown value":  {q: url.Values{apiOwnTransfers: {"on"}}, bad: true},
		"twice":          {q: url.Values{apiOwnTransfers: {ownTransfersAuto, ownTransfersAuto}}, bad: true},
		"no wallets":     {q: url.Values{apiOwnTransfers: {ownTransfersAuto}}, bad: true},
		"address absent": {q: url.Values{apiOwnTransfers: {ownTransfersAuto}, apiWallets: {ownWalletB + "," + ownOutside}}, bad: true},
	} {
		got, err := ownTransferWallets(tc.q, ownWalletA)
		if tc.bad {
			var invalid assetReviewInputError
			if err == nil || !errors.As(err, &invalid) {
				t.Fatalf("%s: want a 400 input error, got %v", name, err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %v %v", name, got, err)
		}
	}
}
