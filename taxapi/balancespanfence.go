package taxapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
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
// with a pending correction are refused. Each fenced day's supply rollup is
// corrected in place in the same transaction: the listed wallets' rows in
// force are taken off and the fence rows put on, by the same per-wallet
// changes the daily append adds, so no backfill of the whole table is
// needed. A day with no rollup row is left without one. Like a rebuild,
// before receives the rows replaced, after the fence rows and rollback a
// script that restores them, and expect pins both digests before anything
// is stored; rollup receives each corrected rollup day, before and after.
func (s *Server) FenceBalanceSpanFor(chain, prefix string, ids []int64, listed []string, from, to time.Time, write bool, before, after, rollback, rollup io.Writer, expect RebuildExpect) (BalanceRebuild, error) {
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
	consensus, err := s.mainnetConsensus(chain)
	if err != nil {
		return out, err
	}
	sha := consensusDigest(consensus)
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
		stored, adjusted, missing, err := spanFenceRollup(tx, chain, addrs, start, end, consensus, sha, old, rows, rollup)
		if err != nil {
			return err
		}
		if err := writeSpanFenceRollback(rollback, chain, addrs, start, end, spanFenceReason(next), old, stored, adjusted); err != nil {
			return err
		}
		out.RollupDays, out.RollupMissing = len(adjusted), missing
		for _, w := range []io.Writer{before, after, rollback, rollup} {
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
		if err := storeSupplyRows(tx, adjusted); err != nil {
			return fmt.Errorf("supply rollup: %w", err)
		}
		// A backfill that started before the fence stores nothing.
		if exists, err := supplyRollupTables(tx); err != nil {
			return err
		} else if exists {
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&BalanceSupplyFence{Chain: chain, ChangedAt: time.Now().UTC()}).Error; err != nil {
				return err
			}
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
// fence replaced. It holds the build row as the fence did and refuses to run
// once the fence rows are not exactly what the fence stored (a later rebuild
// or invalidation owns those days then). It puts back the supply rollup days
// the fence corrected when each is still what the fence stored, and drops
// the fenced days' rollup otherwise, so no rollup built over the fence
// outlives it. It moves the supply fence and the build on.
func writeSpanFenceRollback(w io.Writer, chain string, addrs []string, from, to time.Time, reason string, rows []BalanceDay, stored, adjusted []BalanceSupplyDay) error {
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
	values := func(days []BalanceSupplyDay) string {
		v := make([]string, len(days))
		for i, r := range days {
			v[i] = fmt.Sprintf("(DATE %s, %d, %s::jsonb, %s::jsonb, %s::numeric, %s::numeric, %s::numeric, %s::numeric)", q(r.Day.UTC().Format(apiDateLayout)), r.Wallets, q(r.Statuses), q(r.Liquid), q(r.Delegated), q(r.DelegationError), q(r.Unbonding), q(r.UnbondingError))
		}
		return strings.Join(v, ",\n")
	}
	const cols = "v(day, wallets, statuses, liquid, delegated, delegation_error, unbonding, unbonding_error)"
	same := "s.chain = %s AND s.day = v.day AND s.wallets = v.wallets AND s.statuses::jsonb = v.statuses AND s.liquid::jsonb = v.liquid AND s.delegated::numeric = v.delegated AND s.delegation_error::numeric = v.delegation_error AND s.unbonding::numeric = v.unbonding AND s.unbonding_error::numeric = v.unbonding_error"
	fmt.Fprintf(&b, "DO $fence$ BEGIN IF to_regclass('tax_balance_supply_days') IS NOT NULL AND to_regclass('tax_balance_supply_fences') IS NOT NULL THEN\n")
	if len(adjusted) > 0 {
		fmt.Fprintf(&b, "IF (SELECT count(*) FROM tax_balance_supply_days s JOIN (VALUES\n%s) %s ON "+same+") = %d AND (SELECT count(*) FROM tax_balance_supply_days WHERE chain = %s AND day BETWEEN %s AND %s) = %d THEN\n", values(adjusted), cols, c, len(adjusted), c, f, t, len(adjusted))
		fmt.Fprintf(&b, "UPDATE tax_balance_supply_days s SET wallets = v.wallets, statuses = v.statuses, liquid = v.liquid, delegated = v.delegated, delegation_error = v.delegation_error, unbonding = v.unbonding, unbonding_error = v.unbonding_error, computed_at = now() FROM (VALUES\n%s) %s WHERE s.chain = %s AND s.day = v.day;\n", values(stored), cols, c)
		b.WriteString("ELSE\n")
	}
	fmt.Fprintf(&b, "DELETE FROM tax_balance_supply_days WHERE chain = %s AND day BETWEEN %s AND %s;\n", c, f, t)
	if len(adjusted) > 0 {
		b.WriteString("END IF;\n")
	}
	fmt.Fprintf(&b, "INSERT INTO tax_balance_supply_fences (chain, changed_at) VALUES (%s, now()) ON CONFLICT (chain) DO UPDATE SET changed_at = EXCLUDED.changed_at;\nEND IF; END $fence$;\n", c)
	fmt.Fprintf(&b, "UPDATE tax_balance_builds SET updated_at = now() WHERE chain = %s;\n", c)
	b.WriteString("COMMIT;\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// spanFenceRollup is each stored rollup day from start to end corrected for
// the fence: the change the old rows of the listed wallets made taken off,
// the change the fence rows make put on, both from the row in force before
// start. It returns the stored days, the corrected ones and how many days
// had no rollup row, and writes one line per corrected day to w. A day classified with other
// consensus accounts is refused, since the wallets' classes may differ.
func spanFenceRollup(tx *gorm.DB, chain string, addrs []string, start, end time.Time, consensus map[string]bool, sha string, old, fence []BalanceDay, w io.Writer) (stored, out []BalanceSupplyDay, missing int, err error) {
	exists, err := supplyRollupTables(tx)
	if err != nil || !exists {
		return nil, nil, 0, err
	}
	prior, _, err := walletsInForce(tx, chain, addrs, start, end)
	if err != nil {
		return nil, nil, 0, err
	}
	oldBy := map[string][]BalanceDay{}
	for _, r := range old {
		oldBy[r.Address] = append(oldBy[r.Address], r)
	}
	gone, put := map[string]*supplyTotals{}, map[string]*supplyTotals{}
	for _, f := range fence {
		a := f.Address
		if err := supplyDeltas(chain, consensus[a], prior[a], oldBy[a], gone); err != nil {
			return nil, nil, 0, err
		}
		if err := supplyDeltas(chain, consensus[a], prior[a], []BalanceDay{f}, put); err != nil {
			return nil, nil, 0, err
		}
	}
	var all []BalanceSupplyDay
	if err := tx.Where("chain = ? AND day BETWEEN ? AND ?", chain, start.Format(apiDateLayout), end.Format(apiDateLayout)).Order("day").Find(&all).Error; err != nil {
		return nil, nil, 0, err
	}
	byDay := make(map[string]BalanceSupplyDay, len(all))
	for _, r := range all {
		if r.ConsensusSHA != sha {
			return nil, nil, 0, fmt.Errorf("the supply rollup of %s was classified with other consensus accounts; refill it with a backfill", r.Day.Format(apiDateLayout))
		}
		byDay[r.Day.UTC().Format(apiDateLayout)] = r
	}
	change := newSupplyTotals()
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		k := d.Format(apiDateLayout)
		if dt := put[k]; dt != nil {
			change.plus(dt)
		}
		if dt := gone[k]; dt != nil {
			change.plus(dt.negated())
		}
		r, ok := byDay[k]
		if !ok {
			missing++
			continue
		}
		t, err := totalsOf(r)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("supply rollup %s: %w", k, err)
		}
		t.plus(change)
		nr, err := t.row(chain, d, r.ConsensusSHA)
		if err != nil {
			return nil, nil, 0, err
		}
		line, err := json.Marshal(struct {
			Day    string              `json:"day"`
			Before spanFenceRollupLine `json:"before"`
			After  spanFenceRollupLine `json:"after"`
		}{k, rollupLine(r), rollupLine(nr)})
		if err != nil {
			return nil, nil, 0, err
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			return nil, nil, 0, err
		}
		stored, out = append(stored, r), append(out, nr)
	}
	return stored, out, missing, nil
}

// spanFenceRollupLine is a rollup day's totals, without the time it was
// computed.
type spanFenceRollupLine struct {
	Wallets         int64           `json:"wallets"`
	Statuses        json.RawMessage `json:"statuses"`
	Liquid          json.RawMessage `json:"liquid"`
	Delegated       string          `json:"delegated"`
	DelegationError string          `json:"delegation_error"`
	Unbonding       string          `json:"unbonding"`
	UnbondingError  string          `json:"unbonding_error"`
}

func rollupLine(r BalanceSupplyDay) spanFenceRollupLine {
	return spanFenceRollupLine{r.Wallets, json.RawMessage(r.Statuses), json.RawMessage(r.Liquid), r.Delegated, r.DelegationError, r.Unbonding, r.UnbondingError}
}

// negated is t with every count and amount of the opposite sign.
func (t *supplyTotals) negated() *supplyTotals {
	n := newSupplyTotals()
	n.wallets = -t.wallets
	for k, v := range t.statuses {
		n.statuses[k] = -v
	}
	for k, v := range t.liquid {
		n.liquid[k] = new(big.Int).Neg(v)
	}
	n.delegated.Neg(t.delegated)
	n.delErr.Neg(t.delErr)
	n.unbonding.Neg(t.unbonding)
	n.unbErr.Neg(t.unbErr)
	return n
}
