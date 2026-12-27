package taxapi

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BalanceHold keeps an account's stored days from the rebuild of changed
// history until an operator releases it. It is for accounts whose served
// days were judged by hand and whose rebuild is not proven. It lives apart
// from the queue, which every later change rewrites. An explicit
// -days-rebuild, whose rows are pinned to a checked walk, does not read it.
type BalanceHold struct {
	Chain   string    `gorm:"primaryKey"`
	Address string    `gorm:"primaryKey"`
	Reason  string    `gorm:"not null;check:reason <> ''"`
	SetBy   string    `gorm:"not null;check:set_by <> ''"`
	SetAt   time.Time `gorm:"not null"`
}

func (BalanceHold) TableName() string { return "tax_balance_holds" }

// BalanceHoldMigrate creates the hold table alone, so a list can be held
// before the first run that follows changes.
func BalanceHoldMigrate(db *gorm.DB) error { return db.AutoMigrate(&BalanceHold{}) }

// BalanceHoldResult counts a list's accounts and those whose hold it set or
// released.
type BalanceHoldResult struct{ Listed, Changed int }

// HoldBalanceDays sets a permanent hold on every listed account, all or
// none. An account already held keeps its first reason. Errors name an
// account by its place in the list.
func (s *Server) HoldBalanceDays(chain, prefix string, listed []string, reason, setBy string) (BalanceHoldResult, error) {
	var out BalanceHoldResult
	reason, setBy = strings.TrimSpace(reason), strings.TrimSpace(setBy)
	if reason == "" || setBy == "" {
		return out, errors.New("a hold needs a reason and who set it")
	}
	addrs, err := s.resolveBalanceAddresses(chain, prefix, nil, listed, true)
	if err != nil {
		return out, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	rows := make([]BalanceHold, len(addrs))
	for i, a := range addrs {
		rows[i] = BalanceHold{Chain: chain, Address: a, Reason: reason, SetBy: setBy, SetAt: now}
	}
	out.Listed = len(rows)
	err = s.changeHolds(chain, func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 1000)
		out.Changed = int(res.RowsAffected)
		if res.Error != nil {
			return res.Error
		}
		if ok, err := staleTables(tx); err != nil || !ok {
			return err
		}
		return keepHolds(tx, chain)
	})
	return out, err
}

// ReleaseBalanceDays takes the hold off every listed account. One whose
// history changed meanwhile waits its turn for the next run.
func (s *Server) ReleaseBalanceDays(chain, prefix string, listed []string) (BalanceHoldResult, error) {
	var out BalanceHoldResult
	addrs, err := s.resolveBalanceAddresses(chain, prefix, nil, listed, false)
	if err != nil {
		return out, err
	}
	out.Listed = len(addrs)
	err = s.changeHolds(chain, func(tx *gorm.DB) error {
		res := tx.Where("chain = ? AND address IN ?", chain, addrs).Delete(&BalanceHold{})
		out.Changed = int(res.RowsAffected)
		if res.Error != nil {
			return res.Error
		}
		if ok, err := staleTables(tx); err != nil || !ok {
			return err
		}
		return tx.Model(&BalanceStale{}).Where("chain = ? AND address IN ? AND held = ?", chain, addrs, staleHeldKept).
			Updates(map[string]any{"held": "", staleTried: 0}).Error
	})
	return out, err
}

// changeHolds runs change under the build row's lock, which every store of
// rebuilt days takes before it reads the holds.
func (s *Server) changeHolds(chain string, change func(tx *gorm.DB) error) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var b BalanceBuild
		if err := buildFields(tx).Clauses(clause.Locking{Strength: spanFenceLock}).Where("chain = ?", chain).Take(&b).Error; err != nil {
			return err
		}
		return change(tx)
	})
}

// keepHolds marks the queued accounts that are held permanently.
func keepHolds(tx *gorm.DB, chain string) error {
	return tx.Exec(`UPDATE tax_balance_stale AS q SET held = ? FROM tax_balance_holds h
WHERE h.chain = q.chain AND h.address = q.address AND q.chain = ? AND q.held <> ?`, staleHeldKept, chain, staleHeldKept).Error
}

// queueStale queues addrs for the rebuild of changed history, as changed
// now, whatever an earlier run held them for; a permanent hold stays, and so
// does what is known of how long the account's walk takes, which one more
// change does not shorten. It does nothing before the queue exists.
func queueStale(tx *gorm.DB, chain string, addrs []string, now time.Time) error {
	if len(addrs) == 0 {
		return nil
	}
	if ok, err := staleTables(tx); err != nil || !ok {
		return err
	}
	rows := make([]BalanceStale, len(addrs))
	for i, a := range addrs {
		rows[i] = BalanceStale{Chain: chain, Address: a, MarkedAt: now.UTC().Truncate(time.Microsecond)}
	}
	again := clause.OnConflict{Columns: []clause.Column{{Name: apiChain}, {Name: "address"}}, DoUpdates: clause.Assignments(map[string]any{
		"marked_at": gorm.Expr("excluded.marked_at"), staleTried: 0,
		"held": gorm.Expr("CASE WHEN tax_balance_stale.held = ? THEN tax_balance_stale.held ELSE '' END", staleHeldLong),
	})}
	if err := tx.Clauses(again).CreateInBatches(rows, 1000).Error; err != nil {
		return err
	}
	return keepHolds(tx, chain)
}

// queueDroppedHole queues the accounts a hole recheck takes off a hole: the
// rows are deleted, so the next run cannot read them. A hole that did not
// know its accounts is counted as a change that names none.
func queueDroppedHole(tx *gorm.DB, change indexHoleChange) error {
	named := map[string]bool{}
	for _, a := range change.AfterAddresses {
		named[a.Address] = true
	}
	var gone []string
	for _, a := range change.BeforeAddresses {
		if !named[a.Address] {
			gone = append(gone, a.Address)
		}
	}
	if err := queueStale(tx, change.Before.Chain, gone, time.Now()); err != nil {
		return err
	}
	if change.After != nil || change.Before.AddressesKnown {
		return nil
	}
	if ok, err := staleTables(tx); err != nil || !ok {
		return err
	}
	return countUnnamed(tx, change.Before.Chain, 1, time.Now())
}

// countUnnamed adds n to the changes whose accounts are not known.
func countUnnamed(tx *gorm.DB, chain string, n int64, now time.Time) error {
	return tx.Model(&BalanceStaleCursor{}).Where("chain = ?", chain).
		Updates(map[string]any{"unnamed": gorm.Expr("unnamed + ?", n), "unnamed_since": gorm.Expr("coalesce(unnamed_since, ?)", now.UTC())}).Error
}
