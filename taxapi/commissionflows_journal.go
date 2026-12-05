package taxapi

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// A saved trace decided [From, prior) from the index as it then stood. Row
// ids only show rows added since; an indexer replay rewrites a row in place
// under its old id and can delete one, and both change what a full trace
// decides. The evidence change journal (OPS-817) records the block of every
// row written, rewritten or deleted in the tables a trace reads, and the
// addresses every written row names. A resume checks the journal entries the
// saved run could not see: none may name a block before the saved as-of (or
// no block at all), and every address they name counts as active in the new
// days, so its saved decisions are made again.
//
// A block is placed by its height against the first height at or after the
// saved as-of, as the index stood when the saved run began, so correcting a
// block's time cannot move an entry out of the saved period. A trace saved
// without its snapshot or that height cannot be checked and is traced in full.

// flowJournal is the change journal as a run holds it.
type flowJournal struct {
	install uint64
	// below is the oldest transaction id whose entries are all present.
	below   uint64
	trusted bool
	// meta digests the journal's tables, triggers and functions; any DDL
	// or reinstall changes it.
	meta   string
	blocks []flowJournalBlock
	links  []flowJournalLink
}

type flowJournalBlock struct {
	xid uint64
	// known is false for an entry with no block, or a block since removed.
	known  bool
	height int64
	time   time.Time
}

type flowJournalLink struct {
	xid uint64
	// addr is "" when the change could not be tied to an address.
	addr string
}

// pgSnapshot is a Postgres MVCC snapshot, xmin:xmax:xip.
type pgSnapshot struct {
	xmin, xmax uint64
	xip        map[uint64]bool
}

func parsePgSnapshot(s string) (pgSnapshot, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return pgSnapshot{}, fmt.Errorf("snapshot %q is not xmin:xmax:xip", s)
	}
	var p pgSnapshot
	var err error
	if p.xmin, err = strconv.ParseUint(parts[0], 10, 64); err != nil {
		return pgSnapshot{}, err
	}
	if p.xmax, err = strconv.ParseUint(parts[1], 10, 64); err != nil {
		return pgSnapshot{}, err
	}
	if p.xmax < p.xmin {
		return pgSnapshot{}, fmt.Errorf("snapshot xmax before xmin")
	}
	p.xip = map[uint64]bool{}
	if parts[2] != "" {
		for _, x := range strings.Split(parts[2], ",") {
			v, err := strconv.ParseUint(x, 10, 64)
			if err != nil {
				return pgSnapshot{}, err
			}
			p.xip[v] = true
		}
	}
	return p, nil
}

// visible is whether a transaction's writes were visible to the snapshot.
func (p pgSnapshot) visible(xid uint64) bool {
	return xid < p.xmin || (xid < p.xmax && !p.xip[xid])
}

// readFlowJournal reads the journal inside the caller's transaction, or nil
// when the database has none. since, when set, limits it to the entries that
// snapshot could not see. The journal is trusted only while its own trust
// flag holds and every trigger, function and foreign key it relies on is in
// place.
func readFlowJournal(tx *gorm.DB, since *pgSnapshot) (*flowJournal, error) {
	trust, err := readEvidenceTrust(tx)
	if err != nil {
		return nil, fmt.Errorf("commission change journal trust: %w", err)
	}
	if !trust.Installed {
		return nil, nil
	}
	var meta struct {
		Install string
		Below   string
	}
	if err := tx.Raw(`SELECT s.install_xid::text AS install, p.below::text AS below
  FROM report_evidence_state s, report_evidence_pruned p`).Scan(&meta).Error; err != nil {
		return nil, fmt.Errorf("commission change journal: %w", err)
	}
	j := &flowJournal{trusted: trust.ok(), meta: trust.Meta}
	if j.install, err = strconv.ParseUint(meta.Install, 10, 64); err != nil {
		return nil, fmt.Errorf("commission change journal install: %w", err)
	}
	if j.below, err = strconv.ParseUint(meta.Below, 10, 64); err != nil {
		return nil, fmt.Errorf("commission change journal horizon: %w", err)
	}
	// The journal's keys start with the transaction id, so the entries a
	// later snapshot could not see are a range read.
	floor := "0"
	if since != nil {
		floor = strconv.FormatUint(since.xmin, 10)
	}
	var blocks []struct {
		Xid    string
		Known  bool
		Height *int64
		Time   *time.Time
	}
	if err := tx.Raw(`SELECT l.xid::text AS xid, b.id IS NOT NULL AS known, b.height AS height, b.time_stamp AS time
  FROM report_evidence_log l LEFT JOIN blocks b ON b.id = l.block_id WHERE l.xid >= ?::xid8`, floor).Scan(&blocks).Error; err != nil {
		return nil, fmt.Errorf("commission change journal blocks: %w", err)
	}
	for _, b := range blocks {
		x, err := strconv.ParseUint(b.Xid, 10, 64)
		if err != nil {
			return nil, err
		}
		if since != nil && since.visible(x) {
			continue
		}
		e := flowJournalBlock{xid: x, known: b.Known && b.Time != nil && b.Height != nil}
		if e.known {
			e.height, e.time = *b.Height, b.Time.UTC()
		}
		j.blocks = append(j.blocks, e)
	}
	var links []struct {
		Xid     string
		Address string
	}
	if err := tx.Raw(`SELECT xid::text AS xid, coalesce(address, '') AS address FROM report_evidence_link WHERE xid >= ?::xid8`, floor).Scan(&links).Error; err != nil {
		return nil, fmt.Errorf("commission change journal links: %w", err)
	}
	for _, l := range links {
		x, err := strconv.ParseUint(l.Xid, 10, 64)
		if err != nil {
			return nil, err
		}
		if since != nil && since.visible(x) {
			continue
		}
		j.links = append(j.links, flowJournalLink{xid: x, addr: l.Address})
	}
	return j, nil
}

// flowJournalCheck is what the journal says about one saved trace.
type flowJournalCheck struct {
	reason string
	// active names every address a change since the saved run named.
	active map[string]bool
}

// before is whether an entry's block lies before the as-of whose first
// height is asOfHeight, or cannot be placed. A block past that height whose
// time now falls before asOf counts too: a full trace reads it there.
func (b flowJournalBlock) before(asOfHeight int64, asOf time.Time) bool {
	return !b.known || b.height < asOfHeight || b.time.Before(asOf)
}

// check reads the entries a saved run could not see. saved.Journal is the
// snapshot the saved run read its marks under and saved.AsOfHeight the
// first height at or after its as-of, prior.
func (j *flowJournal) check(saved flowHistoryMarks, prior time.Time) flowJournalCheck {
	if j == nil {
		return flowJournalCheck{reason: "no change journal to check the saved history against"}
	}
	if !j.trusted {
		return flowJournalCheck{reason: "the change journal is not trusted"}
	}
	if saved.Journal == "" {
		return flowJournalCheck{reason: "saved trace has no journal snapshot"}
	}
	if saved.AsOfHeight <= 0 {
		return flowJournalCheck{reason: "saved trace has no as-of height"}
	}
	snap, err := parsePgSnapshot(saved.Journal)
	if err != nil {
		return flowJournalCheck{reason: "saved trace journal snapshot unreadable"}
	}
	if snap.xmin < j.below || snap.xmin < j.install {
		return flowJournalCheck{reason: "the change journal does not reach back to the saved trace"}
	}
	for _, b := range j.blocks {
		if !snap.visible(b.xid) && b.before(saved.AsOfHeight, prior) {
			return flowJournalCheck{reason: "the index changed rows before the saved as-of"}
		}
	}
	out := flowJournalCheck{active: map[string]bool{}}
	for _, l := range j.links {
		if snap.visible(l.xid) {
			continue
		}
		if l.addr == "" {
			return flowJournalCheck{reason: "the index moved rows the change journal cannot name"}
		}
		out.active[l.addr] = true
	}
	return out
}

// flowSideTablesSQL checks the tables a trace reads that the change journal
// does not cover. The ledger scans and the channel lookup add their rows;
// one added after a snapshot, for a block before the height, is history a
// run reading under that snapshot did not see. A channel row has no block,
// so any new one counts. A row's xmin is its full transaction id only while
// ids have not wrapped, so a wrapped database refuses.
const flowSideTablesSQL = `SELECT
  pg_snapshot_xmax(pg_current_snapshot()) >= '4294967296'::xid8 AS wrapped,
  EXISTS (SELECT 1 FROM tax_fee_grants g JOIN txes x ON x.id = g.tx_id JOIN blocks b ON b.id = x.block_id
    WHERE NOT pg_visible_in_snapshot(g.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AND b.height < @height) AS fee_grants,
  EXISTS (SELECT 1 FROM tax_failed_tx_fees f JOIN txes x ON x.id = f.tx_id JOIN blocks b ON b.id = x.block_id
    WHERE NOT pg_visible_in_snapshot(f.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AND b.height < @height) AS failed_fees,
  EXISTS (SELECT 1 FROM tax_index_holes h WHERE NOT pg_visible_in_snapshot(h.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AND h.height < @height)
    OR EXISTS (SELECT 1 FROM tax_index_hole_addresses h WHERE NOT pg_visible_in_snapshot(h.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AND h.height < @height) AS holes,
  EXISTS (SELECT 1 FROM tax_validator_rates r WHERE NOT pg_visible_in_snapshot(r.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AND r.height < @height) AS rates,
  EXISTS (SELECT 1 FROM tax_ibc_channels c WHERE NOT pg_visible_in_snapshot(c.xmin::text::xid8, CAST(@snap AS pg_snapshot))) AS channels`

// flowSideTablesChanged says which unjournaled input gained rows below
// height since the snapshot snap, or "".
func flowSideTablesChanged(db *gorm.DB, snap string, height int64) (string, error) {
	var r struct {
		Wrapped, FeeGrants, FailedFees, Holes, Rates, Channels bool
	}
	if err := db.Raw(flowSideTablesSQL, map[string]any{"snap": snap, "height": height}).Scan(&r).Error; err != nil {
		return "", fmt.Errorf("commission side tables: %w", err)
	}
	switch {
	case r.Wrapped:
		return "transaction ids wrapped, so added rows cannot be told", nil
	case r.FeeGrants:
		return "fee grants were added before the as-of", nil
	case r.FailedFees:
		return "failed transaction fees were added before the as-of", nil
	case r.Holes:
		return "index holes were recorded before the as-of", nil
	case r.Rates:
		return "validator rates were added before the as-of", nil
	case r.Channels:
		return "an IBC channel's chain was recorded", nil
	}
	return "", nil
}

// flowSinceStart is one check, shared by every resumed trace that asked
// before it began, that nothing a resume relied on changed while this run
// went on. A full trace reading after such a change could decide otherwise.
type flowSinceStart struct {
	mu      sync.Mutex
	cond    *sync.Cond
	running bool
	started uint64
	done    uint64
	reason  string
	err     error
}

// after returns the result of a run of check that began after the call.
func (c *flowSinceStart) after(check func() (string, error)) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cond == nil {
		c.cond = sync.NewCond(&c.mu)
	}
	need := c.started + 1
	for c.done < need {
		if c.running {
			c.cond.Wait()
			continue
		}
		c.running = true
		c.started++
		seq := c.started
		c.mu.Unlock()
		reason, err := check()
		c.mu.Lock()
		c.running = false
		c.done, c.reason, c.err = seq, reason, err
		c.cond.Broadcast()
	}
	return c.reason, c.err
}

// sinceStart checks, after a resumed trace's reads, that no journal entry
// this run's snapshot could not see names a block before this run's as-of
// (or no block), that no unjournaled input gained such rows, and that the
// journal is the same installation, still trusted.
func (st *flowStateStore) sinceStart(asOf time.Time) (string, error) {
	return st.since.after(func() (string, error) {
		snap, err := parsePgSnapshot(st.marks.Journal)
		if err != nil || st.marks.AsOfHeight <= 0 || st.journal == nil {
			return "this run has no journal snapshot or as-of height to recheck against", nil
		}
		var reason string
		err = st.s.db.Transaction(func(tx *gorm.DB) error {
			now, err := readFlowJournal(tx, &snap)
			if err != nil {
				return err
			}
			switch {
			case now == nil || !now.trusted:
				reason = "the change journal is not trusted"
				return nil
			case now.install != st.journal.install || now.meta != st.journal.meta:
				reason = "the change journal changed during the run"
				return nil
			}
			for _, b := range now.blocks {
				if b.before(st.marks.AsOfHeight, asOf) {
					reason = "the index changed rows before the as-of during the run"
					return nil
				}
			}
			reason, err = flowSideTablesChanged(tx, st.marks.Journal, st.marks.AsOfHeight)
			return err
		})
		return reason, err
	})
}
