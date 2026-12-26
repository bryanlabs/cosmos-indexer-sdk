package poolpayout

import (
	"math"
	"math/rand"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

func amounts(m map[string]sdkmath.Int) map[string]int64 {
	out := map[string]int64{}
	for d, v := range m {
		out[d] = v.Int64()
	}
	return out
}

// Each withdrawal is floored on the reserve and supply left at its turn.
func TestReplayPaysEachHolderItsFlooredShare(t *testing.T) {
	in := smallInputs(t)
	r := replayPool(in.Pools[0], in.Holders)
	require.Empty(t, r.Failures)
	require.Equal(t, 3, r.Holders)
	require.Equal(t, 1, r.Unsigned)
	require.Equal(t, 2, r.Paid)
	first, second := in.Holders[0].Address, in.Holders[1].Address
	require.Equal(t, map[string]int64{testAtom: 777 * 333 / 1000, testOther: 3331 * 333 / 1000}, amounts(r.received[first]))
	require.Equal(t, map[string]int64{testAtom: (777 - 258) * 567 / 667, testOther: (3331 - 1109) * 567 / 667}, amounts(r.received[second]))
	require.Equal(t, map[string]int64{testAtom: 777 - 258 - 441, testOther: 3331 - 1109 - 1888}, amounts(r.community))
}

// The withdrawal that burns the last pool coins takes the whole remainder, so
// nothing reaches the community pool.
func TestReplayLastWithdrawalTakesTheRest(t *testing.T) {
	in := smallInputs(t)
	r := replayPool(in.Pools[1], in.Holders)
	require.Empty(t, r.Failures)
	require.Equal(t, 3, r.Paid)
	require.Empty(t, r.community)
	last := r.Slots[len(r.Slots)-1]
	require.Equal(t, kindPayout, last.Kind)
	final := last.Events[len(last.Events)-1]
	require.Equal(t, Attr{"withdraw_fee_coins", ""}, final.Attrs[7])
	require.Equal(t, Attr{"success", "success"}, final.Attrs[8])
}

// Too few pool coins for one unit of each reserve coin are refunded, tried
// once more in the next batch, and refunded again.
func TestReplayRefundsDust(t *testing.T) {
	in := smallInputs(t)
	r := replayPool(in.Pools[2], in.Holders)
	require.Empty(t, r.Failures)
	require.Equal(t, 2, r.Refunded)
	var kinds []string
	for _, s := range r.Slots {
		kinds = append(kinds, s.Kind)
	}
	require.Equal(t, []string{kindEscrow, kindEscrow, kindRefund, kindPayout, kindEscrow, kindRefund, kindCommunity}, kinds)
	second := r.Slots[5].Events[4]
	require.Equal(t, []Attr{{"batch_index", "101"}, {"msg_index", "1002"}}, second.Attrs[1:3])
	require.Equal(t, []Attr{{tax.AttributeAttempt, "2"}, {"success", "failure"}}, second.Attrs[6:8])
	first := r.Slots[2].Events[4]
	require.Equal(t, Attr{"success", "failure"}, first.Attrs[6], "the first attempt is not numbered")
}

// A refunded holder left alone with the last pool coins is paid everything on
// the second try.
func TestReplayRefundedHolderTakesTheRestOnTheSecondTry(t *testing.T) {
	p := testPool(t, 1, 5_000_000, 1000, 900)
	r := replayPool(p, []*Holder{
		testHolder(t, 1, true, map[string]int64{p.Denom: 3}),
		testHolder(t, 2, true, map[string]int64{p.Denom: 4_999_997}),
	})
	require.Empty(t, r.Failures)
	require.Equal(t, 1, r.Refunded)
	require.Equal(t, map[string]int64{testAtom: 1, testOther: 1}, amounts(r.received[testAddress(t, 1)]))
	require.Empty(t, r.community)
}

// Every movement fits its slot, starts on a slot boundary, and is wholly named
// by its owner in at least one event.
func TestReplaySlotsAreWhole(t *testing.T) {
	in := smallInputs(t)
	seen := map[uint64]bool{}
	for _, p := range in.Pools {
		for _, s := range replayPool(p, in.Holders).Slots {
			first := s.Events[0].Index
			require.Equal(t, first, tax.GaiaV11ForcedWithdrawal.SlotStart(first))
			named := s.Owner == ""
			for i, e := range s.Events {
				require.Equal(t, first+uint64(i), e.Index)
				require.Equal(t, first, tax.GaiaV11ForcedWithdrawal.SlotStart(e.Index))
				require.False(t, seen[e.Index])
				seen[e.Index] = true
				require.Equal(t, Attr{tax.AttributeReconstructed, tax.ReconstructedGaiaV11ForcedWithdrawal}, e.Attrs[len(e.Attrs)-1])
				for _, a := range e.Attrs {
					named = named || a.Value == s.Owner
				}
			}
			require.True(t, named)
		}
	}
}

// The second attempt ran after every pool's first, so its events come after them.
func TestReplayNumbersTheSecondAttemptAfterEveryPool(t *testing.T) {
	last, second := uint64(0), uint64(math.MaxUint64)
	for _, id := range []int{1, 15, maxPoolID} {
		p := testPool(t, id, 5_000_000, 1000, 900)
		for _, s := range replayPool(p, []*Holder{testHolder(t, 1, true, map[string]int64{p.Denom: 3}), testHolder(t, 2, true, map[string]int64{p.Denom: 4_999_997})}).Slots[:5] {
			again := s.Kind == kindEscrow && s.Events[0].Index >= maxPoolID*poolSpan
			if again {
				second = min(second, s.Events[0].Index)
			} else {
				last = max(last, s.Events[len(s.Events)-1].Index)
			}
		}
	}
	require.Less(t, last, second)
	require.NotEqual(t, uint64(math.MaxUint64), second)
}

// The rounding rule holds whatever the holdings are, and the pool adds up.
func TestReplayAddsUpForRandomPools(t *testing.T) {
	r := rand.New(rand.NewSource(16596000))
	remainders := 0
	for range 300 {
		in := randomInputs(t, r, 1+r.Intn(60))
		plan := mustPlan(t, in, Selection{})
		require.Empty(t, plan.Pools[0].Failures)
		if len(plan.Pools[0].community) > 0 {
			remainders++
		}
	}
	require.Greater(t, remainders, 50)
}

func TestPoolThatDoesNotAddUpIsRefused(t *testing.T) {
	one := sdkmath.NewInt(1)
	for name, c := range map[string]struct {
		change func(*Inputs)
		want   string
	}{
		"a holder is missing":    {func(in *Inputs) { in.Holders = in.Holders[1:] }, "fall short of the supply"},
		"a holder has too much":  {func(in *Inputs) { b := in.Holders[1].Bal; b[in.Pools[0].Denom] = b[in.Pools[0].Denom].Add(one) }, "exceed the supply"},
		"supply after is wrong":  {func(in *Inputs) { in.Pools[0].SupplyAfter = sdkmath.NewInt(99) }, "fall in supply"},
		"a holder is unsigned":   {func(in *Inputs) { in.Holders[1].Signed = false }, "fall in supply"},
		"reserve not emptied":    {func(in *Inputs) { in.Pools[0].ReservesAfter[testAtom] = one }, "still holds"},
		"reserve is wrong":       {func(in *Inputs) { in.Pools[0].Reserves[testAtom] = sdkmath.NewInt(900) }, "are not what the replay gives"},
		"an after balance wrong": {func(in *Inputs) { in.After[in.Holders[1].Address][testAtom] = one }, "1 holders' balances at 16596000"},
		"an after is unread":     {func(in *Inputs) { delete(in.After, in.Holders[1].Address) }, "1 holders have no balance at 16596000"},
	} {
		t.Run(name, func(t *testing.T) {
			in := smallInputs(t)
			c.change(in)
			plan := mustPlan(t, in, Selection{})
			require.Contains(t, strings.Join(plan.Pools[0].Failures, "; "), c.want)
			require.True(t, plan.Pools[2].OK())
			for _, s := range plan.Slots {
				require.GreaterOrEqual(t, s.Events[0].Index, tax.GaiaV11ForcedWithdrawal.Emitted+poolSpan)
			}
			_, err := BuildPlan(in, Selection{Pool: 1}, nil, "")
			require.EqualError(t, err, "pool 1 does not add up")
		})
	}
}

// What the block's own transactions moved is part of the check.
func TestBlockDeltaIsPartOfTheCheck(t *testing.T) {
	in := smallInputs(t)
	a := in.Holders[1].Address
	in.After[a][testAtom] = in.After[a][testAtom].SubRaw(2)
	require.False(t, mustPlan(t, in, Selection{}).Pools[0].OK())
	in.Delta[a] = map[string]sdkmath.Int{testAtom: sdkmath.NewInt(-2)}
	require.True(t, mustPlan(t, in, Selection{}).Pools[0].OK())
}

func TestSelection(t *testing.T) {
	in := smallInputs(t)
	h := in.Holders
	all := mustPlan(t, in, Selection{})
	require.Len(t, all.Accounts, 6)
	kinds := func(p *Plan) map[string]int {
		out := map[string]int{}
		for _, s := range p.Slots {
			out[s.Kind]++
		}
		return out
	}
	require.Equal(t, 2, kinds(all)[kindCommunity])

	first := mustPlan(t, in, Selection{Pool: 2, Limit: 1})
	require.Equal(t, []string{h[0].Address}, first.Accounts)
	require.Equal(t, map[string]int{kindEscrow: 2, kindPayout: 2}, kinds(first), "its coins of pool 1 come with it")
	require.Equal(t, 5, first.Unselected)
	require.NotEqual(t, all.Digest, first.Digest)
	require.Equal(t, first.Digest, mustPlan(t, smallInputs(t), Selection{Pool: 2, Limit: 1}).Digest)

	require.Zero(t, kinds(mustPlan(t, in, Selection{Pool: 2}))[kindCommunity], "pool 1 is only part stored")
	require.Equal(t, 1, kinds(mustPlan(t, in, Selection{Pool: 1}))[kindCommunity])

	guarded := mustPlan(t, in, Selection{}, h[0].Address)
	require.Equal(t, 1, guarded.Protected)
	require.NotContains(t, guarded.Accounts, h[0].Address)
	require.Equal(t, 1, kinds(guarded)[kindCommunity])

	in.Pools[1].SupplyAfter = sdkmath.NewInt(1)
	part := mustPlan(t, in, Selection{})
	require.Equal(t, 3, part.RefusedPool, "a holder of a refused pool waits whole")
	require.NotContains(t, part.Accounts, h[0].Address)
	require.Contains(t, part.Accounts, h[1].Address)
}
