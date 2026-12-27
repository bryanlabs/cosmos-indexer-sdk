package taxapi

import (
	"math/rand"
	"testing"

	"github.com/shopspring/decimal"
)

func TestDelayedAllocationLoss(t *testing.T) {
	in := rev77()
	in.Events = append(in.Events, delayedRelease(in.Events[4], []string{ledgerTestVal}))
	for _, h := range []int64{51, 85, 91, 49} {
		in.Slashes = []ledgerSlash{{Height: h, Validator: ledgerTestVal, Fraction: decimal.New(1, -2), DoubleSign: true}}
		_, err := settlementAt(in, 60)
		if (err != nil) != (h > 50 && h <= 90) {
			t.Fatalf("unexpected loss decision at %d", h)
		}
	}
}

// Enumerate every assignment independently for small synthetic queues.
func TestDelayedAllocationOracle(t *testing.T) {
	rng := rand.New(rand.NewSource(809))
	for trial := 0; trial < 3500; trial++ {
		n := trial%7 + 1
		xs := make([]*claim, n)
		p := make([]releasePayment, n)
		for i := range xs {
			created := int64(i)
			if trial%3 == 0 {
				created /= 2
			}
			net := int64(1000000 + rng.Intn(3))
			exact := rng.Intn(3) == 0
			xs[i] = &claim{created: created, maturity: created + 300000, net: bi(net), exact: exact}
			if !exact {
				net -= int64(rng.Intn(2))
			}
			if trial%5 == 0 && i == 0 {
				net--
			}
			p[i] = releasePayment{created + 300001 + int64(rng.Intn(12)), bi(net)}
		}
		rng.Shuffle(n, func(i, j int) { p[i], p[j] = p[j], p[i] })
		possible := map[[7]int64]bool{}
		var enumerate func(int, int, [7]int64)
		enumerate = func(i, used int, totals [7]int64) {
			if i == n {
				possible[totals] = true
				return
			}
			x := xs[i]
			for j, r := range p {
				d := x.net.Int64() - r.amount.Int64()
				if used&(1<<j) != 0 || r.height <= x.maturity || d != 0 && (x.exact || d != 1) {
					continue
				}
				next := totals
				next[x.created] += r.amount.Int64()
				enumerate(i+1, used|1<<j, next)
			}
		}
		enumerate(0, 0, [7]int64{})
		owner, err := allocateReleases(xs, p)
		if (err == nil) != (len(possible) == 1) {
			t.Fatalf("unexpected decision trial %d", trial)
		}
		if err == nil {
			var got [7]int64
			for j, i := range owner {
				got[xs[i].created] += p[j].amount.Int64()
			}
			if !possible[got] {
				t.Fatalf("wrong totals trial %d", trial)
			}
		}
	}
}
