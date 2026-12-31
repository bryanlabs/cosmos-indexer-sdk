package taxapi

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// A wallet that sends a coin to itself holds what it held before: no lot, no
// disposal, no import row, and the later sale keeps the first lot's basis.
func TestSelfTransferMovesNoLots(t *testing.T) {
	at := func(d int) time.Time { return time.Date(2026, 3, d, 12, 0, 0, 0, time.UTC) }
	row := func(d int, hash, dir, from, to string, amount, price int64) Row {
		q, p := decimal.NewFromInt(amount), decimal.NewFromInt(price)
		return Row{Time: at(d), TxHash: hash, MessageID: uint(d), Category: apiTransfer, Direction: dir, Symbol: apiSymbolATOM, Denom: apiUatom,
			Amount: q, PriceUSD: p, ValueUSD: q.Mul(p), From: from, To: to, wallet: "w"}
	}
	rows := []Row{
		row(1, "A", "in", "x", "w", 10, 2),
		row(2, "B", "in", "w", "w", 10, 5),
		row(3, "C", apiOut, "w", "y", 10, 9),
	}
	for _, tag := range []string{"", TagIncome, TagGift} {
		rows[1].UserTag = tag
		got := Build8949(rows)
		if len(got) != 1 || !got[0].Proceeds.Equal(decimal.NewFromInt(90)) || got[0].DateAcquired == at(2).Format(apiUSDateLayout) {
			t.Fatalf("tag %q: %+v", tag, got)
		}
		held := decimal.Zero
		for _, p := range BuildPositions(rows[:2], at(20), func(string) (decimal.Decimal, bool) { return decimal.NewFromInt(5), true }) {
			held = held.Add(p.Quantity)
		}
		if !held.Equal(decimal.NewFromInt(10)) {
			t.Fatalf("tag %q: holds %s after sending 10 to itself", tag, held)
		}
	}
	rows[1].UserTag = ""
	if got := exportRows(apiKoinly, rows); len(got) != 2 {
		t.Fatalf("import rows: %+v", got)
	}
	if got := exportRows(apiGeneric, rows); len(got) != 3 {
		t.Fatalf("generic rows: %+v", got)
	}
	memo := 0
	lines, err := BuildJournal(rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		if l.TxHash == "B" {
			memo++
			if l.Debit != "" || l.Credit != "" || !strings.Contains(l.Memo, "same wallet") {
				t.Fatalf("journal line %+v", l)
			}
		}
	}
	if memo != 1 {
		t.Fatalf("%d journal lines for the self transfer", memo)
	}
}
