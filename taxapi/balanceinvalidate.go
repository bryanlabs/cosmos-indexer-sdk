package taxapi

import (
	"errors"
	"fmt"
	"io"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const balanceReindexPending = "reindex_pending"
const balanceReindexReason = "the wallet's indexed history is being corrected; stored balances await a complete rebuild"

// InvalidateBalanceDaysFor fences an explicitly reviewed set of touched wallets
// before a range reindex. It replaces their suffix with a pending row, retaining
// the prefix exactly, and clears append resume markers in the same transaction.
// Reads must not walk back through a partially reindexed history. The existing
// rebuild command replaces the pending suffix atomically after reindexing ends.
// The caller must include old and new event recipients, operators, fee payers,
// granters and slash-affected stakers, not just addresses in the new index.
// Like a rebuild, a dry run writes private before/after/rollback evidence only.
func (s *Server) InvalidateBalanceDaysFor(chain, prefix string, ids []int64, listed []string, from time.Time, write bool, before, after, rollback io.Writer) (BalanceRebuild, error) {
	var out BalanceRebuild
	addrs, err := s.resolveBalanceAddresses(chain, prefix, ids, listed, false)
	if err != nil {
		return out, err
	}
	invalidate := func(tx *gorm.DB) error {
		var b BalanceBuild
		q := buildFields(tx).Where("chain = ?", chain)
		if write {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Take(&b).Error; err != nil {
			return err
		}
		if err := rebuildableBuild(b); err != nil {
			return err
		}
		start, err := balanceRebuildStart(b, from)
		if err != nil {
			return err
		}
		// Never let a later invalidation erase an earlier pending boundary.
		if err := checkPendingBefore(tx, chain, addrs, start); err != nil {
			return err
		}
		out.From, out.To, out.Addresses = start, *b.ToDay, len(addrs)
		var old []BalanceDay
		if err := tx.Where("chain = ? AND address IN ? AND day >= ?", chain, addrs, start.Format(apiDateLayout)).Order("address, day").Find(&old).Error; err != nil {
			return err
		}
		out.Before, out.After = len(old), len(addrs)
		rows := make([]BalanceDay, len(addrs))
		for i, a := range addrs {
			rows[i] = BalanceDay{Chain: chain, Address: a, Day: start, Status: balanceReindexPending, Reason: balanceReindexReason, Holdings: "{}"}
		}
		if err := writeDayLines(before, old); err != nil {
			return err
		}
		if err := writeDayLines(after, rows); err != nil {
			return err
		}
		last := out.To
		for _, r := range old {
			if r.Day.After(last) {
				last = r.Day
			}
		}
		if err := writeRollback(rollback, chain, addrs, start, last, old); err != nil {
			return err
		}
		for _, w := range []io.Writer{before, after, rollback} {
			if f, ok := w.(interface{ Sync() error }); ok {
				if err := f.Sync(); err != nil {
					return err
				}
			}
		}
		if !write {
			return nil
		}
		if err := refuseSupplyBackfill(tx, chain); err != nil {
			return err
		}
		if err := tx.Where("chain = ? AND address IN ? AND day >= ?", chain, addrs, start.Format(apiDateLayout)).Delete(&BalanceDay{}).Error; err != nil {
			return err
		}
		if err := tx.CreateInBatches(rows, 1000).Error; err != nil {
			return err
		}
		if err := tx.Where("chain = ? AND address IN ?", chain, addrs).Delete(&BalanceAppended{}).Error; err != nil {
			return err
		}
		// A heavy touched wallet now belongs to the explicit rebuild, which
		// can walk its pending row segment by segment. An older deferred
		// build must not publish its already prepared rows over this fence.
		if err := tx.Where("chain = ? AND address IN ?", chain, addrs).Delete(&BalanceDeferred{}).Error; err != nil {
			return err
		}
		if err := fenceSupplyRollup(tx, chain, start); err != nil {
			return err
		}
		// A rebuild prepared before this fence must not publish old rows.
		return tx.Model(&BalanceBuild{}).Where("chain = ?", chain).Update("updated_at", time.Now().UTC()).Error
	}
	if write {
		err = s.db.Transaction(invalidate)
	} else {
		err = invalidate(s.db)
	}
	out.Written = write && err == nil
	return out, err
}

// balanceRebuildStart clamps a correction predating the built span to its start.
func balanceRebuildStart(b BalanceBuild, from time.Time) (time.Time, error) {
	if b.FromDay == nil || b.ToDay == nil {
		return time.Time{}, errors.New("no balance build has finished yet")
	}
	if from.IsZero() {
		return *b.FromDay, nil
	}
	from = from.UTC().Truncate(24 * time.Hour)
	if from.After(*b.ToDay) {
		return time.Time{}, errors.New("correction starts after the stored span")
	}
	if from.Before(*b.FromDay) {
		from = *b.FromDay
	}
	return from, nil
}

func checkPendingBefore(tx *gorm.DB, chain string, addrs []string, from time.Time) error {
	var n int64
	if err := tx.Model(&BalanceDay{}).Where("chain = ? AND address IN ? AND day < ? AND status = ?", chain, addrs, from.Format(apiDateLayout), balanceReindexPending).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return errors.New("a touched wallet has an earlier pending correction; rebuild from that day or earlier")
	}
	return nil
}

// refusePendingReindex stops ordinary builders and appends from replacing a
// fence using a history whose reindex has not finished. The explicit rebuild
// path is the only writer that clears it.
func refusePendingReindex(tx *gorm.DB, chain string) error {
	var row BalanceDay
	res := tx.Select("day").Where("chain = ? AND status <> '' AND status = ?", chain, balanceReindexPending).Limit(1).Find(&row)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return fmt.Errorf("balance days await a reindex rebuild from %s", row.Day.Format(apiDateLayout))
	}
	return nil
}
