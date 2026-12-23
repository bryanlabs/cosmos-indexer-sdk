package taxapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// An account the append rebuilds that has no stored day before the first
// appended day is stored for the first time. Most such accounts were funded
// in the appended days and held nothing before, but some held for a long
// time without an indexed event naming them (a staker of a validator whose
// rate moved, an account the build never listed). Storing only the appended
// days for those leaves every earlier day without their holdings, and the
// daily supply check of those days short by them (OPS-809). The append walks
// such an account over the whole built span, and when it held anything
// before the appended days, stores the whole span and adds its earlier days
// to the supply rollup; otherwise it stores the appended days as before.

// freshWallets returns those of wallets with no stored day before from,
// read 1000 at a time by the table's primary key.
func (s *Server) freshWallets(chain string, wallets []string, from time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	for i := 0; i < len(wallets); i += 1000 {
		batch := wallets[i:min(i+1000, len(wallets))]
		var fresh []string
		if err := s.db.Raw(`
SELECT a.address FROM unnest(CAST(@addrs AS text[])) a(address)
WHERE NOT EXISTS (SELECT 1 FROM tax_balance_days d
  WHERE d.chain = @chain AND d.address = a.address AND d.day < @from)`,
			map[string]any{"addrs": "{" + strings.Join(batch, ",") + "}", "chain": chain, "from": from.Format(apiDateLayout)}).Scan(&fresh).Error; err != nil {
			return nil, fmt.Errorf("accounts stored for the first time: %w", err)
		}
		for _, a := range fresh {
			out[a] = true
		}
	}
	return out, nil
}

// spanBefore is the day ends of the built span before from.
func (s *Server) spanBefore(ids []int64, build BalanceBuild, from time.Time) ([]time.Time, []heightTime, error) {
	if build.FromDay == nil {
		return nil, nil, nil
	}
	var days []time.Time
	var ends []heightTime
	for d := *build.FromDay; d.Before(from); d = d.AddDate(0, 0, 1) {
		ht, err := s.dayEndBlock(ids, d)
		if err != nil {
			return nil, nil, fmt.Errorf("end of %s: %w", d.Format(apiDateLayout), err)
		}
		days, ends = append(days, d), append(ends, ht)
	}
	return days, ends, nil
}

// heldBefore is the rows dated before from, when any of them is not an
// exact day holding nothing; nil when the account held nothing before from.
func heldBefore(rows []BalanceDay, from time.Time) ([]BalanceDay, error) {
	var early []BalanceDay
	held := false
	for _, r := range rows {
		if !r.Day.Before(from) {
			continue
		}
		early = append(early, r)
		if r.Status != "" {
			held = true
			continue
		}
		var st storedHoldings
		if err := json.Unmarshal([]byte(r.Holdings), &st); err != nil {
			return nil, fmt.Errorf("stored holdings: %w", err)
		}
		if len(st.Liquid)+len(st.Delegations)+len(st.Unbonding)+len(st.DelegationError)+len(st.UnbondingError) > 0 {
			held = true
		}
	}
	if !held {
		return nil, nil
	}
	return early, nil
}

// addEarlySupply adds an account's rows dated before from, stored for the
// first time, to the supply rollup of each day from the first of them to
// the day before from, inside the transaction that stores them. A day with
// no rollup, or one summed with other consensus accounts, is left alone: it
// is summed again by the backfill. It returns the number of days changed.
func addEarlySupply(tx *gorm.DB, chain string, consensus bool, sha string, early []BalanceDay, from time.Time) (int, error) {
	if len(early) == 0 {
		return 0, nil
	}
	deltas := map[string]*supplyTotals{}
	if err := supplyDeltas(chain, consensus, nil, early, deltas); err != nil {
		return 0, err
	}
	var stored []BalanceSupplyDay
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("chain = ? AND day >= ? AND day < ?", chain, early[0].Day.Format(apiDateLayout), from.Format(apiDateLayout)).
		Order("day").Find(&stored).Error; err != nil {
		return 0, fmt.Errorf("supply rollup before %s: %w", from.Format(apiDateLayout), err)
	}
	byDay := make(map[string]BalanceSupplyDay, len(stored))
	for _, r := range stored {
		byDay[r.Day.Format(apiDateLayout)] = r
	}
	run := newSupplyTotals()
	var out []BalanceSupplyDay
	for d := early[0].Day; d.Before(from); d = d.AddDate(0, 0, 1) {
		k := d.Format(apiDateLayout)
		if dt := deltas[k]; dt != nil {
			run.plus(dt)
		}
		cur, ok := byDay[k]
		if !ok || cur.ConsensusSHA != sha {
			continue
		}
		total, err := totalsOf(cur)
		if err != nil {
			return 0, err
		}
		total.plus(run)
		r, err := total.row(chain, d, sha)
		if err != nil {
			return 0, err
		}
		out = append(out, r)
	}
	return len(out), storeSupplyRows(tx, out)
}

// appendHistory is what the append needs to store accounts it stores for
// the first time over the whole built span.
type appendHistory struct {
	fresh      map[string]bool
	from       time.Time
	days       []time.Time
	ends       []heightTime
	rollup     bool
	consensus  map[string]bool
	sha        string
	held       atomic.Int64
	rollupDays atomic.Int64
}

func (s *Server) appendHistory(chain string, ids []int64, build BalanceBuild, wallets []string, days []time.Time, ends []heightTime) (*appendHistory, error) {
	h := &appendHistory{from: days[0]}
	fresh, err := s.freshWallets(chain, wallets, h.from)
	if err != nil {
		return nil, err
	}
	pre, preEnds, err := s.spanBefore(ids, build, h.from)
	if err != nil {
		return nil, err
	}
	if len(pre) == 0 {
		// The appended days follow a build of no earlier day: there is no
		// earlier day to fill.
		return h, nil
	}
	h.fresh = fresh
	if len(fresh) == 0 {
		return h, nil
	}
	h.days = append(append([]time.Time(nil), pre...), days...)
	h.ends = append(append([]heightTime(nil), preEnds...), ends...)
	if s.supplyRollup {
		h.rollup = true
		if h.consensus, err = s.mainnetConsensus(chain); err != nil {
			return nil, err
		}
		h.sha = consensusDigest(h.consensus)
	}
	return h, nil
}

// buildFreshWalletDays walks addr, which has no stored day before the
// appended days, over the whole built span. When it held anything before
// them, the whole span is stored, with its earlier days added to the supply
// rollup in the same transaction, and done is true. Otherwise nothing is
// stored and the append stores the appended days as for any wallet.
func (s *Server) buildFreshWalletDays(chain string, ids []int64, node *ledgerNode, addr string, h *appendHistory, mark func(*gorm.DB) error) (n int, done bool, err error) {
	rows, deferRows, err := s.walletDayChange(chain, ids, node, addr, h.days, h.ends)
	if err != nil || deferRows > 0 {
		// A heavy wallet is deferred by the appended-days build, and the
		// deferred build stores the whole span.
		return 0, false, err
	}
	early, err := heldBefore(rows, h.from)
	if err != nil || early == nil {
		return 0, false, err
	}
	var added int
	n, err = s.storeWalletDays(chain, addr, h.days, rows, 0, func(tx *gorm.DB) error {
		if h.rollup {
			var err error
			if added, err = addEarlySupply(tx, chain, h.consensus[addr], h.sha, early, h.from); err != nil {
				return err
			}
		}
		if mark != nil {
			return mark(tx)
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	h.held.Add(1)
	h.rollupDays.Add(int64(added))
	return n, true, nil
}
