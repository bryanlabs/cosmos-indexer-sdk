package taxapi

import (
	"fmt"
	"sort"

	"gorm.io/gorm"
)

// The stored build lists every account some indexed event, fee or grant
// names when it runs, and the daily append lists those named in the days it
// adds. An account the index first names later, at a height below the
// appended days (an older year backfilled after the build), is listed by
// neither, so its days were never stored and the supply check finds its
// holdings missing (OPS-809). Blocks are numbered as they are indexed, so
// the blocks indexed since a seed pass are the ones with a higher id: the
// seed pass lists the accounts they name and seeds those with no stored
// day. Accounts no event names at all (a genesis balance never moved) come
// from a holder list read from chain state instead.

// UnseededAddresses returns those of addrs that have no stored day at all
// and are neither filtered module nor consensus accounts, read 1000 at a
// time by the table's primary key.
func (s *Server) UnseededAddresses(chain string, addrs []string) ([]string, error) {
	var out []string
	for i := 0; i < len(addrs); i += 1000 {
		batch := addrs[i:min(i+1000, len(addrs))]
		var stored []string
		if err := s.db.Model(&BalanceDay{}).Distinct("address").Where("chain = ? AND address IN ?", chain, batch).Pluck("address", &stored).Error; err != nil {
			return nil, err
		}
		has := make(map[string]bool, len(stored))
		for _, a := range stored {
			has[a] = true
		}
		for _, a := range batch {
			if has[a] || filteredModuleAccount(chain, a) != "" {
				continue
			}
			consensus, err := s.consensusAccount(chain, a)
			if err != nil {
				return nil, err
			}
			if !consensus {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

// LateIndexedAddresses returns the accounts named by an event, fee or fee
// grant in the blocks whose id is in (afterID, throughID], the blocks
// indexed between two seed passes, sorted. Every query walks from the
// blocks through the indexes.
func (s *Server) LateIndexedAddresses(prefix string, afterID, throughID int64) ([]string, error) {
	if throughID <= afterID {
		return nil, fmt.Errorf("block id range (%d, %d] is empty", afterID, throughID)
	}
	out := map[string]bool{}
	moves, mp := s.feeMovesRel()
	params := withParams(mp, map[string]any{"lo": afterID, "hi": throughID, "pattern": prefix + "%"})
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL enable_seqscan = off; SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off").Error; err != nil {
			return err
		}
		for _, q := range []string{`
SELECT DISTINCT a.value FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN messages m ON m.tx_id = x.id
JOIN message_events me ON me.message_id = m.id
JOIN message_event_attributes a ON a.message_event_id = me.id
WHERE b.id > @lo AND b.id <= @hi AND a.value LIKE @pattern`, `
SELECT DISTINCT a.value FROM blocks b
JOIN block_events be ON be.block_id = b.id
JOIN block_event_attributes a ON a.block_event_id = be.id
WHERE b.id > @lo AND b.id <= @hi AND a.value LIKE @pattern`, `
SELECT DISTINCT ad.address FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN fees f ON f.tx_id = x.id
JOIN addresses ad ON ad.id = f.payer_address_id
WHERE b.id > @lo AND b.id <= @hi`, `
SELECT DISTINCT ad.address FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN ` + moves + ` mv ON mv.tx_id = x.id
JOIN addresses ad ON ad.id = mv.payer_id
WHERE b.id > @lo AND b.id <= @hi`, `
SELECT DISTINCT g.granter FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN tax_fee_grants g ON g.tx_id = x.id
WHERE b.id > @lo AND b.id <= @hi`} {
			var named []string
			if err := tx.Raw(q, params).Scan(&named).Error; err != nil {
				return err
			}
			for _, v := range named {
				if acct, ok := accountOf(prefix, v); ok {
					out[acct] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("late indexed addresses: %w", err)
	}
	list := make([]string, 0, len(out))
	for a := range out {
		list = append(list, a)
	}
	sort.Strings(list)
	return list, nil
}
