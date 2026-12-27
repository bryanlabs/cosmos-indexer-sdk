package taxapi

import (
	"fmt"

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
WHERE left(d.value,100)=left(@addr,100) AND d.value=@addr AND a.value='' AND b.chain_id IN @ids AND b.height<@height LIMIT 2`

func delayedUnbonds(db *gorm.DB, ids []int64, events []ledgerEvent) ([]ledgerEvent, error) {
	type payment struct {
		height       int64
		addr, amount string
	}
	paid := map[payment]int{}
	for _, e := range events {
		if e.Type == "complete_unbonding" {
			for _, r := range e.records() {
				paid[payment{e.Height, r["delegator"], r["amount"]}]++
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
		k := payment{e.Height, r["receiver"], r["amount"]}
		if paid[k] > 0 {
			paid[k]--
			continue
		}
		if k.addr != "" && k.amount != "" {
			candidates = append(candidates, e.ID)
			byID[e.ID] = e
		}
	}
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
			var vs []string
			if err := db.Raw(delayedMarkersSQL, map[string]any{"addr": r["receiver"], "height": e.Height, "ids": ids}).Scan(&vs).Error; err != nil {
				return nil, fmt.Errorf("unbonding markers: %w", err)
			}
			events = append(events, delayedRelease(e, vs))
		}
	}
	return events, nil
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
