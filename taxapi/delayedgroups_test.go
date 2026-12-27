package taxapi

import (
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"testing"
)

func TestDelayedSplitOrdinary(t *testing.T) {
	for _, prior := range []bool{false, true} {
		in := unbondFixture(true)
		r := in.Events[4]
		second := r
		second.ID++
		in.Events[3].Attrs[2].Value = "1998uatom"
		in.Events = append(in.Events, second, in.Events[0])
		in.Anchor.Bank["uatom"] = bi(1998)
		conn, m, err := sqlmock.New()
		if err != nil {
			t.Fatal("mock")
		}
		defer conn.Close()
		db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatal("db")
		}
		m.ExpectQuery("SELECT r.id AS receipt").WillReturnRows(sqlmock.NewRows([]string{"receipt", "amount"}).AddRow(second.ID, "999uatom").AddRow(r.ID, "999uatom"))
		for i := 0; i < 2; i++ {
			v := sqlmock.NewRows([]string{"validator"})
			if prior {
				v.AddRow(ledgerTestVal)
			}
			m.ExpectQuery("SELECT DISTINCT v.value").WillReturnRows(v)
		}
		in.Events, err = delayedUnbonds(db, []int64{1}, in.Events)
		if err != nil {
			t.Fatal("load")
		}
		got, err := walkBack(in, []int64{80, 60, 49})
		if err != nil || len(got[49].Unbonding) != 0 || len(got[80].Unbonding) != 0 || got[60].Unbonding[ledgerTestVal].Cmp(bi(1998)) != 0 {
			t.Errorf("split payment changed ordinary holdings (prior marker %t)", prior)
		}
	}
}

func TestDelayedPaidThenEmpty(t *testing.T) {
	for _, id := range []uint64{19, 22} {
		in := unbondFixture(true)
		empty := ev(id, 80, phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "")
		empty.Time = in.Events[3].Time
		in.Events = append(in.Events, empty)
		got, err := walkBack(in, []int64{80, 60, 49})
		if err != nil || len(got[49].Unbonding) != 0 || got[60].Unbonding[ledgerTestVal].Cmp(bi(999)) != 0 || len(got[80].Unbonding) != 0 {
			t.Errorf("duplicate queue processing, order %d", id)
		}
	}
}

func TestDelayedMixedMaturity(t *testing.T) {
	for _, id := range []uint64{19, 22} {
		in := unbondFixture(true)
		empty := ev(id, 80, phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "")
		empty.Time = in.Events[3].Time
		in.Events = append(in.Events, empty, in.Events[0])
		in.Anchor.Unbonding = []unbondingEntry{{ledgerTestVal, 50, bi(999)}}
		got, err := walkBack(in, []int64{80, 60, 49})
		if err != nil || len(got[49].Unbonding) != 0 || got[60].Unbonding[ledgerTestVal].Cmp(bi(1998)) != 0 || got[80].Unbonding[ledgerTestVal].Cmp(bi(999)) != 0 {
			t.Errorf("same-block empty and paid completion order %d", id)
		}
	}
}
