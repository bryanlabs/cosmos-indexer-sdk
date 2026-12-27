package taxapi

import (
	"time"

	"gorm.io/gorm"
)

// StalePlan is what the next run would find to rebuild: the queue it would
// work from, by what it would do with each account.
type StalePlan struct {
	// NoStart is set before the first run, which only stores the point
	// changes are followed from.
	NoStart bool
	Since   time.Time
	// Blocks and Txes changed since then.
	Blocks, Txes int
	// Queued accounts wait from earlier runs; Found ones are new.
	Queued, Found int
	// Rebuild accounts would be walked, First of them with no stored day
	// yet; how many differ is known only from the walk.
	Rebuild, First int
	// Held counts the rest by reason.
	Held map[string]int
	// Unnamed changes name no block or account.
	Unnamed int64
}

// Total is the size of the queue the next run would work from.
func (p StalePlan) Total() int { return p.Queued + p.Found }

// StaleDryRun reads what the next run would queue and counts it by reason.
// It writes nothing, walks nothing and asks no node.
func (s *Server) StaleDryRun(chain, prefix string, opts StaleOptions) (StalePlan, error) {
	p := StalePlan{Held: map[string]int{}}
	if ok, err := staleTables(s.db); err != nil || !ok {
		p.NoStart = err == nil
		return p, err
	}
	var queue []BalanceStale
	if err := s.db.Where("chain = ?", chain).Order("address").Find(&queue).Error; err != nil {
		return p, err
	}
	p.Queued = len(queue)
	found := staleFound{}
	since, err := s.staleSince(chain)
	if err != nil {
		return p, err
	}
	if since == nil {
		p.NoStart = true
	} else {
		p.Since, p.Unnamed = since.cur.ReadAt, since.cur.Unnamed
		if found, err = s.staleChanges(chain, prefix, since.ids, since.cur.Snapshot, since.span); err != nil {
			return p, err
		}
		p.Blocks, p.Txes = found.blocks, found.txes
		p.Unnamed += found.unnamed
	}
	var addrs []string
	for _, q := range queue {
		again := found.accounts[q.Address]
		delete(found.accounts, q.Address)
		// A new change clears what an earlier run held the account for,
		// but does not make its walk shorter.
		if q.Held == staleHeldLong || (q.Held != "" && !again && !opts.Held) {
			p.Held[q.Held]++
			continue
		}
		addrs = append(addrs, q.Address)
	}
	p.Found = len(found.accounts)
	for a := range found.accounts {
		addrs = append(addrs, a)
	}
	consensus, err := s.mainnetConsensus(chain)
	if err != nil {
		return p, err
	}
	for _, a := range addrs {
		why, first, err := s.stalePlanned(chain, a, consensus[a], opts)
		switch {
		case err != nil:
			return p, err
		case why != "":
			p.Held[why]++
		default:
			p.Rebuild++
			if first {
				p.First++
			}
		}
	}
	return p, nil
}

// stalePlanned is why a run would hold one queued account, as far as that
// shows without walking it, and whether it has no stored day.
func (s *Server) stalePlanned(chain, addr string, consensus bool, opts StaleOptions) (why string, first bool, err error) {
	var at struct{ Kept, Deferred, Fenced, Stored bool }
	if err := s.db.Raw(`SELECT
 EXISTS (SELECT 1 FROM tax_balance_holds WHERE chain = @chain AND address = @addr) AS kept,
 EXISTS (SELECT 1 FROM tax_balance_deferred WHERE chain = @chain AND address = @addr) AS deferred,
 EXISTS (SELECT 1 FROM tax_balance_days WHERE chain = @chain AND address = @addr
   AND (status = @pending OR (status = @incomplete AND starts_with(reason, @fence)))) AS fenced,
 EXISTS (SELECT 1 FROM tax_balance_days WHERE chain = @chain AND address = @addr) AS stored`,
		map[string]any{apiChain: chain, qpAddr: addr, "pending": balanceReindexPending, "incomplete": balanceIncompleteS, "fence": spanFenceReasonPrefix}).Scan(&at).Error; err != nil {
		return "", false, err
	}
	switch {
	case at.Kept:
		return staleHeldKept, false, nil
	case at.Deferred:
		return staleHeldDeferred, false, nil
	case at.Fenced:
		return staleHeldFenced, false, nil
	case consensus:
		return staleHeldClass, false, nil
	}
	if opts.Rows >= 0 && filteredModuleAccount(chain, addr) == "" {
		n, err := s.walletRows(addr, opts.Rows)
		if err != nil {
			return "", false, err
		}
		if n > int64(opts.Rows) {
			return staleHeldBusy, false, nil
		}
	}
	return "", !at.Stored, nil
}

// staleSince is where one read of changes starts and which heights it takes
// in.
type staleSince struct {
	cur  BalanceStaleCursor
	ids  []int64
	span staleSpan
}

// staleSpan bounds the heights whose changes can move a stored day: above
// floor, every change up to settled, and up to ceil those of a block that
// was indexed before.
type staleSpan struct{ floor, settled, ceil int64 }

// staleSince reads the saved start and the bounds of the stored days; it is
// nil before either exists.
func (s *Server) staleSince(chain string) (*staleSince, error) {
	build, err := s.balanceBuild(chain)
	if err != nil || build == nil || build.ToDay == nil {
		return nil, err
	}
	var out staleSince
	res := s.db.Where("chain = ?", chain).Limit(1).Find(&out.cur)
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	if out.ids, err = s.chainRowIDs(chain); err != nil {
		return nil, err
	}
	if out.cur.ReadTo != "" {
		out.span = staleSpan{floor: out.cur.ReadFloor, settled: out.cur.ReadSettled, ceil: out.cur.ReadCeil}
		return &out, nil
	}
	out.span, err = s.staleBounds(chain, out.ids, *build)
	return &out, err
}

// backwardBuild is the chain's unfinished backward build, or nil.
func backwardBuild(tx *gorm.DB, chain string) (*BalanceBackBuild, error) {
	var b BalanceBackBuild
	res := tx.Where("chain = ?", chain).Limit(1).Find(&b)
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	return &b, nil
}
