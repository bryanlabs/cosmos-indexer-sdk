package taxapi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// spanFenceLock is the row lock a bounded fence takes on the build row.
const spanFenceLock = "UPDATE"

// spanFenceReason is the reason a bounded fence stores on its row.
func spanFenceReason(next time.Time) string {
	return "the indexed history does not reconcile with chain state before " + next.Format(apiDateLayout) + "; stored balances from that day on are kept"
}

// FenceBalanceSpanFor marks the listed wallets incomplete over the days from
// through to only, and keeps every stored row after to. It is for wallets
// whose later days are anchored to chain state and proven, while their
// earlier stored days are not: a rebuild walks back from the tip and so
// replaces the whole suffix, and an invalidation fences it all. Each wallet
// must already have a stored row on the day after to, so the days that follow
// keep their own values rather than the fence. Deferred wallets and wallets
// with a pending correction are refused. The fenced days' supply rollup is
// dropped in the same transaction. Like a rebuild, before receives the rows
// replaced, after the fence rows and rollback a script that restores them,
// and expect pins both digests before anything is stored.
func (s *Server) FenceBalanceSpanFor(chain, prefix string, ids []int64, listed []string, from, to time.Time, write bool, before, after, rollback io.Writer, expect RebuildExpect) (BalanceRebuild, error) {
	var out BalanceRebuild
	addrs, err := s.resolveBalanceAddresses(chain, prefix, ids, listed, false)
	if err != nil {
		return out, err
	}
	if write && (expect.Before == "" || expect.After == "") {
		return out, errors.New("a bounded fence stores nothing without both expect digests")
	}
	// The fence row's height is read ahead of the transaction, on its own
	// connection; the transaction checks the span still starts there.
	pre, err := s.balanceBuild(chain)
	if err != nil {
		return out, err
	}
	if pre == nil {
		return out, errors.New("no balance build has finished yet")
	}
	first, err := balanceRebuildStart(*pre, from)
	if err != nil {
		return out, err
	}
	chainIDs, err := s.chainRowIDs(chain)
	if err != nil {
		return out, err
	}
	ht, err := s.dayEndBlock(chainIDs, first)
	if err != nil {
		return out, fmt.Errorf("end of %s: %w", first.Format(apiDateLayout), err)
	}
	fence := func(tx *gorm.DB) error {
		var b BalanceBuild
		q := buildFields(tx).Where("chain = ?", chain)
		if write {
			q = q.Clauses(clause.Locking{Strength: spanFenceLock})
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
		end := to.UTC().Truncate(24 * time.Hour)
		if end.Before(start) {
			return errors.New("the fence ends before it starts")
		}
		if !end.Before(*b.ToDay) {
			return errors.New("a bounded fence must end before the stored span does; fence the suffix with an invalidation instead")
		}
		next := end.AddDate(0, 0, 1)
		var pending int64
		if err := tx.Model(&BalanceDay{}).Where("chain = ? AND address IN ? AND status = ?", chain, addrs, balanceReindexPending).Count(&pending).Error; err != nil {
			return err
		}
		if pending > 0 {
			return errors.New("a listed wallet has a pending correction; rebuild it first")
		}
		var deferred int64
		if err := tx.Model(&BalanceDeferred{}).Where("chain = ? AND address IN ?", chain, addrs).Count(&deferred).Error; err != nil {
			return err
		}
		if deferred > 0 {
			return errors.New("a listed wallet is deferred; its deferred build would publish over the fence")
		}
		var kept int64
		if err := tx.Model(&BalanceDay{}).Where("chain = ? AND address IN ? AND day = ?", chain, addrs, next.Format(apiDateLayout)).Count(&kept).Error; err != nil {
			return err
		}
		if kept != int64(len(addrs)) {
			return fmt.Errorf("%d of %d listed wallets have a stored row on %s; the fence would carry into the days after it", kept, len(addrs), next.Format(apiDateLayout))
		}
		if !start.Equal(first) {
			return errors.New("the stored span changed while the fence was prepared")
		}
		out.From, out.To, out.Addresses = start, end, len(addrs)
		var old []BalanceDay
		if err := tx.Where("chain = ? AND address IN ? AND day BETWEEN ? AND ?", chain, addrs, start.Format(apiDateLayout), end.Format(apiDateLayout)).Order("address, day").Find(&old).Error; err != nil {
			return err
		}
		rows := make([]BalanceDay, len(addrs))
		for i, a := range addrs {
			rows[i] = BalanceDay{Chain: chain, Address: a, Day: start, Height: ht.Height, Status: balanceIncompleteS, Reason: spanFenceReason(next), Holdings: "{}"}
		}
		out.Before, out.After = len(old), len(rows)
		var beforeBuf, afterBuf bytes.Buffer
		if err := writeDayLines(&beforeBuf, old); err != nil {
			return err
		}
		if err := writeDayLines(&afterBuf, rows); err != nil {
			return err
		}
		if _, err := before.Write(beforeBuf.Bytes()); err != nil {
			return err
		}
		if _, err := after.Write(afterBuf.Bytes()); err != nil {
			return err
		}
		if err := writeSpanFenceRollback(rollback, chain, addrs, start, end, spanFenceReason(next), old); err != nil {
			return err
		}
		for _, w := range []io.Writer{before, after, rollback} {
			if f, ok := w.(interface{ Sync() error }); ok {
				if err := f.Sync(); err != nil {
					return err
				}
			}
		}
		if err := expect.check(beforeBuf.Bytes(), afterBuf.Bytes()); err != nil {
			return err
		}
		if !write {
			return nil
		}
		if err := tx.Where("chain = ? AND address IN ? AND day BETWEEN ? AND ?", chain, addrs, start.Format(apiDateLayout), end.Format(apiDateLayout)).Delete(&BalanceDay{}).Error; err != nil {
			return err
		}
		if err := tx.CreateInBatches(rows, 1000).Error; err != nil {
			return err
		}
		if err := fenceSupplyRollupDays(tx, chain, start, end); err != nil {
			return err
		}
		// A rebuild prepared before this fence must not publish old rows.
		return tx.Model(&BalanceBuild{}).Where("chain = ?", chain).Update("updated_at", time.Now().UTC()).Error
	}
	if write {
		err = s.db.Transaction(fence)
	} else {
		err = fence(s.db)
	}
	out.Written = write && err == nil
	return out, err
}

// writeSpanFenceRollback writes a script that restores the rows a bounded
// fence replaced. It holds the build row as the fence did, refuses to run
// once the fence rows are not exactly what the fence stored (a later rebuild
// or invalidation owns those days then), drops the restored days' supply
// rollup and moves the build on, so no rollup or prepared rebuild built over
// the fence outlives it.
func writeSpanFenceRollback(w io.Writer, chain string, addrs []string, from, to time.Time, reason string, rows []BalanceDay) error {
	var restore strings.Builder
	if err := writeRollback(&restore, chain, addrs, from, to, rows); err != nil {
		return err
	}
	body := strings.TrimSuffix(strings.TrimPrefix(restore.String(), "BEGIN;\n"), "COMMIT;\n")
	q := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
	list := make([]string, len(addrs))
	for i, a := range addrs {
		list[i] = q(a)
	}
	in := strings.Join(list, ",")
	c, f, t := q(chain), q(from.Format(apiDateLayout)), q(to.Format(apiDateLayout))
	var b strings.Builder
	b.WriteString("BEGIN;\n")
	fmt.Fprintf(&b, "SELECT 1 FROM tax_balance_builds WHERE chain = %s FOR UPDATE;\n", c)
	fmt.Fprintf(&b, "DO $fence$ BEGIN IF (SELECT count(*) FROM tax_balance_days WHERE chain = %s AND address IN (%s) AND day BETWEEN %s AND %s) <> %d "+
		"OR EXISTS (SELECT 1 FROM tax_balance_days WHERE chain = %s AND address IN (%s) AND day BETWEEN %s AND %s AND (day <> %s OR status <> %s OR reason <> %s)) "+
		"OR EXISTS (SELECT 1 FROM tax_balance_days WHERE chain = %s AND address IN (%s) AND status = %s) "+
		"THEN RAISE EXCEPTION 'the fenced days changed after this rollback was written; it restores nothing'; END IF; END $fence$;\n",
		c, in, f, t, len(addrs), c, in, f, t, f, q(balanceIncompleteS), q(reason), c, in, q(balanceReindexPending))
	b.WriteString(body)
	fmt.Fprintf(&b, "DO $fence$ BEGIN IF to_regclass('tax_balance_supply_days') IS NOT NULL AND to_regclass('tax_balance_supply_fences') IS NOT NULL THEN "+
		"DELETE FROM tax_balance_supply_days WHERE chain = %s AND day BETWEEN %s AND %s; "+
		"INSERT INTO tax_balance_supply_fences (chain, changed_at) VALUES (%s, now()) ON CONFLICT (chain) DO UPDATE SET changed_at = EXCLUDED.changed_at; "+
		"END IF; END $fence$;\n", c, f, t, c)
	fmt.Fprintf(&b, "UPDATE tax_balance_builds SET updated_at = now() WHERE chain = %s;\n", c)
	b.WriteString("COMMIT;\n")
	_, err := io.WriteString(w, b.String())
	return err
}
