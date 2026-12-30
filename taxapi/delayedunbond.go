package taxapi

import (
	"fmt"
	"math/big"

	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"gorm.io/gorm"
)

// A held entry can emit an empty complete_unbonding at maturity, then
// pay out in a later end block without another staking event. Only the
// paired bank debit proves the source. Read the earlier markers by wallet
// even when they precede the segment or the earliest requested day.
const delayedPoolSQL = `SELECT r.id AS receipt, a.value AS amount
FROM block_events r
JOIN block_events s ON s.block_id=r.block_id AND s.lifecycle_position=r.lifecycle_position AND s.index=r.index-1
JOIN block_event_types t ON t.id=s.block_event_type_id AND t.type='coin_spent'
JOIN block_event_attributes p ON p.block_event_id=s.id
JOIN block_event_attribute_keys pk ON pk.id=p.block_event_attribute_key_id AND pk.key='spender'
JOIN block_event_attributes a ON a.block_event_id=s.id
JOIN block_event_attribute_keys ak ON ak.id=a.block_event_attribute_key_id AND ak.key='amount'
WHERE r.id IN ? AND p.value=?`

const delayedMarkersSQL = `SELECT DISTINCT v.value AS validator
FROM block_event_attributes d
JOIN block_event_attribute_keys dk ON dk.id=d.block_event_attribute_key_id AND dk.key='delegator'
JOIN block_events e ON e.id=d.block_event_id
JOIN blocks b ON b.id=e.block_id
JOIN block_event_types t ON t.id=e.block_event_type_id AND t.type='complete_unbonding'
JOIN block_event_attributes a ON a.block_event_id=e.id
JOIN block_event_attribute_keys ak ON ak.id=a.block_event_attribute_key_id AND ak.key='amount'
JOIN block_event_attributes v ON v.block_event_id=e.id
JOIN block_event_attribute_keys vk ON vk.id=v.block_event_attribute_key_id AND vk.key='validator'
WHERE left(d.value,100)=left(@addr,100) AND d.value=@addr AND a.value='' AND b.chain_id IN @ids AND b.height<@height`

func delayedUnbonds(db *gorm.DB, ids []int64, events []ledgerEvent) ([]ledgerEvent, error) {
	// The SDK may pay one bank credit per entry but emit a single
	// completion for their sum. Never use an unrelated credit as evidence.
	type payment struct {
		height int64
		addr   string
	}
	paid := map[payment]map[string]*big.Int{}
	for _, e := range events {
		if e.Type == "complete_unbonding" {
			for _, r := range e.records() {
				k := payment{e.Height, r["delegator"]}
				if paid[k] == nil {
					paid[k] = map[string]*big.Int{}
				}
				if err := sumPayment(paid[k], r["amount"]); err != nil {
					return nil, err
				}
			}
		}
	}
	var candidates []uint64
	byID := map[uint64]ledgerEvent{}
	for _, e := range events {
		if e.Type != "coin_received" || e.Phase != phaseEnd {
			continue
		}
		rs := e.records()
		if len(rs) != 1 {
			continue
		}
		r := rs[0]
		if r["receiver"] != "" && r["amount"] != "" {
			candidates = append(candidates, e.ID)
			byID[e.ID] = e
		}
	}
	pool := map[payment][]ledgerEvent{}
	for len(candidates) > 0 {
		n := min(512, len(candidates))
		var debits []struct {
			Receipt uint64
			Amount  string
		}
		if err := db.Raw(delayedPoolSQL, candidates[:n], moduleAccount(stakingtypes.NotBondedPoolName)).Scan(&debits).Error; err != nil {
			return nil, fmt.Errorf("unbonding debits: %w", err)
		}
		candidates = candidates[n:]
		for _, d := range debits {
			e, ok := byID[d.Receipt]
			if !ok {
				return nil, fmt.Errorf("duplicate pool debit")
			}
			delete(byID, d.Receipt)
			r := e.records()[0]
			if r["amount"] != d.Amount {
				return nil, fmt.Errorf("unmatched pool debit at height %d", e.Height)
			}
			k := payment{e.Height, r["receiver"]}
			pool[k] = append(pool[k], e)
		}
	}
	// A wholly missing group is invisible to the pool loop below. Flag it
	// even without empty visits. The walker knows the chain's coin era.
	for k, amounts := range paid {
		if len(amounts) > 0 && len(pool[k]) == 0 {
			events = append(events, ledgerEvent{Height: k.height, Type: "unbacked_completion", Attrs: []ledgerAttr{{"delegator", k.addr}}})
		}
	}
	// Consume ordinary payments as a group, including splits across SQL batches.
	// A mixed group with an unexplained remainder cannot be split by guesswork.
	for k, rs := range pool {
		if len(paid[k]) > 0 {
			total := map[string]*big.Int{}
			for _, e := range rs {
				if err := sumPayment(total, e.records()[0]["amount"]); err != nil {
					return nil, err
				}
			}
			matched := len(total) == len(paid[k])
			for denom, n := range paid[k] {
				if total[denom] == nil || total[denom].Cmp(n) != 0 {
					matched = false
				}
			}
			if !matched {
				// What the completions do not explain is one held payment,
				// if a claim of exactly that amount bears it out.
				e := delayedRelease(rs[0], nil)
				if rest := remainder(total, paid[k]); rest != "" {
					e.Attrs[2].Value = rest
				}
				events = append(events, e)
			}
			continue
		}
		var vs []string
		if err := db.Raw(delayedMarkersSQL+" LIMIT 2", map[string]any{"addr": k.addr, "height": k.height, "ids": ids}).Scan(&vs).Error; err != nil {
			return nil, fmt.Errorf("unbonding markers: %w", err)
		}
		for _, e := range rs {
			events = append(events, delayedRelease(e, vs))
		}
	}
	return events, nil
}

// remainder is the pool's payments less the completions of the same block, or
// nothing when the completions name more than was paid or another coin.
func remainder(total, paid map[string]*big.Int) string {
	if len(total) != 1 || len(paid) > 1 {
		return ""
	}
	for denom, n := range total {
		left := new(big.Int).Set(n)
		for d, m := range paid {
			if d != denom {
				return ""
			}
			left.Sub(left, m)
		}
		if left.Sign() > 0 {
			return left.String() + denom
		}
	}
	return ""
}

func sumPayment(out map[string]*big.Int, amount string) error {
	cs, err := ledgerCoins(amount, "uatom")
	if err != nil {
		return fmt.Errorf("invalid unbonding payment")
	}
	for _, c := range cs {
		addInt(out, c.Denom, c.Amount.BigInt())
	}
	return nil
}

// Keep the original receipt as the only liquid movement. The extra record
// belongs solely to the unbonding walk, at the actual payment height.
func delayedRelease(e ledgerEvent, validators []string) ledgerEvent {
	r := e.records()[0]
	v := ""
	if len(validators) == 1 {
		v = validators[0]
	}
	e.Type = "delayed_unbonding"
	e.Attrs = []ledgerAttr{{"delegator", r["receiver"]}, {"validator", v}, {"amount", r["amount"]}}
	return e
}
