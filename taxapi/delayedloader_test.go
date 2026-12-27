package taxapi

import (
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"testing"
)

func TestDelayedLoadersPostgres(t *testing.T) {
	sc := newSegScenario(t)
	f := sc.f
	a := testAddress(t, 74)
	v := testValoper(t, 75)
	op, err := AccountOperator(a)
	if err != nil {
		t.Fatal("operator")
	}
	credit := func(n string) segFxEvent { return fxe("coin_received", "receiver", a, "amount", n) }
	spend := func(n string) segFxEvent {
		return fxe("coin_spent", "spender", moduleAccount(stakingtypes.NotBondedPoolName), "amount", n)
	}
	marker := func(n string) segFxEvent {
		return fxe("complete_unbonding", "delegator", a, "validator", v, "amount", n)
	}
	block := func(h int64, es ...segFxEvent) {
		f.block(h, 2, es...)
		if f.db.Exec(`WITH positions AS (SELECT id,row_number() OVER (ORDER BY id)-1 AS i FROM block_events WHERE block_id=? AND lifecycle_position=2) UPDATE block_events b SET index=p.i FROM positions p WHERE b.id=p.id`, h).Error != nil {
			t.Fatal("index")
		}
	}
	// Prefix evidence is required even though the walk starts after creation.
	for i, due := range []string{"2025-03-06T00:30:00Z", "2025-03-06T01:30:00Z", "2025-03-06T05:30:00Z", "2025-03-06T06:30:00Z", "2025-03-06T06:30:00Z"} {
		amount := []string{"99uatom", "99uatom", "99uatom", "40uatom", "59uatom"}[i]
		f.msg(int64(201+min(i, 3)), fxe("unbond", "delegator", a, "validator", v, "amount", amount, "completion_time", due))
	}
	block(220, marker(""))
	block(221, marker(""))
	block(225, credit("99uatom"), spend("99uatom"), credit("99uatom"), marker("99uatom"))
	block(226, spend("40uatom"), credit("40uatom"), spend("59uatom"), credit("59uatom"), marker("99uatom"))
	block(230, spend("99uatom"), credit("99uatom"))
	block(231, spend("99uatom"), credit("99uatom"))
	for _, seg := range []bool{false, true} {
		in := unbondFixture(true)
		in.Address = a
		in.Anchor.Height = 250
		in.Anchor.Bank["uatom"] = bi(495)
		in.Events = nil
		for _, span := range [][2]int64{{229, 240}, {224, 229}, {219, 224}} {
			var events []ledgerEvent
			if seg {
				m, _, e := sc.s.segmentEvents(sc.ids, []*segWallet{{addr: a, operator: op}}, span[0], span[1])
				err = e
				events = m[a]
			} else {
				events, _, err = sc.s.ledgerStakeEvents(sc.ids, a, op, span[0], span[1])
			}
			if err != nil {
				t.Fatalf("loader failure segmented=%t", seg)
			}
			in.Events = append(in.Events, events...)
		}
		got, e := walkBack(in, []int64{219, 226, 230, 231})
		if e != nil {
			t.Fatal("walk")
		}
		for h, n := range map[int64]int64{219: 396, 226: 198, 230: 99, 231: 0} {
			x := got[h].Unbonding[v]
			if n == 0 && x != nil || n > 0 && (x == nil || x.Cmp(bi(n)) != 0) {
				t.Fatalf("segmented=%t wrong settlement at %d", seg, h)
			}
		}
	}
}
