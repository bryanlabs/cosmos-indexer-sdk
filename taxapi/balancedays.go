package taxapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BalanceDay is a wallet's holdings at the end of one UTC day, stored only
// when they, or the reason they cannot be rebuilt, differ from the day
// before. A day with no row has the holdings of the wallet's latest row
// before it, so a wallet's first row in the built span is always stored.
type BalanceDay struct {
	Chain        string    `gorm:"primaryKey"`
	Address      string    `gorm:"primaryKey"`
	Day          time.Time `gorm:"primaryKey;type:date"`
	Height       int64
	AnchorHeight int64
	// Status is empty when Holdings is the rebuilt state, otherwise the
	// status the walk-back gave the day, with its reason.
	Status   string
	Reason   string
	Holdings string `gorm:"type:jsonb"`
}

func (BalanceDay) TableName() string { return "tax_balance_days" }

// BalanceBuild is the span of days for which every address was built, and
// the build in progress with the last address it finished.
type BalanceBuild struct {
	Chain        string     `gorm:"primaryKey"`
	FromDay      *time.Time `gorm:"type:date"`
	ToDay        *time.Time `gorm:"type:date"`
	BuildingFrom *time.Time `gorm:"type:date"`
	BuildingTo   *time.Time `gorm:"type:date"`
	Cursor       string
	// AppendingTo is set while the days after ToDay up to it are appended.
	AppendingTo *time.Time `gorm:"type:date"`
	UpdatedAt   time.Time
}

func (BalanceBuild) TableName() string { return "tax_balance_builds" }

// BalanceDeferred is a wallet whose events are too many for the stored build
// to rebuild in one walk-back. It has no stored rows, so /balance keeps
// walking it back live, until a later pass builds it.
type BalanceDeferred struct {
	Chain     string `gorm:"primaryKey"`
	Address   string `gorm:"primaryKey"`
	Rows      int64
	CreatedAt time.Time
}

func (BalanceDeferred) TableName() string { return "tax_balance_deferred" }

// ledgerHeavyRows is the most event attribute rows a wallet may name for the
// stored build to load its events in one walk-back. Module accounts and the
// busiest wallets name millions (bonded_tokens_pool about 21M, distribution
// about 113M), which one query cannot load within the build's memory.
const ledgerHeavyRows = 500000

// walletRows counts the event attribute rows that name addr, up to limit+1.
func (s *Server) walletRows(addr string, limit int) (int64, error) {
	if s.flowShared != nil {
		return s.sharedCount(flowSharedKey{kind: flowSharedWalletRows, addr: addr, n: limit}, func() (int64, error) { return s.readWalletRows(addr, limit) })
	}
	return s.readWalletRows(addr, limit)
}

func (s *Server) readWalletRows(addr string, limit int) (int64, error) {
	var n int64
	err := s.db.Raw(`
SELECT (SELECT count(*) FROM (SELECT 1 FROM message_event_attributes WHERE left(value, 100) = left(@addr, 100) AND value = @addr LIMIT @lim) m)
     + (SELECT count(*) FROM (SELECT 1 FROM block_event_attributes WHERE left(value, 100) = left(@addr, 100) AND value = @addr LIMIT @lim) b)`,
		map[string]any{"addr": addr, "lim": limit + 1}).Scan(&n).Error
	return n, err
}

// walletRowsBefore decides the busy cutoff for a trace ending at end. A
// wallet whose lifetime rows are at most limit is under it before any end,
// and that count is returned. Otherwise its rows from blocks before end are
// counted, up to limit+1, so activity after a trace's as-of date cannot move
// a wallet across the cutoff.
func (s *Server) walletRowsBefore(addr string, limit int, end time.Time) (int64, error) {
	n, err := s.walletRows(addr, limit)
	if err != nil || n <= int64(limit) {
		return n, err
	}
	end = end.UTC()
	if s.flowShared != nil {
		return s.sharedCount(flowSharedKey{kind: flowSharedWalletRowsBefore, addr: addr, end: end, n: limit}, func() (int64, error) {
			return s.readWalletRowsBefore(addr, limit, end)
		})
	}
	return s.readWalletRowsBefore(addr, limit, end)
}

func (s *Server) readWalletRowsBefore(addr string, limit int, end time.Time) (int64, error) {
	var n int64
	err := s.db.Raw(`
SELECT (SELECT count(*) FROM (SELECT 1 FROM message_event_attributes a
          JOIN message_events me ON me.id = a.message_event_id
          JOIN messages m ON m.id = me.message_id
          JOIN txes x ON x.id = m.tx_id
          JOIN blocks b ON b.id = x.block_id
        WHERE left(a.value, 100) = left(@addr, 100) AND a.value = @addr AND b.time_stamp < @end LIMIT @lim) m)
     + (SELECT count(*) FROM (SELECT 1 FROM block_event_attributes a
          JOIN block_events be ON be.id = a.block_event_id
          JOIN blocks b ON b.id = be.block_id
        WHERE left(a.value, 100) = left(@addr, 100) AND a.value = @addr AND b.time_stamp < @end LIMIT @lim) b)`,
		map[string]any{"addr": addr, "lim": limit + 1, "end": end}).Scan(&n).Error
	return min(n, int64(limit)+1), err
}

// deferHeavyWallet records addr as deferred when it names more than
// ledgerHeavyRows attribute rows, and removes any rows stored for it, so no
// day is served from a row that later days were not appended to.
func (s *Server) deferHeavyWallet(chain, addr string) (bool, error) {
	n, err := s.heavyRows(chain, addr)
	if err != nil || n <= ledgerHeavyRows {
		return false, err
	}
	return true, s.deferWallet(chain, addr, n, nil)
}

// heavyRows is walletRows up to ledgerHeavyRows for the balance build. A
// module account whose block movements the index leaves out, or a validator's
// consensus-key account, counts as light: its walk refuses every day as
// incomplete without reading its events, so it is never deferred to a build
// that would rebuild it a segment at a time.
func (s *Server) heavyRows(chain, addr string) (int64, error) {
	if filteredModuleAccount(chain, addr) != "" {
		return 0, nil
	}
	if consensus, err := s.consensusAccount(chain, addr); err != nil || consensus {
		return 0, err
	}
	return s.walletRows(addr, ledgerHeavyRows)
}

// deferWallet records addr, naming n attribute rows, as deferred and removes
// any rows stored for it.
func (s *Server) deferWallet(chain, addr string, n int64, mark func(tx *gorm.DB) error) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Where("chain = ? AND address = ?", chain, addr).Delete(&BalanceDay{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			if err := fenceSupplyRollup(tx, chain, time.Time{}); err != nil {
				return err
			}
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&BalanceDeferred{Chain: chain, Address: addr, Rows: n}).Error; err != nil {
			return err
		}
		if mark != nil {
			return mark(tx)
		}
		return nil
	})
}

// storedHoldings is ledgerHoldings as stored, in base units.
type storedHoldings struct {
	Liquid          map[string]string `json:"liquid,omitempty"`
	Delegations     map[string]string `json:"delegations,omitempty"`
	Unbonding       map[string]string `json:"unbonding,omitempty"`
	DelegationError map[string]string `json:"delegation_error,omitempty"`
	UnbondingError  map[string]string `json:"unbonding_error,omitempty"`
}

func intStrings(m map[string]*big.Int) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v.String()
	}
	return out
}

func stringInts(m map[string]string) (map[string]*big.Int, error) {
	out := make(map[string]*big.Int, len(m))
	for k, v := range m {
		n, ok := new(big.Int).SetString(v, 10)
		if !ok {
			return nil, fmt.Errorf("stored amount %q for %s is not an integer", v, k)
		}
		out[k] = n
	}
	return out, nil
}

// encodeHoldings is canonical: encoding/json sorts map keys, so equal
// holdings encode to equal text.
func encodeHoldings(h ledgerHoldings) (string, error) {
	b, err := json.Marshal(storedHoldings{
		Liquid: intStrings(h.Liquid), Delegations: intStrings(h.Delegations), Unbonding: intStrings(h.Unbonding),
		DelegationError: intStrings(h.DelegationError), UnbondingError: intStrings(h.UnbondingError),
	})
	return string(b), err
}

func decodeHoldings(height int64, text string) (ledgerHoldings, error) {
	if h, ok := decodeHoldingsFast(height, text); ok {
		return h, nil
	}
	return decodeHoldingsJSON(height, text)
}

// decodeHoldingsJSON reads any stored holdings text with encoding/json.
func decodeHoldingsJSON(height int64, text string) (ledgerHoldings, error) {
	var st storedHoldings
	if err := json.Unmarshal([]byte(text), &st); err != nil {
		return ledgerHoldings{}, err
	}
	h := ledgerHoldings{Height: height}
	var err error
	for _, f := range []struct {
		dst *map[string]*big.Int
		src map[string]string
	}{{&h.Liquid, st.Liquid}, {&h.Delegations, st.Delegations}, {&h.Unbonding, st.Unbonding}, {&h.DelegationError, st.DelegationError}, {&h.UnbondingError, st.UnbondingError}} {
		if *f.dst, err = stringInts(f.src); err != nil {
			return ledgerHoldings{}, err
		}
	}
	return h, nil
}

// LedgerAddresses lists, ascending, the account addresses with the chain's
// prefix above after that indexed event attributes name, reading up to limit
// distinct values from each attribute table. It steps through the attribute
// value indexes one value at a time. next is where the following page
// starts, empty once every value has been read.
func (s *Server) LedgerAddresses(prefix, after string, limit int) (addrs []string, next string, err error) {
	lo, hi := prefix+"1", prefix+"2"
	if after > lo {
		lo = after
	}
	merged := map[string]bool{}
	// A table that filled the page has values past its last one unread, so
	// the page ends there, whatever the other table read beyond it.
	bound := hi
	for _, table := range []string{"message_event_attributes", "block_event_attributes"} {
		var values []string
		if err := s.db.Raw(fmt.Sprintf(`
WITH RECURSIVE r(v, n) AS (
  (SELECT left(value, 100), 1 FROM %[1]s WHERE left(value, 100) > @lo AND left(value, 100) < @hi ORDER BY left(value, 100) LIMIT 1)
  UNION ALL
  SELECT (SELECT left(value, 100) FROM %[1]s WHERE left(value, 100) > r.v AND left(value, 100) < @hi ORDER BY left(value, 100) LIMIT 1), n + 1
  FROM r WHERE r.v IS NOT NULL AND n < @limit)
SELECT v FROM r WHERE v IS NOT NULL ORDER BY n`, table), map[string]any{"lo": lo, "hi": hi, "limit": limit}).Scan(&values).Error; err != nil {
			return nil, "", fmt.Errorf("%s values: %w", table, err)
		}
		if len(values) == limit && values[len(values)-1] < bound {
			bound = values[len(values)-1]
		}
		for _, v := range values {
			if hrp, _, err := bech32.DecodeAndConvert(v); err == nil && hrp == prefix {
				merged[v] = true
			}
		}
	}
	out := make([]string, 0, len(merged))
	for v := range merged {
		if v <= bound {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	if bound != hi {
		next = bound
	}
	return out, next, nil
}

// NewLedgerNode is the serving node the API walks back from, configured by
// NODE_REST_API and NODE_RPC_API.
func NewLedgerNode() (*ledgerNode, error) { return newLedgerNode() }

// buildWalletDays stores addr's holdings at the end of each day that differ
// from the day before. Rows already stored in the span are replaced, so a
// rebuild after a correction leaves no stale row. A wallet too heavy to load
// whole is built a segment of blocks at a time once BuildDeferredBalanceDays
// has stored it, and deferred until then. mark, when set, runs in the same
// transaction as the write, so what it records commits with the rows or not
// at all.
func (s *Server) buildWalletDays(chain string, ids []int64, node *ledgerNode, addr string, days []time.Time, ends []heightTime, mark func(tx *gorm.DB) error) (int, error) {
	rows, deferRows, err := s.walletDayChange(chain, ids, node, addr, days, ends)
	if err != nil {
		return 0, err
	}
	return s.storeWalletDays(chain, addr, days, rows, deferRows, mark)
}

// storeWalletDays writes what walletDayChange gave for addr, and runs mark,
// in one transaction.
func (s *Server) storeWalletDays(chain, addr string, days []time.Time, rows []BalanceDay, deferRows int64, mark func(tx *gorm.DB) error) (int, error) {
	if deferRows > 0 {
		return 0, s.deferWallet(chain, addr, deferRows, mark)
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := replaceWalletDays(tx, chain, addr, days, rows); err != nil {
			return err
		}
		if mark != nil {
			return mark(tx)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(rows), nil
}

// reachedEnds refuses a walk anchored below the last of ends, as when the
// node restarted from older state: the days it does not reach would be
// stored as not reached and recorded built.
func reachedEnds(anchor int64, ends []heightTime) error {
	var end int64
	for _, e := range ends {
		end = max(end, e.Height)
	}
	if anchor < end {
		return belowEnd{anchor: anchor, end: end}
	}
	return nil
}

// belowEnd is a walk anchored below the end of a day it builds. The node
// catches up, so it is retried as a read that may succeed later.
type belowEnd struct{ anchor, end int64 }

func (e belowEnd) Error() string {
	return fmt.Sprintf("the node answers to height %d, below the end of the last day built at %d", e.anchor, e.end)
}

// walletDayChange is what buildWalletDays would store for addr, read without
// writing: the rows, or, for a heavy wallet it would defer, its attribute row
// count in deferRows.
func (s *Server) walletDayChange(chain string, ids []int64, node *ledgerNode, addr string, days []time.Time, ends []heightTime) (rows []BalanceDay, deferRows int64, err error) {
	n, err := s.heavyRows(chain, addr)
	if err != nil {
		return nil, 0, err
	}
	if n > ledgerHeavyRows {
		built, err := s.heavyWalletBuilt(chain, addr)
		if err != nil {
			return nil, 0, err
		}
		if !built {
			return nil, n, nil
		}
		got, anchor, failed, err := s.segmentedHoldings(chain, ids, node, []string{addr}, ends, ledgerSegmentBlocks, nil)
		if err != nil {
			return nil, 0, err
		}
		if err := reachedEnds(anchor, ends); err != nil {
			return nil, 0, err
		}
		if failed[addr] != nil {
			// The wallet cannot be built exactly a segment at a time now,
			// so it waits for the deferred build again.
			return nil, n, nil
		}
		rows, err = dayRows(s.db, chain, addr, days, ends, sameAnchor(len(days), anchor), got[addr])
		return rows, 0, err
	}
	rows, err = s.walletDayRows(chain, ids, node, addr, days, ends)
	return rows, 0, err
}

// heavyWalletBuilt reports whether a heavy wallet has stored rows and is not
// deferred: BuildDeferredBalanceDays built it, so later days extend its rows.
func (s *Server) heavyWalletBuilt(chain, addr string) (bool, error) {
	var deferred int64
	if err := s.db.Model(&BalanceDeferred{}).Where("chain = ? AND address = ?", chain, addr).Count(&deferred).Error; err != nil || deferred > 0 {
		return false, err
	}
	var rows int64
	err := s.db.Raw("SELECT count(*) FROM (SELECT 1 FROM tax_balance_days WHERE chain = ? AND address = ? LIMIT 1) r", chain, addr).Scan(&rows).Error
	return rows > 0, err
}

// walletDayRows walks addr back to the end of each day and keeps the days
// that differ from the day before, without writing anything.
func (s *Server) walletDayRows(chain string, ids []int64, node *ledgerNode, addr string, days []time.Time, ends []heightTime) ([]BalanceDay, error) {
	rebuilt, anchor, err := s.rebuildHoldings(chain, ids, node, addr, ends)
	if err != nil {
		return nil, err
	}
	if err := reachedEnds(anchor, ends); err != nil {
		return nil, err
	}
	return dayRows(s.db, chain, addr, days, ends, sameAnchor(len(days), anchor), rebuilt)
}

// sameAnchor is n copies of anchor.
func sameAnchor(n int, anchor int64) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = anchor
	}
	return out
}

// dayRows is the rebuilt days as rows, each walked back from its anchor,
// keeping those that differ from the day before; db reads the latest row
// stored ahead of the span.
func dayRows(db *gorm.DB, chain, addr string, days []time.Time, ends []heightTime, anchors []int64, rebuilt []walletDay) ([]BalanceDay, error) {
	var prev BalanceDay
	res := db.Where("chain = ? AND address = ? AND day < ?", chain, addr, days[0].Format(apiDateLayout)).Order("day DESC").Limit(1).Find(&prev)
	if res.Error != nil {
		return nil, res.Error
	}
	all := make([]BalanceDay, len(rebuilt))
	for i, r := range rebuilt {
		all[i] = BalanceDay{Chain: chain, Address: addr, Day: days[i], Height: ends[i].Height, AnchorHeight: anchors[i], Status: r.Status, Reason: r.Reason, Holdings: "{}"}
		if r.Status == "" {
			var err error
			if all[i].Holdings, err = encodeHoldings(r.Holdings); err != nil {
				return nil, err
			}
		}
	}
	var before *BalanceDay
	if res.RowsAffected > 0 {
		before = &prev
	}
	return changedDays(before, all), nil
}

// replaceWalletDays replaces addr's rows in the span of days with rows.
func replaceWalletDays(tx *gorm.DB, chain, addr string, days []time.Time, rows []BalanceDay) error {
	if err := tx.Where("chain = ? AND address = ? AND day BETWEEN ? AND ?", chain, addr, days[0].Format(apiDateLayout), days[len(days)-1].Format(apiDateLayout)).Delete(&BalanceDay{}).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	return tx.CreateInBatches(rows, 1000).Error
}

// SetDeferredWriteWait sets how long, in all, BuildDeferredBalanceDays waits
// for running appends to finish before it gives up without writing.
func (s *Server) SetDeferredWriteWait(d time.Duration) { s.deferredWriteWait = d }

// BuildDeferredBalanceDays stores the deferred wallets' holdings over the
// built span, walking them back together a segment of blocks at a time, and
// clears their deferral, so /balance serves them from stored rows and later
// appends extend them. only, when set, limits the build to those wallets.
// The rows are written under the build lock; when an append ran meanwhile,
// the days it added are walked too before anything is written.
func (s *Server) BuildDeferredBalanceDays(chain string, node *ledgerNode, segment int64, only []string, logf func(string, ...any)) error {
	build, err := s.balanceBuild(chain)
	if err != nil {
		return err
	}
	if build == nil {
		return errors.New("no balance build has finished yet")
	}
	if build.BuildingFrom != nil {
		return fmt.Errorf("a build of %s to %s is unfinished", build.BuildingFrom.Format(apiDateLayout), build.BuildingTo.Format(apiDateLayout))
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return err
	}
	var deferred []BalanceDeferred
	if err := s.db.Where("chain = ?", chain).Order("address").Find(&deferred).Error; err != nil {
		return err
	}
	want := map[string]bool{}
	for _, a := range only {
		want[a] = true
	}
	var addrs []string
	original := map[string]BalanceDeferred{}
	for _, d := range deferred {
		if len(want) == 0 || want[d.Address] {
			addrs = append(addrs, d.Address)
			original[d.Address] = d
		}
	}
	if len(addrs) == 0 {
		logf("balance days: no deferred wallet to build")
		return nil
	}
	from, to := *build.FromDay, *build.ToDay
	var days []time.Time
	var ends []heightTime
	var anchors []int64
	rebuilt := map[string][]walletDay{}
	// failed holds the wallets the segmented walk could not build exactly;
	// they stay deferred and nothing is written for them.
	failed := map[string]error{}
	walk := func(a, b time.Time) error {
		var dd []time.Time
		var de []heightTime
		for d := a; !d.After(b); d = d.AddDate(0, 0, 1) {
			ht, err := s.dayEndBlock(ids, d)
			if err != nil {
				return fmt.Errorf("end of %s: %w", d.Format(apiDateLayout), err)
			}
			dd, de = append(dd, d), append(de, ht)
		}
		logf("balance days: walking %d deferred wallets over %s to %s", len(addrs), a.Format(apiDateLayout), b.Format(apiDateLayout))
		got, anchor, walletErrs, err := s.segmentedHoldings(chain, ids, node, addrs, de, segment, logf)
		if err != nil {
			return err
		}
		if err := reachedEnds(anchor, de); err != nil {
			return err
		}
		for _, addr := range addrs {
			if e := walletErrs[addr]; e != nil && failed[addr] == nil {
				failed[addr] = e
				logf("balance days: a deferred wallet stays deferred: %v", e)
			}
			rebuilt[addr] = append(rebuilt[addr], got[addr]...)
		}
		for range dd {
			anchors = append(anchors, anchor)
		}
		days, ends = append(days, dd...), append(ends, de...)
		return nil
	}
	if err := walk(from, to); err != nil {
		return err
	}
	// waitLeft is the time left to wait for running appends; walking the
	// days they added does not use it.
	waitLeft := s.deferredWriteWait
	if waitLeft <= 0 {
		waitLeft = time.Hour
	}
	for {
		var busy bool
		var newTo time.Time
		stored, written := 0, 0
		err := s.lockBalanceBuild(chain, func(tx *gorm.DB, b *BalanceBuild) error {
			switch {
			case b.BuildingFrom != nil:
				return fmt.Errorf("a build of %s to %s started meanwhile; nothing was written", b.BuildingFrom.Format(apiDateLayout), b.BuildingTo.Format(apiDateLayout))
			case b.FromDay == nil || !b.FromDay.Equal(from):
				return errors.New("the built span's first day changed meanwhile; nothing was written")
			case b.AppendingTo != nil:
				busy = true
				return nil
			case b.ToDay.After(to):
				newTo = *b.ToDay
				return nil
			}
			stored, written = 0, 0
			for _, addr := range addrs {
				if failed[addr] != nil {
					continue
				}
				// An explicit reindex fence takes the wallet out of this
				// queue. Even if its rebuild finished while we walked, the
				// older prepared rows must not overwrite the corrected ones.
				var current BalanceDeferred
				res := tx.Where("chain = ? AND address = ?", chain, addr).Limit(1).Find(&current)
				if res.Error != nil {
					return res.Error
				}
				old := original[addr]
				if res.RowsAffected == 0 || !current.CreatedAt.Equal(old.CreatedAt) || current.Rows != old.Rows {
					continue
				}
				rows, err := dayRows(tx, chain, addr, days, ends, anchors, rebuilt[addr])
				if err == nil {
					err = replaceWalletDays(tx, chain, addr, days, rows)
				}
				if err != nil {
					return fmt.Errorf("%s: %w", addr, err)
				}
				stored, written = stored+len(rows), written+1
				if err := tx.Where("chain = ? AND address = ?", chain, addr).Delete(&BalanceDeferred{}).Error; err != nil {
					return err
				}
			}
			if written > 0 {
				return fenceSupplyRollup(tx, chain, from)
			}
			return nil
		})
		if err != nil {
			return err
		}
		switch {
		case busy:
			if waitLeft <= 0 {
				return errors.New("the build stayed busy with appends; nothing was written")
			}
			logf("balance days: an append is running; waiting to write")
			nap := min(30*time.Second, waitLeft)
			time.Sleep(nap)
			waitLeft -= nap
		case !newTo.IsZero():
			if err := walk(to.AddDate(0, 0, 1), newTo); err != nil {
				return err
			}
			to = newTo
		default:
			logf("balance days: built %d of %d deferred wallets over %s to %s, %d rows stored", written, len(addrs), from.Format(apiDateLayout), to.Format(apiDateLayout), stored)
			if len(failed) > 0 {
				return fmt.Errorf("%d deferred wallets could not be built segment by segment and stay deferred", len(failed))
			}
			return nil
		}
	}
}

// changedDays keeps the days whose holdings, status or reason differ from
// the day before; before is the latest row stored ahead of the span.
func changedDays(before *BalanceDay, all []BalanceDay) []BalanceDay {
	var rows []BalanceDay
	for _, row := range all {
		if before != nil && before.Status == row.Status && before.Reason == row.Reason && sameJSON(before.Holdings, row.Holdings) {
			continue
		}
		rows = append(rows, row)
		before = &rows[len(rows)-1]
	}
	return rows
}

// sameJSON compares stored holdings, which Postgres returns from jsonb in its
// own key order, with freshly encoded ones.
func sameJSON(a, b string) bool {
	if a == b {
		return true
	}
	var x, y storedHoldings
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	ea, _ := json.Marshal(x)
	eb, _ := json.Marshal(y)
	return string(ea) == string(eb)
}

// BuildBalanceDays stores every address's holdings at the end of each day
// from from to to, through the same walk-back the API runs. Addresses are
// built in batches; the build records the last address of each finished
// batch, so a restarted build with the same span resumes there. When every
// address is done the span joins the built span, which it must touch.
func (s *Server) BuildBalanceDays(chain, prefix string, node *ledgerNode, from, to time.Time, batch, workers int, logf func(string, ...any)) error {
	from, to = from.UTC().Truncate(24*time.Hour), to.UTC().Truncate(24*time.Hour)
	if to.Before(from) {
		return errors.New("the span ends before it starts")
	}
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
	var build BalanceBuild
	cursor := ""
	err = s.lockBalanceBuild(chain, func(tx *gorm.DB, b *BalanceBuild) error {
		if b.AppendingTo != nil {
			return fmt.Errorf("an append through %s is unfinished; finish it with -days-append first", b.AppendingTo.Format(apiDateLayout))
		}
		if err := fenceSupplyRollup(tx, chain, from); err != nil {
			return err
		}
		if b.FromDay != nil && (from.After(b.ToDay.AddDate(0, 0, 1)) || to.Before(b.FromDay.AddDate(0, 0, -1))) {
			return fmt.Errorf("the span %s to %s does not touch the built span %s to %s", from.Format(apiDateLayout), to.Format(apiDateLayout), b.FromDay.Format(apiDateLayout), b.ToDay.Format(apiDateLayout))
		}
		if b.BuildingFrom != nil && b.BuildingFrom.Equal(from) && b.BuildingTo.Equal(to) {
			cursor = b.Cursor
		} else if b.BuildingFrom != nil {
			return fmt.Errorf("a build of %s to %s is unfinished", b.BuildingFrom.Format(apiDateLayout), b.BuildingTo.Format(apiDateLayout))
		}
		b.BuildingFrom, b.BuildingTo, b.Cursor = &from, &to, cursor
		build = *b
		return tx.Save(b).Error
	})
	if err != nil {
		return err
	}
	if cursor != "" {
		logf("balance days: resuming %s to %s after %s", from.Format(apiDateLayout), to.Format(apiDateLayout), cursor)
	}
	// A wallet first built here, before the built span, has no row on the
	// span's first day, so its rows here would wrongly stay in force through
	// the span. It is built through the whole span instead.
	var fillDays []time.Time
	var fillEnds []heightTime
	if build.FromDay != nil && to.Before(*build.FromDay) {
		for d := *build.FromDay; !d.After(*build.ToDay); d = d.AddDate(0, 0, 1) {
			ht, err := s.dayEndBlock(ids, d)
			if err != nil {
				return fmt.Errorf("end of %s: %w", d.Format(apiDateLayout), err)
			}
			fillDays, fillEnds = append(fillDays, d), append(fillEnds, ht)
		}
	}
	walletDays := func(addr string) ([]time.Time, []heightTime, error) {
		if fillDays == nil {
			return days, ends, nil
		}
		var n int64
		if err := s.db.Model(&BalanceDay{}).Where("chain = ? AND address = ? AND day = ?", chain, addr, build.FromDay.Format(apiDateLayout)).Count(&n).Error; err != nil {
			return nil, nil, err
		}
		if n > 0 {
			return days, ends, nil
		}
		// Building it through the whole built span would delete and store
		// again its rows there, which a backward build never does. It keeps
		// the rows it has, and days before them read from the live walk.
		return nil, nil, nil
	}
	var built, stored, skipped int
	buildEach := func(addrs []string) error {
		var mu sync.Mutex
		var firstErr error
		work := make(chan string)
		var wg sync.WaitGroup
		for w := 0; w < max(workers, 1); w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for a := range work {
					wd, we, err := walletDays(a)
					n := 0
					if err == nil && wd == nil {
						mu.Lock()
						skipped++
						mu.Unlock()
						continue
					}
					if err == nil {
						n, err = s.buildWalletDays(chain, ids, node, a, wd, we, nil)
					}
					mu.Lock()
					if err != nil && firstErr == nil {
						firstErr = fmt.Errorf("%s: %w", a, err)
					}
					stored += n
					mu.Unlock()
				}
			}()
		}
		for _, a := range addrs {
			work <- a
		}
		close(work)
		wg.Wait()
		return firstErr
	}
	// A wallet behind the cursor was built by an earlier run, whose node may
	// have been behind and stored days it did not reach as not reached. A
	// rebuild now refuses such a node, so those wallets are built again
	// before the build resumes.
	if cursor != "" {
		redo, err := s.unreachedWallets(chain, from, to)
		if err != nil {
			return err
		}
		if len(redo) > 0 {
			logf("balance days: %d addresses have a day of %s to %s that reads as not reached, so they are rebuilt before the build resumes", len(redo), from.Format(apiDateLayout), to.Format(apiDateLayout))
			if err := buildEach(withWallets(nil, redo)); err != nil {
				return err
			}
		}
	}
	for {
		addrs, next, err := s.LedgerAddresses(prefix, cursor, batch)
		if err != nil {
			return err
		}
		if err := buildEach(addrs); err != nil {
			return err
		}
		built += len(addrs)
		if next == "" {
			break
		}
		cursor = next
		if err := s.db.Model(&BalanceBuild{}).Where("chain = ?", chain).Update("cursor", cursor).Error; err != nil {
			return err
		}
		logf("balance days: %d addresses built, %d rows stored", built, stored)
	}
	err = s.lockBalanceBuild(chain, func(tx *gorm.DB, b *BalanceBuild) error {
		if b.FromDay == nil || from.Before(*b.FromDay) {
			b.FromDay = &from
		}
		if b.ToDay == nil || to.After(*b.ToDay) {
			b.ToDay = &to
		}
		b.BuildingFrom, b.BuildingTo, b.Cursor = nil, nil, ""
		build = *b
		if err := fenceSupplyRollup(tx, chain, from); err != nil {
			return err
		}
		return tx.Save(b).Error
	})
	if err != nil {
		return err
	}
	if skipped > 0 {
		logf("balance days: %d addresses have no row on %s, so they keep the rows they have and read days before them live", skipped, buildFromDayText(fillDays))
	}
	logf("balance days: built %s to %s for %d addresses, %d rows stored; built span %s to %s", from.Format(apiDateLayout), to.Format(apiDateLayout), built, stored, build.FromDay.Format(apiDateLayout), build.ToDay.Format(apiDateLayout))
	return nil
}

// lockBalanceBuild runs change on the chain's build row, created when
// missing, holding the row's lock, so a build and an append never both start.
func (s *Server) lockBalanceBuild(chain string, change func(tx *gorm.DB, b *BalanceBuild) error) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&BalanceBuild{Chain: chain}).Error; err != nil {
			return err
		}
		var b BalanceBuild
		if err := buildFields(tx).Clauses(clause.Locking{Strength: "UPDATE"}).Where("chain = ?", chain).First(&b).Error; err != nil {
			return err
		}
		if err := refusePendingReindex(tx, chain); err != nil {
			return err
		}
		return change(tx, &b)
	})
}

// buildFields names BalanceBuild's columns instead of selecting *, so a column
// a newer image's migration adds to tax_balance_builds does not change the
// result type of statements a running API has cached (SQLSTATE 0A000).
func buildFields(db *gorm.DB) *gorm.DB { return db.Session(&gorm.Session{QueryFields: true}) }

// balanceBuild is the chain's stored build state, or nil before any build.
func (s *Server) balanceBuild(chain string) (*BalanceBuild, error) {
	var build BalanceBuild
	res := buildFields(s.db).Where("chain = ?", chain).Limit(1).Find(&build)
	if res.Error != nil || res.RowsAffected == 0 || build.FromDay == nil {
		return nil, res.Error
	}
	return &build, nil
}

// storedBalanceDay is addr's stored row in force at the end of day: its
// latest row on or before day, when day is in the built span. A pending
// reindex also fences later unbuilt days so they cannot walk partial history.
func (s *Server) storedBalanceDay(build *BalanceBuild, addr string, day time.Time) (BalanceDay, bool, error) {
	day = day.UTC().Truncate(24 * time.Hour)
	if build == nil || day.Before(*build.FromDay) {
		return BalanceDay{}, false, nil
	}
	var row BalanceDay
	res := s.db.Where("chain = ? AND address = ? AND day BETWEEN ? AND ?", build.Chain, addr, build.FromDay.Format(apiDateLayout), day.Format(apiDateLayout)).Order("day DESC").Limit(1).Find(&row)
	if res.Error != nil || res.RowsAffected == 0 {
		return BalanceDay{}, false, res.Error
	}
	if !storedRowInForce(build, day, row) {
		return BalanceDay{}, false, nil
	}
	return row, true, nil
}

// storedRowInForce is whether row, the latest stored row of its address on
// or before day (a UTC day in the built span), is in force at day: a day
// past the span has no row in force unless a pending reindex fences it.
func storedRowInForce(build *BalanceBuild, day time.Time, row BalanceDay) bool {
	return !day.After(*build.ToDay) || row.Status == balanceReindexPending
}

// storedBalanceDaysBatch is how many addresses one storedBalanceDays query
// asks for.
const storedBalanceDaysBatch = 1000

// storedBalanceDays is storedBalanceDay for many addresses: for each address
// with a stored row in force at the end of day, that row. Each address's row
// is picked by the same lookup storedBalanceDay makes, as one LATERAL probe
// per address, so the two agree row for row. Addresses are joined with
// commas, so one containing a comma is never asked for.
func (s *Server) storedBalanceDays(build *BalanceBuild, addrs []string, day time.Time) (map[string]BalanceDay, error) {
	day = day.UTC().Truncate(24 * time.Hour)
	out := map[string]BalanceDay{}
	if build == nil || day.Before(*build.FromDay) {
		return out, nil
	}
	ask := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a != "" && !strings.Contains(a, ",") {
			ask = append(ask, a)
		}
	}
	for i := 0; i < len(ask); i += storedBalanceDaysBatch {
		chunk := ask[i:min(i+storedBalanceDaysBatch, len(ask))]
		var rows []BalanceDay
		if err := s.db.Raw(`
SELECT d.chain, d.address, d.day, d.height, d.anchor_height, d.status, d.reason, d.holdings
FROM unnest(string_to_array(@addrs, ',')) AS w(address)
CROSS JOIN LATERAL (SELECT b.chain, b.address, b.day, b.height, b.anchor_height, b.status, b.reason, b.holdings FROM tax_balance_days b
  WHERE b.chain = @chain AND b.address = w.address AND b.day BETWEEN @from AND @day ORDER BY b.day DESC LIMIT 1) d`,
			map[string]any{"addrs": strings.Join(chunk, ","), "chain": build.Chain, "from": build.FromDay.Format(apiDateLayout), "day": day.Format(apiDateLayout)}).Scan(&rows).Error; err != nil {
			return nil, fmt.Errorf("stored balance days: %w", err)
		}
		for _, r := range rows {
			if storedRowInForce(build, day, r) {
				out[r.Address] = r
			}
		}
	}
	return out, nil
}

// buildFromDayText is the first day of fillDays, the built span's first day.
func buildFromDayText(fillDays []time.Time) string {
	if len(fillDays) == 0 {
		return ""
	}
	return fillDays[0].Format(apiDateLayout)
}
