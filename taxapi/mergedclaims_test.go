package taxapi

import (
	"strconv"
	"testing"
	"time"

	st "github.com/cosmos/cosmos-sdk/x/staking/types"
)

func TestDelayedClaimLifecycleSQL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refuse bool
	}{
		{"duplicate", true}, {"cancelled", false}, {"merged", false}, {"separate", false},
		{"shortSum", true}, {"differentHeight", true}, {"differentDue", true}, {"unknownPrincipal", true},
		{"splitOneMarker", true}, {"sumTwoMarkers", false}, {"sorted", false}, {"duplicatePair", true}, {"corroborated", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSegScenario(t)
			f := s.f
			a, v := testAddress(t, 94), testValoper(t, 95)
			op, _ := AccountOperator(a)
			b, p := moduleAccount(st.BondedPoolName), moduleAccount(st.NotBondedPoolName)
			coin := func(n int64) string { return strconv.FormatInt(n, 10) + "uatom" }
			create := func(h, d, n int64) {
				due := time.Date(2025, 3, 1, 0, 30, 0, 0, time.UTC).Add(time.Duration(d-100) * time.Hour)
				if tc.name == "differentDue" && n == 41 {
					due = due.Add(time.Nanosecond)
				}
				tr := fxe("transfer", "sender", b, "recipient", p, "amount", coin(n))
				es := []segFxEvent{tr}
				switch tc.name {
				case "duplicate":
					es = append(es, tr)
				case "unknownPrincipal":
					es = nil
				case "duplicatePair", "corroborated", "sorted":
					pair := []segFxEvent{fxe("coin_spent", "spender", b, "amount", coin(n)), fxe("coin_received", "receiver", p, "amount", coin(n))}
					es = append(es, pair...)
					if tc.name == "sorted" {
						es = []segFxEvent{pair[1], pair[0], tr}
					}
					if tc.name == "duplicatePair" {
						es = append(es, pair...)
					}
				}
				f.msg(h, append(es, fxe("unbond", "delegator", a, "validator", v, "amount", coin(n), "completion_time", due.Format(time.RFC3339Nano)))...)
			}
			visit := func(h int64) { f.block(h, 2, fxe("complete_unbonding", "delegator", a, "validator", v, "amount", "")) }
			pay := func(h, n int64) {
				f.block(h, 2, fxe("coin_spent", "spender", p, "amount", coin(n)), fxe("coin_received", "receiver", a, "amount", coin(n)))
				if f.db.Exec(`WITH x AS (SELECT id,row_number() OVER(ORDER BY id) AS i FROM block_events WHERE block_id=? AND lifecycle_position=2) UPDATE block_events SET index=x.i FROM x WHERE block_events.id=x.id`, h).Error != nil {
					t.Fatal("index")
				}
			}
			create(201, 220, 60)
			first, last, exit := int64(101), int64(0), int64(230)
			prefix := map[int64]int64{200: 0, 201: 101, 219: 101, 220: 101}
			switch tc.name {
			case "cancelled":
				f.msg(205, fxe("cancel_unbonding_delegation", "delegator", a, "validator", v, "creation_height", "201", "amount", coin(60)))
				create(223, 242, 41)
				visit(242)
				first, exit = 41, 245
				prefix = map[int64]int64{200: 0, 201: 60, 204: 60, 205: 0, 220: 0, 222: 0, 223: 41, 242: 41}
			case "duplicate", "duplicatePair", "corroborated", "sorted":
				visit(220)
				first = 60
				if tc.name == "duplicate" {
					first--
				}
				prefix = map[int64]int64{200: 0, 201: 60, 220: 60}
			default:
				h := int64(201)
				if tc.name == "differentHeight" {
					h++
				}
				create(h, 220, 41)
				visit(220)
				if tc.name == "separate" || tc.name == "sumTwoMarkers" {
					visit(220)
				}
				if tc.name == "shortSum" {
					first--
				}
				if tc.name == "separate" || tc.name == "splitOneMarker" {
					first, last = 41, 60
					pay(233, last)
				}
			}
			pay(exit, first)
			for _, lo := range []int64{229, 219, 205} {
				for _, seg := range []bool{false, true} {
					in := unbondFixture(true)
					in.Address = a
					in.Anchor.Height = 250
					in.Anchor.Bank["uatom"] = bi(first + last)
					var err error
					if seg {
						m, _, e := s.s.segmentEvents(s.ids, []*segWallet{{addr: a, operator: op}}, lo, 250)
						in.Events, err = m[a], e
					} else {
						in.Events, _, err = s.s.ledgerStakeEvents(s.ids, a, op, lo, 250)
					}
					if err != nil {
						t.Fatal("loader")
					}
					got, err := walkBack(in, []int64{245, 244, 233, 232, 230, 229})
					if tc.refuse {
						if _, ok := err.(ledgerUnknown); !ok {
							t.Fatalf("expected refusal lo=%d segmented=%t", lo, seg)
						}
						continue
					}
					if err != nil {
						t.Fatalf("unexpected refusal lo=%d segmented=%t", lo, seg)
					}
					for _, h := range []int64{229, 230, 232, 233, 244, 245} {
						var pending int64
						if h < exit {
							pending += first
						}
						if h < 233 {
							pending += last
						}
						x := got[h]
						if zeroIfNilAllocation(x.Unbonding[v]).Cmp(bi(pending)) != 0 || zeroIfNilAllocation(x.Liquid["uatom"]).Cmp(bi(first+last-pending)) != 0 || len(x.UnbondingError) != 0 {
							t.Fatalf("holdings h=%d", h)
						}
					}
					for h, n := range prefix {
						m, bounds, e := checkedUnbondingAt(in, h)
						if e != nil || len(bounds) != 0 || zeroIfNilAllocation(m[v]).Cmp(bi(n)) != 0 {
							t.Fatalf("pending h=%d", h)
						}
					}
				}
			}
		})
	}
}
