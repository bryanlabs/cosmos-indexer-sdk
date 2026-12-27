package taxapi

import (
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"math/big"
	"strconv"
	"testing"
	"time"
)

func zeroIfNilAllocation(n *big.Int) *big.Int {
	if n == nil {
		return bi(0)
	}
	return n
}
func TestDelayedAllocationSQL(t *testing.T) {
	for _, tc := range []struct {
		name                                                 string
		asked, held, secondHeld, firstPay, lastPay, firstNet int64
		refuse                                               bool
	}{
		{"short", 100, 100, 0, 99, 0, 0, true},
		{"close", 99, 99, 100, 99, 100, 99, false},
		{"reverse", 99, 99, 100, 100, 99, 99, false},
		{"global", 99, 0, 0, 99, 100, 99, false},
		{"globalReverse", 99, 0, 0, 100, 99, 99, false},
		{"supported", 100, 99, 0, 99, 0, 99, false},
		{"forcedRound", 100, 100, 0, 99, 100, 100, false},
		{"ambiguous", 100, 0, 0, 99, 100, 0, true},
		{"ambiguousReverse", 100, 0, 0, 100, 99, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newSegScenario(t)
			f := sc.f
			a, v := testAddress(t, 74), testValoper(t, 75)
			op, _ := AccountOperator(a)
			pool := moduleAccount(stakingtypes.NotBondedPoolName)
			coin := func(n int64) string { return strconv.FormatInt(n, 10) + "uatom" }
			create := func(h, due, ask, held int64) {
				at := time.Date(2025, 3, 1, 0, 30, 0, 0, time.UTC).Add(time.Duration(due-100) * time.Hour)
				var es []segFxEvent
				if held > 0 {
					es = append(es, fxe("transfer", "sender", moduleAccount(stakingtypes.BondedPoolName), "recipient", pool, "amount", coin(held)))
				}
				f.msg(h, append(es, fxe("unbond", "delegator", a, "validator", v, "amount", coin(ask), "completion_time", at.Format(time.RFC3339Nano)))...)
				f.block(due, 2, fxe("complete_unbonding", "delegator", a, "validator", v, "amount", ""))
			}
			pay := func(h, n int64) {
				f.block(h, 2, fxe("coin_spent", "spender", pool, "amount", coin(n)), fxe("coin_received", "receiver", a, "amount", coin(n)))
				if f.db.Exec(`WITH positions AS (SELECT id,row_number() OVER (ORDER BY id)-1 AS i FROM block_events WHERE block_id=? AND lifecycle_position=2) UPDATE block_events b SET index=p.i FROM positions p WHERE b.id=p.id`, h).Error != nil {
					t.Fatal("index")
				}
			}
			create(201, 220, tc.asked, tc.held)
			if tc.lastPay > 0 {
				create(211, 225, 100, tc.secondHeld)
				pay(232, tc.lastPay)
			}
			pay(230, tc.firstPay)
			for _, lo := range []int64{229, 219, 205} {
				for _, seg := range []bool{false, true} {
					in := unbondFixture(true)
					in.Address = a
					in.Anchor.Height = 250
					sum := tc.firstPay + tc.lastPay
					in.Anchor.Bank["uatom"] = bi(sum)
					var err error
					if seg {
						m, _, e := sc.s.segmentEvents(sc.ids, []*segWallet{{addr: a, operator: op}}, lo, 250)
						err = e
						in.Events = m[a]
					} else {
						in.Events, _, err = sc.s.ledgerStakeEvents(sc.ids, a, op, lo, 250)
					}
					if err != nil {
						t.Fatal("loader")
					}
					got, err := walkBack(in, []int64{232, 230, 229})
					if tc.refuse {
						if _, ok := err.(ledgerUnknown); !ok {
							t.Fatalf("expected refusal lo=%d segmented=%t", lo, seg)
						}
						continue
					}
					if err != nil {
						t.Fatalf("unexpected refusal lo=%d segmented=%t", lo, seg)
					}
					for h, p := range map[int64]int64{232: 0, 230: tc.lastPay, 229: sum} {
						x := got[h]
						if zeroIfNilAllocation(x.Liquid["uatom"]).Cmp(bi(sum-p)) != 0 || zeroIfNilAllocation(x.Unbonding[v]).Cmp(bi(p)) != 0 || len(x.UnbondingError) != 0 {
							t.Fatalf("wrong holdings h=%d", h)
						}
					}
					for h, p := range map[int64]int64{200: 0, 201: tc.firstNet, 210: tc.firstNet, 211: sum, 220: sum, 225: sum} {
						m, b, e := checkedUnbondingAt(in, h)
						if e != nil || len(b) != 0 || zeroIfNilAllocation(m[v]).Cmp(bi(p)) != 0 {
							t.Fatalf("prefix pending h=%d", h)
						}
					}
				}
			}
		})
	}
}
