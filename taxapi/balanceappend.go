package taxapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BalanceAppended is a wallet the unfinished append through Through already
// rebuilt, so a rerun of the same days skips it.
type BalanceAppended struct {
	Chain   string    `gorm:"primaryKey"`
	Address string    `gorm:"primaryKey"`
	Through time.Time `gorm:"type:date"`
}

func (BalanceAppended) TableName() string { return "tax_balance_appended" }

// appendRetryWaits are the pauses before each retry of a wallet whose rebuild
// failed on a read that may succeed later.
var appendRetryWaits = []time.Duration{15 * time.Second, time.Minute, 4 * time.Minute, 10 * time.Minute}

// AppendBalanceDays extends the built span with the finished days after it,
// up to through. A wallet's holdings at the end of a day change only through
// what the chain records for it: an event naming it or its operator address,
// a fee it paid or a grant it covered, an index hole that names it, a change
// in the tokens per share of a validator it is staked with, or a slash
// reaching its unbonding entries. Only those wallets, and those whose last
// stored day could not be rebuilt, are rebuilt for the new days; every other
// wallet's last stored row stays in force, as it does within the span. A
// staker of a validator whose rate changed is rebuilt only when the tokens
// its unchanged shares show move at one of the day ends or its stored row
// cannot be trusted to equal its rebuild (appendStakes). A window this cannot
// bound (an index hole whose addresses are unknown, a slash of an unknown
// validator, or a double sign, which also reaches redelegations) is built for
// every address instead.
//
// Days are appended only once their blocks are all indexed and the ledger
// scan and the validator rates cover them; until then nothing is appended
// and those days keep walking back live.
//
// Changes to days already stored are read after the append, and the accounts
// they name are rebuilt last, in what is left of the run, which also ends the
// walks still going (balancestale.go).
// Neither holds back the new days, but a failure of either is the run's error.
// Its log ends with the counts of the queue, after the error of a run that
// failed.
func (s *Server) AppendBalanceDays(chain, prefix string, node *ledgerNode, through time.Time, workers int, logf func(string, ...any)) error {
	return s.appendBalanceDays(chain, prefix, node, through, workers, logf, nil)
}

// AppendBalanceDaysWithSlashScan keeps a failed optional scan inside the
// append's retry budget. No scan runs unless both append and stale repair
// succeeded; a failed run must not silently certify its follow-on work.
func (s *Server) AppendBalanceDaysWithSlashScan(chain, prefix string, node *ledgerNode, through time.Time, workers int, logf func(string, ...any)) error {
	return s.appendBalanceDays(chain, prefix, node, through, workers, logf, func() error {
		_, err := s.ScanRecentSlashes(chain, node, logf)
		if err != nil {
			return fmt.Errorf("slash scan: %w", err)
		}
		return nil
	})
}

func (s *Server) appendBalanceDays(chain, prefix string, node *ledgerNode, through time.Time, workers int, logf func(string, ...any), after func() error) (err error) {
	defer s.staleOutcome(chain, &err, logf)
	follow, marked := s.lookStale(chain, logf)
	began, budget := s.staleBudget(chain, time.Now())
	appended := s.appendNewDays(chain, prefix, node, through, workers, logf)
	if marked == nil && follow {
		marked = s.markStale(chain, prefix, logf)
	}
	if marked != nil {
		marked = fmt.Errorf("changed history: %w", marked)
		logf("balance days: %v", marked)
	}
	err = errors.Join(marked, budget, appended)
	if appended == nil && budget == nil {
		err = errors.Join(err, s.rebuildStale(chain, node, workers, began, s.staleOptions(), logf))
	}
	if err != nil {
		return err
	}
	return s.finishBalanceAppend(chain, after)
}

// finishBalanceAppend clears the shared retry budget only when every enabled
// phase succeeded. A scan failure leaves the saved start for the Job retry.
func (s *Server) finishBalanceAppend(chain string, after func() error) error {
	if after != nil {
		if err := after(); err != nil {
			return err
		}
	}
	return s.staleBudgetDone(chain)
}

// appendNewDays appends the finished days of AppendBalanceDays.
func (s *Server) appendNewDays(chain, prefix string, node *ledgerNode, through time.Time, workers int, logf func(string, ...any)) error {
	sp, err := s.nextAppend(chain, through, logf)
	if err != nil || sp == nil {
		return err
	}
	build, days, ends := sp.build, sp.days, sp.ends
	if sp.finish {
		if err := s.finishReached(chain, node, *build.BuildingTo); err != nil {
			return err
		}
		logf("balance days: finishing the build of %s to %s", build.BuildingFrom.Format(apiDateLayout), build.BuildingTo.Format(apiDateLayout))
		return s.BuildBalanceDays(chain, prefix, node, *build.BuildingFrom, *build.BuildingTo, 2000, workers, logf)
	}
	from, to := days[0], days[len(days)-1]

	plan, why, err := s.appendWallets(chain, prefix, sp.ids, node, sp.scan, build, sp.lo, days, ends)
	if err != nil {
		return err
	}
	if why != "" {
		logf("balance days: %s, so %s to %s is built for every address", why, from.Format(apiDateLayout), to.Format(apiDateLayout))
		return s.BuildBalanceDays(chain, prefix, node, from, to, 2000, workers, logf)
	}
	wallets := plan.wallets
	logf("balance days: %s to %s rebuilds %d addresses: %s", from.Format(apiDateLayout), to.Format(apiDateLayout), len(wallets), plan.summary())

	err = s.lockBalanceBuild(chain, func(tx *gorm.DB, b *BalanceBuild) error {
		if b.BuildingFrom != nil || !b.ToDay.Equal(*build.ToDay) {
			return errors.New("the build changed while the append was prepared")
		}
		if b.AppendingTo == nil || !b.AppendingTo.Equal(to) {
			if err := tx.Where("chain = ?", chain).Delete(&BalanceAppended{}).Error; err != nil {
				return err
			}
		}
		b.AppendingTo = &to
		return tx.Save(b).Error
	})
	if err != nil {
		return err
	}
	redo, err := s.unreachedWallets(chain, from, to)
	if err != nil {
		return err
	}
	if len(redo) > 0 {
		logf("balance days: %d addresses have a day of %s to %s that reads as not reached, so they are rebuilt whatever an earlier run recorded", len(redo), from.Format(apiDateLayout), to.Format(apiDateLayout))
		wallets = withWallets(wallets, redo)
	}
	hist, err := s.appendHistory(chain, sp.ids, build, wallets, days, ends)
	if err != nil {
		return err
	}
	if len(hist.fresh) > 0 {
		logf("balance days: %d of %d addresses have no stored day before %s, so each is walked over the whole built span first", len(hist.fresh), len(wallets), from.Format(apiDateLayout))
	}
	stored, err := s.appendEach(chain, wallets, to, workers, redo, func(a string, mark func(*gorm.DB) error) (int, error) {
		if hist.fresh[a] {
			n, done, err := s.buildFreshWalletDays(chain, sp.ids, node, a, hist, mark)
			if done || err != nil {
				return n, err
			}
		}
		return s.buildWalletDays(chain, sp.ids, node, a, days, ends, mark)
	}, logf)
	if err != nil {
		return err
	}
	if n := hist.held.Load(); n > 0 {
		logf("balance days: %d addresses stored for the first time held before %s, so their whole span is stored and %d earlier supply rollup days were added to", n, from.Format(apiDateLayout), hist.rollupDays.Load())
	}
	var supply []BalanceSupplyDay
	var fence BalanceSupplyFence
	if s.supplyRollup {
		start := time.Now()
		if err := s.db.Where("chain = ?", chain).Limit(1).Find(&fence).Error; err != nil {
			return err
		}
		var skip string
		supply, skip, err = s.appendSupplyRows(chain, wallets, from, to)
		if err != nil {
			return err
		}
		if skip != "" {
			logf("balance days: supply rollup not stored: %s; run -days-supply-backfill", skip)
		} else {
			logf("balance days: supply rollup of %d days from %d rebuilt addresses in %s", len(supply), len(wallets), time.Since(start).Round(time.Millisecond))
		}
	}
	err = s.lockBalanceBuild(chain, func(tx *gorm.DB, b *BalanceBuild) error {
		if err := tx.Where("chain = ?", chain).Delete(&BalanceAppended{}).Error; err != nil {
			return err
		}
		if len(supply) > 0 {
			var now BalanceSupplyFence
			if err := tx.Where("chain = ?", chain).Limit(1).Find(&now).Error; err != nil {
				return err
			}
			if now.ChangedAt.Equal(fence.ChangedAt) {
				if err := storeSupplyRows(tx, supply); err != nil {
					return err
				}
			} else {
				logf("balance days: stored days were rewritten while the supply rollup was summed, so it is not stored")
			}
		}
		b.ToDay, b.AppendingTo = &to, nil
		return tx.Save(b).Error
	})
	if err != nil {
		return err
	}
	logf("balance days: appended %s to %s, %d addresses rebuilt, %d rows stored", from.Format(apiDateLayout), to.Format(apiDateLayout), len(wallets), stored)
	return nil
}

// finishReached refuses to finish an unfinished build through to while the
// node, or the ledger scan, serves less than the last block of to: the
// rebuild would store the days it cannot reach as not reached and record
// them built.
func (s *Server) finishReached(chain string, node *ledgerNode, to time.Time) error {
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return err
	}
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return err
	}
	end, err := s.dayEndBlock(ids, to)
	if err != nil {
		return fmt.Errorf("end of %s: %w", to.Format(apiDateLayout), err)
	}
	tip, err := s.ledgerTip(ids, node, scan.FeeGrantsTo)
	if err != nil {
		return err
	}
	if tip.Height < end.Height {
		return fmt.Errorf("the node serves height %d, below the end of the unfinished build at %d", tip.Height, end.Height)
	}
	return nil
}

// appendSpan is what the next append covers: the finished days after the
// built span, the end of each, and lo, the end of the last built day. finish
// is set instead when a build of the days after the span is unfinished and
// must finish first.
type appendSpan struct {
	build  BalanceBuild
	ids    []int64
	scan   LedgerScan
	days   []time.Time
	ends   []heightTime
	lo     int64
	finish bool
}

// nextAppend finds the days an append through through covers. It is nil,
// with the reason logged, when there is nothing to append yet.
func (s *Server) nextAppend(chain string, through time.Time, logf func(string, ...any)) (*appendSpan, error) {
	if err := refusePendingReindex(s.db, chain); err != nil {
		return nil, err
	}
	var build BalanceBuild
	if err := buildFields(s.db).Where("chain = ?", chain).Limit(1).Find(&build).Error; err != nil {
		return nil, err
	}
	if build.ToDay == nil {
		logf("balance days: no build has finished yet, nothing appended")
		return nil, nil
	}
	if build.BuildingFrom != nil {
		if !build.BuildingFrom.Equal(build.ToDay.AddDate(0, 0, 1)) {
			logf("balance days: a build of %s to %s is unfinished, nothing appended", build.BuildingFrom.Format(apiDateLayout), build.BuildingTo.Format(apiDateLayout))
			return nil, nil
		}
		return &appendSpan{build: build, finish: true}, nil
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return nil, err
	}
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return nil, err
	}
	last, err := s.dayEndBlock(ids, *build.ToDay)
	if err != nil {
		return nil, fmt.Errorf("end of %s: %w", build.ToDay.Format(apiDateLayout), err)
	}
	through = through.UTC().Truncate(24 * time.Hour)
	if build.AppendingTo != nil && through.After(*build.AppendingTo) {
		// An append that stopped part way finishes its own days first, so
		// the wallets it already rebuilt are not rebuilt again.
		logf("balance days: finishing the append through %s", build.AppendingTo.Format(apiDateLayout))
		through = *build.AppendingTo
	}
	var days []time.Time
	var ends []heightTime
	for d := build.ToDay.AddDate(0, 0, 1); !d.After(through); d = d.AddDate(0, 0, 1) {
		ht, err := s.dayEndBlock(ids, d)
		if errors.Is(err, errBalanceNotReached) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("end of %s: %w", d.Format(apiDateLayout), err)
		}
		if ht.Height > scan.FeeGrantsTo {
			logf("balance days: the ledger scan has not reached the end of %s yet", d.Format(apiDateLayout))
			break
		}
		var recorded int64
		if err := s.db.Model(&ValidatorRateSample{}).Where("chain = ? AND height = ?", chain, ht.Height).Count(&recorded).Error; err != nil {
			return nil, err
		}
		if recorded == 0 {
			logf("balance days: validator rates at the end of %s are not recorded yet", d.Format(apiDateLayout))
			break
		}
		days, ends = append(days, d), append(ends, ht)
	}
	if len(days) == 0 {
		logf("balance days: nothing to append after %s yet", build.ToDay.Format(apiDateLayout))
		return nil, nil
	}
	from, to := days[0], days[len(days)-1]
	lo, hi := last.Height, ends[len(ends)-1].Height
	if missing, err := s.windowIndexed(ids, lo, hi); err != nil {
		return nil, err
	} else if missing > 0 {
		logf("balance days: %d blocks of %s to %s are not indexed yet, nothing appended", missing, from.Format(apiDateLayout), to.Format(apiDateLayout))
		return nil, nil
	}
	return &appendSpan{build: build, ids: ids, scan: scan, days: days, ends: ends, lo: lo}, nil
}

// unreachedWallets is the wallets with a day from from to to that reads as
// not reached: a row stored in the span, or the latest row before it, which
// stays in force on from while no row follows it, as a day equal to the one
// before is not stored. Every one of those days has ended, and a rebuild now
// refuses a node that has not reached them, so these rows were written by an
// older build whose node was behind, and an earlier run's record that it
// rebuilt the wallet does not hold.
func (s *Server) unreachedWallets(chain string, from, to time.Time) (map[string]bool, error) {
	var addrs []string
	err := s.db.Raw(`SELECT DISTINCT d.address FROM tax_balance_days d
WHERE d.chain = ? AND d.day <= ? AND d.status <> '' AND d.status = ?
  AND NOT EXISTS (SELECT 1 FROM tax_balance_days n WHERE n.chain = d.chain AND n.address = d.address AND n.day > d.day AND n.day <= ?)`,
		chain, to.Format(apiDateLayout), balanceNotReached, from.Format(apiDateLayout)).Scan(&addrs).Error
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		out[a] = true
	}
	return out, nil
}

// withWallets is wallets with every address of add it does not list, in
// order.
func withWallets(wallets []string, add map[string]bool) []string {
	have := make(map[string]bool, len(wallets))
	for _, a := range wallets {
		have[a] = true
	}
	var extra []string
	for a := range add {
		if !have[a] {
			extra = append(extra, a)
		}
	}
	sort.Strings(extra)
	return append(wallets[:len(wallets):len(wallets)], extra...)
}

// appendEach rebuilds each wallet with build, skipping those an earlier run
// of the append through to already rebuilt, other than those in redo, and
// recording each it finishes, so a run that stops part way resumes where it
// stopped. build writes a wallet's
// rows and runs mark, which records it rebuilt, in one transaction, so a
// wallet stopped part way has either both or neither. A rebuild that fails on
// a read that may succeed later is retried after each of appendRetryWaits.
// One wallet's failure does not stop the others; the first is returned once
// every wallet was tried.
func (s *Server) appendEach(chain string, wallets []string, to time.Time, workers int, redo map[string]bool, build func(addr string, mark func(*gorm.DB) error) (int, error), logf func(string, ...any)) (int, error) {
	var done []string
	if err := s.db.Model(&BalanceAppended{}).Where("chain = ? AND through = ?", chain, to.Format(apiDateLayout)).Pluck("address", &done).Error; err != nil {
		return 0, err
	}
	if len(done) > 0 {
		skip := make(map[string]bool, len(done))
		for _, a := range done {
			skip[a] = !redo[a]
		}
		left := wallets[:0:0]
		for _, a := range wallets {
			if !skip[a] {
				left = append(left, a)
			}
		}
		logf("balance days: resuming the append through %s, %d of %d addresses already rebuilt", to.Format(apiDateLayout), len(wallets)-len(left), len(wallets))
		wallets = left
	}
	var mu sync.Mutex
	var firstErr error
	var stored, finished int
	work := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < max(workers, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range work {
				mark := func(tx *gorm.DB) error {
					return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&BalanceAppended{Chain: chain, Address: a, Through: to}).Error
				}
				n, err := build(a, mark)
				for i := 0; err != nil && i < len(appendRetryWaits) && transientReadError(err); i++ {
					logf("balance days: %s: %v; retrying in %s", a, err, appendRetryWaits[i])
					time.Sleep(appendRetryWaits[i])
					n, err = build(a, mark)
				}
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", a, err)
				}
				stored += n
				if finished++; finished%5000 == 0 {
					logf("balance days: %d of %d addresses rebuilt, %d rows stored", finished, len(wallets), stored)
				}
				mu.Unlock()
			}
		}()
	}
	for _, a := range wallets {
		work <- a
	}
	close(work)
	wg.Wait()
	return stored, firstErr
}

// transientReadError reports whether err is a read that timed out, lost its
// connection or was refused by a busy or restarting server. A certificate or
// other configuration failure is not retried.
func transientReadError(err error) bool {
	var behind belowEnd
	if errors.As(err, &behind) {
		return true
	}
	var status *servicehttp.StatusError
	if errors.As(err, &status) {
		code := status.Code
		return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED)
}

// appendPlan is the wallets an append rebuilds, sorted, the stakers it
// leaves on their stored rows although a validator they stake with changed
// its rate, and how many wallets each rule added, in the order the rules ran.
type appendPlan struct {
	wallets []string
	skipped []string
	counts  []appendCount
}

type appendCount struct {
	rule string
	n    int
}

func (p appendPlan) summary() string {
	parts := make([]string, 0, len(p.counts)+1)
	for _, c := range p.counts {
		parts = append(parts, fmt.Sprintf("%s %d", c.rule, c.n))
	}
	parts = append(parts, fmt.Sprintf("stakers skipped with an unchanged stake %d (32-byte accounts %d)", len(p.skipped), len(p.skippedLong())))
	return strings.Join(parts, ", ")
}

// skippedLong is the skipped stakers that are 32-byte accounts, sorted as
// skipped is.
func (p appendPlan) skippedLong() []string {
	var out []string
	for _, a := range p.skipped {
		if moduleLengthAccount(a) {
			out = append(out, a)
		}
	}
	return out
}

// accountOf is the account an attribute value names: an account address
// with the prefix as itself, an operator address as its account.
func accountOf(prefix, v string) (string, bool) {
	hrp, _, err := bech32.DecodeAndConvert(v)
	switch {
	case err != nil:
	case hrp == prefix:
		return v, true
	case hrp == prefix+apiValoper:
		if acct, err := OperatorAccount(v); err == nil {
			return acct, true
		}
	}
	return "", false
}

// appendWallets plans the wallets whose holdings at the end of one of the
// days ending at ends may differ from their last stored row, the one in force
// at the end of block lo, or says why the window cannot be bounded.
func (s *Server) appendWallets(chain, prefix string, ids []int64, node *ledgerNode, scan LedgerScan, build BalanceBuild, lo int64, days []time.Time, ends []heightTime) (appendPlan, string, error) {
	var plan appendPlan
	hi := ends[len(ends)-1].Height
	tip, err := s.ledgerTip(ids, node, scan.FeeGrantsTo)
	if err != nil {
		return plan, "", err
	}
	// A wallet left on its stored row is one whose rebuild would store
	// nothing; below the window's end the rebuild stores days not reached.
	if tip.Height < hi {
		return plan, "", fmt.Errorf("the node serves height %d, below the end of the window at %d", tip.Height, hi)
	}
	out := map[string]bool{}
	add := func(v string) {
		if acct, ok := accountOf(prefix, v); ok {
			out[acct] = true
		}
	}
	counted := 0
	count := func(rule string) {
		plan.counts = append(plan.counts, appendCount{rule, len(out) - counted})
		counted = len(out)
	}

	var unknownHoles int64
	cleared, cp := s.clearedHoleCond("h")
	if err := s.db.Raw(`SELECT count(*) FROM tax_index_holes h WHERE h.chain = @chain AND h.height > @lo AND h.height <= @hi AND NOT h.addresses_known AND `+cleared,
		withParams(cp, map[string]any{apiChain: chain, "lo": lo, "hi": hi})).Scan(&unknownHoles).Error; err != nil {
		return plan, "", err
	}
	if unknownHoles > 0 {
		return plan, fmt.Sprintf("%d blocks in the window are missing transactions whose addresses are unknown", unknownHoles), nil
	}
	slashes, err := s.ledgerSlashes(ids, lo, hi, node, tip.Height, nil)
	var inc balanceIncomplete
	if errors.As(err, &inc) {
		return plan, inc.reason, nil
	}
	if err != nil {
		return plan, "", err
	}
	affected := map[string]bool{}
	for _, sl := range slashes {
		if sl.DoubleSign {
			return plan, fmt.Sprintf("%s was slashed for a double sign at height %d", sl.Validator, sl.Height), nil
		}
		affected[sl.Validator] = true
	}

	// Everything named from two blocks before the window, where a downtime
	// slash in it can reach new entries, up to the tip the stakers are read
	// at, so a staker who left a validator after the window is still found.
	rel, rp := s.effectiveRel()
	moves, mp := s.feeMovesRel()
	params := withParams(rp, mp, map[string]any{qpIDs: ids, "lo": lo - 2, "hi": tip.Height, "pattern": prefix + "%"})
	var named []string
	// Left to itself the planner scans every event attribute for a day's
	// blocks; walked from the blocks through the indexes it takes seconds.
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL enable_seqscan = off; SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off").Error; err != nil {
			return err
		}
		for _, q := range []string{
			`
SELECT DISTINCT a.value FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN messages m ON m.tx_id = x.id
JOIN message_events me ON me.message_id = m.id
JOIN message_event_attributes a ON a.message_event_id = me.id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi AND a.value LIKE @pattern`, `
SELECT DISTINCT a.value FROM blocks b
JOIN block_events be ON be.block_id = b.id
JOIN block_event_attributes a ON a.block_event_id = be.id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi AND a.value LIKE @pattern`, `
SELECT DISTINCT ad.address FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN fees f ON f.tx_id = x.id
JOIN addresses ad ON ad.id = f.payer_address_id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi`, `
SELECT DISTINCT ad.address FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN ` + moves + ` mv ON mv.tx_id = x.id
JOIN addresses ad ON ad.id = mv.payer_id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi`, `
SELECT DISTINCT g.granter FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN tax_fee_grants g ON g.tx_id = x.id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi`,
			// Rows whose effective inclusion is in the window, wherever the
			// row itself is dated.
			`
SELECT DISTINCT a.value FROM blocks b
JOIN ` + rel + ` p ON p.block_id = b.id
JOIN messages m ON m.tx_id = p.tx_id
JOIN message_events me ON me.message_id = m.id
JOIN message_event_attributes a ON a.message_event_id = me.id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi AND a.value LIKE @pattern`, `
SELECT DISTINCT ad.address FROM blocks b
JOIN ` + rel + ` p ON p.block_id = b.id
JOIN fees f ON f.tx_id = p.tx_id
JOIN addresses ad ON ad.id = f.payer_address_id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi`, `
SELECT DISTINCT ad.address FROM blocks b
JOIN ` + rel + ` p ON p.block_id = b.id
JOIN ` + moves + ` mv ON mv.tx_id = p.tx_id
JOIN addresses ad ON ad.id = mv.payer_id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi`, `
SELECT DISTINCT p.granter FROM blocks b
JOIN ` + rel + ` p ON p.block_id = b.id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi AND p.granter <> ''`,
		} {
			named = named[:0]
			if err := tx.Raw(q, params).Scan(&named).Error; err != nil {
				return err
			}
			for _, v := range named {
				add(v)
			}
		}
		return nil
	})
	if err != nil {
		return plan, "", fmt.Errorf("named addresses: %w", err)
	}
	count("named by an event, fee or grant")
	named = named[:0]
	if err := s.db.Model(&IndexHoleAddress{}).Where("chain = ? AND height > ? AND height <= ?", chain, lo, hi).Distinct().Pluck("address", &named).Error; err != nil {
		return plan, "", err
	}
	for _, v := range named {
		add(v)
	}
	count("named by an index hole")

	named = named[:0]
	if err := s.db.Raw(`
SELECT d.address FROM tax_balance_days d
WHERE d.chain = @chain AND d.status <> '' AND d.day BETWEEN @from AND @to
AND NOT EXISTS (SELECT 1 FROM tax_balance_days n
  WHERE n.chain = d.chain AND n.address = d.address AND n.day > d.day AND n.day <= @to)`,
		map[string]any{apiChain: chain, "from": build.FromDay.Format(apiDateLayout), "to": build.ToDay.Format(apiDateLayout)}).Scan(&named).Error; err != nil {
		return plan, "", fmt.Errorf("unbuilt wallets: %w", err)
	}
	for _, v := range named {
		add(v)
	}
	count("last stored day not built")

	heights := []int64{lo}
	for _, e := range ends {
		heights = append(heights, e.Height)
	}
	changed, err := s.changedRates(chain, heights)
	if err != nil {
		return plan, "", err
	}
	if plan.skipped, err = s.appendStakes(chain, prefix, ids, node, tip, heights, days, changed, affected, out, count); err != nil {
		return plan, "", err
	}

	plan.wallets = make([]string, 0, len(out))
	for a := range out {
		plan.wallets = append(plan.wallets, a)
	}
	sort.Strings(plan.wallets)
	sort.Strings(plan.skipped)
	return plan, "", nil
}

// Why a validator's stakers, or one staker, are all rebuilt rather than
// checked by their stake.
const (
	stakeSlashedInWindow = "staked with a validator slashed in the window"
	stakeMoved           = "stakers whose stake moved"
	stakeWhole           = "stakers of a changed validator kept whole"
	stakeKept            = "stakers kept"
	stakeSlashedAfter    = "stake or unbonding with a validator slashed after the window"
	stakeAfterSlash      = "stakers of a validator slashed after the window"
)

// appendStakes adds to out the stakers, read at the tip, whose holdings the
// rate changes between heights can move, and returns the stakers it leaves
// on their stored rows.
//
// Every staker of a validator slashed in the window is rebuilt. For the
// other validators whose rate changed, a staker no other rule named has no
// event, fee or grant from two blocks before the window up to the tip, so
// its shares on every validator at each day end are its shares at the tip,
// and its bank balance and unbonding entries are unchanged too (an unbonding
// entry changes only by a slash, a cancel or its completion, and the latter
// two name the delegator). What its rebuild shows on such a validator at a
// day end is then exactly what the walk shows for those shares at the
// recorded rate of that block (rateBook.shown), with no bound. Such a staker
// is left on its stored row only when that figure is the same at the end of
// the last built day and every new day, equal to the stake its last stored
// row before the new days holds, and that row is an exact, built one with no
// rows already in the new days.
//
// Every staker of a validator slashed after the window, up to the tip, is
// rebuilt too, whether or not its rate changed in the window: the rebuild
// walks back across that slash, which can bound an unbonding entry it
// reaches.
//
// Whatever leaves that reasoning in doubt rebuilds every staker of the
// validator, or of every validator: a slash after the window that cannot be
// attributed, unindexed blocks or an index hole of unknown addresses after
// the window (every validator with a rate recorded at a day end); a rate
// missing at a day end or proved absent; a validator at one token per share at the tip, which the walk
// takes as one throughout. A staker an index hole after the window names is
// always rebuilt, and a 32-byte account (a share record, an interchain
// account or a contract) is when the window reaches below
// shareRecordsNamedFrom (stakerKeptWhy).
func (s *Server) appendStakes(chain, prefix string, ids []int64, node *ledgerNode, tip heightTime, heights []int64, days []time.Time, changed, affected map[string]bool, out map[string]bool, count func(string)) ([]string, error) {
	hi := heights[len(heights)-1]
	whole := map[string]string{}
	for v := range affected {
		whole[v] = stakeSlashedInWindow
	}
	rest := map[string]bool{}
	for v := range changed {
		if whole[v] == "" {
			rest[v] = true
		}
	}
	narrow := map[string][]rateSample{}
	holeAfter := map[string]bool{}
	// What happened after the window is read whatever the rates did: a slash
	// there bounds the unbonding entries a rebuild walks back across, on a
	// validator whose rate in the window did not change too.
	why, slashedAfter, holeNamed, err := s.afterWindow(chain, ids, node, hi, tip)
	if err != nil {
		return nil, err
	}
	for _, v := range holeNamed {
		if acct, ok := accountOf(prefix, v); ok {
			holeAfter[acct] = true
		}
	}
	if why != "" {
		recorded, err := s.recordedValidators(chain, heights)
		if err != nil {
			return nil, err
		}
		for v := range recorded {
			if whole[v] == "" {
				whole[v] = why
			}
		}
		for v := range rest {
			if whole[v] == "" {
				whole[v] = why
			}
		}
		rest = nil
	}
	for v := range slashedAfter {
		if whole[v] == "" {
			whole[v] = stakeAfterSlash
		}
		delete(rest, v)
	}
	if len(rest) > 0 {
		rates, err := s.ratesAt(chain, heights)
		if err != nil {
			return nil, err
		}
		tipRates, err := node.validatorRates(tip.Height)
		if err != nil {
			return nil, fmt.Errorf("validator rates at height %d: %w", tip.Height, err)
		}
		var held map[string]string
		narrow, held = stakeValidators(rest, slashedAfter, rates, heights, tip.Height, tipRates, s.ledgerAbsent)
		for v, why := range held {
			whole[v] = why
		}
	}

	// Every staker of a validator kept whole, grouped by why.
	var order []string
	byWhy := map[string][]string{}
	for v, why := range whole {
		if byWhy[why] == nil {
			order = append(order, why)
		}
		byWhy[why] = append(byWhy[why], v)
	}
	sort.Slice(order, func(i, j int) bool {
		return order[i] == stakeSlashedInWindow || (order[j] != stakeSlashedInWindow && order[i] < order[j])
	})
	for _, why := range order {
		vs := byWhy[why]
		sort.Strings(vs)
		for _, v := range vs {
			dels, unb, err := node.stakers(v, tip.Height)
			if err != nil {
				return nil, fmt.Errorf("stakers of %s at height %d: %w", v, tip.Height, err)
			}
			for _, d := range dels {
				if acct, ok := accountOf(prefix, d.addr); ok {
					out[acct] = true
				}
			}
			for _, a := range unb {
				if acct, ok := accountOf(prefix, a); ok {
					out[acct] = true
				}
			}
		}
		if why == stakeSlashedInWindow || why == stakeAfterSlash {
			count(why)
		} else {
			count(stakeWhole + " (" + why + ")")
		}
	}

	// The stakers of the other validators, each checked by its stake.
	vs := make([]string, 0, len(narrow))
	for v := range narrow {
		vs = append(vs, v)
	}
	sort.Strings(vs)
	cand := map[string]*stakeCheck{}
	for _, v := range vs {
		dels, unb, err := node.stakers(v, tip.Height)
		if err != nil {
			return nil, fmt.Errorf("stakers of %s at height %d: %w", v, tip.Height, err)
		}
		samples := narrow[v]
		for _, d := range dels {
			acct, ok := accountOf(prefix, d.addr)
			if !ok || out[acct] {
				continue
			}
			c := cand[acct]
			if c == nil {
				c = &stakeCheck{}
				cand[acct] = c
			}
			if c.why != "" {
				continue
			}
			if !d.known {
				c.why = "delegator shares unreadable"
				continue
			}
			amt, moved := stakeShown(v, d.shares, samples)
			if moved {
				c.why = stakeMoved
				continue
			}
			c.want = append(c.want, stakeAmount{v, amt})
		}
		for _, a := range unb {
			acct, ok := accountOf(prefix, a)
			if !ok || out[acct] {
				continue
			}
			c := cand[acct]
			if c == nil {
				c = &stakeCheck{}
				cand[acct] = c
			}
			if c.why == "" && !c.has(v) {
				c.want = append(c.want, stakeAmount{v, nil})
			}
		}
	}
	var check []string
	for a, c := range cand {
		if c.why == "" {
			c.why = stakerKeptWhy(chain, heights[0], a, holeAfter)
		}
		if c.why == "" {
			check = append(check, a)
		}
	}
	sort.Strings(check)
	stored, err := s.storedStakes(chain, check, days[0], days[len(days)-1])
	if err != nil {
		return nil, err
	}
	var skipped []string
	for _, a := range check {
		c := cand[a]
		if c.why = stakeStoredReason(stored[a], c.want, slashedAfter); c.why == "" {
			skipped = append(skipped, a)
		}
	}
	whys := map[string]bool{}
	for _, c := range cand {
		if c.why != "" {
			whys[c.why] = true
		}
	}
	keptOrder := make([]string, 0, len(whys))
	for why := range whys {
		keptOrder = append(keptOrder, why)
	}
	sort.Slice(keptOrder, func(i, j int) bool {
		return keptOrder[i] == stakeMoved || (keptOrder[j] != stakeMoved && keptOrder[i] < keptOrder[j])
	})
	for _, why := range keptOrder {
		for a, c := range cand {
			if c.why == why {
				out[a] = true
			}
		}
		if why == stakeMoved {
			count(why)
		} else {
			count(stakeKept + " (" + why + ")")
		}
	}
	return skipped, nil
}

// stakeRecordUnnamed is why a 32-byte staker is rebuilt in a window that
// reaches below shareRecordsNamedFrom.
const stakeRecordUnnamed = "32-byte account in a window before redemptions name share records"

// stakerKeptWhy says why staker a, whose stake on the checked validators is
// unchanged, is rebuilt anyway rather than checked against its stored row, or
// "" to check it. lo is the end of the last built day.
//
// A 32-byte account (a share record, an interchain account or a contract)
// is checked like any other once the window, from two blocks below lo, lies
// where every message that moves a share record's delegation names the
// record: there its rebuild reads only events whose attribute is its address
// (ledgerStakeEvents, and shareRecordEventsFor only from messages that name
// it), which the planner's named query reads for every address, and the
// walk's one other 32-byte branch, the refusal below
// shareRecordsNamedFrom, is not reached. Below it a redemption can move a
// record without naming it, so it is rebuilt.
func stakerKeptWhy(chain string, lo int64, a string, holeAfter map[string]bool) string {
	switch {
	case moduleLengthAccount(a) && lo-2 < shareRecordsNamedFrom(chain):
		return stakeRecordUnnamed
	case holeAfter[a]:
		return "named by an index hole after the window"
	}
	return ""
}

// moduleLengthAccount says addr holds 32 bytes, as share record and
// interchain accounts do.
func moduleLengthAccount(addr string) bool {
	_, long := moduleLength(addr)
	return long
}

// stakeCheck is one staker of the validators checked by stake: why it is
// rebuilt, or the stake on each of those validators its stored row must
// hold to be left in force (nil for no delegation).
type stakeCheck struct {
	why  string
	want []stakeAmount
}

type stakeAmount struct {
	validator string
	amount    *big.Int
}

func (c *stakeCheck) has(v string) bool {
	for _, w := range c.want {
		if w.validator == v {
			return true
		}
	}
	return false
}

// afterWindow reads what happened between the end of the window, hi, and the
// tip that the stake check relies on. why is set when no staker can be
// checked by its stake; otherwise slashed is the validators slashed there
// and named the values the index holes there name.
func (s *Server) afterWindow(chain string, ids []int64, node *ledgerNode, hi int64, tip heightTime) (why string, slashed map[string]bool, named []string, err error) {
	slashed = map[string]bool{}
	if tip.Height <= hi {
		return "", slashed, nil, nil
	}
	missing, err := s.windowIndexed(ids, hi, tip.Height)
	if err != nil {
		return "", nil, nil, err
	}
	if missing > 0 {
		return fmt.Sprintf("%d blocks after the window are not indexed", missing), nil, nil, nil
	}
	var unknown int64
	cleared, cp := s.clearedHoleCond("h")
	if err := s.db.Raw(`SELECT count(*) FROM tax_index_holes h WHERE h.chain = @chain AND h.height > @lo AND h.height <= @hi AND NOT h.addresses_known AND `+cleared,
		withParams(cp, map[string]any{apiChain: chain, "lo": hi, "hi": tip.Height})).Scan(&unknown).Error; err != nil {
		return "", nil, nil, err
	}
	if unknown > 0 {
		return "an index hole after the window has unknown addresses", nil, nil, nil
	}
	slashes, err := s.ledgerSlashes(ids, hi, tip.Height, node, tip.Height, nil)
	var inc balanceIncomplete
	if errors.As(err, &inc) {
		return "a slash after the window cannot be attributed", nil, nil, nil
	}
	if err != nil {
		return "", nil, nil, err
	}
	for _, sl := range slashes {
		if sl.DoubleSign {
			return "a double sign after the window", nil, nil, nil
		}
		slashed[sl.Validator] = true
	}
	if err := s.db.Model(&IndexHoleAddress{}).Where("chain = ? AND height > ? AND height <= ?", chain, hi, tip.Height).Distinct().Pluck("address", &named).Error; err != nil {
		return "", nil, nil, err
	}
	return "", slashed, named, nil
}

// recordedValidators is every validator with a rate recorded at one of
// heights.
func (s *Server) recordedValidators(chain string, heights []int64) (map[string]bool, error) {
	var ops []string
	if err := s.db.Raw(`SELECT DISTINCT operator FROM tax_validator_rates WHERE chain = ? AND height IN ?`, chain, heights).Scan(&ops).Error; err != nil {
		return nil, fmt.Errorf("validators: %w", err)
	}
	out := make(map[string]bool, len(ops))
	for _, v := range ops {
		out[v] = true
	}
	return out, nil
}

// ratesAt reads every validator's recorded tokens and shares at heights,
// parsed as rateSamples parses them for the walk.
func (s *Server) ratesAt(chain string, heights []int64) (map[string]map[int64]validatorRate, error) {
	var rows []ValidatorRateSample
	if err := s.db.Raw(`SELECT chain, operator, height, tokens::text AS tokens, shares::text AS shares FROM tax_validator_rates WHERE chain = ? AND height IN ?`, chain, heights).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("validator rates: %w", err)
	}
	out := map[string]map[int64]validatorRate{}
	for _, r := range rows {
		tokens, err := parseInt(r.Tokens)
		if err != nil {
			return nil, fmt.Errorf("validator rate tokens %q: %w", r.Tokens, err)
		}
		shares, err := decimal.NewFromString(r.Shares)
		if err != nil {
			return nil, fmt.Errorf("validator rate shares %q: %w", r.Shares, err)
		}
		if out[r.Operator] == nil {
			out[r.Operator] = map[int64]validatorRate{}
		}
		out[r.Operator][r.Height] = validatorRate{Tokens: tokens, Shares: shares}
	}
	return out, nil
}

// stakeValidators splits the changed validators into those whose stakers
// are checked by their stake, each with its rate at every height as the walk
// from tipHeight reads it, and those whose stakers are all rebuilt, with
// why. The walk takes the rate at a height below the tip from the recorded
// sample there and at the tip from the node, and takes a validator at one
// token per share at the tip, with no slash, as one throughout.
func stakeValidators(changed, slashedAfter map[string]bool, rates map[string]map[int64]validatorRate, heights []int64, tipHeight int64, tipRates map[string]validatorRate, absent map[AbsentAt]bool) (map[string][]rateSample, map[string]string) {
	narrow, whole := map[string][]rateSample{}, map[string]string{}
	for v := range changed {
		at, ok := tipRates[v]
		switch {
		case slashedAfter[v]:
			whole[v] = "slashed after the window"
			continue
		case !ok:
			whole[v] = "not a validator at the tip"
			continue
		case at.unit():
			whole[v] = "one token per share at the tip"
			continue
		}
		var samples []rateSample
		for _, h := range heights {
			r, ok := rates[v][h]
			if h == tipHeight {
				r = at
			}
			if !ok && h != tipHeight {
				whole[v] = "rate not recorded at every day end"
				break
			}
			if _, ok := r.rate(); !ok {
				whole[v] = "no delegator shares at a day end"
				break
			}
			if absent[AbsentAt{v, h}] {
				whole[v] = "proved absent at a day end"
				break
			}
			samples = append(samples, rateSample{h, r})
		}
		if whole[v] == "" {
			narrow[v] = samples
		}
	}
	return narrow, whole
}

// stakeShown is what the walk shows for shares sh on v at the end of each
// sample's block when a recorded rate falls on that block: the shares times
// the rate as chainTokens rounds them, with no bound. amt is the figure at
// the first sample; moved is set when a later figure differs, or a figure is
// bounded or cannot be read.
func stakeShown(v string, sh decimal.Decimal, samples []rateSample) (amt *big.Int, moved bool) {
	book := rateBook{unit: map[string]bool{}, samples: map[string][]rateSample{v: samples}, slashes: map[string][]ledgerSlash{}, unread: map[rateRead]bool{}, absent: map[rateRead]bool{}}
	for i, smp := range samples {
		got, bound, err := book.shown(v, smp.Height, shareSpan{sh, sh})
		if err != nil || bound.Sign() != 0 {
			return nil, true
		}
		if i == 0 {
			amt = got
		} else if got.Cmp(amt) != 0 {
			return nil, true
		}
	}
	return amt, false
}

// storedStake is a staker's last stored row before the new days, and
// whether it has rows in them already.
type storedStake struct {
	Address  string
	Found    bool
	Status   string
	Holdings string
	Inside   bool
}

const storedStakeBatch = 2000

// storedStakes reads each address's last stored row before first and
// whether it has a row from first to last.
func (s *Server) storedStakes(chain string, addrs []string, first, last time.Time) (map[string]storedStake, error) {
	out := make(map[string]storedStake, len(addrs))
	for i := 0; i < len(addrs); i += storedStakeBatch {
		chunk := addrs[i:min(i+storedStakeBatch, len(addrs))]
		var rows []storedStake
		if err := s.db.Raw(`
SELECT w.address, d.found IS NOT NULL AS found, COALESCE(d.status, '') AS status, COALESCE(d.holdings::text, '') AS holdings, n.inside IS NOT NULL AS inside
FROM unnest(string_to_array(@addrs, ',')) AS w(address)
LEFT JOIN LATERAL (SELECT true AS found, b.status, b.holdings FROM tax_balance_days b
  WHERE b.chain = @chain AND b.address = w.address AND b.day < @first ORDER BY b.day DESC LIMIT 1) d ON true
LEFT JOIN LATERAL (SELECT true AS inside FROM tax_balance_days b
  WHERE b.chain = @chain AND b.address = w.address AND b.day BETWEEN @first AND @last LIMIT 1) n ON true`,
			map[string]any{"addrs": strings.Join(chunk, ","), apiChain: chain, "first": first.Format(apiDateLayout), "last": last.Format(apiDateLayout)}).Scan(&rows).Error; err != nil {
			return nil, fmt.Errorf("stored stakes: %w", err)
		}
		for _, r := range rows {
			if s.appendStoredBefore {
				r.Inside = false
			}
			out[r.Address] = r
		}
	}
	return out, nil
}

// stakeStoredReason says why a staker's stored row may not be what its
// rebuild gives for the new days, or "" when the row is an exact, built one,
// the staker has no rows in the new days yet, the row holds the stake want
// names on each of its validators (none for a nil amount), and none of the
// validators it delegates to or unbonds from is in slashedAfter: the rebuild
// walks back from the tip across such a slash, which can bound an unbonding
// entry it reaches.
func stakeStoredReason(st storedStake, want []stakeAmount, slashedAfter map[string]bool) string {
	switch {
	case !st.Found:
		return "no stored day before the new days"
	case st.Inside:
		return "rows already stored in the new days"
	case st.Status != "":
		return "last stored day not built"
	}
	var h storedHoldings
	if err := json.Unmarshal([]byte(st.Holdings), &h); err != nil {
		return "stored holdings unreadable"
	}
	if len(h.DelegationError) > 0 || len(h.UnbondingError) > 0 {
		return "stored day is bounded"
	}
	for _, held := range []map[string]string{h.Delegations, h.Unbonding} {
		for v := range held {
			if slashedAfter[v] {
				return stakeSlashedAfter
			}
		}
	}
	for _, w := range want {
		got, ok := h.Delegations[w.validator]
		if w.amount == nil || w.amount.Sign() == 0 {
			if ok {
				return "stored stake differs"
			}
			continue
		}
		n, valid := new(big.Int).SetString(got, 10)
		if !ok || !valid || n.Cmp(w.amount) != 0 {
			return "stored stake differs"
		}
	}
	return ""
}

// changedRates is every validator whose tokens per share differ between two
// consecutive heights, or that is recorded at one and not the other.
func (s *Server) changedRates(chain string, heights []int64) (map[string]bool, error) {
	var rows []ValidatorRateSample
	if err := s.db.Raw(`SELECT chain, operator, height, tokens::text AS tokens, shares::text AS shares FROM tax_validator_rates WHERE chain = ? AND height IN ?`, chain, heights).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("validator rates: %w", err)
	}
	at := map[int64]map[string][2]decimal.Decimal{}
	for _, r := range rows {
		t, err := decimal.NewFromString(r.Tokens)
		if err != nil {
			return nil, fmt.Errorf("validator rate tokens %q: %w", r.Tokens, err)
		}
		sh, err := decimal.NewFromString(r.Shares)
		if err != nil {
			return nil, fmt.Errorf("validator rate shares %q: %w", r.Shares, err)
		}
		if at[r.Height] == nil {
			at[r.Height] = map[string][2]decimal.Decimal{}
		}
		at[r.Height][r.Operator] = [2]decimal.Decimal{t, sh}
	}
	for _, h := range heights {
		if len(at[h]) == 0 {
			return nil, fmt.Errorf("no validator rates are recorded at height %d", h)
		}
	}
	out := map[string]bool{}
	for i := 1; i < len(heights); i++ {
		a, b := at[heights[i-1]], at[heights[i]]
		for v, x := range a {
			y, ok := b[v]
			if !ok || !x[0].Mul(y[1]).Equal(y[0].Mul(x[1])) {
				out[v] = true
			}
		}
		for v := range b {
			if _, ok := a[v]; !ok {
				out[v] = true
			}
		}
	}
	return out, nil
}

// stakerShares is a delegator of a validator and its delegator shares;
// known is false when the node's shares could not be read.
type stakerShares struct {
	addr   string
	shares decimal.Decimal
	known  bool
}

// stakers lists the delegators, with their shares, and the unbonding
// delegators of validator v at height.
func (n *ledgerNode) stakers(v string, height int64) ([]stakerShares, []string, error) {
	var dels []stakerShares
	err := n.paged("/cosmos/staking/v1beta1/validators/"+v+"/delegations", height, func(get func(any) error) (pageResp, error) {
		var body struct {
			DelegationResponses []struct {
				Delegation struct {
					DelegatorAddress string `json:"delegator_address"`
					Shares           string `json:"shares"`
				} `json:"delegation"`
			} `json:"delegation_responses"`
			Pagination pageResp `json:"pagination"`
		}
		if err := get(&body); err != nil {
			return pageResp{}, err
		}
		for _, d := range body.DelegationResponses {
			sh, err := decimal.NewFromString(d.Delegation.Shares)
			dels = append(dels, stakerShares{addr: d.Delegation.DelegatorAddress, shares: sh, known: err == nil})
		}
		return body.Pagination, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("delegations: %w", err)
	}
	var unb []string
	err = n.paged("/cosmos/staking/v1beta1/validators/"+v+"/unbonding_delegations", height, func(get func(any) error) (pageResp, error) {
		var body struct {
			UnbondingResponses []struct {
				DelegatorAddress string `json:"delegator_address"`
			} `json:"unbonding_responses"`
			Pagination pageResp `json:"pagination"`
		}
		if err := get(&body); err != nil {
			return pageResp{}, err
		}
		for _, u := range body.UnbondingResponses {
			unb = append(unb, u.DelegatorAddress)
		}
		return body.Pagination, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("unbonding delegations: %w", err)
	}
	return dels, unb, nil
}
