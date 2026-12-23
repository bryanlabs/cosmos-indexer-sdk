package taxapi

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BalanceBackBuild is an unfinished build of the days just before the built
// span. It keeps its own state, apart from the build row, so the hourly
// append and builds inside the built span go on while it runs. The built
// span takes its days only when every address is done; until then those
// days read live, as before the build.
type BalanceBackBuild struct {
	Chain   string    `gorm:"primaryKey"`
	FromDay time.Time `gorm:"type:date"`
	ToDay   time.Time `gorm:"type:date"`
	// Cursor is the last address of the listing's last finished batch.
	Cursor string
	// Sweeping is set once the listing is done; the sweep lists the
	// addresses again from SweepCursor and builds those that gained a row
	// on the built span's first day after the listing passed them.
	Sweeping    bool
	SweepCursor string
	StartedAt   time.Time
	UpdatedAt   time.Time
}

func (BalanceBackBuild) TableName() string { return "tax_balance_backbuilds" }

// BalanceBackBuilt is a wallet past the cursor that the unfinished backward
// build already stored, written in the same transaction as its rows, so a
// resumed build does not build it again.
type BalanceBackBuilt struct {
	Chain   string `gorm:"primaryKey"`
	Address string `gorm:"primaryKey"`
}

func (BalanceBackBuilt) TableName() string { return "tax_balance_backbuilt" }

// backTally counts what a backward build did with each listed address.
type backTally struct {
	listed, built, done, noAnchor, heavy, stored int
}

func (t backTally) String() string {
	return fmt.Sprintf("%d listed, %d built, %d already built, %d without a row on the built span's first day, %d heavy left to read live, %d rows stored", t.listed, t.built, t.done, t.noAnchor, t.heavy, t.stored)
}

// buildBalanceDaysBackward builds days, which end the day before the built
// span starts, for every listed address with a row on the span's first day.
// A wallet without one was never built and keeps reading live. A heavy
// wallet that cannot be walked a segment at a time is left as it is, its
// rows in the built span untouched, and reads the new days live. Each
// wallet's rows commit with its marker, so a stopped build resumes without
// building a finished wallet again. After the listing, a sweep lists every
// address again and builds those that gained a row on the span's first day
// meanwhile (a wallet another run seeded behind the cursor). Then, under the
// build row's lock, the built span starts at days[0].
func (s *Server) buildBalanceDaysBackward(chain, prefix string, node *ledgerNode, ids []int64, days []time.Time, ends []heightTime, batch, workers int, logf func(string, ...any)) error {
	from, to := days[0], days[len(days)-1]
	anchor := to.AddDate(0, 0, 1)
	if err := refusePendingReindex(s.db, chain); err != nil {
		return err
	}
	var bb BalanceBackBuild
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var rows []BalanceBackBuild
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("chain = ?", chain).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > 0 {
			bb = rows[0]
			if !bb.FromDay.Equal(from) || !bb.ToDay.Equal(to) {
				return fmt.Errorf("a backward build of %s to %s is unfinished", bb.FromDay.Format(apiDateLayout), bb.ToDay.Format(apiDateLayout))
			}
			return nil
		}
		if err := tx.Where("chain = ?", chain).Delete(&BalanceBackBuilt{}).Error; err != nil {
			return err
		}
		bb = BalanceBackBuild{Chain: chain, FromDay: from, ToDay: to, StartedAt: time.Now().UTC()}
		return tx.Create(&bb).Error
	})
	if err != nil {
		return err
	}
	if bb.Cursor != "" || bb.Sweeping {
		logf("balance days: resuming the backward build of %s to %s (sweep %v)", from.Format(apiDateLayout), to.Format(apiDateLayout), bb.Sweeping)
	}
	has := func(q *gorm.DB) (bool, error) {
		var n int64
		err := q.Limit(1).Count(&n).Error
		return n > 0, err
	}
	one := func(a string, sweep bool, t *backTally, mu *sync.Mutex) error {
		count := func(f func(*backTally)) {
			mu.Lock()
			f(t)
			mu.Unlock()
		}
		ok, err := has(s.db.Model(&BalanceDay{}).Where("chain = ? AND address = ? AND day = ?", chain, a, anchor.Format(apiDateLayout)))
		if err != nil {
			return err
		}
		if !ok {
			count(func(t *backTally) { t.noAnchor++ })
			return nil
		}
		if sweep {
			ok, err = has(s.db.Model(&BalanceDay{}).Where("chain = ? AND address = ? AND day BETWEEN ? AND ?", chain, a, from.Format(apiDateLayout), to.Format(apiDateLayout)))
		} else {
			ok, err = has(s.db.Model(&BalanceBackBuilt{}).Where("chain = ? AND address = ?", chain, a))
		}
		if err != nil {
			return err
		}
		if ok {
			count(func(t *backTally) { t.done++ })
			return nil
		}
		rows, deferRows, err := s.backwardDayChange(chain, ids, node, a, days, ends)
		if err != nil {
			return err
		}
		if deferRows > 0 {
			count(func(t *backTally) { t.heavy++ })
			return nil
		}
		n, err := s.storeWalletDays(chain, a, days, rows, 0, func(tx *gorm.DB) error {
			return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&BalanceBackBuilt{Chain: chain, Address: a}).Error
		})
		if err != nil {
			return err
		}
		count(func(t *backTally) { t.built++; t.stored += n })
		if s.backBuildHook != nil {
			return s.backBuildHook(a)
		}
		return nil
	}
	each := func(addrs []string, sweep bool, t *backTally) error {
		var mu sync.Mutex
		var firstErr error
		// An error names the address's place in the batch, never the
		// address: the log is kept.
		work := make(chan int)
		var wg sync.WaitGroup
		for w := 0; w < max(workers, 1); w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range work {
					if err := one(addrs[i], sweep, t, &mu); err != nil {
						mu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("address %d of %d in the batch: %w", i+1, len(addrs), err)
						}
						mu.Unlock()
					}
				}
			}()
		}
		for i := range addrs {
			mu.Lock()
			stop := firstErr != nil
			mu.Unlock()
			if stop {
				break
			}
			work <- i
		}
		close(work)
		wg.Wait()
		mu.Lock()
		t.listed += len(addrs)
		mu.Unlock()
		return firstErr
	}
	// pass lists every address after cursor, a batch at a time, recording
	// the last address of each finished batch with save.
	pass := func(cursor string, sweep bool, save func(tx *gorm.DB, next string) error) (backTally, error) {
		var t backTally
		for {
			addrs, next, err := s.LedgerAddresses(prefix, cursor, batch)
			if err != nil {
				return t, err
			}
			if err := each(addrs, sweep, &t); err != nil {
				return t, err
			}
			if next == "" {
				return t, nil
			}
			cursor = next
			if err := s.db.Transaction(func(tx *gorm.DB) error { return save(tx, cursor) }); err != nil {
				return t, err
			}
			what := "listing"
			if sweep {
				what = "sweep"
			}
			logf("balance days: backward %s of %s to %s: %s", what, from.Format(apiDateLayout), to.Format(apiDateLayout), t)
		}
	}
	if !bb.Sweeping {
		t, err := pass(bb.Cursor, false, func(tx *gorm.DB, next string) error {
			// Markers up to the cursor are no longer needed: the resumed
			// listing starts after it.
			if err := tx.Where("chain = ? AND address <= ?", chain, next).Delete(&BalanceBackBuilt{}).Error; err != nil {
				return err
			}
			return tx.Model(&BalanceBackBuild{}).Where("chain = ?", chain).Update("cursor", next).Error
		})
		if err != nil {
			return err
		}
		logf("balance days: backward listing of %s to %s done: %s", from.Format(apiDateLayout), to.Format(apiDateLayout), t)
		if err := s.db.Model(&BalanceBackBuild{}).Where("chain = ?", chain).Updates(map[string]any{"sweeping": true, "sweep_cursor": ""}).Error; err != nil {
			return err
		}
		bb.SweepCursor = ""
	}
	t, err := pass(bb.SweepCursor, true, func(tx *gorm.DB, next string) error {
		return tx.Model(&BalanceBackBuild{}).Where("chain = ?", chain).Update("sweep_cursor", next).Error
	})
	if err != nil {
		return err
	}
	logf("balance days: backward sweep of %s to %s done: %s", from.Format(apiDateLayout), to.Format(apiDateLayout), t)
	var build BalanceBuild
	err = s.lockBalanceBuild(chain, func(tx *gorm.DB, b *BalanceBuild) error {
		if b.FromDay == nil || !b.FromDay.Equal(anchor) {
			return errors.New("the built span no longer starts the day after the backward build; nothing was joined")
		}
		b.FromDay = &from
		if err := tx.Where("chain = ?", chain).Delete(&BalanceBackBuilt{}).Error; err != nil {
			return err
		}
		if err := tx.Where("chain = ?", chain).Delete(&BalanceBackBuild{}).Error; err != nil {
			return err
		}
		build = *b
		return tx.Save(b).Error
	})
	if err != nil {
		return err
	}
	logf("balance days: built %s to %s backward; built span %s to %s", from.Format(apiDateLayout), to.Format(apiDateLayout), build.FromDay.Format(apiDateLayout), build.ToDay.Format(apiDateLayout))
	return nil
}

// backwardDayChange is walletDayChange for a backward build. A walk-back that
// meets a point it cannot walk past (a slash or staking record it cannot
// attribute) refuses every day it walks, those after the point too; over a
// span of years that would leave a wallet's later days to read live although
// a walk to them alone is exact. So when the walk refuses the span's last day
// and a walk to that day alone does not, the first day a walk reaches without
// refusing is found by halving, and the days from it on are taken from that
// walk; the days before it are refused as the whole walk refused them. Each
// day is then what a walk down to it alone gives. Heavy wallets take the
// segmented walk unchanged.
func (s *Server) backwardDayChange(chain string, ids []int64, node *ledgerNode, addr string, days []time.Time, ends []heightTime) ([]BalanceDay, int64, error) {
	n, err := s.heavyRows(chain, addr)
	if err != nil {
		return nil, 0, err
	}
	if n > ledgerHeavyRows {
		return s.walletDayChange(chain, ids, node, addr, days, ends)
	}
	walk := func(lo int) ([]walletDay, int64, error) {
		got, anchor, err := s.rebuildHoldings(chain, ids, node, addr, ends[lo:])
		if err != nil {
			return nil, 0, err
		}
		if err := reachedEnds(anchor, ends[lo:]); err != nil {
			return nil, 0, err
		}
		return got, anchor, nil
	}
	rebuilt, anchor, err := walk(0)
	if err != nil {
		return nil, 0, err
	}
	anchors := sameAnchor(len(days), anchor)
	last := len(days) - 1
	if last > 0 && rebuilt[last].Status != "" {
		top, topAnchor, err := walk(last)
		if err != nil {
			return nil, 0, err
		}
		if top[0].Status == "" {
			// Days from good on are reached without refusing; days up to
			// bad are not.
			bad, good, best, bestAnchor := 0, last, top, topAnchor
			for good-bad > 1 {
				mid := (bad + good) / 2
				got, a, err := walk(mid)
				if err != nil {
					return nil, 0, err
				}
				if got[0].Status == "" {
					good, best, bestAnchor = mid, got, a
				} else {
					bad = mid
				}
			}
			copy(rebuilt[good:], best)
			for i := good; i <= last; i++ {
				anchors[i] = bestAnchor
			}
		}
	}
	rows, err := dayRows(s.db, chain, addr, days, ends, anchors, rebuilt)
	return rows, 0, err
}
