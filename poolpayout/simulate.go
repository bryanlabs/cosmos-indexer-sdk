package poolpayout

import (
	"fmt"
	"strconv"
	"strings"

	sdkmath "cosmossdk.io/math"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

const (
	escrowAccount        = "cosmos1tx68a8k9yz54z06qfve9l2zxvgsz4ka3hr8962"
	distributionAccount  = "cosmos1jv65s3grqf6v6jl3dp4t6c9t9rk99cd88lyufl"
	maxPoolID            = 1000
	poolSpan             = 1_000_000
	slotSize             = tax.ReconstructedSlotSize
	kindEscrow           = "escrow"
	kindPayout           = "payout"
	kindRefund           = "refund"
	kindCommunity        = "community"
	attributeAmountName  = "amount"
	attributeSenderName  = "sender"
	attributeSpenderName = "spender"
)

// Attr is one event attribute.
type Attr struct{ Key, Value string }

// Event is one rebuilt event at its BeginBlock index.
type Event struct {
	Index uint64
	Type  string
	Attrs []Attr
}

// Slot is one coin movement: every event it emitted, at consecutive indexes
// from a multiple of tax.ReconstructedSlotSize past the emitted events. Owner
// is the holder it moves coins for, empty for the community pool's remainder.
type Slot struct {
	Owner  string
	Kind   string
	Events []Event
}

// PoolResult is one pool replayed on its own, with what it moved and whether
// that adds up to what the chain shows.
type PoolResult struct {
	Pool  *Pool
	Slots []Slot
	// Holders held the pool's coin and Unsigned of them were not paid.
	Holders, Unsigned int
	Paid, Refunded    int
	// Failures say why the pool is refused; empty means it adds up.
	Failures []string

	slots     [2]int
	held      sdkmath.Int
	burned    map[string]sdkmath.Int
	received  map[string]map[string]sdkmath.Int
	community map[string]sdkmath.Int
}

// OK reports whether the pool may be stored.
func (r *PoolResult) OK() bool { return len(r.Failures) == 0 }

// Coverage is the share of the pool's supply the holders account for.
func (r *PoolResult) Coverage() string {
	if !r.Pool.SupplyBefore.IsPositive() {
		return "n/a"
	}
	bps := r.held.MulRaw(1_000_000).Quo(r.Pool.SupplyBefore)
	return fmt.Sprintf("%s.%04d%%", bps.QuoRaw(10_000), bps.ModRaw(10_000).Int64())
}

type withdrawal struct {
	msg    int64
	holder *Holder
	amount sdkmath.Int
}

// replayPool replays ForceWithdrawal of liquidity v1.6.0 for one pool. Every
// signed holder escrows its whole pool coin balance in store order, and the
// batch pays each in turn: floor(reserve left * coins / supply left) of each
// reserve coin, or everything left to the withdrawal that burns the last of
// the supply. A withdrawal the pool cannot pay in full coins is refunded. The
// module then tries the holders once more and sends what remains to the
// community pool.
//
// The module ran the holders across all pools at once. No pool's figures
// depend on another's, so each is replayed alone and its events are numbered
// in its own ranges, where they stay whatever becomes of the other pools. The
// second attempt's ranges follow every pool's first, so the payments keep the
// order the module made them in.
func replayPool(p *Pool, holders []*Holder) *PoolResult {
	r := &PoolResult{
		Pool: p, held: sdkmath.ZeroInt(), burned: map[string]sdkmath.Int{},
		received: map[string]map[string]sdkmath.Int{}, community: map[string]sdkmath.Int{},
	}
	supply, batch, msg := p.SupplyBefore, p.BatchIndex, p.MsgIndex
	reserves := map[string]sdkmath.Int{}
	denoms := p.denoms()
	for _, d := range denoms {
		reserves[d] = p.Reserves[d]
	}
	depleted := func() bool {
		if !supply.IsPositive() {
			return true
		}
		for _, d := range denoms {
			if !reserves[d].IsPositive() {
				return true
			}
		}
		return false
	}

	held := map[*Holder]sdkmath.Int{}
	var signed []*Holder
	for _, h := range holders {
		amount, ok := h.Bal[p.Denom]
		if !ok || !amount.IsPositive() {
			continue
		}
		r.Holders++
		r.held = r.held.Add(amount)
		if !h.Signed {
			r.Unsigned++
			continue
		}
		held[h] = amount
		signed = append(signed, h)
	}

	for pass := 0; pass < 2; pass++ {
		var queue []withdrawal
		for _, h := range signed {
			amount := held[h]
			if !amount.IsPositive() || depleted() || amount.GT(supply) {
				continue
			}
			r.add(pass, h.Address, kindEscrow, send(h.Address, escrowAccount, coin(amount, p.Denom))...)
			held[h] = sdkmath.ZeroInt()
			queue = append(queue, withdrawal{msg, h, amount})
			msg++
		}
		for _, w := range queue {
			paid, last := map[string]sdkmath.Int{}, w.amount.Equal(supply)
			ok := !depleted() && !w.amount.GT(supply)
			if ok {
				for _, d := range denoms {
					paid[d] = reserves[d]
					if !last {
						paid[d] = reserves[d].Mul(w.amount).Quo(supply)
					}
					ok = ok && paid[d].IsPositive()
				}
			}
			result := []Attr{
				{"pool_id", strconv.Itoa(p.ID)},
				{"batch_index", strconv.FormatInt(batch, 10)},
				{"msg_index", strconv.FormatInt(w.msg, 10)},
				{"withdrawer", w.holder.Address},
				{"pool_coin_denom", p.Denom},
				{"pool_coin_amount", w.amount.String()},
			}
			if pass > 0 {
				result = append(result, Attr{tax.AttributeAttempt, strconv.Itoa(pass + 1)})
			}
			if !ok {
				events := send(escrowAccount, w.holder.Address, coin(w.amount, p.Denom))
				r.add(pass, w.holder.Address, kindRefund, append(events, event("withdraw_from_pool", append(result, Attr{"success", "failure"})...))...)
				held[w.holder] = w.amount
				r.Refunded++
				continue
			}
			got, burned, fee := coins(paid), coin(w.amount, p.Denom), ""
			if !last {
				fee = coins(map[string]sdkmath.Int{denoms[0]: sdkmath.ZeroInt(), denoms[1]: sdkmath.ZeroInt()})
			}
			r.add(pass, w.holder.Address, kindPayout,
				event("coin_spent", Attr{attributeSpenderName, p.Reserve}, Attr{attributeAmountName, got}),
				event("message", Attr{attributeSenderName, p.Reserve}),
				event("coin_received", Attr{"receiver", w.holder.Address}, Attr{attributeAmountName, got}),
				event("transfer", Attr{"recipient", w.holder.Address}, Attr{attributeAmountName, got}),
				event("coin_spent", Attr{attributeSpenderName, escrowAccount}, Attr{attributeAmountName, burned}),
				event("burn", Attr{"burner", escrowAccount}, Attr{attributeAmountName, burned}),
				event("withdraw_from_pool", append(result, Attr{"withdraw_coins", got}, Attr{"withdraw_fee_coins", fee}, Attr{"success", "success"})...))
			for d, v := range paid {
				reserves[d] = reserves[d].Sub(v)
			}
			supply = supply.Sub(w.amount)
			r.burned[w.holder.Address] = w.amount
			r.received[w.holder.Address] = paid
			r.Paid++
		}
		if len(queue) > 0 {
			batch++
		}
	}
	for _, d := range denoms {
		if reserves[d].IsPositive() {
			r.community[d] = reserves[d]
		}
	}
	if len(r.community) > 0 {
		r.add(1, "", kindCommunity, send(p.Reserve, distributionAccount, coins(r.community))...)
	}
	r.prove(supply)
	return r
}

// prove checks the pool against the chain's own totals.
//
// Rounding: each payment is under its exact share of the coins then left by
// less than one unit, and what it leaves behind raises the share of everyone
// after it. So with u of s pool coins never withdrawn, the reserve left for the
// community pool is at least the exact share reserve*u/s, and above it by at
// most one unit per withdrawal; when every coin was withdrawn it is zero.
func (r *PoolResult) prove(supplyLeft sdkmath.Int) {
	fail := func(format string, args ...any) { r.Failures = append(r.Failures, fmt.Sprintf(format, args...)) }
	p := r.Pool
	switch {
	case r.held.LT(p.SupplyBefore):
		fail("the holders' pool coins fall short of the supply at 16595999")
	case r.held.GT(p.SupplyBefore):
		fail("the holders' pool coins exceed the supply at 16595999")
	}
	burned := sdkmath.ZeroInt()
	for _, v := range r.burned {
		burned = burned.Add(v)
	}
	if !burned.Equal(p.SupplyBefore.Sub(p.SupplyAfter)) || !supplyLeft.Equal(p.SupplyAfter) {
		fail("the pool coins burned are not the fall in supply across the block")
	}
	for i, d := range p.denoms() {
		paid := sdkmath.ZeroInt()
		for _, got := range r.received {
			paid = paid.Add(got[d])
		}
		rest, ok := r.community[d]
		if !ok {
			rest = sdkmath.ZeroInt()
		}
		if !paid.Add(rest).Equal(p.Reserves[d]) {
			fail("reserve coin %d: payments and the community pool's remainder are not the reserve", i+1)
		}
		if after, ok := p.ReservesAfter[d]; ok && !after.IsZero() {
			fail("reserve coin %d: the reserve account still holds some at 16596000", i+1)
		}
		low, high := sdkmath.ZeroInt(), sdkmath.ZeroInt()
		if supplyLeft.IsPositive() && p.SupplyBefore.IsPositive() {
			low = p.Reserves[d].Mul(supplyLeft).Quo(p.SupplyBefore)
			high = low.AddRaw(int64(r.Paid) + 1)
		}
		if rest.LT(low) || rest.GT(high) {
			fail("reserve coin %d: the remainder is outside the rounding rule", i+1)
		}
	}
	if uint64(max(r.slots[0], r.slots[1]))*slotSize > poolSpan {
		fail("too many movements for the pool's index range")
	}
}

func (r *PoolResult) add(pass int, owner, kind string, events ...Event) {
	first := tax.GaiaV11ForcedWithdrawal.Emitted + uint64(pass*maxPoolID+r.Pool.ID-1)*poolSpan + uint64(r.slots[pass])*slotSize
	r.slots[pass]++
	for i := range events {
		events[i].Index = first + uint64(i)
	}
	r.Slots = append(r.Slots, Slot{Owner: owner, Kind: kind, Events: events})
}

func event(kind string, attrs ...Attr) Event {
	return Event{Type: kind, Attrs: append(append([]Attr{}, attrs...), Attr{tax.AttributeReconstructed, tax.ReconstructedGaiaV11ForcedWithdrawal})}
}

// send is what SDK 0.45 bank SendCoins emits.
func send(from, to, amount string) []Event {
	return []Event{
		event("coin_spent", Attr{attributeSpenderName, from}, Attr{attributeAmountName, amount}),
		event("coin_received", Attr{"receiver", to}, Attr{attributeAmountName, amount}),
		event("transfer", Attr{"recipient", to}, Attr{attributeSenderName, from}, Attr{attributeAmountName, amount}),
		event("message", Attr{attributeSenderName, from}),
	}
}

func coin(amount sdkmath.Int, denom string) string { return amount.String() + denom }

func coins(m map[string]sdkmath.Int) string {
	parts := make([]string, 0, len(m))
	for _, d := range sortedKeys(m) {
		parts = append(parts, coin(m[d], d))
	}
	return strings.Join(parts, ",")
}
