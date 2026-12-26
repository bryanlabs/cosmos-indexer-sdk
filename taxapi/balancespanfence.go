package taxapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// spanFenceLock is the row lock a bounded fence takes on the build row.
const spanFenceLock = "UPDATE"

// spanFenceReason is the reason a bounded fence stores on its row.
func spanFenceReason(next time.Time) string {
	return spanFenceReasonPrefix + next.Format(apiDateLayout) + "; stored balances from that day on are kept"
}

// spanFenceReasonPrefix opens the reason of every bounded fence row.
const spanFenceReasonPrefix = "the indexed history does not reconcile with chain state before "

// spanFenced reports whether row is a bounded fence's. Its days are served
// incomplete as stored, never walked back live: the walk reads the same
// indexed history the fence found does not reconcile, and from the tip it
// can pass the days the fence covers without noticing.
func spanFenced(row BalanceDay) bool {
	return row.Status == balanceIncompleteS && strings.HasPrefix(row.Reason, spanFenceReasonPrefix)
}

// FenceBalanceSpanFor marks the listed wallets incomplete over the days from
// through to only, and keeps every stored row after to. It is for wallets
// whose later days are anchored to chain state and proven, while their
// earlier stored days are not: a rebuild walks back from the tip and so
// replaces the whole suffix, and an invalidation fences it all. Each wallet
// must have a stored row on the day after to, so the days that follow keep
// their own values rather than the fence. With carry set, a wallet without
// one gets it: the row in force on to is copied to the day after, which
// changes no later day's answer; after ends with those copies and rollback
// takes them out again. Deferred wallets and wallets
// with a pending correction are refused. Each fenced day's supply rollup is
// corrected in place in the same transaction: the listed wallets' rows in
// force are taken off and the fence rows put on, by the same per-wallet
// changes the daily append adds, so no backfill of the whole table is
// needed. A day with no rollup row is left without one. Like a rebuild,
// before receives the rows replaced, after the fence rows and rollback a
// script that restores them, and expect pins both digests before anything
// is stored; rollup receives each corrected rollup day, before and after.
func (s *Server) FenceBalanceSpanFor(chain, prefix string, ids []int64, listed []string, from, to time.Time, carry, write bool, before, after, rollback, rollup io.Writer, expect RebuildExpect) (BalanceRebuild, error) {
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
	var nextEnd heightTime
	if carry {
		next := to.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
		if nextEnd, err = s.dayEndBlock(chainIDs, next); err != nil {
			return out, fmt.Errorf("end of %s: %w", next.Format(apiDateLayout), err)
		}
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
		var kept []string
		if err := tx.Model(&BalanceDay{}).Where("chain = ? AND address IN ? AND day = ?", chain, addrs, next.Format(apiDateLayout)).Pluck("address", &kept).Error; err != nil {
			return err
		}
		if len(kept) != len(addrs) && !carry {
			return fmt.Errorf("%d of %d listed wallets have a stored row on %s; the fence would carry into the days after it", len(kept), len(addrs), next.Format(apiDateLayout))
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
		carried, err := carriedRows(addrs, kept, old, next, nextEnd.Height)
		if err != nil {
			return err
		}
		out.Before, out.After, out.Carried = len(old), len(rows)+len(carried), len(carried)
		var beforeBuf, afterBuf bytes.Buffer
		if err := writeDayLines(&beforeBuf, old); err != nil {
			return err
		}
		if err := writeDayLines(&afterBuf, append(rows[:len(rows):len(rows)], carried...)); err != nil {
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
		if err := writeSpanFenceRollback(rollback, chain, addrs, start, end, spanFenceReason(next), old, carried, stored, adjusted); err != nil {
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
		if len(carried) > 0 {
			if err := tx.CreateInBatches(carried, 1000).Error; err != nil {
				return err
			}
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

// carriedRows is, for each wallet of addrs without a stored row on next, a
// copy on next of its row in force on the day before, the last of its rows in
// old. old is ordered by address and day and starts at the span's first day,
// so a wallet with no row in it has none in force and is refused.
func carriedRows(addrs, kept []string, old []BalanceDay, next time.Time, height int64) ([]BalanceDay, error) {
	have := make(map[string]bool, len(kept))
	for _, a := range kept {
		have[a] = true
	}
	last := make(map[string]BalanceDay, len(addrs))
	for _, r := range old {
		last[r.Address] = r
	}
	var out []BalanceDay
	for _, a := range addrs {
		if have[a] {
			continue
		}
		r, ok := last[a]
		if !ok {
			return nil, fmt.Errorf("a listed wallet has no stored row to carry to %s", next.Format(apiDateLayout))
		}
		r.Day, r.Height = next, height
		out = append(out, r)
	}
	return out, nil
}

// writeSpanFenceRollback writes a script that restores the rows a bounded
// fence replaced. It holds the build row as the fence did and refuses to run
// once the fence rows are not exactly what the fence stored (a later rebuild
// or invalidation owns those days then), nor once a row the fence carried to
// the day after is not as stored; it deletes those rows. It puts back the supply rollup days
// the fence corrected when each is still what the fence stored, and drops
// the fenced days' rollup otherwise, so no rollup built over the fence
// outlives it. It moves the supply fence and the build on.
func writeSpanFenceRollback(w io.Writer, chain string, addrs []string, from, to time.Time, reason string, rows, carried []BalanceDay, stored, adjusted []BalanceSupplyDay) error {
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
	if len(carried) > 0 {
		v := make([]string, len(carried))
		for i, r := range carried {
			v[i] = fmt.Sprintf("(%s, DATE %s, %d::bigint, %d::bigint, %s, %s, %s::jsonb)", q(r.Address), q(r.Day.Format(apiDateLayout)), r.Height, r.AnchorHeight, q(r.Status), q(r.Reason), q(r.Holdings))
		}
		fmt.Fprintf(&b, "DO $fence$ DECLARE n bigint; BEGIN DELETE FROM tax_balance_days d USING (VALUES\n%s) v(address, day, height, anchor_height, status, reason, holdings) "+
			"WHERE d.chain = %s AND d.address = v.address AND d.day = v.day AND d.height = v.height AND d.anchor_height = v.anchor_height AND d.status = v.status AND d.reason = v.reason AND d.holdings = v.holdings; "+
			"GET DIAGNOSTICS n = ROW_COUNT; IF n <> %d THEN RAISE EXCEPTION 'a carried day changed after this rollback was written; it restores nothing'; END IF; END $fence$;\n",
			strings.Join(v, ",\n"), c, len(carried))
	}
	b.WriteString(body)
	// Each corrected day is put back by the fields the fence changed, only
	// while the day is still the fence's: its computed time and every
	// changed field as the fence stored them. Any later writer of the day
	// recomputes it, and then the fenced days' rollup is dropped instead.
	fmt.Fprintf(&b, "DO $fence$ BEGIN IF to_regclass('tax_balance_supply_days') IS NOT NULL AND to_regclass('tax_balance_supply_fences') IS NOT NULL THEN\n")
	if len(adjusted) > 0 {
		arr := func(keys []string) string {
			v := make([]string, len(keys))
			for i, k := range keys {
				v[i] = q(k)
			}
			return "ARRAY[" + strings.Join(v, ",") + "]::text[]"
		}
		obj := func(m map[string]string) string {
			j, _ := json.Marshal(m)
			return q(string(j)) + "::jsonb"
		}
		rows := make([]string, len(adjusted))
		for i := range adjusted {
			st, ad := stored[i], adjusted[i]
			sp, sd, ap, aa, err := liquidChanged(st.Liquid, ad.Liquid)
			if err != nil {
				return err
			}
			rows[i] = fmt.Sprintf("(DATE %s, %d, %s::jsonb, %s::numeric, %s::numeric, %s::numeric, %s::numeric, %s, %s, %d, %s::jsonb, %s::numeric, %s::numeric, %s::numeric, %s::numeric, %s, %s)",
				q(ad.Day.UTC().Format(apiDateLayout)), ad.Wallets, q(ad.Statuses), q(ad.Delegated), q(ad.DelegationError), q(ad.Unbonding), q(ad.UnbondingError), obj(ap), arr(aa),
				st.Wallets, q(st.Statuses), q(st.Delegated), q(st.DelegationError), q(st.Unbonding), q(st.UnbondingError), obj(sp), arr(sd))
		}
		values := "(VALUES\n" + strings.Join(rows, ",\n") + ") v(day, aw, ast, ad, ade, au, aue, al, aabsent, sw, sst, sd, sde, su, sue, spatch, sdrop)"
		at := q(adjusted[0].ComputedAt.UTC().Format("2006-01-02 15:04:05.999999") + "+00")
		fmt.Fprintf(&b, "IF (SELECT count(*) FROM tax_balance_supply_days s JOIN %s ON s.chain = %s AND s.day = v.day AND s.computed_at = TIMESTAMPTZ %s "+
			"AND s.wallets = v.aw AND s.statuses = v.ast AND s.delegated = v.ad AND s.delegation_error = v.ade AND s.unbonding = v.au AND s.unbonding_error = v.aue "+
			"AND s.liquid @> v.al AND NOT (s.liquid ?| v.aabsent)) = %d AND (SELECT count(*) FROM tax_balance_supply_days WHERE chain = %s AND day BETWEEN %s AND %s) = %d THEN\n",
			values, c, at, len(adjusted), c, f, t, len(adjusted))
		fmt.Fprintf(&b, "UPDATE tax_balance_supply_days s SET wallets = v.sw, statuses = v.sst, liquid = (s.liquid - v.sdrop) || v.spatch, delegated = v.sd, delegation_error = v.sde, unbonding = v.su, unbonding_error = v.sue, computed_at = now() FROM %s WHERE s.chain = %s AND s.day = v.day;\n", values, c)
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
	// One computed time, to the microsecond Postgres keeps, names the days
	// this fence stored, for its rollback.
	at := time.Now().UTC().Truncate(time.Microsecond)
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
		nr.ComputedAt = at
		sp, _, ap, _, err := liquidChanged(r.Liquid, nr.Liquid)
		if err != nil {
			return nil, nil, 0, err
		}
		line, err := json.Marshal(struct {
			Day    string              `json:"day"`
			Before spanFenceRollupLine `json:"before"`
			After  spanFenceRollupLine `json:"after"`
		}{k, rollupLine(r, sp), rollupLine(nr, ap)})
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

// spanFenceRollupLine is a rollup day's totals as a fence changed them:
// every count and amount, and of the liquid amounts only those it changed
// (a denomination with none is left out).
type spanFenceRollupLine struct {
	Wallets         int64             `json:"wallets"`
	Statuses        json.RawMessage   `json:"statuses"`
	LiquidChanged   map[string]string `json:"liquid_changed"`
	Delegated       string            `json:"delegated"`
	DelegationError string            `json:"delegation_error"`
	Unbonding       string            `json:"unbonding"`
	UnbondingError  string            `json:"unbonding_error"`
}

func rollupLine(r BalanceSupplyDay, liquid map[string]string) spanFenceRollupLine {
	return spanFenceRollupLine{r.Wallets, json.RawMessage(r.Statuses), liquid, r.Delegated, r.DelegationError, r.Unbonding, r.UnbondingError}
}

// liquidChanged compares two rollup liquid maps by the denominations whose
// amounts differ: of those, a's amounts and the ones a lacks, then b's
// amounts and the ones b lacks.
func liquidChanged(a, b string) (aHas map[string]string, aLacks []string, bHas map[string]string, bLacks []string, err error) {
	var am, bm map[string]string
	if err := json.Unmarshal([]byte(a), &am); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("supply rollup liquid: %w", err)
	}
	if err := json.Unmarshal([]byte(b), &bm); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("supply rollup liquid: %w", err)
	}
	aHas, bHas = map[string]string{}, map[string]string{}
	aLacks, bLacks = []string{}, []string{}
	keys := map[string]bool{}
	for k := range am {
		keys[k] = true
	}
	for k := range bm {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		av, aok := am[k]
		bv, bok := bm[k]
		if aok == bok && av == bv {
			continue
		}
		if aok {
			aHas[k] = av
		} else {
			aLacks = append(aLacks, k)
		}
		if bok {
			bHas[k] = bv
		} else {
			bLacks = append(bLacks, k)
		}
	}
	return aHas, aLacks, bHas, bLacks, nil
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
