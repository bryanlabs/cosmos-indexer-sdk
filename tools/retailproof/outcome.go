package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Outcome is the wallet's filing result. Ties means every check passed or
// is incomplete only because lots arrived by transfer, whose basis the
// methodology leaves unknown by design (INF-205); those lines are counted
// and disclosed. FullBasis means it ties and no Form 8949 line has an
// unknown basis, so no filer input is needed.
type Outcome struct {
	Ties              bool     `json:"ties"`
	FullBasis         bool     `json:"full_basis"`
	BasisUnknownLines int      `json:"basis_unknown_lines"`
	Lines             int      `json:"lines"`
	NotTied           []string `json:"not_tied,omitempty"`
	// FilerExcludedReceipts counts label-mismatch receipts the run excluded
	// as valueless on the filer's behalf (-exclude-label-mismatch).
	FilerExcludedReceipts int `json:"filer_excluded_receipts,omitempty"`
}

var basisOnlyReasons = map[string]bool{"BASIS_OR_PROCEEDS_UNKNOWN": true, "OPEN_LOTS_BASIS_UNKNOWN": true}

func classify(w walletResult) Outcome {
	o := Outcome{Ties: true}
	for _, c := range w.Checks {
		if strings.HasSuffix(c.Name, "form_8949_schedule_d") {
			o.BasisUnknownLines += c.Counts["basis_unknown_lines"]
			o.Lines += c.Counts["lines"]
			if c.Counts["proceeds_unknown_lines"] > 0 {
				o.Ties = false
				o.NotTied = appendOnce(o.NotTied, "PROCEEDS_UNKNOWN")
			}
		}
		switch c.Status {
		case statusPass:
		case statusIncomplete:
			for _, r := range c.Reasons {
				if !basisOnlyReasons[r] {
					o.Ties = false
					o.NotTied = appendOnce(o.NotTied, r)
				}
			}
			if len(c.Reasons) == 0 {
				o.Ties = false
				o.NotTied = appendOnce(o.NotTied, strings.ToUpper(c.Name)+"_INCOMPLETE")
			}
		default:
			o.Ties = false
			for _, r := range c.Reasons {
				o.NotTied = appendOnce(o.NotTied, r)
			}
			if len(c.Reasons) == 0 {
				o.NotTied = appendOnce(o.NotTied, strings.ToUpper(c.Name)+"_"+strings.ToUpper(c.Status))
			}
		}
	}
	if w.Status == "" || len(w.Checks) == 0 {
		o.Ties = false
	}
	o.FullBasis = o.Ties && o.BasisUnknownLines == 0
	sort.Strings(o.NotTied)
	return o
}

func appendOnce(xs []string, x string) []string {
	for _, y := range xs {
		if y == x {
			return xs
		}
	}
	return append(xs, x)
}

// transfersOutAsSales discloses untagged transfers and IBC sends out that
// Form 8949 carries as sales, pending Dan's decision on that rule: their
// rows, the 8949 lines they produced, and their share of the disposal
// rows' proceeds in basis points. Lines are attributed per sale date by
// the subset of that day's lines whose quantities add to the transfers'
// quantity; a day whose lines cannot be attributed is counted, never
// guessed.
func transfersOutAsSales(lines []form8949Line, rows []eventRow) checkResult {
	c := checkResult{Name: "transfers_out_as_sales", Status: statusPass, Source: "disclosure only: disposal rows of the exported events and the 8949 lines"}
	type day struct{ transferQty, otherQty map[string]decimal.Decimal }
	days := map[string]*day{}
	total, transfer := decimal.Zero, decimal.Zero
	n := 0
	for _, r := range rows {
		if !disposalCategory(r) {
			continue
		}
		v := dec(r.Value)
		total = total.Add(v)
		k := r.Time.UTC().Format("01/02/2006")
		if days[k] == nil {
			days[k] = &day{map[string]decimal.Decimal{}, map[string]decimal.Decimal{}}
		}
		if r.Category == "transfer" || r.Category == "ibc_out" {
			n++
			transfer = transfer.Add(v)
			days[k].transferQty[r.Asset] = days[k].transferQty[r.Asset].Add(r.Amount)
		} else {
			days[k].otherQty[r.Asset] = days[k].otherQty[r.Asset].Add(r.Amount)
		}
	}
	c.count("rows", n)
	if n == 0 {
		c.count("lines", 0)
		c.count("proceeds_share_bp", 0)
		return c
	}
	byDay := map[string][]form8949Line{}
	for _, l := range lines {
		byDay[l.Sold] = append(byDay[l.Sold], l)
	}
	attributed, unattributed := 0, 0
	for k, d := range days {
		for asset, want := range d.transferQty {
			var qs []decimal.Decimal
			for _, l := range byDay[k] {
				if l.Asset == asset {
					qs = append(qs, l.Quantity)
				}
			}
			if d.otherQty[asset].IsZero() {
				attributed += len(qs)
				continue
			}
			// The other disposals that day are usually one or two fees:
			// find their few lines first, the rest are the transfers'.
			if m, ok := smallSubsetCount(qs, d.otherQty[asset], 4); ok {
				attributed += len(qs) - m
			} else if m, ok := subsetCount(qs, want); ok {
				attributed += m
			} else {
				unattributed++
			}
		}
	}
	c.count("lines", attributed)
	if unattributed > 0 {
		c.count("days_unattributed", unattributed)
	}
	if total.IsPositive() {
		c.count("proceeds_share_bp", int(transfer.Div(total).Mul(decimal.NewFromInt(10000)).Round(0).IntPart()))
	}
	return c
}

// subsetCount finds the subset of qs adding to want and returns its size;
// it gives up above 18 lines.
func subsetCount(qs []decimal.Decimal, want decimal.Decimal) (int, bool) {
	if len(qs) > 18 {
		return 0, false
	}
	for mask := 1; mask < 1<<len(qs); mask++ {
		s, m := decimal.Zero, 0
		for i, q := range qs {
			if mask&(1<<i) != 0 {
				s = s.Add(q)
				m++
			}
		}
		if s.Equal(want) {
			return m, true
		}
	}
	return 0, false
}

// hifoCheck compares a HIFO report from lotSince with the FIFO one: two
// HIFO fetches are identical, quantities per asset match FIFO, total
// printed proceeds match FIFO within rounding of the line splits, and the
// known-basis total is at least FIFO's. Where the printed totals are not, the
// unrounded ones are recomputed from an independent price (knownBasisNotBelow).
func hifoCheck(fifo, h1, h2 []form8949Line, b1, b2 []byte, unit unitPrice) checkResult {
	c := checkResult{Name: "hifo_vs_fifo", Status: statusPass, Source: "the API's HIFO and FIFO 8949 for the same disposals"}
	if string(normalizeVolatile(b1)) != string(normalizeVolatile(b2)) {
		c.Status = statusFail
		c.reason("HIFO_RERUN_DIFFERS")
	} else {
		c.count("hifo_rerun_identical", 1)
	}
	type agg struct {
		qty      map[string]decimal.Decimal
		proceeds []decimal.Decimal
		known    decimal.Decimal
		unknown  int
	}
	sum := func(ls []form8949Line) agg {
		a := agg{qty: map[string]decimal.Decimal{}}
		for _, l := range ls {
			a.qty[l.Asset] = a.qty[l.Asset].Add(l.Quantity)
			a.proceeds = append(a.proceeds, l.Proceeds)
			if l.BasisUnknown {
				a.unknown++
			} else {
				a.known = a.known.Add(l.Basis)
			}
		}
		return a
	}
	f, h := sum(fifo), sum(h1)
	for asset := range mergeKeys(f.qty, h.qty) {
		if f.qty[asset].Equal(h.qty[asset]) {
			c.count("assets_quantity_tied", 1)
		} else {
			c.Status = statusFail
			c.reason("HIFO_QUANTITY_MISMATCH")
		}
	}
	fp := decimal.Zero
	for _, p := range f.proceeds {
		fp = fp.Add(p)
	}
	ok, drift, _ := tieCents(fp, h.proceeds)
	switch {
	case ok:
		c.count("proceeds_tied", 1)
	case drift:
		c.count("proceeds_within_line_rounding", 1)
	default:
		c.Status = statusFail
		c.reason("HIFO_PROCEEDS_MISMATCH")
	}
	switch {
	case h.known.GreaterThanOrEqual(f.known):
		c.count("known_basis_not_below_fifo", 1)
	case knownBasisNotBelow(fifo, h1, unit) == nil:
		// Only the cents each line is printed to put HIFO below FIFO.
		c.count("known_basis_not_below_fifo_recomputed", 1)
	default:
		c.Status = statusFail
		c.reason("HIFO_KNOWN_BASIS_BELOW_FIFO")
	}
	c.Detail = map[string]string{"fifo_known_basis": f.known.String(), "hifo_known_basis": h.known.String()}
	c.count("fifo_lines", len(fifo))
	c.count("hifo_lines", len(h1))
	c.count("fifo_basis_unknown_lines", f.unknown)
	c.count("hifo_basis_unknown_lines", h.unknown)
	return c
}

// unitPrice is the independent price of one unit of an 8949 asset on a day.
type unitPrice func(asset, day string) (decimal.Decimal, error)

// knownBasisNotBelow proves HIFO's known basis is at least FIFO's before the
// lines were rounded to cents. For every asset whose printed known basis is
// lower under HIFO it recomputes each known line of both reports as quantity
// times the independent price of the acquisition day. A line that is not its
// recomputed basis to the cent is an error, and so is a recomputed total that
// is still lower.
func knownBasisNotBelow(fifo, hifo []form8949Line, unit unitPrice) error {
	printed := func(ls []form8949Line) map[string]decimal.Decimal {
		out := map[string]decimal.Decimal{}
		for _, l := range ls {
			if !l.BasisUnknown {
				out[l.Asset] = out[l.Asset].Add(l.Basis)
			}
		}
		return out
	}
	exact := func(ls []form8949Line, asset string) (decimal.Decimal, error) {
		sum := decimal.Zero
		for _, l := range ls {
			if l.BasisUnknown || l.Asset != asset {
				continue
			}
			day, err := time.Parse("01/02/2006", l.Acquired)
			if err != nil {
				return sum, fmt.Errorf("acquired date %q: %w", l.Acquired, err)
			}
			p, err := unit(asset, day.Format("2006-01-02"))
			if err != nil {
				return sum, err
			}
			b := l.Quantity.Mul(p)
			if !b.Round(2).Equal(l.Basis) {
				return sum, fmt.Errorf("a line's basis %s is not its recomputed %s", l.Basis, b)
			}
			sum = sum.Add(b)
		}
		return sum, nil
	}
	f, h := printed(fifo), printed(hifo)
	for asset := range mergeKeys(f, h) {
		if h[asset].GreaterThanOrEqual(f[asset]) {
			continue
		}
		fe, err := exact(fifo, asset)
		if err != nil {
			return err
		}
		he, err := exact(hifo, asset)
		if err != nil {
			return err
		}
		if he.LessThan(fe) {
			return fmt.Errorf("HIFO's recomputed basis %s is below FIFO's %s", he, fe)
		}
	}
	return nil
}

// oracleUnitPrice prices an 8949 asset by the one denom the exported rows show
// under that label, on exactly the day asked.
func oracleUnitPrice(rows []eventRow, oracle func(denom, day string) (oracleAnswer, error)) unitPrice {
	denoms := map[string]map[string]bool{}
	for _, r := range rows {
		if denoms[r.Asset] == nil {
			denoms[r.Asset] = map[string]bool{}
		}
		denoms[r.Asset][r.Denom] = true
	}
	return func(asset, day string) (decimal.Decimal, error) {
		if len(denoms[asset]) != 1 {
			return decimal.Zero, fmt.Errorf("the label is used by %d denoms", len(denoms[asset]))
		}
		for d := range denoms[asset] {
			a, err := oracle(d, day)
			if err != nil {
				return decimal.Zero, err
			}
			if !a.Found || (a.Date != "" && a.Date != day) {
				return decimal.Zero, errors.New("no oracle price that day")
			}
			return decimal.NewFromFloat(a.USD), nil
		}
		return decimal.Zero, nil
	}
}

func mergeKeys(a, b map[string]decimal.Decimal) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// smallSubsetCount finds a subset of at most k of qs adding to want.
func smallSubsetCount(qs []decimal.Decimal, want decimal.Decimal, k int) (int, bool) {
	var walk func(start, left int, sum decimal.Decimal, size int) (int, bool)
	walk = func(start, left int, sum decimal.Decimal, size int) (int, bool) {
		if size > 0 && sum.Equal(want) {
			return size, true
		}
		if left == 0 {
			return 0, false
		}
		for i := start; i < len(qs); i++ {
			if m, ok := walk(i+1, left-1, sum.Add(qs[i]), size+1); ok {
				return m, true
			}
		}
		return 0, false
	}
	return walk(0, k, decimal.Zero, 0)
}
