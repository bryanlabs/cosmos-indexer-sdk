package taxapi

import (
	"errors"
	"fmt"
	"math/rand"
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

// positioned gives the rows of the named transactions stored positions in
// their block, in the order named, and returns the rows.
func positioned(rows []Row, hashes ...string) []Row {
	for i := range rows {
		for seq, h := range hashes {
			if rows[i].TxHash == h {
				rows[i].txSeq, rows[i].hasTxSeq = uint64(seq), true
			}
		}
	}
	return rows
}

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
// the sender keeps the rest of the second lot. The two sales are a minute
// apart: in one block with no stored positions their order would not be
// given, and the carry rule would unpair the transfer.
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
		ownSale(ownWalletA, sale.Add(time.Minute), 4, 10),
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
	if got := (reportJobOptions{ownTransfers: true}).keySuffix(ownTwoWallets()); got != "|own:auto|match:4" {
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
	if err := writePreviewCSV(&plain, apiSumm, rows, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := writePreviewCSV(&shared, apiSumm, rows, true, false, false); err != nil {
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

// setRowWallet stamps the wallet a row was read for (the history
// generator's hook).
var setRowWallet = func(r *Row, w string) { r.wallet = w }

func ownPositionOf(rows []Row, at time.Time, wallet string) Position {
	p := buildPositions(rows, at, func(string) (decimal.Decimal, bool) { return d(10), true }, true, wallet)
	if len(p) == 0 {
		return Position{}
	}
	return p[0]
}

// The result does not depend on the order the wallets were read in: coins
// sent to B arrive before B's later sale in the same block, whichever wallet
// comes first. The block's positions are stored; without them the transfer
// is not paired.
func TestOwnTransferWalletOrderDoesNotMatter(t *testing.T) {
	at := ownDay1.AddDate(0, 0, 2)
	buy := ownReward(ownWalletA, ownDay1, 1, 2, 1)
	out, in := ownLeg(ownWalletA, ownWalletA, ownWalletB, "T", at, 1, 3), ownLeg(ownWalletB, ownWalletA, ownWalletB, "T", at, 1, 3)
	sale := ownSale(ownWalletB, at, 1, 3)
	if rows := MarkOwnTransfers([]Row{buy, out, in, sale}, ownTwoWallets()); rows[1].OwnTransfer || rows[1].OwnTransferUnpaired != ownUnpairedOrderUnconfirmed || rows[2].OwnTransferUnpaired != ownUnpairedOrderUnconfirmed {
		t.Fatalf("a transfer in a block without positions should stay unpaired: %+v", rows)
	}
	for _, rows := range [][]Row{{buy, out, in, sale}, {in, sale, buy, out}} {
		rows = MarkOwnTransfers(positioned(append([]Row(nil), rows...), "T", "SALE"+ownWalletB), ownTwoWallets())
		lines := form8949ForWallet(rows, ownWalletB, true)
		if len(lines) != 1 || !lines[0].CostBasis.Equal(d(2)) || !lines[0].GainLoss.Equal(d(1)) || lines[0].BasisUnknown {
			t.Fatalf("%s first: B's sale should use A's lot: %+v", rows[0].wallet, lines)
		}
		if p := ownPositionOf(rows, at.AddDate(0, 0, 1), ownWalletB); !p.Quantity.IsZero() {
			t.Fatalf("%s first: B should hold nothing: %+v", rows[0].wallet, p)
		}
	}
}

// A reward arriving at a withdraw address and sent on is spent from the
// reward's lot, not from nothing, both across own wallets and in a
// one-wallet report. Sent on in the same block, the reward move walls the
// block off and B receives the coin as with own transfers off; sent on in
// the next block, the transfer is paired and B holds the reward's lot.
func TestRewardMoveSpentInSameBlock(t *testing.T) {
	at := ownDay1.AddDate(0, 0, 2)
	move := ownLeg(ownWalletA, ownOutside, ownWalletA, "W", at, 1, 3)
	move.RewardTrigger, move.MessageID = tax.TriggerWithdrawAddress, 6
	out, in := ownLeg(ownWalletA, ownWalletA, ownWalletB, "T", at, 1, 3), ownLeg(ownWalletB, ownWalletA, ownWalletB, "T", at, 1, 3)
	rows := walledOff(t, "sent on in the same block", positioned([]Row{move, out, in}, "W", "T"), ownTwoWallets())
	end := at.AddDate(0, 0, 1)
	a, b := ownPositionOf(rows, end, ownWalletA), ownPositionOf(rows, end, ownWalletB)
	if !a.Quantity.IsZero() || !b.Quantity.Equal(d(1)) {
		t.Fatalf("same block: A %+v B %+v", a, b)
	}
	out.Time, in.Time = at.Add(time.Minute), at.Add(time.Minute)
	rows = MarkOwnTransfers(positioned([]Row{move, out, in}, "W", "T"), ownTwoWallets())
	a, b = ownPositionOf(rows, end, ownWalletA), ownPositionOf(rows, end, ownWalletB)
	if !hasOwnTransfer(rows) || !a.Quantity.IsZero() || !b.Quantity.Equal(d(1)) || !b.BasisUnknownQty.IsZero() || !b.CostBasisUSD.Equal(d(3)) {
		t.Fatalf("moved reward double counted: A %+v B %+v", a, b)
	}

	sent := ownLeg(ownWalletA, ownWalletA, ownOutside, "S", at, 1, 3)
	single := []Row{move, sent}
	if lines := Build8949(single); len(lines) != 1 || lines[0].BasisUnknown || !lines[0].CostBasis.Equal(d(3)) {
		t.Fatalf("one-wallet send should spend the moved reward: %+v", lines)
	}
	if p := BuildPositions(single, end, func(string) (decimal.Decimal, bool) { return d(10), true }); len(p) != 0 {
		t.Fatalf("one wallet should hold nothing: %+v", p)
	}

	// The delegator's reward lot leaves with its move before a later row of
	// the block spends anything, also when the move is read first.
	reward := ownReward(ownWalletA, at, 2, 4, 8)
	away := reward
	away.Direction, away.Category, away.RewardTrigger, away.From, away.To, away.SubIndex = apiOut, apiTransfer, tax.TriggerWithdrawAddress, ownWalletA, ownOutside, 1
	spend := ownSale(ownWalletA, at, 1, 5)
	lines := Build8949([]Row{away, reward, spend})
	if len(lines) != 1 || !lines[0].BasisUnknown {
		t.Fatalf("a sale after the reward moved away has no lot: %+v", lines)
	}
}

// Positions count an unpriced acquisition as unknown basis, as Form 8949
// does, also after it moves to another wallet.
func TestPositionsUnpricedAcquisitionUnknownBasis(t *testing.T) {
	at := ownDay1.AddDate(0, 0, 2)
	unpriced := ownReward(ownWalletA, ownDay1, 1, 0, 1)
	unpriced.PriceMissing = true
	end := at.AddDate(0, 0, 1)
	if p := BuildPositions([]Row{unpriced}, end, func(string) (decimal.Decimal, bool) { return d(10), true }); len(p) != 1 || !p[0].BasisUnknownQty.Equal(d(1)) || !p[0].UnrealizedGainUSD.IsZero() {
		t.Fatalf("one-wallet unpriced lot: %+v", p)
	}
	rows := MarkOwnTransfers([]Row{unpriced, ownLeg(ownWalletA, ownWalletA, ownWalletB, "T", at, 1, 3), ownLeg(ownWalletB, ownWalletA, ownWalletB, "T", at, 1, 3)}, ownTwoWallets())
	if p := ownPositionOf(rows, end, ownWalletB); !p.BasisUnknownQty.Equal(d(1)) || !p.UnrealizedGainUSD.IsZero() {
		t.Fatalf("moved unpriced lot: %+v", p)
	}
	sold := build8949(append(rows, ownSale(ownWalletB, end, 1, 10)), true)
	if len(sold) != 1 || !sold[0].BasisUnknown {
		t.Fatalf("Form 8949 should agree: %+v", sold)
	}
}

// Positions keep a backdated acquisition in date order, so FIFO moves the
// lot Form 8949 moves.
func TestPositionsBackdatedAcquisitionOrder(t *testing.T) {
	at := ownDay1.AddDate(0, 0, 2)
	basis, old := d(9), ownDay1.AddDate(-1, 0, 0)
	manual := ownLeg(ownWalletA, ownOutside, ownWalletA, "M", ownDay1.AddDate(0, 0, 1), 1, 4)
	manual.ManualBasisUSD, manual.ManualAcquiredDate = &basis, &old
	buy := ownReward(ownWalletA, ownDay1, 1, 2, 1)
	end := at.AddDate(0, 0, 1)
	if p := BuildPositions([]Row{buy, manual}, end, func(string) (decimal.Decimal, bool) { return d(10), true }); len(p) != 1 || p[0].OldestLot != old.Format(apiDateLayout) {
		t.Fatalf("one-wallet oldest lot: %+v", p)
	}
	rows := MarkOwnTransfers([]Row{buy, manual, ownLeg(ownWalletA, ownWalletA, ownWalletB, "T", at, 1, 3), ownLeg(ownWalletB, ownWalletA, ownWalletB, "T", at, 1, 3)}, ownTwoWallets())
	p := ownPositionOf(rows, end, ownWalletB)
	sold := build8949(append(rows, ownSale(ownWalletB, end, 1, 10)), true)
	if !p.CostBasisUSD.Equal(d(9)) || len(sold) != 1 || !sold[0].CostBasis.Equal(d(9)) {
		t.Fatalf("positions and Form 8949 should move the backdated lot: %+v %+v", p, sold)
	}
}

// The network fee of an own transfer is charged where the chain charged it,
// before the transaction's messages, as a one-wallet report charges it: it
// spends the oldest lot and the transfer carries the rest. Its Form 8949
// line is the one the sender's report alone gives.
func TestOwnTransferFeeOrderMatchesSingleWallet(t *testing.T) {
	at := ownDay1.AddDate(0, 0, 2)
	fee := ownFee(ownWalletA, "T", at)
	small := ownReward(ownWalletA, ownDay1, 1, 2, 1)
	small.Amount, small.ValueUSD = fee.Amount, small.PriceUSD.Mul(fee.Amount)
	big := ownReward(ownWalletA, ownDay1.AddDate(0, 0, 1), 1, 4, 2)
	out, in := ownLeg(ownWalletA, ownWalletA, ownWalletB, "T", at, 1, 3), ownLeg(ownWalletB, ownWalletA, ownWalletB, "T", at, 1, 3)
	alone := Build8949([]Row{small, big, out, fee})
	joint := MarkOwnTransfers([]Row{small, big, out, fee, in}, ownTwoWallets())
	lines := form8949ForWallet(joint, ownWalletA, true)
	var feeLine []Form8949Row
	for _, l := range alone {
		if l.DateAcquired == lines[0].DateAcquired && l.Description == lines[0].Description {
			feeLine = append(feeLine, l)
		}
	}
	if len(alone) != 2 || len(lines) != 1 || len(feeLine) != 1 || !lines[0].CostBasis.Equal(feeLine[0].CostBasis) || !lines[0].GainLoss.Equal(feeLine[0].GainLoss) {
		t.Fatalf("fee line differs from the one-wallet report: %+v vs %+v", lines, alone)
	}
	if !lines[0].CostBasis.Equal(decimal.RequireFromString("0.02")) {
		t.Fatalf("fee basis: %+v", lines)
	}
	if b := ownPositionOf(joint, at.AddDate(0, 0, 1), ownWalletB); !b.CostBasisUSD.Equal(d(4)) {
		t.Fatalf("receiver basis: %+v", b)
	}
}

// A transfer whose rows wait on a classification review is not paired.
func TestOwnTransferSkipsPendingReview(t *testing.T) {
	at := ownDay1.AddDate(0, 0, 2)
	out, in := ownLeg(ownWalletA, ownWalletA, ownWalletB, "T", at, 1, 3), ownLeg(ownWalletB, ownWalletA, ownWalletB, "T", at, 1, 3)
	out.Detail, in.Detail = `{"review_required":"true"}`, `{"review_required":"true"}`
	rows, err := applyReviewedRows([]Row{out, in}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	rows = MarkOwnTransfers(rows, ownTwoWallets())
	if PendingSemanticReviews(rows) != 2 || rows[0].UserTag != "" || rows[1].UserTag != "" || rows[0].OwnTransfer || rows[1].OwnTransfer {
		t.Fatalf("pending rows should stay unpaired: %+v", rows)
	}
}

// For random small histories across three wallets, with authz-wrapped and
// multi-message transactions, the result is the same for every order the
// wallets are read in and when a repair has reinserted rows out of read
// order; every wallet ends holding what it
// received less what it spent, so an own transfer conserves units less its
// fee; and the known basis that went in is the basis Form 8949 disposed of
// plus the basis still held.
func TestOwnTransferPropertyHistories(t *testing.T) {
	wallets := []string{"cosmos1propa", "cosmos1propb", "cosmos1propc"}
	orders := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for seed := int64(1); seed <= 200; seed++ {
		g := newHistoryGen(seed, wallets)
		g.shared, g.unpriced, g.manual, g.exec = true, seed%2 == 0, seed%3 == 0, seed%4 != 0
		hist := g.history(30)
		end := g.at.AddDate(0, 0, 1)
		shuffle := rand.New(rand.NewSource(seed))
		var first map[string]string
		for n, order := range append(orders, orders[0]) {
			var rows []Row
			for _, i := range order {
				w := hist[wallets[i]]
				if n == len(orders) {
					w = reinserted(w, shuffle)
				}
				rows = append(rows, w...)
			}
			rows = MarkOwnTransfers(rows, wallets)
			got := map[string]string{}
			disposed, held := decimal.Zero, decimal.Zero
			for _, w := range wallets {
				lines := form8949ForWallet(rows, w, true)
				p := ownPositionOf(rows, end, w)
				got[w] = fmt.Sprintf("%+v|%+v", lines, p)
				if !p.Quantity.Equal(g.hold[w]) {
					t.Fatalf("seed %d order %v: %s holds %s, want %s", seed, order, w, p.Quantity, g.hold[w])
				}
				for _, l := range lines {
					if l.BasisUnknown && l.DateAcquired == apiVariousDates {
						t.Fatalf("seed %d order %v: %s spent coins it had no lot for: %+v", seed, order, w, l)
					}
					disposed = disposed.Add(l.CostBasis)
				}
				held = held.Add(p.CostBasisUSD)
			}
			if !disposed.Add(held).Equal(g.knownBasis()) {
				t.Fatalf("seed %d order %v: basis %s disposed + %s held, want %s", seed, order, disposed, held, g.knownBasis())
			}
			if first == nil {
				first = got
				continue
			}
			if !reflect.DeepEqual(first, got) {
				t.Fatalf("seed %d: wallet order %v (reinserted %v) changed the result", seed, order, n == len(orders))
			}
		}
	}
}

// singleWalletDigestBase is singleWalletDigest with each fee replayed
// before its transaction's messages, where the chain took it. On 216fdf3,
// before own transfers, the digest was
// 2bc9f622f7c55088e9555af4ce81a8d14ffe30bbcfa37f7fb838d7067021d6a0, and this
// code gives that digest again when fees are replayed after the messages, so
// the fee's place is the only change these histories show.
const singleWalletDigestBase = "2930b916ad5f70e4128cd3bc1a751795e16d98f3862c77440e9db36734365ad3"

// A one-wallet report keeps its bytes across random histories.
func TestSingleWalletDigestUnchanged(t *testing.T) {
	if got := singleWalletDigest(); got != singleWalletDigestBase {
		t.Fatalf("one-wallet output changed: %s", got)
	}
}
