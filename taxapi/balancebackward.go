package taxapi

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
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
	// Swept is set once the sweep is done. The built span then takes the
	// days as soon as the tail queue holds no wallet still to build.
	Swept     bool
	StartedAt time.Time
	UpdatedAt time.Time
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

// Kinds of wallet the main pass of a backward build leaves to the tail queue.
const (
	// backTailHeavy names more event attribute rows than one walk loads, so
	// it is walked a segment at a time, which reads every block of the span
	// (hours for one wallet); the tail walks them together.
	backTailHeavy = "heavy"
	// backTailSlow is a wallet whose walk ran past the main pass's
	// per-wallet limit; the walk was cancelled and nothing of it kept.
	backTailSlow = "slow"
)

// backTailRefused is the Failed class of a heavy wallet the segmented walk
// cannot build exactly; its new days read live, as an unbuilt wallet's do.
const backTailRefused = "the segmented walk refused it"

// BalanceBackTail is a wallet the main pass of an unfinished backward build
// left for the tail queue: nothing is stored for it in the new days until
// the tail builds it, and the built span does not take the days while one is
// left to build. A wallet the tail cannot build exactly keeps its row with
// Failed set and reads its new days live.
type BalanceBackTail struct {
	Chain   string `gorm:"primaryKey"`
	Address string `gorm:"primaryKey"`
	Kind    string
	// Rows is a heavy wallet's event attribute row count (past the limit,
	// at least ledgerHeavyRows+1); Ms is how long a slow wallet's walk ran
	// before it was cancelled.
	Rows      int64
	Ms        int64
	Failed    string
	CreatedAt time.Time
}

func (BalanceBackTail) TableName() string { return "tax_balance_backtail" }

// backProgress counts what a backward build or its tail has walked: each
// listed address, each tail wallet stored and each block segment read. It
// only grows while the build moves, so its watcher alerts on it standing still.
var backProgress atomic.Int64

// BackwardProgress is how much the backward build or tail in this process
// has walked so far.
func BackwardProgress() int64 { return backProgress.Load() }

// SetBackwardWalletLimit bounds one wallet's walk in a backward build's main
// pass; a walk past it is cancelled and the wallet left to the tail queue.
// Zero walks every wallet to the end.
func (s *Server) SetBackwardWalletLimit(d time.Duration) { s.backWalletLimit = d }

// SetBackwardFeedAhead bounds how many addresses a backward build lists past
// its saved cursor while a wallet before them is still walking. Zero sizes
// it from the workers and the per-wallet limit (backFeedPages).
func (s *Server) SetBackwardFeedAhead(n int) { s.backFeedAhead = n }

// backFeedPages is how many listing pages of batch addresses a backward
// build keeps in flight: enough that workers walking about a second each
// keep busy for the whole per-wallet limit while one wallet holds the
// saved cursor, and at least two so the next page is listed while one
// builds.
func (s *Server) backFeedPages(batch, workers int) int {
	batch = max(batch, 1)
	ahead := s.backFeedAhead
	if ahead <= 0 {
		limit := s.backWalletLimit
		if limit <= 0 {
			limit = 5 * time.Minute
		}
		ahead = max(workers, 1) * int(limit/time.Second)
	}
	return max((ahead+batch-1)/batch, 2)
}

// backTally counts what a backward build did with each listed address.
type backTally struct {
	listed, built, done, noAnchor, heavy, tailHeavy, tailSlow, stored int
}

func (t backTally) String() string {
	return fmt.Sprintf("%d listed, %d built, %d already built, %d without a row on the built span's first day, %d heavy left to read live, %d heavy and %d slow left to the tail queue, %d rows stored", t.listed, t.built, t.done, t.noAnchor, t.heavy, t.tailHeavy, t.tailSlow, t.stored)
}

// buildBalanceDaysBackward builds days, which end the day before the built
// span starts, for every listed address with a row on the span's first day.
// A wallet without one was never built and keeps reading live. A heavy
// wallet that cannot be walked a segment at a time is left as it is, its
// rows in the built span untouched, and reads the new days live. Each
// wallet's rows commit with its marker, so a stopped build resumes without
// building a finished wallet again. After the listing, a sweep lists every
// address again and builds those that gained a row on the span's first day
// meanwhile (a wallet another run seeded behind the cursor). A heavy wallet,
// and one whose walk runs past the per-wallet limit, is left to the tail
// queue (BuildBalanceDaysBackwardTail) so it never holds the pass. Workers
// take addresses from one continuous stream, so a wallet walking up to that
// limit holds only its own worker while the rest go on. Then,
// once the tail queue has nothing left to build, under the build row's lock
// the built span starts at days[0].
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
	if bb.Swept {
		return s.joinBackward(chain, from, to, logf)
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
		defer backProgress.Add(1)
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
		if err == nil && !ok {
			ok, err = has(s.db.Model(&BalanceBackTail{}).Where("chain = ? AND address = ?", chain, a))
		}
		if err != nil {
			return err
		}
		if ok {
			count(func(t *backTally) { t.done++ })
			return nil
		}
		rows, deferRows, tail, err := s.backwardMainWalk(chain, ids, node, a, days, ends)
		if err != nil {
			return err
		}
		if deferRows > 0 {
			count(func(t *backTally) { t.heavy++ })
			return nil
		}
		if tail != nil {
			if err := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(tail).Error; err != nil {
				return err
			}
			count(func(t *backTally) {
				if tail.Kind == backTailHeavy {
					t.tailHeavy++
				} else {
					t.tailSlow++
				}
			})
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
	pages := s.backFeedPages(batch, workers)
	// pass lists every address after cursor, a page of batch addresses at a
	// time, and feeds them to the workers as one stream: a worker takes the
	// next address as soon as its wallet is done, so a slow wallet holds one
	// worker, never the others. Pages are listed ahead while earlier ones
	// build, at most pages of them past the saved cursor. A page's end is
	// saved with save only once that page and every page before it are
	// finished, so the saved cursor is always one a page-at-a-time pass
	// would have saved, every address up to it is done, and a resumed build
	// lists from it and skips the wallets past it already marked built or
	// left to the tail queue.
	pass := func(cursor string, sweep bool, save func(tx *gorm.DB, next string) error) (backTally, error) {
		what := "listing"
		if sweep {
			what = "sweep"
		}
		var t backTally
		var mu sync.Mutex
		var firstErr error
		stop := make(chan struct{})
		fail := func(err error) {
			mu.Lock()
			defer mu.Unlock()
			if firstErr == nil {
				firstErr = err
				close(stop)
			}
		}
		// page is one listing page; left counts its addresses not yet done.
		type page struct {
			n, left int
			next    string
		}
		type item struct {
			p    *page
			addr string
			i    int
		}
		// done carries each page to the saver as it is listed (addr empty),
		// before any of its addresses reach a worker, then once for each of
		// its addresses that finished; only the saver touches left.
		done := make(chan item, 4*max(workers, 1))
		slots := make(chan struct{}, pages)
		work := make(chan item)
		var saverDone sync.WaitGroup
		saverDone.Add(1)
		go func() {
			defer saverDone.Done()
			var open []*page
			saving := true
			for it := range done {
				if it.addr == "" {
					open = append(open, it.p)
				} else {
					it.p.left--
				}
				for saving && len(open) > 0 && open[0].left == 0 {
					p := open[0]
					open = open[1:]
					mu.Lock()
					t.listed += p.n
					tally := t
					mu.Unlock()
					if p.next != "" {
						if err := s.db.Transaction(func(tx *gorm.DB) error { return save(tx, p.next) }); err != nil {
							fail(err)
							saving = false
							break
						}
						logf("balance days: backward %s of %s to %s: %s", what, from.Format(apiDateLayout), to.Format(apiDateLayout), tally)
					}
					<-slots
				}
			}
		}()
		var wg sync.WaitGroup
		for w := 0; w < max(workers, 1); w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for it := range work {
					// An error names the address's place in its page,
					// never the address: the log is kept. A failed
					// address is not reported done, so no cursor passes
					// it.
					if err := one(it.addr, sweep, &t, &mu); err != nil {
						fail(fmt.Errorf("address %d of %d in the %s page after the saved cursor: %w", it.i+1, it.p.n, what, err))
						continue
					}
					done <- it
				}
			}()
		}
		// The listing feeds the workers until it ends or a wallet fails.
		listErr := func() error {
			for {
				select {
				case slots <- struct{}{}:
				case <-stop:
					return nil
				}
				addrs, next, err := s.LedgerAddresses(prefix, cursor, batch)
				if err != nil {
					return err
				}
				p := &page{n: len(addrs), left: len(addrs), next: next}
				done <- item{p: p}
				for i, a := range addrs {
					select {
					case work <- item{p: p, addr: a, i: i}:
					case <-stop:
						return nil
					}
				}
				if next == "" {
					return nil
				}
				cursor = next
			}
		}()
		if listErr != nil {
			fail(listErr)
		}
		close(work)
		wg.Wait()
		close(done)
		saverDone.Wait()
		mu.Lock()
		defer mu.Unlock()
		return t, firstErr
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
	if err := s.db.Model(&BalanceBackBuild{}).Where("chain = ?", chain).Update("swept", true).Error; err != nil {
		return err
	}
	return s.joinBackward(chain, from, to, logf)
}

// tailLeft counts the tail queue's wallets still to build, by kind.
func (s *Server) tailLeft(chain string) (heavy, slow, refused int64, err error) {
	type kindCount struct {
		Kind   string
		Failed bool
		N      int64
	}
	var got []kindCount
	if err := s.db.Model(&BalanceBackTail{}).Select("kind, failed <> '' AS failed, count(*) AS n").Where("chain = ?", chain).Group("kind, failed <> ''").Scan(&got).Error; err != nil {
		return 0, 0, 0, err
	}
	for _, k := range got {
		switch {
		case k.Failed:
			refused += k.N
		case k.Kind == backTailHeavy:
			heavy += k.N
		default:
			slow += k.N
		}
	}
	return heavy, slow, refused, nil
}

// joinBackward gives the built span the backward build's days once the
// tail queue has no wallet left to build; until then it only says what is
// left. The tail's refused wallets read their new days live.
func (s *Server) joinBackward(chain string, from, to time.Time, logf func(string, ...any)) error {
	heavy, slow, refused, err := s.tailLeft(chain)
	if err != nil {
		return err
	}
	if heavy+slow > 0 {
		logf("balance days: backward build of %s to %s waits for its tail queue: %d heavy and %d slow wallets to build, %d refused; run -days-backward-tail", from.Format(apiDateLayout), to.Format(apiDateLayout), heavy, slow, refused)
		return nil
	}
	anchor := to.AddDate(0, 0, 1)
	var build BalanceBuild
	err = s.lockBalanceBuild(chain, func(tx *gorm.DB, b *BalanceBuild) error {
		if b.FromDay == nil || !b.FromDay.Equal(anchor) {
			return errors.New("the built span no longer starts the day after the backward build; nothing was joined")
		}
		// No supply rollup is kept for days the span does not hold yet;
		// any row for the joined days predates their stored rows.
		if err := fenceSupplyRollupDays(tx, chain, from, to); err != nil {
			return err
		}
		b.FromDay = &from
		for _, m := range []any{&BalanceBackBuilt{}, &BalanceBackTail{}, &BalanceBackBuild{}} {
			if err := tx.Where("chain = ?", chain).Delete(m).Error; err != nil {
				return err
			}
		}
		build = *b
		return tx.Save(b).Error
	})
	if err != nil {
		return err
	}
	logf("balance days: built %s to %s backward (%d tail wallets refused, reading live); built span %s to %s", from.Format(apiDateLayout), to.Format(apiDateLayout), refused, build.FromDay.Format(apiDateLayout), build.ToDay.Format(apiDateLayout))
	return nil
}

// backwardMainWalk is backwardDayChange for the main pass of a backward
// build: a heavy wallet the forward build already stored, or one whose walk
// runs past the per-wallet limit, is returned as a tail queue row instead,
// and nothing of its walk is kept.
func (s *Server) backwardMainWalk(chain string, ids []int64, node *ledgerNode, addr string, days []time.Time, ends []heightTime) ([]BalanceDay, int64, *BalanceBackTail, error) {
	n, err := s.heavyRows(chain, addr)
	if err != nil {
		return nil, 0, nil, err
	}
	if n > ledgerHeavyRows {
		built, err := s.heavyWalletBuilt(chain, addr)
		if err != nil {
			return nil, 0, nil, err
		}
		if !built {
			return nil, n, nil, nil
		}
		return nil, 0, &BalanceBackTail{Chain: chain, Address: addr, Kind: backTailHeavy, Rows: n, CreatedAt: time.Now().UTC()}, nil
	}
	if s.backWalletLimit <= 0 {
		rows, err := s.backwardLightChange(chain, ids, node, addr, days, ends)
		return rows, 0, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.backWalletLimit)
	defer cancel()
	began := time.Now()
	rows, err := s.walletReader(s.db.WithContext(ctx)).backwardLightChange(chain, ids, node, addr, days, ends)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, 0, &BalanceBackTail{Chain: chain, Address: addr, Kind: backTailSlow, Ms: time.Since(began).Milliseconds(), CreatedAt: time.Now().UTC()}, nil
	}
	return rows, 0, nil, err
}

// walletReader is s reading through db, a handle bound to one wallet's
// deadline, sharing s's caches. Locks and once-only state are not copied;
// they are per Server and only guard caches a wallet's walk does not need
// shared.
func (s *Server) walletReader(db *gorm.DB) *Server {
	return &Server{
		db: db, oracle: s.oracle, fx: s.fx, native: s.native,
		readOnlyLedger: s.readOnlyLedger, appendStoredBefore: s.appendStoredBefore,
		pinnedScan: s.pinnedScan, pinnedTip: s.pinnedTip, ledgerAbsent: s.ledgerAbsent,
		deferredWriteWait: s.deferredWriteWait, reportRowCap: s.reportRowCap,
		consensus: s.consensus, supplyRollup: s.supplyRollup,
		ledgerCovShared: s.ledgerCoverageMemory(), ledgerCovSince: s.ledgerCovSince,
		statementMaxRows: s.statementMaxRows, statementTimeout: s.statementTimeout, statementSummaryOff: s.statementSummaryOff,
		legacy: s.legacy, legacySchema: s.legacySchema, covRollup: s.covRollup,
		staking: s.staking, unbonding: s.unbonding, earlyHub: s.earlyHub,
		rebuildStrict: s.rebuildStrict, preview: s.preview, failedFeePreview: s.failedFeePreview, blockReads: s.blockReads,
		segmentReaders: s.segmentReaders, earlyMessages: s.earlyMessages, stakeChunk: s.stakeChunk,
		backWalletLimit: s.backWalletLimit, flowShared: s.flowShared,
		feeMovesOff: s.feeMovesOff, feeMovePreview: s.feeMovePreview, feeMovesSeen: s.feeMovesSeen,
	}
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
	rows, err := s.backwardLightChange(chain, ids, node, addr, days, ends)
	return rows, 0, err
}

// backwardLightChange is backwardDayChange for a wallet under the heavy
// limit.
func (s *Server) backwardLightChange(chain string, ids []int64, node *ledgerNode, addr string, days []time.Time, ends []heightTime) ([]BalanceDay, error) {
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
		return nil, err
	}
	anchors := sameAnchor(len(days), anchor)
	last := len(days) - 1
	if last > 0 && rebuilt[last].Status != "" {
		top, topAnchor, err := walk(last)
		if err != nil {
			return nil, err
		}
		if top[0].Status == "" {
			// Days from good on are reached without refusing; days up to
			// bad are not.
			bad, good, best, bestAnchor := 0, last, top, topAnchor
			for good-bad > 1 {
				mid := (bad + good) / 2
				got, a, err := walk(mid)
				if err != nil {
					return nil, err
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
	return dayRows(s.db, chain, addr, days, ends, anchors, rebuilt)
}

// BuildBalanceDaysBackwardTail builds the wallets the main pass of the
// unfinished backward build left to its tail queue, once that pass is done:
// the heavy wallets group at a time, walked together a segment at a time
// (segment blocks; one walk reads every block of the span whatever the
// group's size), and the slow wallets workers at a time with no limit. Each
// wallet's rows commit with its marker and the removal of its tail row. A
// heavy wallet the segmented walk cannot build exactly keeps its tail row,
// marked refused, and reads its new days live. When none is left to build,
// the built span takes the days.
func (s *Server) BuildBalanceDaysBackwardTail(chain string, node *ledgerNode, segment int64, group, workers int, logf func(string, ...any)) error {
	var bbs []BalanceBackBuild
	if err := s.db.Where("chain = ?", chain).Find(&bbs).Error; err != nil {
		return err
	}
	if len(bbs) == 0 {
		return errors.New("no backward build is unfinished")
	}
	bb := bbs[0]
	if !bb.Swept {
		return errors.New("the backward build's main pass is not done; its tail waits for it")
	}
	if err := refusePendingReindex(s.db, chain); err != nil {
		return err
	}
	from, to := bb.FromDay.UTC(), bb.ToDay.UTC()
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return err
	}
	var days []time.Time
	var ends []heightTime
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		ht, err := s.dayEndBlock(ids, d)
		if err != nil {
			return fmt.Errorf("end of %s: %w", d.Format(apiDateLayout), err)
		}
		days, ends = append(days, d), append(ends, ht)
	}
	var tail []BalanceBackTail
	if err := s.db.Where("chain = ? AND failed = ''", chain).Order("address").Find(&tail).Error; err != nil {
		return err
	}
	var heavy, slow []string
	for _, w := range tail {
		if w.Kind == backTailHeavy {
			heavy = append(heavy, w.Address)
		} else {
			slow = append(slow, w.Address)
		}
	}
	logf("balance days: backward tail of %s to %s: %d heavy and %d slow wallets to build", from.Format(apiDateLayout), to.Format(apiDateLayout), len(heavy), len(slow))
	store := func(a string, rows []BalanceDay) (int, error) {
		n, err := s.storeWalletDays(chain, a, days, rows, 0, func(tx *gorm.DB) error {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&BalanceBackBuilt{Chain: chain, Address: a}).Error; err != nil {
				return err
			}
			return tx.Where("chain = ? AND address = ?", chain, a).Delete(&BalanceBackTail{}).Error
		})
		if err == nil && s.backBuildHook != nil {
			err = s.backBuildHook(a)
		}
		backProgress.Add(1)
		return n, err
	}
	var built, refused, stored int
	if segment <= 0 {
		segment = ledgerSegmentBlocks
	}
	group = max(group, 1)
	for lo := 0; lo < len(heavy); lo += group {
		addrs := heavy[lo:min(lo+group, len(heavy))]
		began := time.Now()
		got, anchor, failed, err := s.segmentedHoldings(chain, ids, node, addrs, ends, segment, logf)
		if err != nil {
			return err
		}
		if err := reachedEnds(anchor, ends); err != nil {
			return err
		}
		for _, a := range addrs {
			if failed[a] != nil {
				if err := s.db.Model(&BalanceBackTail{}).Where("chain = ? AND address = ?", chain, a).Update("failed", backTailRefused).Error; err != nil {
					return err
				}
				refused++
				continue
			}
			rows, err := dayRows(s.db, chain, a, days, ends, sameAnchor(len(days), anchor), got[a])
			if err != nil {
				return err
			}
			n, err := store(a, rows)
			if err != nil {
				return err
			}
			built, stored = built+1, stored+n
		}
		logf("balance days: backward tail heavy group of %d walked in %s: %d built, %d refused, %d rows stored so far", len(addrs), time.Since(began).Round(time.Second), built, refused, stored)
	}
	var mu sync.Mutex
	var firstErr error
	work := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < max(workers, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range work {
				rows, err := s.backwardLightChange(chain, ids, node, a, days, ends)
				var n int
				if err == nil {
					n, err = store(a, rows)
				}
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = fmt.Errorf("a slow tail wallet: %w", err)
				}
				if err == nil {
					built, stored = built+1, stored+n
				}
				mu.Unlock()
			}
		}()
	}
	for _, a := range slow {
		mu.Lock()
		stop := firstErr != nil
		mu.Unlock()
		if stop {
			break
		}
		work <- a
	}
	close(work)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	logf("balance days: backward tail of %s to %s done: %d built, %d refused, %d rows stored", from.Format(apiDateLayout), to.Format(apiDateLayout), built, refused, stored)
	return s.joinBackward(chain, from, to, logf)
}
