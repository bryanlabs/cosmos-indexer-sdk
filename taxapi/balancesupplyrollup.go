package taxapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BalanceSupplyDay totals the stored balance days in force at the end of
// one UTC day, so a supply check reads one row instead of every wallet's.
// Amounts sum only the days the API serves as exact; every other wallet in
// force is counted under the reason it is not served. It is written by the
// daily append behind a flag (SetSupplyRollup) and by a bounded backfill.
type BalanceSupplyDay struct {
	Chain string    `gorm:"primaryKey"`
	Day   time.Time `gorm:"primaryKey;type:date"`
	// Wallets have a stored row in force on the day.
	Wallets int64
	// Statuses counts those wallets by why the day is not served ("" is
	// served as exact).
	Statuses string `gorm:"type:jsonb"`
	// Liquid is denom to the summed bank balance of the served wallets.
	Liquid          string `gorm:"type:jsonb"`
	Delegated       string `gorm:"type:numeric"`
	DelegationError string `gorm:"type:numeric"`
	Unbonding       string `gorm:"type:numeric"`
	UnbondingError  string `gorm:"type:numeric"`
	// ConsensusSHA names the consensus account set the day was classified
	// with, so a check can tell when a validator joined since.
	ConsensusSHA string
	ComputedAt   time.Time
}

func (BalanceSupplyDay) TableName() string { return "tax_balance_supply_days" }

// BalanceSupplyFence records the last time stored days were rewritten
// rather than appended (a rebuild, seed, invalidation, deferred or span
// build). A rewrite deletes the rollup from its first day; a backfill that
// started before it stores nothing.
type BalanceSupplyFence struct {
	Chain     string `gorm:"primaryKey"`
	ChangedAt time.Time
}

func (BalanceSupplyFence) TableName() string { return "tax_balance_supply_fences" }

// SetSupplyRollup has the daily append also store the supply rollup of the
// days it appends. It is off unless set.
func (s *Server) SetSupplyRollup(on bool) { s.supplyRollup = on }

// fenceSupplyRollup drops the rollup from day on, inside the transaction
// that rewrites stored days from that day.
func fenceSupplyRollup(tx *gorm.DB, chain string, day time.Time) error {
	// Before the tables are made there is no rollup to drop; the backfill
	// makes them, then reads the fence, under the same build row lock.
	exists, err := supplyRollupTables(tx)
	if err != nil || !exists {
		return err
	}
	if err := tx.Where("chain = ? AND day >= ?", chain, day.Format(apiDateLayout)).Delete(&BalanceSupplyDay{}).Error; err != nil {
		return fmt.Errorf("supply rollup fence: %w", err)
	}
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&BalanceSupplyFence{Chain: chain, ChangedAt: time.Now().UTC()}).Error
}

// fenceSupplyRollupDays drops the rollup of the days from through to only,
// inside the transaction that gives the built span those days, and moves the
// fence so a rollup run that read them before notices.
func fenceSupplyRollupDays(tx *gorm.DB, chain string, from, to time.Time) error {
	exists, err := supplyRollupTables(tx)
	if err != nil || !exists {
		return err
	}
	if err := tx.Where("chain = ? AND day BETWEEN ? AND ?", chain, from.Format(apiDateLayout), to.Format(apiDateLayout)).Delete(&BalanceSupplyDay{}).Error; err != nil {
		return fmt.Errorf("supply rollup fence: %w", err)
	}
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&BalanceSupplyFence{Chain: chain, ChangedAt: time.Now().UTC()}).Error
}

// supplyRollupTables reports whether the rollup's tables exist, resolved by
// the search path as every statement here is.
func supplyRollupTables(tx *gorm.DB) (bool, error) {
	var ok bool
	err := tx.Raw("SELECT to_regclass('tax_balance_supply_fences') IS NOT NULL AND to_regclass('tax_balance_supply_days') IS NOT NULL").Scan(&ok).Error
	if err != nil {
		return false, fmt.Errorf("supply rollup tables: %w", err)
	}
	return ok, nil
}

// supplyTotals is a rollup day being summed, or the change one day makes.
type supplyTotals struct {
	wallets   int64
	statuses  map[string]int64
	liquid    map[string]*big.Int
	delegated *big.Int
	delErr    *big.Int
	unbonding *big.Int
	unbErr    *big.Int
}

func newSupplyTotals() *supplyTotals {
	return &supplyTotals{statuses: map[string]int64{}, liquid: map[string]*big.Int{}, delegated: new(big.Int), delErr: new(big.Int), unbonding: new(big.Int), unbErr: new(big.Int)}
}

func sumInto(dst *big.Int, m map[string]string, sign int) error {
	for k, v := range m {
		n, ok := new(big.Int).SetString(v, 10)
		if !ok {
			return fmt.Errorf("stored amount for %s is not an integer", k)
		}
		if sign < 0 {
			n.Neg(n)
		}
		dst.Add(dst, n)
	}
	return nil
}

// supplyClass is why a stored day is not served, "" when it is.
func supplyClass(chain string, row BalanceDay, consensus bool) string {
	switch {
	case row.Status != "":
		return row.Status
	case filteredModuleAccount(chain, row.Address) != "":
		return "filtered_module"
	case consensus:
		return closingConsensus
	}
	return ""
}

// add counts row in force (sign 1) or no longer in force (sign -1).
func (t *supplyTotals) add(chain string, row BalanceDay, consensus bool, sign int) error {
	class := supplyClass(chain, row, consensus)
	t.statuses[class] += int64(sign)
	if class != "" {
		return nil
	}
	var st storedHoldings
	if err := json.Unmarshal([]byte(row.Holdings), &st); err != nil {
		return fmt.Errorf("stored holdings: %w", err)
	}
	for denom, v := range st.Liquid {
		if t.liquid[denom] == nil {
			t.liquid[denom] = new(big.Int)
		}
		if err := sumInto(t.liquid[denom], map[string]string{denom: v}, sign); err != nil {
			return err
		}
	}
	for _, f := range []struct {
		dst *big.Int
		src map[string]string
	}{{t.delegated, st.Delegations}, {t.delErr, st.DelegationError}, {t.unbonding, st.Unbonding}, {t.unbErr, st.UnbondingError}} {
		if err := sumInto(f.dst, f.src, sign); err != nil {
			return err
		}
	}
	return nil
}

func (t *supplyTotals) plus(o *supplyTotals) {
	t.wallets += o.wallets
	for k, v := range o.statuses {
		t.statuses[k] += v
	}
	for k, v := range o.liquid {
		if t.liquid[k] == nil {
			t.liquid[k] = new(big.Int)
		}
		t.liquid[k].Add(t.liquid[k], v)
	}
	t.delegated.Add(t.delegated, o.delegated)
	t.delErr.Add(t.delErr, o.delErr)
	t.unbonding.Add(t.unbonding, o.unbonding)
	t.unbErr.Add(t.unbErr, o.unbErr)
}

// supplyDeltas adds the change each of one wallet's rows makes on its day,
// given the row in force before the first of them (nil when none is).
func supplyDeltas(chain string, consensus bool, prior *BalanceDay, rows []BalanceDay, out map[string]*supplyTotals) error {
	for _, r := range rows {
		k := r.Day.Format(apiDateLayout)
		d := out[k]
		if d == nil {
			d = newSupplyTotals()
			out[k] = d
		}
		if prior == nil {
			d.wallets++
		} else if err := d.add(chain, *prior, consensus, -1); err != nil {
			return err
		}
		if err := d.add(chain, r, consensus, 1); err != nil {
			return err
		}
		prior = &r
	}
	return nil
}

func (t *supplyTotals) row(chain string, day time.Time, consensusSHA string) (BalanceSupplyDay, error) {
	statuses := map[string]int64{}
	for k, v := range t.statuses {
		if v < 0 {
			return BalanceSupplyDay{}, fmt.Errorf("supply rollup %s: %d wallets of status %q", day.Format(apiDateLayout), v, k)
		}
		if v > 0 {
			statuses[k] = v
		}
	}
	liquid := map[string]string{}
	for k, v := range t.liquid {
		if v.Sign() < 0 {
			return BalanceSupplyDay{}, fmt.Errorf("supply rollup %s: negative %s", day.Format(apiDateLayout), k)
		}
		if v.Sign() > 0 {
			liquid[k] = v.String()
		}
	}
	sb, _ := json.Marshal(statuses)
	lb, _ := json.Marshal(liquid)
	return BalanceSupplyDay{Chain: chain, Day: day, Wallets: t.wallets, Statuses: string(sb), Liquid: string(lb),
		Delegated: t.delegated.String(), DelegationError: t.delErr.String(), Unbonding: t.unbonding.String(), UnbondingError: t.unbErr.String(),
		ConsensusSHA: consensusSHA, ComputedAt: time.Now().UTC()}, nil
}

func totalsOf(r BalanceSupplyDay) (*supplyTotals, error) {
	t := newSupplyTotals()
	t.wallets = r.Wallets
	if err := json.Unmarshal([]byte(r.Statuses), &t.statuses); err != nil {
		return nil, err
	}
	var liquid map[string]string
	if err := json.Unmarshal([]byte(r.Liquid), &liquid); err != nil {
		return nil, err
	}
	for k, v := range liquid {
		n, ok := new(big.Int).SetString(v, 10)
		if !ok {
			return nil, fmt.Errorf("rollup amount for %s", k)
		}
		t.liquid[k] = n
	}
	for _, f := range []struct {
		dst *big.Int
		src string
	}{{t.delegated, r.Delegated}, {t.delErr, r.DelegationError}, {t.unbonding, r.Unbonding}, {t.unbErr, r.UnbondingError}} {
		if _, ok := f.dst.SetString(f.src, 10); !ok {
			return nil, errors.New("rollup amount is not an integer")
		}
	}
	return t, nil
}

// consensusDigest names the consensus account set.
func consensusDigest(set map[string]bool) string {
	list := make([]string, 0, len(set))
	for a := range set {
		list = append(list, a)
	}
	sort.Strings(list)
	h := sha256.Sum256([]byte(strings.Join(list, "\n")))
	return hex.EncodeToString(h[:8])
}

// mainnetConsensus is the consensus account set the rollup classifies with.
func (s *Server) mainnetConsensus(chain string) (map[string]bool, error) {
	if chain != "mainnet" {
		return map[string]bool{}, nil
	}
	set, err := s.consensusAccountSet()
	if err != nil || set == nil {
		return map[string]bool{}, err
	}
	return set, nil
}

// walletsInForce reads, for up to 1000 wallets, the row in force before
// from and the rows from from to to, by the table's primary key.
func walletsInForce(db *gorm.DB, chain string, addrs []string, from, to time.Time) (map[string]*BalanceDay, map[string][]BalanceDay, error) {
	var priors []BalanceDay
	if err := db.Raw(`
SELECT d.* FROM unnest(CAST(@addrs AS text[])) a(address)
CROSS JOIN LATERAL (SELECT * FROM tax_balance_days d
  WHERE d.chain = @chain AND d.address = a.address AND d.day < @from
  ORDER BY d.day DESC LIMIT 1) d`, map[string]any{"addrs": "{" + strings.Join(addrs, ",") + "}", "chain": chain, "from": from.Format(apiDateLayout)}).Scan(&priors).Error; err != nil {
		return nil, nil, fmt.Errorf("rows in force: %w", err)
	}
	var rows []BalanceDay
	if err := db.Where("chain = ? AND address IN ? AND day BETWEEN ? AND ?", chain, addrs, from.Format(apiDateLayout), to.Format(apiDateLayout)).
		Order("address, day").Find(&rows).Error; err != nil {
		return nil, nil, fmt.Errorf("window rows: %w", err)
	}
	prior := make(map[string]*BalanceDay, len(priors))
	for i := range priors {
		prior[priors[i].Address] = &priors[i]
	}
	window := map[string][]BalanceDay{}
	for _, r := range rows {
		window[r.Address] = append(window[r.Address], r)
	}
	return prior, window, nil
}

// appendSupplyRows prepares the rollup of the appended days from to to:
// the day before from's rollup plus the change of every wallet the append
// rebuilt. It returns no rows, and why, when that day has no rollup yet.
func (s *Server) appendSupplyRows(chain string, wallets []string, from, to time.Time) ([]BalanceSupplyDay, string, error) {
	prev := from.AddDate(0, 0, -1)
	var base BalanceSupplyDay
	res := s.db.Where("chain = ? AND day = ?", chain, prev.Format(apiDateLayout)).Limit(1).Find(&base)
	if res.Error != nil {
		return nil, "", res.Error
	}
	if res.RowsAffected == 0 {
		return nil, fmt.Sprintf("%s has no supply rollup to add to", prev.Format(apiDateLayout)), nil
	}
	consensus, err := s.mainnetConsensus(chain)
	if err != nil {
		return nil, "", err
	}
	sha := consensusDigest(consensus)
	if base.ConsensusSHA != sha {
		return nil, fmt.Sprintf("the consensus accounts changed since the rollup of %s", prev.Format(apiDateLayout)), nil
	}
	total, err := totalsOf(base)
	if err != nil {
		return nil, "", err
	}
	sorted := append([]string(nil), wallets...)
	sort.Strings(sorted)
	deltas := map[string]*supplyTotals{}
	for i := 0; i < len(sorted); i += 1000 {
		batch := sorted[i:min(i+1000, len(sorted))]
		prior, window, err := walletsInForce(s.db, chain, batch, from, to)
		if err != nil {
			return nil, "", err
		}
		for _, a := range batch {
			if err := supplyDeltas(chain, consensus[a], prior[a], window[a], deltas); err != nil {
				return nil, "", fmt.Errorf("supply rollup: %w", err)
			}
		}
	}
	var out []BalanceSupplyDay
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		if dt := deltas[d.Format(apiDateLayout)]; dt != nil {
			total.plus(dt)
		}
		r, err := total.row(chain, d, sha)
		if err != nil {
			return nil, "", err
		}
		out = append(out, r)
	}
	return out, "", nil
}

// storeSupplyRows writes rollup days, replacing any of the same day.
func storeSupplyRows(tx *gorm.DB, rows []BalanceSupplyDay) error {
	if len(rows) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(rows, 100).Error
}

// SupplyBackfillWait, when set, runs before each statement of a supply
// rollup backfill and returns once the next one may start, so a long backfill
// can sit out the minutes other work needs the database (the hourly top-up).
// A write the backfill sleeps through is caught as before: the store refuses
// a moved span or fence, and the second read refuses a row the first missed.
var SupplyBackfillWait func()

// SupplyRollupBackfill is what a supply rollup backfill read and stored.
type SupplyRollupBackfill struct {
	Days, Statements int
	Pages            int64
	Rows             int64
	Wallets          int64
	Longest          time.Duration
	Written          bool
	Last             BalanceSupplyDay
}

// BackfillSupplyRollup sums the stored days of the built span into the
// rollup. The rows one day has in force lie all over the table (a row is
// stored only when a wallet changes, and nothing indexes the day alone),
// so it reads the table twice in physical page ranges of pages pages per
// statement, each a bounded sequential read: first every row's key, which
// gives each row the day the wallet's next row replaces it, then every
// row's holdings, added on its day and taken off on that next day. With
// write it stores the days under the build lock, unless the second read
// met a row the first did not, or stored days were rewritten, or the
// built span moved since it started. While a backfill that writes runs, the
// hourly rebuild of changed history waits and a one-off correction refuses:
// either would move the fence and void its reads.
func (s *Server) BackfillSupplyRollup(chain string, pages int64, write bool, logf func(string, ...any)) (SupplyRollupBackfill, error) {
	if !write {
		return s.backfillSupplyRollup(chain, pages, false, logf)
	}
	var out SupplyRollupBackfill
	err := s.db.Connection(func(conn *gorm.DB) (err error) {
		conn = conn.Session(&gorm.Session{NewDB: true})
		if err := conn.Exec("SELECT pg_advisory_lock(?, hashtext(?))", supplyBackfillLock, chain).Error; err != nil {
			return fmt.Errorf("supply backfill lock: %w", err)
		}
		defer conn.Exec("SELECT pg_advisory_unlock(?, hashtext(?))", supplyBackfillLock, chain)
		own := NewServer(conn, s.oracle, s.native)
		out, err = own.backfillSupplyRollup(chain, pages, true, logf)
		return err
	})
	return out, err
}

// supplyBackfillLock is the advisory lock class, with the chain as its key,
// a supply backfill holds for its session. A transaction that corrects
// stored rollup days in place takes it shared.
const supplyBackfillLock = 80901

// supplyBackfillRuns reports whether a supply backfill is running, and
// keeps one from starting until the transaction tx ends.
func supplyBackfillRuns(tx *gorm.DB, chain string) (bool, error) {
	var free bool
	err := tx.Raw("SELECT pg_try_advisory_xact_lock_shared(?, hashtext(?))", supplyBackfillLock, chain).Scan(&free).Error
	return !free, err
}

// refuseSupplyBackfill refuses a one-off correction of stored days while a
// supply backfill runs, which it would void.
func refuseSupplyBackfill(tx *gorm.DB, chain string) error {
	busy, err := supplyBackfillRuns(tx, chain)
	if err == nil && busy {
		err = errStaleBackfill
	}
	return err
}

func (s *Server) backfillSupplyRollup(chain string, pages int64, write bool, logf func(string, ...any)) (SupplyRollupBackfill, error) {
	var out SupplyRollupBackfill
	if pages < 1 {
		return out, errors.New("pages must be positive")
	}
	build, err := s.balanceBuild(chain)
	if err != nil {
		return out, err
	}
	if build == nil || build.FromDay == nil || build.ToDay == nil {
		return out, errors.New("no balance build has finished yet")
	}
	if build.BuildingFrom != nil || build.AppendingTo != nil {
		return out, errors.New("a build or append is running")
	}
	var fence BalanceSupplyFence
	exists, err := supplyRollupTables(s.db)
	if err != nil {
		return out, err
	}
	if exists {
		if err := s.db.Where("chain = ?", chain).Limit(1).Find(&fence).Error; err != nil {
			return out, err
		}
	} else if write {
		return out, errors.New("the supply rollup tables do not exist yet")
	}
	consensus, err := s.mainnetConsensus(chain)
	if err != nil {
		return out, err
	}
	sha := consensusDigest(consensus)
	from, to := *build.FromDay, *build.ToDay
	span := int(to.Sub(from).Hours()/24) + 1
	if span > 65535 {
		return out, errors.New("the built span is too long")
	}
	dayOf := func(d time.Time) uint16 { return uint16(d.Sub(from).Hours() / 24) }

	// scan reads every page range of the table, each statement bounded by
	// its range, with cols of the rows of the built span.
	scan := func(cols string, each func(rows []BalanceDay) error) (int64, error) {
		var n int64
		if err := s.db.Raw("SELECT pg_relation_size('tax_balance_days') / current_setting('block_size')::bigint").Scan(&n).Error; err != nil {
			return 0, err
		}
		// The rows an append writes meanwhile are of days after the
		// span, which the reads leave out; any other write moves the fence.
		for p := int64(0); p < n; p += pages {
			if SupplyBackfillWait != nil {
				SupplyBackfillWait()
			}
			var rows []BalanceDay
			start := time.Now()
			q := fmt.Sprintf("SELECT %s FROM tax_balance_days WHERE ctid >= '(%d,0)'::tid AND ctid < '(%d,0)'::tid AND chain = ? AND day BETWEEN ? AND ?", cols, p, p+pages)
			if err := s.db.Raw(q, chain, from.Format(apiDateLayout), to.Format(apiDateLayout)).Scan(&rows).Error; err != nil {
				return 0, fmt.Errorf("pages %d to %d: %w", p, p+pages, err)
			}
			out.Longest = max(out.Longest, time.Since(start))
			out.Statements++
			if err := each(rows); err != nil {
				return 0, err
			}
			if out.Statements%25 == 0 {
				logf("supply rollup backfill: %d statements, page %d of %d, longest %s", out.Statements, min(p+pages, n), n, out.Longest)
			}
		}
		return n, nil
	}

	days := map[string][]uint16{}
	var keys int64
	n, err := scan("address, day", func(rows []BalanceDay) error {
		for _, r := range rows {
			days[r.Address] = append(days[r.Address], dayOf(r.Day))
		}
		keys += int64(len(rows))
		return nil
	})
	if err != nil {
		return out, err
	}
	out.Pages = n
	for _, ds := range days {
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		for i := 1; i < len(ds); i++ {
			if ds[i] == ds[i-1] {
				return out, errors.New("a wallet has two rows of one day")
			}
		}
	}
	out.Wallets = int64(len(days))
	logf("supply rollup backfill: %d rows of %d wallets in %d pages", keys, out.Wallets, n)

	deltas := make([]*supplyTotals, span)
	at := func(d uint16) *supplyTotals {
		if deltas[d] == nil {
			deltas[d] = newSupplyTotals()
		}
		return deltas[d]
	}
	_, err = scan("address, day, status, holdings", func(rows []BalanceDay) error {
		for _, r := range rows {
			ds, d := days[r.Address], dayOf(r.Day)
			i := sort.Search(len(ds), func(i int) bool { return ds[i] >= d })
			if i == len(ds) || ds[i] != d {
				return errors.New("a row appeared between the two reads; stored days changed, run it again")
			}
			if i == 0 {
				at(d).wallets++
			}
			if err := at(d).add(chain, r, consensus[r.Address], 1); err != nil {
				return err
			}
			if i+1 < len(ds) {
				if err := at(ds[i+1]).add(chain, r, consensus[r.Address], -1); err != nil {
					return err
				}
			}
			out.Rows++
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	if out.Rows != keys {
		return out, fmt.Errorf("the second read found %d rows, the first %d; stored days changed, run it again", out.Rows, keys)
	}
	total := newSupplyTotals()
	var rollup []BalanceSupplyDay
	for i, d := 0, from; i < span; i, d = i+1, d.AddDate(0, 0, 1) {
		if deltas[i] != nil {
			total.plus(deltas[i])
		}
		r, err := total.row(chain, d, sha)
		if err != nil {
			return out, err
		}
		rollup = append(rollup, r)
	}
	out.Days = len(rollup)
	out.Last = rollup[len(rollup)-1]
	logf("supply rollup backfill: %s to %s, %d statements, %d rows, %d wallets, longest statement %s", from.Format(apiDateLayout), to.Format(apiDateLayout), out.Statements, out.Rows, out.Wallets, out.Longest)
	if !write {
		return out, nil
	}
	err = s.lockBalanceBuild(chain, func(tx *gorm.DB, b *BalanceBuild) error {
		if b.BuildingFrom != nil || b.AppendingTo != nil || b.FromDay == nil || !b.FromDay.Equal(from) || b.ToDay == nil || !b.ToDay.Equal(to) {
			return errors.New("the built span moved during the backfill; nothing was written, run it again")
		}
		var now BalanceSupplyFence
		if err := tx.Where("chain = ?", chain).Limit(1).Find(&now).Error; err != nil {
			return err
		}
		if !now.ChangedAt.Equal(fence.ChangedAt) {
			return errors.New("stored days were rewritten during the backfill; nothing was written, run it again")
		}
		return storeSupplyRows(tx, rollup)
	})
	if err != nil {
		return out, err
	}
	out.Written = true
	return out, nil
}

// SupplyRollupDay reads one day's rollup, ok false when it has none.
func (s *Server) SupplyRollupDay(chain string, day time.Time) (BalanceSupplyDay, bool, error) {
	var r BalanceSupplyDay
	res := s.db.Where("chain = ? AND day = ?", chain, day.Format(apiDateLayout)).Limit(1).Find(&r)
	return r, res.RowsAffected > 0, res.Error
}
