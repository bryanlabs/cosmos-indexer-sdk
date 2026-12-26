package poolpayout

import (
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

const (
	testAtom  = "uatom"
	testOther = "ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2"
)

func testAddress(t testing.TB, n int) string {
	t.Helper()
	key := make([]byte, 20)
	key[18], key[19] = byte(n>>8), byte(n)
	addr, err := bech32.ConvertAndEncode("cosmos", key)
	if err != nil {
		t.Fatal(err)
	}
	return addr
}

func testPool(t testing.TB, id int, supply, atom, other int64) *Pool {
	n := sdkmath.NewInt
	return &Pool{
		ID: id, Denom: fmt.Sprintf("pool%064X", id), Reserve: testAddress(t, 60000+id),
		Reserves: map[string]sdkmath.Int{testAtom: n(atom), testOther: n(other)}, ReservesAfter: map[string]sdkmath.Int{},
		SupplyBefore: n(supply), SupplyAfter: n(0), BatchIndex: 100, MsgIndex: 1000,
	}
}

func testHolder(t testing.TB, n int, signed bool, held map[string]int64) *Holder {
	h := &Holder{Address: testAddress(t, n), Signed: signed, Bal: map[string]sdkmath.Int{testAtom: sdkmath.NewInt(5)}}
	for d, v := range held {
		h.Bal[d] = sdkmath.NewInt(v)
	}
	return h
}

// testInputs gives the pools the after state their own replay produces.
func testInputs(pools []*Pool, holders []*Holder) *Inputs {
	in := &Inputs{
		Pools: pools, Holders: holders, After: map[string]map[string]sdkmath.Int{}, Delta: map[string]map[string]sdkmath.Int{},
		Digests: map[string]string{"pools": "p", "holders": "h"},
	}
	for _, h := range holders {
		in.After[h.Address] = map[string]sdkmath.Int{}
		for d, v := range h.Bal {
			in.After[h.Address][d] = v
		}
	}
	for _, p := range pools {
		r := replayPool(p, holders)
		for addr, v := range r.burned {
			in.After[addr][p.Denom] = in.After[addr][p.Denom].Sub(v)
			for d, got := range r.received[addr] {
				have, ok := in.After[addr][d]
				if !ok {
					have = sdkmath.ZeroInt()
				}
				in.After[addr][d] = have.Add(got)
			}
		}
	}
	return in
}

// smallInputs is three pools: 1 has an unsigned holder, so part of its reserve
// goes to the community pool; 2 pays out in full; 3 has a holder whose few
// pool coins are worth less than one unit of a reserve coin and are refunded.
func smallInputs(t testing.TB) *Inputs {
	p1, p2, p3 := testPool(t, 1, 1000, 777, 3331), testPool(t, 2, 600, 101, 100003), testPool(t, 3, 5_000_000, 1000, 900)
	p1.SupplyAfter = sdkmath.NewInt(100)
	p3.SupplyAfter = sdkmath.NewInt(13)
	return testInputs([]*Pool{p1, p2, p3}, []*Holder{
		testHolder(t, 1, true, map[string]int64{p1.Denom: 333, p2.Denom: 200}),
		testHolder(t, 2, true, map[string]int64{p1.Denom: 567}),
		testHolder(t, 3, false, map[string]int64{p1.Denom: 100}),
		testHolder(t, 4, true, map[string]int64{p2.Denom: 399}),
		testHolder(t, 5, true, map[string]int64{p2.Denom: 1}),
		testHolder(t, 6, true, map[string]int64{p3.Denom: 3}),
		testHolder(t, 7, true, map[string]int64{p3.Denom: 4_999_987}),
		testHolder(t, 8, false, map[string]int64{p3.Denom: 10}),
	})
}

// randomInputs is one pool of n holders with random holdings.
func randomInputs(t testing.TB, r *rand.Rand, n int) *Inputs {
	p := testPool(t, 1, 0, 1+r.Int63n(1_000_000_000), 1+r.Int63n(1_000_000_000_000))
	var holders []*Holder
	supply := int64(0)
	for i := 1; i <= n; i++ {
		amount := 1 + r.Int63n(1+r.Int63n(1_000_000_000))
		signed := r.Intn(12) > 0
		supply += amount
		holders = append(holders, testHolder(t, i, signed, map[string]int64{p.Denom: amount}))
	}
	p.SupplyBefore = sdkmath.NewInt(supply)
	left := supply
	for _, v := range replayPool(p, holders).burned {
		left -= v.Int64()
	}
	p.SupplyAfter = sdkmath.NewInt(left)
	return testInputs([]*Pool{p}, holders)
}

// protecting is what a lookup that found these wallets returns.
func protecting(accounts ...string) *Protection {
	p := &Protection{accounts: map[string]bool{}}
	for _, a := range accounts {
		p.accounts[a] = true
	}
	return p
}

func mustPlan(t testing.TB, in *Inputs, sel Selection, protected ...string) *Plan {
	t.Helper()
	plan, err := BuildPlan(in, sel, protecting(protected...))
	if err != nil {
		t.Fatal(err)
	}
	return plan
}
