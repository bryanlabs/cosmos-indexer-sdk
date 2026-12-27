package taxapi

import (
	"math/big"
	"testing"
	"time"
)

func unbondingAt(in ledgerInput, h int64) (map[string]*big.Int, map[string]*big.Int) {
	out, bounds, err := checkedUnbondingAt(in, h)
	if err != nil {
		panic(err)
	}
	return out, bounds
}

func TestDelayedUnbondAmbiguous(t *testing.T) {
	for _, vs := range [][]string{nil, {ledgerTestVal, ledgerTestVal2}} {
		in := unbondFixture(true)
		in.Events = append(in.Events, delayedRelease(in.Events[4], vs))
		if _, err := walkBack(in, []int64{60}); err == nil {
			t.Fatal("accepted unattributed release")
		}
	}
}

func TestDelayedUnbondNormalCompletion(t *testing.T) {
	in := unbondFixture(true)
	got := load77(t, in.Events[3:], in.Events[4].ID)
	if len(got) != 2 {
		t.Fatal("ordinary payout changed")
	}
}

func TestDelayedUnbond(t *testing.T) {
	in := unbondFixture(true)
	in.Events[3].Attrs[2].Value = ""
	in.Events[4].Height = 90
	in.Events[4].Time = in.Events[3].Time.Add(time.Hour)
	in.Events = append(in.Events, delayedRelease(in.Events[4], []string{ledgerTestVal}))
	before, _ := unbondingAt(in, 49)
	if n := before[ledgerTestVal]; n != nil && n.Sign() != 0 {
		t.Fatal("held before creation")
	}
	got, err := walkBack(in, []int64{60, 80, 89, 90})
	if err != nil {
		t.Fatal("walk failed")
	}
	for _, h := range []int64{60, 80, 89} {
		if n := got[h].Unbonding[ledgerTestVal]; n == nil || n.Cmp(bi(999)) != 0 {
			t.Fatalf("missing delayed unbonding at %d", h)
		}
		if len(got[h].Liquid) != 0 {
			t.Fatal("early liquid")
		}
	}
	if len(got[90].Unbonding) != 0 || got[90].Liquid["uatom"].Cmp(bi(999)) != 0 {
		t.Fatal("wrong payout boundary")
	}
}
