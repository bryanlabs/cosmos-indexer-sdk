package taxapi

import (
	"math/big"
	"testing"
	"time"

	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

func TestPaymentEvidenceEra(t *testing.T) {
	if coinEventsFrom("cosmoshub-4") != hubCoinEventsFrom || coinEventsFrom("testnet") != 0 {
		t.Fatal("wrong chain cutoff")
	}
	in := ledgerInput{CoinEventsFrom: coinEventsFrom("mainnet"), Events: []ledgerEvent{{Type: "unbacked_completion", Height: hubCoinEventsFrom - 1}}}
	if _, err := settlementAt(in, 0); err != nil {
		t.Fatal("pre-coin refusal")
	}
	in.Events[0].Height++
	if _, err := settlementAt(in, 0); err == nil {
		t.Fatal("cutoff acceptance")
	}
	if _, err := settlementAt(in, in.Events[0].Height); err != nil {
		t.Fatal("refused after the missing payment")
	}
}

func TestPaymentEvidenceSQL(t *testing.T) {
	or0 := func(n *big.Int) *big.Int {
		if n == nil {
			return bi(0)
		}
		return n
	}
	for _, shape := range []string{"gap", "paired", "receiptOnly", "rounded", "roundedPair", "olderRounded", "conflict", "tinyMissing", "tinyPaid", "unproven", "legacy", "modern"} {
		t.Run(shape, func(t *testing.T) {
			sc := newSegScenario(t)
			f := sc.f
			a, v := testAddress(t, 74), testValoper(t, 75)
			op, _ := AccountOperator(a)
			pool := moduleAccount(stakingtypes.NotBondedPoolName)
			create := func(h, due int64, asked string, extra ...segFxEvent) {
				at := time.Date(2025, 3, 1, 0, 30, 0, 0, time.UTC).Add(time.Duration(due-100) * time.Hour)
				f.msg(h, append(extra, fxe("unbond", "delegator", a, "validator", v, "amount", asked, "completion_time", at.Format(time.RFC3339Nano)))...)
			}
			block := func(h int64, es ...segFxEvent) {
				f.block(h, 2, es...)
				if f.db.Exec(`WITH positions AS (SELECT id,row_number() OVER (ORDER BY id)-1 AS i FROM block_events WHERE block_id=? AND lifecycle_position=2) UPDATE block_events b SET index=p.i FROM positions p WHERE b.id=p.id`, h).Error != nil {
					t.Fatal("index")
				}
			}
			complete := func(n string) segFxEvent {
				return fxe("complete_unbonding", "delegator", a, "validator", v, "amount", n)
			}
			pay := func(h int64, n string, extra ...segFxEvent) {
				block(h, append([]segFxEvent{fxe("coin_spent", "spender", pool, "amount", n), fxe("coin_received", "receiver", a, "amount", n)}, extra...)...)
			}
			var old, tiny int64
			exit := int64(230)
			refuse := false
			switch shape {
			case "gap", "paired", "receiptOnly":
				create(211, 230, "99uatom")
				refuse = shape != "paired"
				switch shape {
				case "gap":
					block(230, complete("99uatom"))
				case "receiptOnly":
					block(230, fxe("coin_received", "receiver", a, "amount", "99uatom"), complete("99uatom"))
				default:
					pay(230, "99uatom", complete("99uatom"))
				}
			case "legacy", "modern":
				create(181, 200, "99uatom")
				block(200, complete("99uatom"))
				old = 99
				create(201, 220, "99uatom")
				block(220, complete(""))
				pay(230, "99uatom")
			default:
				held := "99uatom"
				if shape == "tinyMissing" || shape == "tinyPaid" {
					held = "100uatom"
				}
				var evidence []segFxEvent
				if shape != "unproven" {
					evidence = append(evidence, fxe("transfer", "sender", moduleAccount(stakingtypes.BondedPoolName), "recipient", pool, "amount", held))
				}
				if shape == "roundedPair" || shape == "conflict" {
					if shape == "roundedPair" {
						evidence = nil
					} else {
						held = "100uatom"
					}
					evidence = append(evidence, fxe("coin_spent", "spender", moduleAccount(stakingtypes.BondedPoolName), "amount", held), fxe("coin_received", "receiver", pool, "amount", held))
				}
				if shape == "olderRounded" {
					at := time.Date(2025, 3, 6, 0, 30, 0, 0, time.UTC)
					f.msg(201, append(evidence, fxe("message", "module", "staking", "sender", a), fxe("unbond", "validator", v, "amount", "100uatom", "completion_time", at.Format(time.RFC3339Nano)))...)
				} else {
					create(201, 220, "100uatom", evidence...)
				}
				f.msg(205, fxe("cancel_unbonding_delegation", "delegator", a, "validator", v, "amount", "99uatom", "creation_height", "201"))
				create(215, 232, "99uatom")
				block(220, complete(""))
				if shape == "tinyPaid" {
					tiny = 1
					pay(230, "1uatom")
				}
				exit = 232
				pay(exit, "99uatom", complete("99uatom"))
				// "unproven" can owe one unit at most, never paid nor open.
				refuse = shape == "conflict" || shape == "tinyMissing"
			}
			for _, lo := range []int64{229, 219, 205} {
				for _, seg := range []bool{false, true} {
					in := unbondFixture(true)
					in.Address = a
					in.Anchor.Height = 250
					in.Anchor.Bank["uatom"] = bi(99 + old + tiny)
					if shape == "legacy" {
						in.CoinEventsFrom = 210
					}
					if shape == "legacy" && lo < 210 {
						in.TransfersBelow = 210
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
						t.Fatal("loader")
					}
					got, err := walkBack(in, []int64{232, 230, 229})
					if refuse {
						if _, ok := err.(ledgerUnknown); !ok {
							t.Fatalf("expected refusal lo=%d segmented=%t", lo, seg)
						}
						continue
					}
					if err != nil {
						t.Fatalf("unexpected refusal lo=%d segmented=%t", lo, seg)
					}
					for _, h := range []int64{232, 230, 229} {
						pending := int64(0)
						if h < exit {
							pending += 99
						}
						if h < 230 {
							pending += tiny
						}
						x := got[h]
						if or0(x.Liquid["uatom"]).Cmp(bi(old+99+tiny-pending)) != 0 || or0(x.Unbonding[v]).Cmp(bi(pending)) != 0 || len(x.UnbondingError) != 0 || len(x.Liquid) > 1 || len(x.Unbonding) > 1 {
							t.Fatalf("wrong holdings h=%d lo=%d segmented=%t", h, lo, seg)
						}
					}
					if shape == "modern" {
						// The payment missing at 200 leaves only the days before it unknown.
						if _, _, e := checkedUnbondingAt(in, 199); e == nil {
							t.Fatal("answered before a missing payment")
						}
					}
					// The evidence prefix can also answer pending-only boundaries outside
					// the liquid window. Never replay the earlier wallet movements here.
					// Without proof the ordinary accounting answers, from the window alone.
					if exit == 232 && shape != "unproven" {
						for _, h := range []int64{205, 204, 201, 200} {
							n := int64(0)
							if h >= 201 {
								n = tiny
								if h < 205 {
									n += 99
								}
							}
							m, b, e := checkedUnbondingAt(in, h)
							if e != nil || len(b) != 0 || or0(m[v]).Cmp(bi(n)) != 0 {
								t.Fatalf("cancel boundary h=%d", h)
							}
						}
					}
				}
			}
		})
	}
}
