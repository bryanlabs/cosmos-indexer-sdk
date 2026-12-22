package taxapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// lotFIFOGoldenDigest is lotGoldenDigest taken on the engines before lot
// methods existed (c74764e). FIFO must give the same bytes.
const lotFIFOGoldenDigest = "7d6ae4b074c9d8d75f483b5e199060ae4f4579469797fd2bdf22d29a110ad244"

func lsDay(n int) time.Time { return ownDay1.AddDate(0, 0, n) }

func lsHIFO(since time.Time) lotSelection { return lotSelection{method: lotMethodHIFO, since: since} }

func lsSale(wallet string, at time.Time, amount, price int64, n int) Row {
	r := ownSale(wallet, at, amount, price)
	r.TxHash, r.MessageID = fmt.Sprintf("SALE%s%d", wallet, n), uint(900+n)
	return r
}

func lsOSMO(r Row) Row {
	r.Symbol, r.Denom = "OSMO", "uosmo"
	return r
}

// lsTransferIn is a receipt from outside the wallet set: its basis is
// unknown whatever its receipt-time price.
func lsTransferIn(at time.Time, amount, price int64) Row {
	return ownLeg(ownWalletA, ownOutside, ownWalletA, "INX"+at.Format(apiDateLayout), at, amount, price)
}

// lsLines is each line as acquired date, description, basis, term and
// whether its basis is unknown.
func lsLines(form []Form8949Row) []string {
	out := make([]string, 0, len(form))
	for _, l := range form {
		term := "short"
		if l.LongTerm {
			term = "long"
		}
		out = append(out, fmt.Sprintf("%s %s %s %s unknown=%t", l.DateAcquired, l.Description, l.CostBasis.StringFixed(2), term, l.BasisUnknown))
	}
	return out
}

func lsSame(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\ngot\n  %s\nwant\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// FIFO is byte for byte what the engines gave before lot methods existed,
// over every random history the carry rule's property tests use.
func TestLotMethodFIFOGolden(t *testing.T) {
	if got := lotGoldenDigest(); got != lotFIFOGoldenDigest {
		t.Fatalf("FIFO output changed: digest %s, want %s", got, lotFIFOGoldenDigest)
	}
}

// One wallet's disposals under HIFO, against FIFO on the same rows.
func TestLotMethodHIFOPicks(t *testing.T) {
	cases := []struct {
		name       string
		rows       []Row
		sel        lotSelection
		hifo, fifo []string
	}{
		{
			name: "highest cost first",
			rows: []Row{ownReward(ownWalletA, lsDay(0), 10, 2, 1), ownReward(ownWalletA, lsDay(1), 10, 5, 2), ownReward(ownWalletA, lsDay(2), 10, 3, 3), lsSale(ownWalletA, lsDay(400), 10, 6, 1)},
			hifo: []string{"01/02/2025 10 ATOM 50.00 long unknown=false"},
			fifo: []string{"01/01/2025 10 ATOM 20.00 long unknown=false"},
		},
		{
			name: "partial lots",
			rows: []Row{ownReward(ownWalletA, lsDay(0), 10, 2, 1), ownReward(ownWalletA, lsDay(1), 10, 5, 2), ownReward(ownWalletA, lsDay(2), 10, 3, 3), lsSale(ownWalletA, lsDay(400), 15, 6, 1), lsSale(ownWalletA, lsDay(401), 15, 6, 2)},
			hifo: []string{"01/02/2025 10 ATOM 50.00 long unknown=false", "01/03/2025 5 ATOM 15.00 long unknown=false", "01/03/2025 5 ATOM 15.00 long unknown=false", "01/01/2025 10 ATOM 20.00 long unknown=false"},
			fifo: []string{"01/01/2025 10 ATOM 20.00 long unknown=false", "01/02/2025 5 ATOM 25.00 long unknown=false", "01/02/2025 5 ATOM 25.00 long unknown=false", "01/03/2025 10 ATOM 30.00 long unknown=false"},
		},
		{
			name: "equal cost goes earliest first",
			rows: []Row{ownReward(ownWalletA, lsDay(0), 10, 5, 1), ownReward(ownWalletA, lsDay(1), 10, 5, 2), ownReward(ownWalletA, lsDay(2), 10, 1, 3), lsSale(ownWalletA, lsDay(400), 10, 6, 1), lsSale(ownWalletA, lsDay(401), 10, 6, 2)},
			hifo: []string{"01/01/2025 10 ATOM 50.00 long unknown=false", "01/02/2025 10 ATOM 50.00 long unknown=false"},
			fifo: []string{"01/01/2025 10 ATOM 50.00 long unknown=false", "01/02/2025 10 ATOM 50.00 long unknown=false"},
		},
		{
			name: "unknown basis goes last and stays flagged",
			rows: []Row{lsTransferIn(lsDay(0), 10, 100), ownReward(ownWalletA, lsDay(1), 10, 2, 1), lsSale(ownWalletA, lsDay(400), 10, 6, 1), lsSale(ownWalletA, lsDay(401), 10, 6, 2)},
			hifo: []string{"01/02/2025 10 ATOM 20.00 long unknown=false", "01/01/2025 10 ATOM" + basisUnknownNote + " 0.00 long unknown=true"},
			fifo: []string{"01/01/2025 10 ATOM" + basisUnknownNote + " 0.00 long unknown=true", "01/02/2025 10 ATOM 20.00 long unknown=false"},
		},
		{
			name: "holding period comes from the lot taken",
			rows: []Row{ownReward(ownWalletA, lsDay(0), 10, 2, 1), ownReward(ownWalletA, lsDay(300), 10, 5, 2), lsSale(ownWalletA, lsDay(400), 10, 6, 1)},
			hifo: []string{"10/28/2025 10 ATOM 50.00 short unknown=false"},
			fifo: []string{"01/01/2025 10 ATOM 20.00 long unknown=false"},
		},
		{
			name: "assets keep their own lots",
			rows: []Row{ownReward(ownWalletA, lsDay(0), 10, 2, 1), lsOSMO(ownReward(ownWalletA, lsDay(1), 10, 9, 2)), ownReward(ownWalletA, lsDay(2), 10, 4, 3), lsSale(ownWalletA, lsDay(400), 10, 6, 1), lsOSMO(lsSale(ownWalletA, lsDay(401), 10, 6, 2))},
			hifo: []string{"01/03/2025 10 ATOM 40.00 long unknown=false", "01/02/2025 10 OSMO 90.00 long unknown=false"},
			fifo: []string{"01/01/2025 10 ATOM 20.00 long unknown=false", "01/02/2025 10 OSMO 90.00 long unknown=false"},
		},
		{
			name: "a fee is a disposal like any other",
			rows: []Row{ownReward(ownWalletA, lsDay(0), 10, 2, 1), ownReward(ownWalletA, lsDay(1), 10, 5, 2), ownFee(ownWalletA, "FEE1", lsDay(400))},
			hifo: []string{"01/02/2025 0.01 ATOM 0.05 long unknown=false"},
			fifo: []string{"01/01/2025 0.01 ATOM 0.02 long unknown=false"},
		},
		{
			name: "disposals before the effective date stay FIFO",
			rows: []Row{ownReward(ownWalletA, lsDay(0), 10, 2, 1), ownReward(ownWalletA, lsDay(1), 10, 3, 2), ownReward(ownWalletA, lsDay(2), 10, 5, 3), lsSale(ownWalletA, lsDay(200), 10, 6, 1), lsSale(ownWalletA, lsDay(400), 10, 6, 2)},
			sel:  lsHIFO(lsDay(300)),
			hifo: []string{"01/01/2025 10 ATOM 20.00 short unknown=false", "01/03/2025 10 ATOM 50.00 long unknown=false"},
			fifo: []string{"01/01/2025 10 ATOM 20.00 short unknown=false", "01/02/2025 10 ATOM 30.00 long unknown=false"},
		},
		{
			name: "no lot at all",
			rows: []Row{lsSale(ownWalletA, lsDay(400), 10, 6, 1)},
			hifo: []string{"Various 10 ATOM" + basisUnknownNote + " 0.00 short unknown=true"},
			fifo: []string{"Various 10 ATOM" + basisUnknownNote + " 0.00 short unknown=true"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sel := c.sel
			if sel.fifo() {
				sel = lsHIFO(ownDay1)
			}
			hifo := build8949With(append([]Row(nil), c.rows...), false, sel)
			lsSame(t, "hifo", lsLines(hifo), c.hifo)
			lsSame(t, "fifo", lsLines(Build8949(append([]Row(nil), c.rows...))), c.fifo)
			for _, l := range hifo {
				sold, err := time.Parse(apiUSDateLayout, l.DateSold)
				if err != nil {
					t.Fatal(err)
				}
				want := lotMethodHIFO
				if sold.Before(sel.since) {
					want = lotMethodFIFO
				}
				if l.LotMethod != want {
					t.Fatalf("line sold %s records lot method %q, want %q", l.DateSold, l.LotMethod, want)
				}
			}
		})
	}
}

// Lots of one date and cost go in the order FIFO takes them.
func TestLotMethodHIFOSameDateTies(t *testing.T) {
	rows := []Row{ownReward(ownWalletA, lsDay(0), 4, 5, 1), ownReward(ownWalletA, lsDay(0), 6, 5, 2), ownReward(ownWalletA, lsDay(0), 7, 1, 3), lsSale(ownWalletA, lsDay(400), 5, 6, 1)}
	fifo := Build8949(append([]Row(nil), rows...))
	hifo := build8949With(append([]Row(nil), rows...), false, lsHIFO(ownDay1))
	lsSame(t, "same-date ties", lsLines(hifo), lsLines(fifo))
}

// The choice inside one queue: known basis by cost, then unknown basis,
// then lots dated after the sale, each in queue order.
func TestLotMethodHighestCostLotTiers(t *testing.T) {
	sold := lsDay(10)
	known := func(cost int64, day int) lot { return lot{qty: d(1), cost: d(cost), date: lsDay(day)} }
	unknown := func(day int) lot { return lot{qty: d(1), cost: d(99), date: lsDay(day), basisUnknown: true} }
	cases := []struct {
		name string
		q    []lot
		want int
	}{
		{"highest", []lot{known(1, 0), known(3, 1), known(2, 2)}, 1},
		{"equal cost earliest", []lot{known(3, 0), known(3, 1)}, 0},
		{"known before unknown", []lot{unknown(0), known(1, 1)}, 1},
		{"unknown in queue order", []lot{unknown(0), unknown(1)}, 0},
		{"dated after the sale last", []lot{known(9, 11), unknown(1)}, 1},
		{"only after the sale", []lot{known(1, 11), known(9, 12)}, 0},
		{"manual date after sale beats nothing", []lot{known(9, 20)}, 0},
	}
	for _, c := range cases {
		if got := highestCostLot(c.q, sold); got != c.want {
			t.Errorf("%s: took lot %d, want %d", c.name, got, c.want)
		}
	}
	q := []lot{known(1, 0), known(2, 1), known(3, 2)}
	shared := q[:3]
	rest := takeLot(q, 1)
	if len(rest) != 2 || !rest[0].cost.Equal(d(1)) || !rest[1].cost.Equal(d(3)) || !shared[1].cost.Equal(d(2)) {
		t.Fatalf("takeLot changed the queue it shares or dropped the wrong lot: %+v %+v", rest, shared)
	}
}

// An own transfer still carries the sender's FIFO lots with their dates and
// basis under HIFO; the receiver's disposals then pick by cost among its
// own lots and the carried ones.
func TestLotMethodHIFOOwnTransferCarriesFIFOLots(t *testing.T) {
	rows := func() []Row {
		return []Row{
			ownReward(ownWalletA, lsDay(0), 10, 2, 1),
			ownReward(ownWalletA, lsDay(1), 10, 8, 2),
			ownReward(ownWalletB, lsDay(3), 10, 5, 3),
			ownLeg(ownWalletA, ownWalletA, ownWalletB, "OWNTX", lsDay(5), 10, 3),
			ownLeg(ownWalletB, ownWalletA, ownWalletB, "OWNTX", lsDay(5), 10, 3),
			lsSale(ownWalletB, lsDay(400), 10, 20, 1),
			lsSale(ownWalletB, lsDay(401), 10, 20, 2),
			lsSale(ownWalletA, lsDay(402), 10, 20, 3),
		}
	}
	sel := lsHIFO(ownDay1)
	marked := MarkOwnTransfersWith(rows(), ownTwoWallets(), sel)
	if !marked[3].OwnTransfer || !marked[4].OwnTransfer {
		t.Fatalf("the own transfer was not carried under HIFO: %+v", marked[3:5])
	}
	lsSame(t, "receiver under HIFO", lsLines(form8949ForWalletWith(marked, ownWalletB, true, sel)), []string{
		"01/04/2025 10 ATOM 50.00 long unknown=false",
		"01/01/2025 10 ATOM 20.00 long unknown=false",
	})
	lsSame(t, "sender under HIFO", lsLines(form8949ForWalletWith(marked, ownWalletA, true, sel)), []string{
		"01/02/2025 10 ATOM 80.00 long unknown=false",
	})
	fifo := MarkOwnTransfers(rows(), ownTwoWallets())
	lsSame(t, "receiver under FIFO", lsLines(form8949ForWallet(fifo, ownWalletB, true)), []string{
		"01/01/2025 10 ATOM 20.00 long unknown=false",
		"01/04/2025 10 ATOM 50.00 long unknown=false",
	})
}

// Positions replay the same HIFO as Form 8949, so the open lots are what
// the disposals left, and the basis acquired is the basis sold plus the
// basis still open.
func TestLotMethodHIFOPositionsAgree(t *testing.T) {
	rows := []Row{ownReward(ownWalletA, lsDay(0), 10, 2, 1), ownReward(ownWalletA, lsDay(1), 10, 5, 2), ownReward(ownWalletA, lsDay(2), 10, 3, 3), lsSale(ownWalletA, lsDay(400), 15, 6, 1)}
	sel := lsHIFO(ownDay1)
	price := func(string) (decimal.Decimal, bool) { return d(6), true }
	pos := positionsAsOfWith(append([]Row(nil), rows...), lsDay(500), false, sel).positions(ownWalletA, price)
	if len(pos) != 1 || !pos[0].Quantity.Equal(d(15)) || !pos[0].CostBasisUSD.Equal(d(35)) || pos[0].Lots != 2 || pos[0].OldestLot != "2025-01-01" {
		t.Fatalf("HIFO positions: %+v", pos)
	}
	sold := decimal.Zero
	for _, l := range build8949With(append([]Row(nil), rows...), false, sel) {
		sold = sold.Add(l.CostBasis)
	}
	if !sold.Add(pos[0].CostBasisUSD).Equal(d(100)) {
		t.Fatalf("basis sold %s and open %s do not add up to the 100 acquired", sold, pos[0].CostBasisUSD)
	}
	fifo := positionsAsOf(append([]Row(nil), rows...), lsDay(500), false).positions(ownWalletA, price)
	if !fifo[0].CostBasisUSD.Equal(d(55)) {
		t.Fatalf("FIFO positions: %+v", fifo)
	}
}

// Over every random history: on the same pairing, HIFO disposes of the
// same units for the same proceeds as FIFO, wallet by wallet, and leaves
// each wallet holding the same quantities, while the basis differs; and a
// HIFO report whose effective date follows every row is FIFO.
func TestLotMethodPropertySameUnitsAndProceeds(t *testing.T) {
	sel, late := lsHIFO(time.Time{}), lsHIFO(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))
	far := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	differ, histories := 0, 0
	units := func(form []Form8949Row) map[string]decimal.Decimal {
		out := map[string]decimal.Decimal{}
		for _, l := range form {
			f := strings.Fields(l.Description)
			if len(f) < 2 || f[0] == "NFT" {
				out["nft "+l.Description] = out["nft "+l.Description].Add(decimal.NewFromInt(1))
				continue
			}
			out[f[1]] = out[f[1]].Add(decimal.RequireFromString(f[0]))
		}
		return out
	}
	total := func(form []Form8949Row, f func(Form8949Row) decimal.Decimal) decimal.Decimal {
		s := decimal.Zero
		for _, l := range form {
			s = s.Add(f(l))
		}
		return s
	}
	for _, seed := range lotGoldenSeeds {
		for name, h := range fifteenthHists(seed) {
			histories++
			marked := MarkOwnTransfers(append([]Row(nil), h.rows...), h.wallets)
			lateMarked := MarkOwnTransfersWith(append([]Row(nil), h.rows...), h.wallets, late)
			hifoPos := positionsAsOfWith(append([]Row(nil), h.rows...), far, true, sel)
			fifoPos := positionsAsOf(append([]Row(nil), h.rows...), far, true)
			for _, w := range h.wallets {
				fifo := form8949ForWallet(marked, w, true)
				hifo := form8949ForWalletWith(marked, w, true, sel)
				if fmt.Sprint(units(fifo)) != fmt.Sprint(units(hifo)) {
					t.Fatalf("%s %s: units %v under HIFO, %v under FIFO", name, w, units(hifo), units(fifo))
				}
				proceeds := func(l Form8949Row) decimal.Decimal { return l.Proceeds }
				if !total(fifo, proceeds).Equal(total(hifo, proceeds)) {
					t.Fatalf("%s %s: proceeds %s under HIFO, %s under FIFO", name, w, total(hifo, proceeds), total(fifo, proceeds))
				}
				basis := func(l Form8949Row) decimal.Decimal { return l.CostBasis }
				if !total(fifo, basis).Equal(total(hifo, basis)) {
					differ++
				}
				qty := func(p []Position) string {
					var b strings.Builder
					for _, x := range p {
						fmt.Fprintf(&b, "%s=%s ", x.Asset, x.Quantity)
					}
					return b.String()
				}
				if a, b := qty(hifoPos.positions(w, noPositionPrice)), qty(fifoPos.positions(w, noPositionPrice)); a != b {
					t.Fatalf("%s %s: open quantities %s under HIFO, %s under FIFO", name, w, a, b)
				}
				lateLines := form8949ForWalletWith(lateMarked, w, true, late)
				for i := range lateLines {
					if lateLines[i].LotMethod != lotMethodFIFO {
						t.Fatalf("%s %s: a line before the effective date records %q", name, w, lateLines[i].LotMethod)
					}
					lateLines[i].LotMethod = ""
				}
				if lineText(lateLines) != lineText(fifo) {
					t.Fatalf("%s %s: HIFO from after every row is not FIFO", name, w)
				}
			}
		}
	}
	if differ == 0 {
		t.Fatalf("HIFO never changed a basis over %d histories", histories)
	}
	t.Logf("HIFO changed the basis of %d wallet reports over %d histories", differ, histories)
}

func noPositionPrice(string) (decimal.Decimal, bool) { return decimal.Zero, false }

func TestLotSelectionFromQuery(t *testing.T) {
	cases := []struct {
		query string
		want  lotSelection
		err   bool
	}{
		{"", lotSelection{}, false},
		{"lot_method=fifo", lotSelection{}, false},
		{"lot_method=FIFO", lotSelection{}, false},
		{"lot_method=hifo&lot_method_since=2026-01-01", lsHIFO(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), false},
		{"lot_method=HIFO&lot_method_since=2026-01-01", lsHIFO(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), false},
		{"lot_method=hifo", lotSelection{}, true},
		{"lot_method=hifo&lot_method_since=2026-13-01", lotSelection{}, true},
		{"lot_method=hifo&lot_method_since=01/01/2026", lotSelection{}, true},
		{"lot_method=lifo", lotSelection{}, true},
		{"lot_method=specific", lotSelection{}, true},
		{"lot_method=fifo&lot_method_since=2026-01-01", lotSelection{}, true},
		{"lot_method_since=2026-01-01", lotSelection{}, true},
		{"lot_method=hifo&lot_method=hifo&lot_method_since=2026-01-01", lotSelection{}, true},
		{"lot_method=hifo&lot_method_since=2026-01-01&lot_method_since=2026-01-01", lotSelection{}, true},
	}
	for _, c := range cases {
		q, _ := url.ParseQuery(c.query)
		got, err := lotSelectionFromQuery(q)
		var input assetReviewInputError
		if c.err {
			if err == nil || !errors.As(err, &input) {
				t.Errorf("%q: error %v, want a 400 input error", c.query, err)
			}
			continue
		}
		if err != nil || got.method != c.want.method || !got.since.Equal(c.want.since) {
			t.Errorf("%q: got %+v, %v, want %+v", c.query, got, err, c.want)
		}
	}
}

// A FIFO answer keeps its shape: no lot method column, field, header or
// cache key part. A HIFO one names its method everywhere.
func TestLotMethodOutputShape(t *testing.T) {
	rows := []Row{ownReward(ownWalletA, lsDay(0), 10, 2, 1), ownReward(ownWalletA, lsDay(1), 10, 5, 2), lsSale(ownWalletA, lsDay(400), 10, 6, 1)}
	fifoHeader := "Address,Part,Description of property,Date acquired,Date sold,Proceeds (USD),Cost basis (USD),Gain or loss (USD),Basis unknown,Proceeds unknown\n"
	var buf bytes.Buffer
	_ = Write8949CSV(&buf, Build8949(append([]Row(nil), rows...)))
	if !strings.HasPrefix(buf.String(), fifoHeader) {
		t.Fatalf("FIFO CSV header changed: %q", buf.String())
	}
	buf.Reset()
	_ = Write8949CSV(&buf, build8949With(append([]Row(nil), rows...), false, lsHIFO(lsDay(300))))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if lines[0] != strings.TrimSuffix(fifoHeader, "\n")+",Lot method" || !strings.HasSuffix(lines[1], ",hifo") {
		t.Fatalf("HIFO CSV: %q", buf.String())
	}

	sched, _ := json.Marshal(BuildScheduleD(Build8949(append([]Row(nil), rows...))))
	if strings.Contains(string(sched), "lot_method") {
		t.Fatalf("FIFO Schedule D names a lot method: %s", sched)
	}

	hifo := lsHIFO(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	for _, c := range []struct {
		opts reportJobOptions
		addr []string
		want string
	}{
		{reportJobOptions{}, []string{ownWalletA}, ""},
		{reportJobOptions{lots: hifo}, []string{ownWalletA}, "|lots:hifo:2026-01-01"},
		{reportJobOptions{ownTransfers: true, lots: hifo}, ownTwoWallets(), "|own:auto|match:5|lots:hifo:2026-01-01"},
	} {
		if got := c.opts.keySuffix(c.addr); got != c.want {
			t.Errorf("key suffix %q, want %q", got, c.want)
		}
	}

	rec := httptest.NewRecorder()
	setLotMethodHeaders(rec, lotSelection{})
	if len(rec.Header()) != 0 || (lotSelection{}).fields() != nil {
		t.Fatalf("FIFO names a lot method: %v", rec.Header())
	}
	rec = httptest.NewRecorder()
	setLotMethodHeaders(rec, hifo)
	if rec.Header().Get("X-Lot-Method") != lotMethodHIFO || rec.Header().Get("X-Lot-Method-Since") != "2026-01-01" {
		t.Fatalf("HIFO headers: %v", rec.Header())
	}
	if f := hifo.fields(); f[apiLotMethod] != lotMethodHIFO || f[apiLotMethodSince] != "2026-01-01" {
		t.Fatalf("HIFO fields: %v", f)
	}
}

// The carry rule under HIFO: which carries a report keeps, and the figures
// of every class that holds one, are a function of the history, not of the
// order its rows were read in, as under FIFO. HIFO can rest on the order of
// one block's rows where FIFO does not, so the rule replays HIFO to decide.
func TestLotMethodHIFOReadOrderProperty(t *testing.T) {
	readOrderProperty(t, lsHIFO(time.Time{}))
}
