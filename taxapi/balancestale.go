package taxapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The append picks the accounts it rebuilds from what the chain records at
// the heights of the days it adds. A row written later for a day already
// stored (an index hole filled, a message placed, a failed transaction's fee
// corrected) lies below those heights, so nothing in the append sees it, and
// every stored day before the change keeps the balance the account had
// without it. An account first named by such a row has no stored day at all.
//
// So each run also asks what changed instead of where: it keeps the
// database snapshot it last looked under, and reads the evidence change
// journal (OPS-817) and the few inputs the journal does not cover for rows
// that snapshot could not see. Accounts named by a changed row at a height
// inside the stored days are queued in tax_balance_stale, and rebuilt after
// the append with the time the run has left (balancestalerebuild.go).

// BalanceStale is an account whose stored days may no longer equal what its
// history shows.
type BalanceStale struct {
	Chain   string `gorm:"primaryKey"`
	Address string `gorm:"primaryKey"`
	// MarkedAt is when the change was last seen; a rebuild clears the mark
	// it read and no later one.
	MarkedAt time.Time `gorm:"not null"`
	// Tries counts rebuilds that failed since the mark.
	Tries int `gorm:"not null;default:0"`
	// Cuts counts walks a run's end cut off. It outlives a new change.
	Cuts int `gorm:"not null;default:0"`
	// Held is why the hourly run leaves the account to an operator, or
	// empty while it waits its turn.
	Held string `gorm:"not null;default:''"`
}

func (BalanceStale) TableName() string { return "tax_balance_stale" }

// BalanceStaleCursor is how far the index's changes have been read.
type BalanceStaleCursor struct {
	Chain string `gorm:"primaryKey"`
	// Snapshot is the pg_snapshot the last read ran under.
	Snapshot string `gorm:"not null"`
	ReadAt   time.Time
	// Meta digests the journal's definition at that read.
	Meta string `gorm:"not null;default:''"`
	// Unnamed counts changes since UnnamedSince that name no block or
	// account, so whom they reach is not known.
	Unnamed      int64 `gorm:"not null;default:0"`
	UnnamedSince *time.Time
	// ReadTo is the snapshot, and the heights the stored days had, taken by
	// a run before it appends; empty once that run read the changes. The
	// read comes after the append, so what it moves the cursor to is this.
	ReadTo      string `gorm:"not null;default:''"`
	ReadFloor   int64  `gorm:"not null;default:0"`
	ReadSettled int64  `gorm:"not null;default:0"`
	ReadCeil    int64  `gorm:"not null;default:0"`
	// BudgetFrom is when a run that has not succeeded began, which the
	// Job's retries of it count their time for rebuilds from.
	BudgetFrom *time.Time
}

func (BalanceStaleCursor) TableName() string { return "tax_balance_stale_cursors" }

const (
	qpTxIDs   = "tx_ids"
	qpSnap    = "snap"
	qpPattern = "pattern"
	// staleSideRows is the most changed rows one read takes from an
	// unjournaled input: more is a rewrite of the table, not a repair.
	staleSideRows = 500000
	staleBatch    = 500
	// staleFirstIndex is how long after its time the live indexer may take
	// to first store a block; what it stores later counts as a change.
	staleFirstIndex = "5 minutes"
)

// staleJournalTrust reads whether the change journal can be relied on.
var staleJournalTrust = readEvidenceTrust

// errStaleUnread is a gap in what the change journal can still show: the
// changes in it are lost to the queue until an operator accounts for them.
type errStaleUnread struct{ why string }

func (e errStaleUnread) Error() string {
	return "changes to stored days since the last run cannot be read: " + e.why +
		"; rebuild the accounts changed since then, then set a new start with -days-stale-baseline"
}

// staleFound is what one read of the changes found.
type staleFound struct {
	snapshot string
	meta     string
	blocks   int
	txes     int
	rebuilt  int
	unnamed  int64
	accounts map[string]bool
}

// staleTables reports whether the queue's tables exist.
func staleTables(db *gorm.DB) (bool, error) {
	var ok bool
	err := db.Raw("SELECT to_regclass('tax_balance_stale') IS NOT NULL AND to_regclass('tax_balance_stale_cursors') IS NOT NULL AND to_regclass('tax_balance_holds') IS NOT NULL").Scan(&ok).Error
	return ok, err
}

// StaleBaseline starts the read of index changes at the database as it now
// is and clears the count of unnamed changes. Changes before it are the
// caller's to have rebuilt.
func (s *Server) StaleBaseline(chain string, logf func(string, ...any)) error {
	var snap string
	if err := s.db.Raw("SELECT pg_current_snapshot()::text").Scan(&snap).Error; err != nil {
		return err
	}
	trust, err := staleJournalTrust(s.db)
	if err != nil {
		return err
	}
	c := BalanceStaleCursor{Chain: chain, Snapshot: snap, ReadAt: time.Now().UTC(), Meta: trust.Meta}
	if err := s.db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&c).Error; err != nil {
		return err
	}
	logf("balance days: index changes are followed from now on; stored days changed before now are not looked for")
	return nil
}

// lookStale keeps, before the append, where the read of changes that follows
// it stands: the heights of the days stored now, and the snapshot the next
// run reads on from. The append itself reads the blocks of the days it adds,
// so those are not taken for changes. What a run that ended early kept is
// used again. follow is false when there is nothing to read yet.
func (s *Server) lookStale(chain string, logf func(string, ...any)) (follow bool, err error) {
	if ok, err := staleTables(s.db); err != nil || !ok {
		return false, err
	}
	since, err := s.staleSince(chain)
	if err != nil {
		return false, err
	}
	if since == nil {
		return false, s.startStale(chain, logf)
	}
	if since.cur.ReadTo != "" {
		return true, nil
	}
	var snap string
	if err := s.db.Raw("SELECT pg_current_snapshot()::text").Scan(&snap).Error; err != nil {
		return false, err
	}
	return true, s.db.Model(&BalanceStaleCursor{}).Where("chain = ?", chain).
		Updates(map[string]any{"read_to": snap, "read_floor": since.span.floor, "read_settled": since.span.settled, "read_ceil": since.span.ceil}).Error
}

// startStale sets the first start on a chain with stored days.
func (s *Server) startStale(chain string, logf func(string, ...any)) error {
	build, err := s.balanceBuild(chain)
	if err != nil || build == nil || build.ToDay == nil {
		return err
	}
	trust, err := staleJournalTrust(s.db)
	if err != nil {
		return err
	}
	if !trust.Installed {
		logf("balance days: no change journal is installed, so changes to days already stored are not followed")
		return nil
	}
	return s.StaleBaseline(chain, logf)
}

// staleRetryWindow is how long after a failed run began another run is taken
// for the Job's retry of it: just under the hour between two runs.
const staleRetryWindow = 55 * time.Minute

// staleBudget is when the time for rebuilds began: at now, or at the start
// of the failed run this one retries, so retries together take one budget
// and the next day's append is not kept waiting behind them.
func (s *Server) staleBudget(chain string, now time.Time) (time.Time, error) {
	if ok, err := staleTables(s.db); err != nil || !ok {
		return now, err
	}
	var cur BalanceStaleCursor
	if err := s.db.Where("chain = ?", chain).Limit(1).Find(&cur).Error; err != nil {
		return now, err
	}
	if cur.BudgetFrom != nil {
		if d := now.Sub(*cur.BudgetFrom); d >= 0 && d < staleRetryWindow {
			return *cur.BudgetFrom, nil
		}
	}
	return now, s.db.Model(&BalanceStaleCursor{}).Where("chain = ?", chain).Update("budget_from", now.UTC()).Error
}

func (s *Server) staleBudgetDone(chain string) error {
	if ok, err := staleTables(s.db); err != nil || !ok {
		return err
	}
	return s.db.Model(&BalanceStaleCursor{}).Where("chain = ? AND budget_from IS NOT NULL", chain).Update("budget_from", nil).Error
}

// logStale counts the queue and what is held, by cause.
func (s *Server) logStale(chain string, logf func(string, ...any)) {
	if ok, err := staleTables(s.db); err != nil || !ok {
		return
	}
	var rows []struct {
		Held    string
		N, Slow int
	}
	var listed int64
	err := s.db.Raw("SELECT held, count(*) AS n, count(*) FILTER (WHERE tries >= ?) AS slow FROM tax_balance_stale WHERE chain = ? GROUP BY held ORDER BY held", staleTries, chain).Scan(&rows).Error
	if err == nil {
		err = s.db.Model(&BalanceHold{}).Where("chain = ?", chain).Count(&listed).Error
	}
	if err != nil {
		logf("balance days: held accounts could not be counted: %v", err)
		return
	}
	waiting, slow, held := 0, 0, 0
	var why []string
	for _, r := range rows {
		if r.Held == "" {
			waiting, slow = r.N, r.Slow
			continue
		}
		held += r.N
		why = append(why, fmt.Sprintf("%d (%s)", r.N, r.Held))
	}
	line := fmt.Sprintf("balance days: changed history: %d addresses wait their turn (%d after %d or more failed tries), %d held", waiting, slow, staleTries, held)
	if held > 0 {
		line += ": " + strings.Join(why, "; ")
	}
	logf("%s; %d on the permanent hold list", line, listed)
}

// markStale queues every account whose stored days a change since the last
// read may have altered, and moves the cursor to this read, in one
// transaction. Changes no stored day was walked back over are left to the
// append, which reads those heights as they stand when it adds their day.
func (s *Server) markStale(chain, prefix string, logf func(string, ...any)) error {
	if ok, err := staleTables(s.db); err != nil || !ok {
		return err
	}
	since, err := s.staleSince(chain)
	if err != nil {
		return err
	}
	if since == nil {
		return s.startStale(chain, logf)
	}
	cur := since.cur
	start := time.Now()
	found, err := s.staleChanges(chain, prefix, since.ids, cur.Snapshot, since.span)
	if err != nil {
		return err
	}
	if cur.Meta != "" && found.meta != cur.Meta {
		// Off for a while and on again reads as sound at both ends.
		logf("balance days: the change journal's definition changed since the last run, so changes made meanwhile may not all be in it")
		found.unnamed++
	}
	if cur.ReadTo != "" {
		found.snapshot = cur.ReadTo
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	addrs := make([]string, 0, len(found.accounts))
	for a := range found.accounts {
		addrs = append(addrs, a)
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := queueStale(tx, chain, addrs, now); err != nil {
			return err
		}
		if found.unnamed > 0 {
			if err := countUnnamed(tx, chain, found.unnamed, now); err != nil {
				return err
			}
		}
		if err := tx.Model(&BalanceStaleCursor{}).Where("chain = ?", chain).
			Updates(map[string]any{"snapshot": found.snapshot, "read_at": now, "meta": found.meta, "read_to": ""}).Error; err != nil {
			return err
		}
		return tx.Where("chain = ?", chain).Take(&cur).Error
	})
	if err != nil {
		return err
	}
	logf("balance days: %d blocks and %d transactions of stored days changed since the last run, naming %d addresses, read in %s", found.blocks, found.txes, len(addrs), time.Since(start).Round(time.Millisecond))
	if found.rebuilt > 0 {
		logf("balance days: %d of the changed blocks hold events rebuilt from archive balances; accounts only those name are not queued, their loader's own rebuild owns them", found.rebuilt)
	}
	if cur.Unnamed > 0 {
		logf("balance days: WARNING: %d index changes since %s name no block, so the stored days they changed are not known; rebuild those accounts, then clear this with -days-stale-baseline", cur.Unnamed, cur.UnnamedSince.UTC().Format(time.RFC3339))
	}
	return nil
}

// staleBounds is the heights a change must lie at to move a stored day. Each
// stored day is walked back from the newest block of the moment its walk
// began, so a later row up to that block can reach it, not only one up to
// the end of the last day.
func (s *Server) staleBounds(chain string, ids []int64, build BalanceBuild) (staleSpan, error) {
	var out staleSpan
	back, err := backwardBuild(s.db, chain)
	if err != nil {
		return out, err
	}
	first := *build.FromDay
	if build.BuildingFrom != nil && build.BuildingFrom.Before(first) {
		first = *build.BuildingFrom
	}
	if back != nil && back.FromDay.Before(first) {
		first = back.FromDay
	}
	floor, err := s.dayEndBlock(ids, first)
	if err != nil && !errors.Is(err, errBalanceBeforeIndex) {
		return out, fmt.Errorf("end of %s: %w", first.Format(apiDateLayout), err)
	}
	last, err := s.dayEndBlock(ids, *build.ToDay)
	if err != nil {
		return out, fmt.Errorf("end of %s: %w", build.ToDay.Format(apiDateLayout), err)
	}
	out = staleSpan{floor: floor.Height, settled: last.Height, ceil: last.Height}
	if back != nil || build.BuildingTo != nil || build.AppendingTo != nil {
		// It does not build again the accounts it finished, and when each
		// was walked is not recorded.
		out.ceil = math.MaxInt64
		return out, nil
	}
	// Every writer of stored days moves the build's time after its walks.
	next, ok, err := s.firstBlockAt(ids, build.UpdatedAt, last.Height, math.MaxInt64)
	if err != nil {
		return out, fmt.Errorf("last walk: %w", err)
	}
	if ok {
		out.ceil = max(out.ceil, next.Height-1)
	} else {
		out.ceil = math.MaxInt64
	}
	return out, nil
}

// staleSeen selects, by a row's own transaction id, the rows an input
// without a journal gained or had rewritten since a snapshot. A row written
// inside a savepoint carries the savepoint's id, which the snapshot does not
// list as running, so the row is not tested against the snapshot itself: any
// id from the oldest transaction then running on counts, a savepoint's being
// above its transaction's. Some rows the last read had seen are read again.
// A deleted row is not seen; a hole recheck, which deletes, queues for
// itself.
const staleSeen = "CAST(%s.xmin::text AS bigint) >= CAST(@xmin AS bigint)"

// staleSideTables are the inputs of a balance walk, keyed by transaction,
// that the change journal does not cover.
var staleSideTables = []string{FailedTxFee{}.TableName(), FeeGrantUse{}.TableName(), FeePayerMove{}.TableName(), TxInclusion{}.TableName()}

// staleChanges reads what changed since snap at the heights of span, under
// one snapshot of its own.
func (s *Server) staleChanges(chain, prefix string, ids []int64, snap string, span staleSpan) (staleFound, error) {
	out := staleFound{accounts: map[string]bool{}}
	since, err := parsePgSnapshot(snap)
	if err != nil {
		return out, errStaleUnread{"the saved snapshot is unreadable"}
	}
	params := map[string]any{qpSnap: snap, "xmin": strconv.FormatUint(since.xmin, 10), qpIDs: ids, apiChain: chain, "floor": span.floor, "settled": span.settled, "ceil": span.ceil}
	moves, mp := s.feeMovesRel()
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := staleReadable(tx, since, &out); err != nil {
			return err
		}
		if err := staleUnnamed(tx, params, &out); err != nil {
			return err
		}
		var blocks []struct {
			ID  int64
			Xid string
		}
		if err := tx.Raw(`SELECT b.id AS id, l.xid::text AS xid FROM report_evidence_log l JOIN blocks b ON b.id = l.block_id
WHERE l.xid >= CAST(@xmin AS xid8) AND NOT pg_visible_in_snapshot(l.xid, CAST(@snap AS pg_snapshot))
  AND b.chain_id IN @ids AND b.height > @floor
  AND (b.height <= @settled OR (b.height <= @ceil AND l.logged_at > b.time_stamp + interval '`+staleFirstIndex+`'))`, params).Scan(&blocks).Error; err != nil {
			return fmt.Errorf("changed blocks: %w", err)
		}
		blockIDs, xids := map[string]bool{}, map[string]bool{}
		for _, b := range blocks {
			blockIDs[strconv.FormatInt(b.ID, 10)] = true
			xids[b.Xid] = true
		}
		txIDs, err := staleSideTxes(tx, params)
		if err != nil {
			return err
		}
		// A transaction the chain included twice counts at the copy that
		// took effect, which can lie in the span while its row does not.
		var moved []struct {
			ID  int64
			Xid string
		}
		if err := tx.Raw(`SELECT DISTINCT i.tx_id AS id, l.xid::text AS xid FROM report_evidence_log l JOIN txes x ON x.block_id = l.block_id
JOIN tax_tx_inclusions i ON i.tx_id = x.id AND i.effective
WHERE l.xid >= CAST(@xmin AS xid8) AND NOT pg_visible_in_snapshot(l.xid, CAST(@snap AS pg_snapshot))
  AND i.chain = @chain AND i.height > @floor AND i.height <= @settled`, params).Scan(&moved).Error; err != nil {
			return fmt.Errorf("changed transactions included elsewhere: %w", err)
		}
		for _, m := range moved {
			txIDs[strconv.FormatInt(m.ID, 10)] = true
			xids[m.Xid] = true
		}
		var direct []string
		if err := tx.Raw(`SELECT DISTINCT a.address FROM tax_index_hole_addresses a
WHERE a.chain = @chain AND a.height > @floor AND a.height <= @ceil AND (`+fmt.Sprintf(staleSeen, "a")+`
  OR EXISTS (SELECT 1 FROM tax_index_hole_clearances c WHERE c.chain = a.chain AND c.height = a.height AND `+fmt.Sprintf(staleSeen, "c")+`))`, params).Scan(&direct).Error; err != nil {
			return fmt.Errorf("changed index holes: %w", err)
		}
		// The addresses a change took off a row are only in the journal's
		// links, under the change's own transaction id.
		if len(xids) > 0 {
			var links []string
			if err := tx.Raw(`SELECT DISTINCT address FROM report_evidence_link WHERE address IS NOT NULL AND xid = ANY(CAST(@xids AS xid8[]))`,
				map[string]any{"xids": pgArray(xids)}).Scan(&links).Error; err != nil {
				return fmt.Errorf("changed addresses: %w", err)
			}
			direct = append(direct, links...)
		}
		out.blocks, out.txes = len(blockIDs), len(txIDs)
		add := func(vs []string) {
			for _, v := range vs {
				if a, ok := accountOf(prefix, v); ok {
					out.accounts[a] = true
				}
			}
		}
		add(direct)
		rebuilt, err := rebuiltBlocks(tx, chain)
		if err != nil {
			return err
		}
		for id := range rebuilt {
			if !blockIDs[strconv.FormatInt(id, 10)] {
				delete(rebuilt, id)
			}
		}
		out.rebuilt = len(rebuilt)
		return s.staleNames(tx, prefix, moves, mp, blockIDs, txIDs, rebuilt, add)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return out, err
}

// staleReadable refuses a read that could miss a change, and keeps the
// snapshot this read runs under.
func staleReadable(tx *gorm.DB, since pgSnapshot, out *staleFound) error {
	trust, err := staleJournalTrust(tx)
	if err != nil {
		return fmt.Errorf("change journal: %w", err)
	}
	if !trust.Installed {
		return errStaleUnread{"the change journal is gone"}
	}
	if !trust.ok() {
		return errStaleUnread{"the change journal cannot be trusted"}
	}
	var at struct {
		Snapshot, Install, Below string
	}
	if err := tx.Raw(`SELECT pg_current_snapshot()::text AS snapshot,
  (SELECT install_xid::text FROM report_evidence_state) AS install, (SELECT below::text FROM report_evidence_pruned) AS below`).Scan(&at).Error; err != nil {
		return fmt.Errorf("change journal: %w", err)
	}
	now, err := parsePgSnapshot(at.Snapshot)
	if err != nil {
		return err
	}
	install, err := strconv.ParseUint(at.Install, 10, 64)
	if err != nil {
		return fmt.Errorf("change journal install: %w", err)
	}
	below, err := strconv.ParseUint(at.Below, 10, 64)
	if err != nil {
		return fmt.Errorf("change journal horizon: %w", err)
	}
	switch {
	case since.xmax > now.xmax:
		return errStaleUnread{"the database is older than the last run, as after a restore"}
	case since.xmin < install:
		return errStaleUnread{"the change journal was installed after the last run"}
	case since.xmin < below:
		return errStaleUnread{"the change journal was trimmed past the last run"}
	case now.xmax >= 1<<32:
		// A row carries the low half of its transaction id.
		return errStaleUnread{"transaction ids wrapped, so rows of the inputs without a journal cannot be dated"}
	}
	out.snapshot, out.meta = at.Snapshot, trust.Meta
	return nil
}

// staleUnnamed counts the changes that cannot be tied to an account: a
// journal mark with no block, from a transaction that names none (a bulk
// writer that does not name its blocks, a truncate, an edit of a lookup
// table), a block since removed, and a hole whose addresses are unknown that
// was recorded or cleared.
func staleUnnamed(tx *gorm.DB, params map[string]any, out *staleFound) error {
	if err := tx.Raw(`SELECT
 (SELECT count(DISTINCT l.xid) FROM report_evidence_log l LEFT JOIN blocks b ON b.id = l.block_id
   WHERE l.xid >= CAST(@xmin AS xid8) AND NOT pg_visible_in_snapshot(l.xid, CAST(@snap AS pg_snapshot)) AND b.id IS NULL
   AND (l.block_id IS NOT NULL OR NOT EXISTS (SELECT 1 FROM report_evidence_log n WHERE n.xid = l.xid AND n.block_id IS NOT NULL)))
+ (SELECT count(*) FROM tax_index_holes h WHERE h.chain = @chain AND h.height > @floor AND h.height <= @ceil AND NOT h.addresses_known
   AND (`+fmt.Sprintf(staleSeen, "h")+` OR EXISTS (SELECT 1 FROM tax_index_hole_clearances c
     WHERE c.chain = h.chain AND c.height = h.height AND `+fmt.Sprintf(staleSeen, "c")+`)))`, params).Scan(&out.unnamed).Error; err != nil {
		return fmt.Errorf("unnamed changes: %w", err)
	}
	return nil
}

// staleSideTxes is the transactions, with an inclusion or their own block at
// a height above floor up to ceil, whose row in an input without a journal
// changed.
func staleSideTxes(tx *gorm.DB, params map[string]any) (map[string]bool, error) {
	changed := map[string]bool{}
	for _, t := range staleSideTables {
		var exists bool
		if err := tx.Raw("SELECT to_regclass(?) IS NOT NULL", t).Scan(&exists).Error; err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		var got []int64
		if err := tx.Raw("SELECT r.tx_id FROM "+t+" r WHERE "+fmt.Sprintf(staleSeen, "r")+" LIMIT "+strconv.Itoa(staleSideRows+1), params).Scan(&got).Error; err != nil {
			return nil, fmt.Errorf("changes of %s: %w", t, err)
		}
		if len(got) > staleSideRows {
			return nil, errStaleUnread{fmt.Sprintf("more than %d rows of %s were rewritten", staleSideRows, t)}
		}
		for _, id := range got {
			changed[strconv.FormatInt(id, 10)] = true
		}
	}
	if len(changed) == 0 {
		return changed, nil
	}
	if err := staleLookups(tx); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, part := range staleParts(changed) {
		var in []int64
		if err := tx.Raw(`SELECT x.id FROM unnest(CAST(@tx_ids AS bigint[])) k(id) JOIN txes x ON x.id = k.id JOIN blocks b ON b.id = x.block_id
WHERE b.chain_id IN @ids AND b.height > @floor AND b.height <= @ceil
UNION SELECT i.tx_id FROM tax_tx_inclusions i WHERE i.chain = @chain AND i.height > @floor AND i.height <= @ceil AND i.tx_id = ANY(CAST(@tx_ids AS bigint[]))`,
			withParams(params, map[string]any{qpTxIDs: part})).Scan(&in).Error; err != nil {
			return nil, fmt.Errorf("heights of changed transactions: %w", err)
		}
		for _, id := range in {
			out[strconv.FormatInt(id, 10)] = true
		}
	}
	return out, nil
}

// staleLookups keeps the rest of a transaction's reads on their indexes:
// left to itself the planner scans whole event tables for a few blocks.
func staleLookups(tx *gorm.DB) error {
	return tx.Exec("SET LOCAL enable_seqscan = off; SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off").Error
}

// rebuiltBlocks is the chain's blocks whose events may include rebuilt ones,
// by row id.
func rebuiltBlocks(tx *gorm.DB, chain string) (map[int64]tax.ReconstructedBlock, error) {
	out := map[int64]tax.ReconstructedBlock{}
	for _, b := range tax.ReconstructedBlocks {
		if !slices.Contains(chainIDs(chain), b.ChainID) {
			continue
		}
		var ids []int64
		if err := tx.Raw("SELECT b.id FROM blocks b JOIN chains c ON c.id = b.chain_id WHERE c.chain_id = ? AND b.height = ?", b.ChainID, b.Height).Scan(&ids).Error; err != nil {
			return nil, fmt.Errorf("rebuilt blocks: %w", err)
		}
		for _, id := range ids {
			out[id] = b
		}
	}
	return out, nil
}

// staleNames gives add every address the changed blocks and transactions
// name, by the rules the append names the accounts of its own days with. Of a
// block in rebuilt it reads only the events the chain returned: the others
// name every account an upgrade paid, so one late row of that block would
// queue them all, and loading them has its own rebuild and holds.
func (s *Server) staleNames(tx *gorm.DB, prefix, moves string, mp map[string]any, blocks, txes map[string]bool, rebuilt map[int64]tax.ReconstructedBlock, add func([]string)) error {
	if len(blocks)+len(txes) == 0 {
		return nil
	}
	if err := staleLookups(tx); err != nil {
		return err
	}
	rel, rp := s.effectiveRel()
	whole := map[string]bool{}
	for b := range blocks {
		whole[b] = true
	}
	for id, b := range rebuilt {
		delete(whole, strconv.FormatInt(id, 10))
		var named []string
		if err := tx.Raw(`SELECT DISTINCT a.value FROM block_events be JOIN block_event_attributes a ON a.block_event_id = be.id
WHERE be.block_id = ? AND NOT (be.lifecycle_position = ? AND be.index >= ?) AND a.value LIKE ?`, id, models.BeginBlockEvent, b.Emitted, prefix+"%").Scan(&named).Error; err != nil {
			return fmt.Errorf("addresses of a rebuilt block: %w", err)
		}
		add(named)
	}
	for _, part := range staleParts(blocks) {
		p := withParams(rp, map[string]any{"block_ids": part})
		var in []int64
		if err := tx.Raw(`SELECT x.id FROM unnest(CAST(@block_ids AS bigint[])) k(id) JOIN txes x ON x.block_id = k.id
UNION SELECT p.tx_id FROM `+rel+` p WHERE p.block_id = ANY(CAST(@block_ids AS bigint[]))`, p).Scan(&in).Error; err != nil {
			return fmt.Errorf("transactions of changed blocks: %w", err)
		}
		for _, id := range in {
			txes[strconv.FormatInt(id, 10)] = true
		}
	}
	for _, part := range staleParts(whole) {
		p := map[string]any{"block_ids": part, qpPattern: prefix + "%"}
		var named []string
		if err := tx.Raw(`SELECT DISTINCT a.value FROM unnest(CAST(@block_ids AS bigint[])) k(id) JOIN block_events be ON be.block_id = k.id
JOIN block_event_attributes a ON a.block_event_id = be.id WHERE a.value LIKE @pattern`, p).Scan(&named).Error; err != nil {
			return fmt.Errorf("addresses of changed blocks: %w", err)
		}
		add(named)
	}
	const from = " FROM unnest(CAST(@tx_ids AS bigint[])) k(id) "
	for _, part := range staleParts(txes) {
		p := withParams(rp, mp, map[string]any{qpTxIDs: part, qpPattern: prefix + "%"})
		for _, q := range []string{
			`SELECT DISTINCT a.value` + from + `JOIN messages m ON m.tx_id = k.id JOIN message_events me ON me.message_id = m.id
JOIN message_event_attributes a ON a.message_event_id = me.id WHERE a.value LIKE @pattern`,
			`SELECT DISTINCT ad.address` + from + `JOIN fees f ON f.tx_id = k.id JOIN addresses ad ON ad.id = f.payer_address_id`,
			`SELECT DISTINCT ad.address` + from + `JOIN ` + moves + ` mv ON mv.tx_id = k.id JOIN addresses ad ON ad.id IN (mv.payer_id, mv.indexed_payer_id)`,
			`SELECT DISTINCT g.granter` + from + `JOIN tax_fee_grants g ON g.tx_id = k.id`,
			`SELECT DISTINCT p.granter` + from + `JOIN ` + rel + ` p ON p.tx_id = k.id WHERE p.granter <> ''`,
		} {
			var named []string
			if err := tx.Raw(q, p).Scan(&named).Error; err != nil {
				return fmt.Errorf("addresses of changed transactions: %w", err)
			}
			add(named)
		}
	}
	return nil
}

// pgArray is a set of numbers as one Postgres array literal.
func pgArray(set map[string]bool) string {
	list := make([]string, 0, len(set))
	for v := range set {
		list = append(list, v)
	}
	return "{" + strings.Join(list, ",") + "}"
}

// staleParts is a set of ids as array literals of at most staleBatch each.
func staleParts(set map[string]bool) []string {
	var out []string
	part := make([]string, 0, staleBatch)
	flush := func() {
		if len(part) > 0 {
			out = append(out, "{"+strings.Join(part, ",")+"}")
			part = part[:0]
		}
	}
	for v := range set {
		if part = append(part, v); len(part) == staleBatch {
			flush()
		}
	}
	flush()
	return out
}

// emptyHoldings reports whether a stored day is exact and holds nothing.
func emptyHoldings(r BalanceDay) (bool, error) {
	if r.Status != "" {
		return false, nil
	}
	var st storedHoldings
	if err := json.Unmarshal([]byte(r.Holdings), &st); err != nil {
		return false, fmt.Errorf("stored holdings: %w", err)
	}
	return len(st.Liquid)+len(st.Delegations)+len(st.Unbonding)+len(st.DelegationError)+len(st.UnbondingError) == 0, nil
}

// staleUnread reports whether err is a lost stretch of index changes.
func staleUnread(err error) bool {
	var e errStaleUnread
	return errors.As(err, &e)
}
