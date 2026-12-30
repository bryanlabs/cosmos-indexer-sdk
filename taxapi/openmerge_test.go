package taxapi

import (
	"testing"
	"time"

	st "github.com/cosmos/cosmos-sdk/x/staking/types"
)

// Use the normal SQL clock, including microsecond truncation, rather than
// the compact whole-hour periods of the segment fixture.
func TestDelayedOpenMergeSQL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refuse bool
	}{
		{"precision", false}, {"openMerge", false}, {"partial", false}, {"lastBefore", false}, {"firstAfter", false},
		{"missingPrevious", true}, {"early", true}, {"previousOverlap", true}, {"visitOverlap", true}, {"wrongPeriod", true}, {"lateCancel", true},
		{"differentInstant", true}, {"unknownPrincipal", true}, {"shortAnchor", true}, {"duplicateAnchor", true}, {"mergedCancel", true}, {"unknownPeriod", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newSegScenario(t)
			sc.s.settlementClock = nil
			f := sc.f
			a, v := testAddress(t, 97), testValoper(t, 98)
			op, _ := AccountOperator(a)
			bonded, pool := moduleAccount(st.BondedPoolName), moduleAccount(st.NotBondedPoolName)
			start := time.Date(2025, 3, 1, 0, 30, 0, 800000000, time.UTC)
			due := start.Add(21 * 24 * time.Hour)
			prev, visit := due.Add(-600*time.Millisecond), due.Add(time.Hour)
			paid := "51uatom"
			n := int64(51)
			switch tc.name {
			case "openMerge":
				prev = due.Add(-time.Hour)
			case "early":
				prev, visit = due.Add(-time.Hour), prev
			case "previousOverlap":
				prev = due
			case "visitOverlap":
				visit = due
			case "lastBefore":
				prev = due.Add(-time.Microsecond)
			case "firstAfter":
				visit = due.Add(time.Microsecond)
			case "wrongPeriod":
				start = start.Add(-time.Second)
			case "partial", "lateCancel":
				paid = "34uatom"
				n = 34
				h := int64(220)
				if tc.name == "lateCancel" {
					h = 222
				}
				f.msg(h, fxe("cancel_unbonding_delegation", "delegator", a, "validator", v, "creation_height", "201", "amount", "17uatom"))
			}
			// Stretch the hourly fixture between creation and maturity.
			if f.db.Exec(`UPDATE blocks SET time_stamp=CASE WHEN height=220 THEN ?::timestamptz WHEN height=221 THEN ?::timestamptz WHEN height<220 THEN ?::timestamptz+(height-201)*interval '1 hour' ELSE ?::timestamptz+(height-221)*interval '1 hour' END`, prev, visit, start, visit).Error != nil {
				t.Fatal("headers")
			}
			if tc.name == "missingPrevious" && f.db.Exec(`UPDATE blocks SET height=99999 WHERE height=220`).Error != nil {
				t.Fatal("previous")
			}
			create := func(h int64, amount, when string, proof bool) {
				var es []segFxEvent
				if proof {
					es = append(es, fxe("transfer", "sender", bonded, "recipient", pool, "amount", amount))
				}
				f.msg(h, append(es, fxe("unbond", "delegator", a, "validator", v, "amount", amount, "completion_time", when))...)
			}
			create(201, "51uatom", due.Format(time.RFC3339), true)
			f.block(221, 2, fxe("complete_unbonding", "delegator", a, "validator", v, "amount", ""))
			f.block(230, 2, fxe("coin_spent", "spender", pool, "amount", paid), fxe("coin_received", "receiver", a, "amount", paid))
			if f.db.Exec(`WITH x AS (SELECT id,row_number() OVER(PARTITION BY block_id ORDER BY id) AS i FROM block_events WHERE lifecycle_position=2) UPDATE block_events SET index=x.i FROM x WHERE block_events.id=x.id`).Error != nil {
				t.Fatal("index")
			}
			open := visit.Add(18*time.Hour + 21*24*time.Hour)
			if tc.name == "unknownPeriod" {
				open = open.Add(time.Second)
			}
			openTotal := int64(101)
			if tc.name == "precision" {
				openTotal = 0
			} else {
				create(239, "51uatom", open.Format(time.RFC3339), true)
				second := open.Format(time.RFC3339)
				if tc.name == "differentInstant" {
					second = open.Add(time.Nanosecond).Format(time.RFC3339Nano)
				}
				create(239, "50uatom", second, tc.name != "unknownPrincipal")
				if tc.name == "mergedCancel" {
					f.msg(241, fxe("cancel_unbonding_delegation", "delegator", a, "validator", v, "creation_height", "239", "amount", "1uatom"))
				}
			}
			for _, seg := range []bool{false, true} {
				in := unbondFixture(true)
				in.Address = a
				in.Events = nil
				in.Anchor.Height = 250
				in.Anchor.Time = visit.Add(29 * time.Hour)
				in.Anchor.Bank["uatom"] = bi(n)
				sum := openTotal
				if tc.name == "shortAnchor" || tc.name == "mergedCancel" {
					sum--
				}
				if sum > 0 {
					in.Anchor.Unbonding = []unbondingEntry{{v, 239, bi(sum)}}
				}
				if tc.name == "duplicateAnchor" {
					in.Anchor.Unbonding = append(in.Anchor.Unbonding, in.Anchor.Unbonding[0])
				}
				in.Anchor.Delegations[v] = bi(51)
				in.Anchor.Rates[v] = rate(1000, 1000)
				in.Samples[v] = []rateSample{{190, rate(1000, 1000)}, {249, rate(1000, 1000)}}
				w, err := newLedgerWalker(in)
				if err != nil {
					t.Fatal("init")
				}
				cuts := []int64{200}
				if seg {
					cuts = []int64{244, 229, 219, 205, 200}
				}
				hi := int64(250)
				for _, lo := range cuts {
					var events []ledgerEvent
					if seg {
						m, _, e := sc.s.segmentEvents(sc.ids, []*segWallet{{addr: a, operator: op}}, lo, hi)
						events, err = m[a], e
					} else {
						events, _, err = sc.s.ledgerStakeEvents(sc.ids, a, op, lo, hi)
					}
					if err != nil {
						t.Fatal("loader")
					}
					w.add(events)
					for h := hi - 1; h >= lo; h-- {
						g, e := w.answer(h)
						if tc.refuse {
							// Only the days the entry in doubt could have been open.
							if _, ok := e.(ledgerUnknown); !ok && h >= 201 && h < 230 {
								t.Fatalf("expected refusal segmented=%t height=%d", seg, h)
							}
							if h < 201 && tc.name != "early" && e != nil {
								t.Fatalf("refusal before the entry segmented=%t height=%d: %v", seg, h, e)
							}
							continue
						}
						if e != nil {
							t.Fatalf("refusal segmented=%t height=%d", seg, h)
						}
						pending, liq := int64(0), int64(0)
						switch {
						case h >= 230:
							liq = n
						case h >= 220:
							pending = n
						case h >= 201:
							pending = 51
						}
						if h >= 239 {
							pending += openTotal
						}
						if zeroIfNilAllocation(g.Liquid["uatom"]).Cmp(bi(liq)) != 0 || zeroIfNilAllocation(g.Unbonding[v]).Cmp(bi(pending)) != 0 || zeroIfNilAllocation(g.Delegations[v]).Cmp(bi(51+n+openTotal-liq-pending)) != 0 || len(g.UnbondingError)+len(g.DelegationError) != 0 {
							t.Fatalf("different segmented=%t height=%d", seg, h)
						}
					}
					hi = lo
				}
			}
		})
	}
}
