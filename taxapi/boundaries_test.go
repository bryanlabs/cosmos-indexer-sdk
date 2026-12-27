package taxapi

import (
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"testing"
	"time"
)

func TestBoundaryJoint(t *testing.T) {
	in := unbondFixture(true)
	other := in.Events[0]
	other.ID = 13
	empty := rev77().Events[3]
	empty.ID = 22
	late := rev77().Events[4]
	late.ID = 23
	in.Events = append(in.Events, other, empty, late, delayedRelease(late, []string{ledgerTestVal}))
	in.Anchor.Bank["uatom"] = bi(1998)
	got, e := walkBack(in, []int64{90, 89, 79, 49})
	if e != nil {
		t.Fatal("refused")
	}
	if len(got[90].Unbonding) != 0 || got[89].Unbonding[ledgerTestVal].Cmp(bi(999)) != 0 || got[79].Unbonding[ledgerTestVal].Cmp(bi(1998)) != 0 {
		t.Fatal("wrong payment boundary")
	}
	if len(got[49].Unbonding) != 0 {
		t.Fatal("residual before creation")
	}
}
func TestBoundaryCancel(t *testing.T) {
	in := unbondFixture(true)
	first := unbondFixture(true).Events[0]
	first.Attrs[2].Value = "999uatom"
	in.Events[0].Height = 70
	in.Events[0].ID = 14
	in.Events[0].Attrs[3].Value = unbondFixtureStart.Add(unbondFixturePeriod + time.Hour).Format(time.RFC3339Nano)
	for i := 3; i <= 4; i++ {
		in.Events[i].Height = 90
		in.Events[i].Time = in.Events[i].Time.Add(time.Hour)
	}
	in.Events = append(in.Events, first, ev(13, 65, phaseTx, "cancel_unbonding_delegation", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "999uatom", "creation_height", "50"), rev77().Events[3])
	for _, h := range []int64{81, 66, 60, 49} {
		m, _, err := checkedUnbondingAt(in, h)
		if err != nil {
			t.Fatalf("refused cancellation at %d", h)
		}
		n := m[ledgerTestVal]
		if (h == 81 || h == 60) != (n != nil && n.Cmp(bi(999)) == 0) || n != nil && n.Sign() != 0 && h != 81 && h != 60 {
			t.Fatal("wrong cancellation")
		}
	}
}
func TestBoundarySQL(t *testing.T) {
	for _, shape := range []string{"blind", "mask", "stale", "missing", "spent", "valid", "cancel", "noCreation", "notDue", "ordinaryMissing", "wrongDue"} {
		t.Run(shape, func(t *testing.T) {
			sc := newSegScenario(t)
			f := sc.f
			a, v := testAddress(t, 74), testValoper(t, 75)
			op, _ := AccountOperator(a)
			block := func(h int64, es ...segFxEvent) {
				f.block(h, 2, es...)
				if f.db.Exec(`WITH positions AS (SELECT id,row_number() OVER (ORDER BY id)-1 AS i FROM block_events WHERE block_id=? AND lifecycle_position=2) UPDATE block_events b SET index=p.i FROM positions p WHERE b.id=p.id`, h).Error != nil {
					t.Fatal("index")
				}
			}
			marker := fxe("complete_unbonding", "delegator", a, "validator", v, "amount", "")
			pay := func(h int64) {
				block(h, fxe("coin_spent", "spender", moduleAccount(stakingtypes.NotBondedPoolName), "amount", "99uatom"), fxe("coin_received", "receiver", a, "amount", "99uatom"))
			}
			create := func(ch, due int64) {
				at := time.Date(2025, 3, 1, 0, 30, 0, 0, time.UTC).Add(time.Duration(due-100) * time.Hour)
				f.msg(ch, fxe("unbond", "delegator", a, "validator", v, "amount", "99uatom", "completion_time", at.Format(time.RFC3339Nano)))
			}
			switch shape {
			case "stale", "spent":
				if shape == "spent" {
					create(201, 210)
				}
				block(210, marker)
				pay(215)
				pay(230)
			case "ordinaryMissing":
				create(201, 220)
				block(220, marker)
				pay(225)
				create(216, 232)
				block(232, fxe("complete_unbonding", "delegator", a, "validator", v, "amount", "99uatom"))
			case "wrongDue":
				create(201, 210)
				block(220, marker)
				pay(230)
			case "cancel":
				create(201, 220)
				f.msg(205, fxe("cancel_unbonding_delegation", "delegator", a, "validator", v, "amount", "99uatom", "creation_height", "201"))
				create(215, 232)
				block(220, marker)
				block(232, fxe("coin_spent", "spender", moduleAccount(stakingtypes.NotBondedPoolName), "amount", "99uatom"), fxe("coin_received", "receiver", a, "amount", "99uatom"), fxe("complete_unbonding", "delegator", a, "validator", v, "amount", "99uatom"))
			default:
				if shape == "notDue" {
					create(218, 245)
				}
				if shape == "missing" || shape == "valid" {
					create(201, 220)
				}
				block(220, marker)
				if shape == "valid" || shape == "noCreation" {
					pay(230)
				}
			}
			for _, lo := range []int64{229, 219} {
				for _, seg := range []bool{false, true} {
					in := unbondFixture(true)
					in.Address = a
					in.Anchor.Height = 250
					in.Anchor.Bank["uatom"] = bi(99)
					if shape == "mask" || shape == "notDue" {
						in.Anchor.Unbonding = []unbondingEntry{{v, 218, bi(99)}}
					}
					var err error
					if seg {
						m, _, e := sc.s.segmentEvents(sc.ids, []*segWallet{{addr: a, operator: op}}, lo, 250)
						err = e
						in.Events = m[a]
					} else {
						in.Events, _, err = sc.s.ledgerStakeEvents(sc.ids, a, op, lo, 250)
					}
					if err != nil {
						t.Fatal("loader error")
					}
					got, e := walkBack(in, []int64{229})
					if shape == "valid" || shape == "cancel" {
						if e != nil || len(got[229].Liquid) != 0 || len(got[229].Unbonding) != 1 || got[229].Unbonding[v].Cmp(bi(99)) != 0 {
							t.Errorf("wrong settlement lo=%d segmented=%t", lo, seg)
						}
						continue
					}
					if _, ok := e.(ledgerUnknown); !ok && e != nil {
						t.Fatal("unexpected error class")
					}
					if e == nil {
						t.Errorf("unsupported acceptance lo=%d segmented=%t liquid=%d pending=%d", lo, seg, len(got[229].Liquid), len(got[229].Unbonding))
					}
				}
			}
		})
	}
}
