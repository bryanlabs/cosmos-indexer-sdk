package taxapi

import (
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"testing"
	"time"
)

func rev77() ledgerInput {
	in := unbondFixture(true)
	in.Events[3].Attrs[2].Value = ""
	in.Events[4].Height = 90
	in.Events[4].Time = in.Events[3].Time.Add(time.Hour)
	return in
}
func TestR77Segments(t *testing.T) {
	in := rev77()
	w, e := newLedgerWalker(in)
	if e != nil {
		t.Fatal("setup")
	}
	r := in.Events[4]
	w.add([]ledgerEvent{r, delayedRelease(r, []string{ledgerTestVal})})
	for _, h := range []int64{90, 89, 80, 79, 50, 49} {
		if h == 80 {
			w.add(in.Events[3:4])
		}
		if h == 50 {
			w.add(in.Events[:3])
		}
		g, e := w.answer(h)
		if e != nil {
			t.Fatalf("refused %d", h)
		}
		if h == 90 || h == 49 {
			if len(g.Unbonding) != 0 {
				t.Fatal("outside")
			}
		} else if n := g.Unbonding[ledgerTestVal]; n == nil || n.Cmp(in.Anchor.Bank["uatom"]) != 0 || len(g.Liquid) != 0 {
			t.Fatalf("boundary %d", h)
		}
	}
}
func load77(t *testing.T, es []ledgerEvent, id uint64, vs ...string) []ledgerEvent {
	conn, m, e := sqlmock.New()
	if e != nil {
		t.Fatal("mock")
	}
	defer conn.Close()
	db, e := gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{Logger: logger.Discard})
	if e != nil {
		t.Fatal("gorm")
	}
	rows := sqlmock.NewRows([]string{"receipt", "amount"})
	if id != 0 {
		rows.AddRow(id, rev77().Events[4].records()[0]["amount"])
	}
	m.ExpectQuery("SELECT r.id AS receipt").WillReturnRows(rows)
	if id != 0 && len(es) == 1 {
		v := sqlmock.NewRows([]string{"validator"})
		for _, s := range vs {
			v.AddRow(s)
		}
		m.ExpectQuery("SELECT DISTINCT v.value").WillReturnRows(v)
	}
	out, e := delayedUnbonds(db, []int64{1}, es)
	if e != nil || m.ExpectationsWereMet() != nil {
		t.Fatal("mock query mismatch")
	}
	return out
}
func TestR77Sources(t *testing.T) {
	in := rev77()
	r := in.Events[4]
	if len(load77(t, []ledgerEvent{r}, 0)) != 1 {
		t.Fatal("nonpool")
	}
	for _, vs := range [][]string{nil, {ledgerTestVal, ledgerTestVal2}} {
		in.Events = load77(t, []ledgerEvent{r}, r.ID, vs...)
		if _, e := walkBack(in, []int64{89}); e == nil {
			t.Fatal("ambiguous accepted")
		}
	}
}
func TestR77Mixed(t *testing.T) {
	in := unbondFixture(true)
	r := in.Events[4]
	other := r
	other.ID -= 2
	in.Events = load77(t, []ledgerEvent{other, in.Events[3], r}, r.ID, ledgerTestVal2)
	bank := in.Anchor.Bank["uatom"]
	bank.Add(bank, bank)
	g, e := walkBack(in, []int64{79})
	if e != nil {
		t.Fatal("refusal")
	}
	if len(g[79].Unbonding) != 1 || g[79].Unbonding[ledgerTestVal].Cmp(bi(999)) != 0 || len(g[79].Liquid) != 0 {
		t.Fatal("unrelated equal credit consumed ordinary match; false delayed release")
	}
}
func TestR77Open(t *testing.T) {
	in := rev77()
	a := rev77()
	a.Events[0].Height = 55
	a.Events[0].Time = a.Events[0].Time.Add(time.Minute)
	a.Events[0].Attrs[3].Value = a.Events[0].Time.Add(unbondFixturePeriod).Format(time.RFC3339Nano)
	a.Events[3].Height = 85
	a.Events[3].Time = a.Events[3].Time.Add(time.Minute)
	for i := range a.Events {
		a.Events[i].ID += 100
		if i < 3 {
			a.Events[i].Height = 55
			a.Events[i].Time = a.Events[0].Time
		}
	}
	in.Events = append(in.Events, a.Events[:4]...)
	in.Events = append(in.Events, delayedRelease(in.Events[4], []string{ledgerTestVal}))
	in.Anchor.Unbonding = []unbondingEntry{{ledgerTestVal, 55, a.Anchor.Bank["uatom"]}}
	g, e := walkBack(in, []int64{54})
	if e != nil {
		t.Fatal("refusal")
	}
	if len(g[54].Unbonding) != 1 || g[54].Unbonding[ledgerTestVal].Cmp(bi(999)) != 0 {
		t.Fatal("open newer entry erased older pending entry")
	}
}
func TestR77Missing(t *testing.T) {
	in := rev77()
	in.Events = in.Events[:4]
	_, e := walkBack(in, []int64{89})
	if e == nil {
		t.Fatal("missing receipt accepted as early liquid")
	}
}
func TestR77Pair(t *testing.T) {
	in := rev77()
	a := rev77()
	a.Events[0].Height = 55
	a.Events[0].Time = a.Events[0].Time.Add(time.Minute)
	a.Events[0].Attrs[3].Value = a.Events[0].Time.Add(unbondFixturePeriod).Format(time.RFC3339Nano)
	a.Events[3].Height = 85
	a.Events[3].Time = a.Events[3].Time.Add(time.Minute)
	a.Events[4].Height = 91
	a.Events[4].Time = a.Events[4].Time.Add(time.Minute)
	for i := range a.Events {
		a.Events[i].ID += 100
		if i < 3 {
			a.Events[i].Height = 55
			a.Events[i].Time = a.Events[0].Time
		}
	}
	in.Events = append(in.Events, a.Events...)
	for _, r := range []ledgerEvent{in.Events[4], a.Events[4]} {
		in.Events = append(in.Events, delayedRelease(r, []string{ledgerTestVal}))
	}
	unit := a.Anchor.Bank["uatom"]
	in.Anchor.Bank["uatom"].Add(unit, unit)
	g, e := walkBack(in, []int64{91, 90, 89, 54})
	if e != nil {
		t.Fatal("walk refused")
	}
	if len(g[91].Unbonding) != 0 || g[90].Unbonding[ledgerTestVal].Cmp(unit) != 0 || g[89].Unbonding[ledgerTestVal].Cmp(in.Anchor.Bank["uatom"]) != 0 {
		t.Fatal("payment boundaries")
	}
	if n := g[54].Unbonding[ledgerTestVal]; n == nil || n.Cmp(unit) != 0 {
		t.Fatal("older entry understated between creations")
	}
}
