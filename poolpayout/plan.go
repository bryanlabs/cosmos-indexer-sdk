package poolpayout

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	sdkmath "cosmossdk.io/math"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// Selection is which accounts a run stores: those with a pool coin of Pool
// (0 is any pool), the first Limit of them in store order (0 is all), and only
// those in Accounts when it is set. An account is always stored whole, with
// its coins of every pool, so no report shows part of a payout.
type Selection struct {
	Pool     int
	Limit    int
	Accounts map[string]bool
	// AccountsDigest is the sha256 of the Accounts file.
	AccountsDigest string
}

// Plan is what a run would store and why the rest is left out.
type Plan struct {
	Pools []*PoolResult
	// Known holds every event of every accepted pool by index; Slots the ones
	// this run stores.
	Known map[uint64]Event
	Slots []Slot
	// Accounts are the selected holders. Protected, RefusedPool and
	// Unselected count the paid holders left out.
	Accounts                           []string
	Protected, RefusedPool, Unselected int
	// PoolDigests is each accepted pool's events digest over all its slots.
	PoolDigests map[int]string
	// Digest pins the inputs, the selection, the protected holders and every
	// event to store.
	Digest string
	// Allowed counts the selected accounts that are protected and that the
	// operator listed to be stored all the same.
	Allowed    int
	protection *Protection
}

// Events counts the plan's events and attributes.
func (p *Plan) Events() (events, attrs int) {
	for _, s := range p.Slots {
		events += len(s.Events)
		for _, e := range s.Events {
			attrs += len(e.Attrs)
		}
	}
	return events, attrs
}

// BuildPlan replays and proves every pool, then selects what to store.
// Accounts protection protects are never selected. A plan built without one is
// for reading only: Apply refuses it.
func BuildPlan(in *Inputs, sel Selection, protection *Protection) (*Plan, error) {
	p := &Plan{Known: map[uint64]Event{}, PoolDigests: map[int]string{}, protection: protection}
	byID := map[int]*PoolResult{}
	for _, pool := range in.Pools {
		r := replayPool(pool, in.Holders)
		p.Pools = append(p.Pools, r)
		byID[pool.ID] = r
	}
	checkAfter(in, p.Pools)
	if sel.Pool != 0 {
		if r := byID[sel.Pool]; r == nil {
			return nil, fmt.Errorf("no pool %d", sel.Pool)
		} else if !r.OK() {
			return nil, fmt.Errorf("pool %d does not add up", sel.Pool)
		}
	}

	refused := map[string]bool{}
	paidIn := map[string][]int{}
	for _, r := range p.Pools {
		for _, s := range r.Slots {
			if s.Owner == "" {
				continue
			}
			if !r.OK() {
				refused[s.Owner] = true
			}
			if pools := paidIn[s.Owner]; len(pools) == 0 || pools[len(pools)-1] != r.Pool.ID {
				paidIn[s.Owner] = append(pools, r.Pool.ID)
			}
		}
	}
	chosen := map[string]bool{}
	for _, h := range in.Holders {
		pools := paidIn[h.Address]
		if len(pools) == 0 {
			continue
		}
		switch {
		case protection != nil && protection.Protects(h.Address):
			p.Protected++
		case refused[h.Address]:
			p.RefusedPool++
		case sel.Accounts != nil && !sel.Accounts[h.Address],
			sel.Pool != 0 && !hasPool(pools, sel.Pool),
			sel.Limit > 0 && len(p.Accounts) >= sel.Limit:
			p.Unselected++
		default:
			chosen[h.Address] = true
			p.Accounts = append(p.Accounts, h.Address)
		}
	}

	for _, r := range p.Pools {
		if !r.OK() {
			continue
		}
		whole := true
		for _, s := range r.Slots {
			whole = whole && (s.Owner == "" || chosen[s.Owner])
		}
		h := sha256.New()
		for _, s := range r.Slots {
			for _, e := range s.Events {
				p.Known[e.Index] = e
				hashEvent(h, e)
			}
			if chosen[s.Owner] || s.Owner == "" && whole {
				p.Slots = append(p.Slots, s)
			}
		}
		p.PoolDigests[r.Pool.ID] = hex.EncodeToString(h.Sum(nil))
	}
	protectedDigest := "not looked up"
	if protection != nil {
		protectedDigest = protection.digest(in.Holders)
		_, p.Allowed = protection.Count(p.Accounts)
	}
	p.Digest = p.digest(in, sel, protectedDigest)
	return p, nil
}

func hasPool(pools []int, id int) bool {
	i := sort.SearchInts(pools, id)
	return i < len(pools) && pools[i] == id
}

func (p *Plan) digest(in *Inputs, sel Selection, protectedDigest string) string {
	h := sha256.New()
	head, _ := json.Marshal(map[string]any{
		"format": 1, "block": tax.GaiaV11ForcedWithdrawal, "inputs": in.Digests, "protected": protectedDigest,
		"pool": sel.Pool, "limit": sel.Limit, "accounts": sel.AccountsDigest,
	})
	_, _ = h.Write(head)
	for _, s := range p.Slots {
		for _, e := range s.Events {
			hashEvent(h, e)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hashEvent(w io.Writer, e Event) {
	data, _ := json.Marshal(e)
	_, _ = w.Write(append(data, '\n'))
}

// checkAfter is the independent check: every holder's pool and reserve coins
// at 16595999, moved by the replay and by the block's own transactions and
// events, must be the balance the chain shows at 16596000. A holder that
// differs, or was not read, fails every pool it was paid by or holds.
func checkAfter(in *Inputs, results []*PoolResult) {
	watched := map[string]bool{}
	for _, r := range results {
		watched[r.Pool.Denom] = true
		for d := range r.Pool.Reserves {
			watched[d] = true
		}
	}
	wrong, unread := map[int]int{}, map[int]int{}
	for _, h := range in.Holders {
		want := map[string]sdkmath.Int{}
		add := func(d string, v sdkmath.Int) {
			if have, ok := want[d]; ok {
				v = have.Add(v)
			}
			want[d] = v
		}
		for d, v := range h.Bal {
			add(d, v)
		}
		for d, v := range in.Delta[h.Address] {
			add(d, v)
		}
		var pools []int
		for _, r := range results {
			if v, ok := h.Bal[r.Pool.Denom]; ok && v.IsPositive() {
				pools = append(pools, r.Pool.ID)
			}
			if v, ok := r.burned[h.Address]; ok {
				add(r.Pool.Denom, v.Neg())
			}
			for d, v := range r.received[h.Address] {
				add(d, v)
			}
		}
		after, read := in.After[h.Address]
		same := true
		for d := range watched {
			w, g := want[d], after[d]
			if w.IsNil() {
				w = sdkmath.ZeroInt()
			}
			if g.IsNil() {
				g = sdkmath.ZeroInt()
			}
			same = same && w.Equal(g)
		}
		for _, id := range pools {
			switch {
			case !read:
				unread[id]++
			case !same:
				wrong[id]++
			}
		}
	}
	for _, r := range results {
		if n := unread[r.Pool.ID]; n > 0 {
			r.Failures = append(r.Failures, fmt.Sprintf("%d holders have no balance at 16596000", n))
		}
		if n := wrong[r.Pool.ID]; n > 0 {
			r.Failures = append(r.Failures, fmt.Sprintf("%d holders' balances at 16596000 are not what the replay gives", n))
		}
	}
}
