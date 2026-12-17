package taxapi

import (
	"database/sql"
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
	if saved.JournalMeta == "" {
		return flowJournalCheck{reason: "saved trace has no journal metadata"}
	}
	if saved.JournalMeta != j.meta {
		return flowJournalCheck{reason: "the change journal's tables or triggers changed since the saved trace"}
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
			case snap.xmin < now.below:
				reason = "the change journal was pruned past this run's start"
				return nil
			}
			for _, b := range now.blocks {
				if b.before(st.marks.AsOfHeight, asOf) {
					reason = "the index changed rows before the as-of during the run"
					return nil
				}
			}
			reason, err = flowSidesChanged(tx, st.marks.Journal, st.rowIDs, st.marks.AsOfHeight, st.marks.Sides)
			return err
		}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		return reason, err
	})
}

// flowSideMarks is what a run saw of the inputs the change journal does not
// cover. The ledger scans only add fee grants, failed fees and rates, so a
// count of the rows its snapshot saw tells a later reader whether any of
// them was since removed or rewritten; the added ones are checked by height
// (flowSideTablesSQL). The index holes, their addresses and clearances, and
// the IBC channels are small and change an opening or a destination at any
// height, so their whole contents are digested and any change refuses.
//
// The block events and their attributes are wallet history (unbonding
// completions, slashes, begin and end block transfers) the journal does not
// cover, and the indexer upserts them in place when it indexes a block again.
// Their counts are the rows the snapshot saw, less those of the traced
// chain's blocks at or after the as-of height, so a rewritten or removed one
// lowers the count a later reader sees under that snapshot, and one added
// there is found by the same read (flowBlockEventsChanged). Rows of the
// traced chain's later blocks are the new days a resume reads again, so
// rewriting them refuses nothing. Rows of any other chain count at every
// height: the busy-wallet read takes attributes of every chain by time, so
// another chain's heights say nothing about the as-of. Their types and
// attribute keys, and the transaction inclusions the ledger reads decide which
// copy of a transaction took effect, are small and digested whole.
type flowSideMarks struct {
	FeeGrants       int64  `json:",omitempty"`
	FailedFees      int64  `json:",omitempty"`
	Rates           int64  `json:",omitempty"`
	BlockEvents     int64  `json:",omitempty"`
	BlockEventAttrs int64  `json:",omitempty"`
	Holes           string `json:",omitempty"`
	Channels        string `json:",omitempty"`
	Kinds           string `json:",omitempty"`
}

// flowSideMarkTables are the tables flowSideMarks reads.
var flowSideMarkTables = []string{"tax_fee_grants", "tax_failed_tx_fees", "tax_validator_rates",
	"tax_index_holes", "tax_index_hole_addresses", "tax_index_hole_clearances", "tax_ibc_channels",
	"block_events", "block_event_attributes", "block_event_types", "block_event_attribute_keys", "tax_tx_inclusions"}

// flowSideDigestSQL digests the hole tables, the channels, and the block
// event types, attribute keys and transaction inclusions. Rows are read
// as text under a fixed time zone and date style so every session digests
// the same contents alike.
const flowSideDigestSQL = `encode(sha256(convert_to(
    coalesce((SELECT string_agg(t::text, E'\n' ORDER BY t::text) FROM tax_index_holes t), '') || E'\x1e' ||
    coalesce((SELECT string_agg(t::text, E'\n' ORDER BY t::text) FROM tax_index_hole_addresses t), '') || E'\x1e' ||
    coalesce((SELECT string_agg(t::text, E'\n' ORDER BY t::text) FROM tax_index_hole_clearances t), ''), 'UTF8')), 'hex') AS holes,
  encode(sha256(convert_to(
    coalesce((SELECT string_agg(t::text, E'\n' ORDER BY t::text) FROM tax_ibc_channels t), ''), 'UTF8')), 'hex') AS channels,
  encode(sha256(convert_to(
    coalesce((SELECT string_agg(t::text, E'\n' ORDER BY t::text) FROM block_event_types t), '') || E'\x1e' ||
    coalesce((SELECT string_agg(t::text, E'\n' ORDER BY t::text) FROM block_event_attribute_keys t), '') || E'\x1e' ||
    coalesce((SELECT string_agg(t::text, E'\n' ORDER BY t::text) FROM tax_tx_inclusions t), ''), 'UTF8')), 'hex') AS kinds`

// flowSideSession fixes the text form of the rows digested in tx, for the
// rest of tx: callers read the side marks last.
func flowSideSession(tx *gorm.DB) (bool, error) {
	var missing int
	if err := tx.Raw(`SELECT count(*) FROM unnest(?::text[]) n WHERE to_regclass(n) IS NULL`, "{"+strings.Join(flowSideMarkTables, ",")+"}").Scan(&missing).Error; err != nil {
		return false, fmt.Errorf("commission side tables: %w", err)
	}
	if missing > 0 {
		return false, nil
	}
	for _, q := range []string{`SET LOCAL TimeZone = 'UTC'`, `SET LOCAL DateStyle = 'ISO, YMD'`, `SET LOCAL extra_float_digits = 3`} {
		if err := tx.Exec(q).Error; err != nil {
			return false, fmt.Errorf("commission side tables: %w", err)
		}
	}
	return true, nil
}

// readFlowSideMarks reads the side marks in the caller's transaction, whose
// snapshot the run's marks share. They are empty when a table is missing, and
// a later resume from them is refused.
func readFlowSideMarks(tx *gorm.DB, ids []int64, height int64) (flowSideMarks, error) {
	var m flowSideMarks
	ok, err := flowSideSession(tx)
	if err != nil || !ok {
		return flowSideMarks{}, err
	}
	if err := tx.Raw(`SELECT (SELECT count(*) FROM tax_fee_grants) AS fee_grants,
  (SELECT count(*) FROM tax_failed_tx_fees) AS failed_fees,
  (SELECT count(*) FROM tax_validator_rates) AS rates,
  ` + flowSideDigestSQL).Scan(&m).Error; err != nil {
		return flowSideMarks{}, fmt.Errorf("commission side marks: %w", err)
	}
	// Without an as-of height the block event counts stay zero; a resume
	// needs that height and refuses before it reads them.
	if height > 0 && len(ids) > 0 {
		if err := tx.Raw(flowBlockEventCountsSQL, map[string]any{"height": height, "ids": ids}).Scan(&m).Error; err != nil {
			return flowSideMarks{}, fmt.Errorf("commission block event marks: %w", err)
		}
	}
	return m, nil
}

// flowSidesChanged says, in the caller's transaction, why the side inputs
// are not what the snapshot snap saw as saved, or "": a row it saw removed or
// rewritten, or any change to the holes or channels.
func flowSidesChanged(tx *gorm.DB, snap string, ids []int64, height int64, saved flowSideMarks) (string, error) {
	if saved.Holes == "" || saved.Channels == "" || saved.Kinds == "" {
		return "saved trace has no side-table marks", nil
	}
	// Presence first: a missing table refuses the resume, and the queries
	// below would only fail on it.
	ok, err := flowSideSession(tx)
	if err != nil {
		return "", err
	}
	if !ok {
		return "a side table the saved trace read is missing", nil
	}
	if reason, err := flowSideTablesChanged(tx, snap, height); err != nil || reason != "" {
		return reason, err
	}
	var r struct {
		Wrapped                      bool
		FeeGrants, FailedFees, Rates int64
		Holes, Channels, Kinds       string
	}
	if err := tx.Raw(`SELECT pg_snapshot_xmax(pg_current_snapshot()) >= '4294967296'::xid8 AS wrapped,
  (SELECT count(*) FROM tax_fee_grants t WHERE pg_visible_in_snapshot(t.xmin::text::xid8, CAST(@snap AS pg_snapshot))) AS fee_grants,
  (SELECT count(*) FROM tax_failed_tx_fees t WHERE pg_visible_in_snapshot(t.xmin::text::xid8, CAST(@snap AS pg_snapshot))) AS failed_fees,
  (SELECT count(*) FROM tax_validator_rates t WHERE pg_visible_in_snapshot(t.xmin::text::xid8, CAST(@snap AS pg_snapshot))) AS rates,
  `+flowSideDigestSQL, map[string]any{"snap": snap}).Scan(&r).Error; err != nil {
		return "", fmt.Errorf("commission side marks: %w", err)
	}
	switch {
	case r.Wrapped:
		return "transaction ids wrapped, so removed rows cannot be told", nil
	case r.FeeGrants != saved.FeeGrants:
		return "fee grants the saved trace read were removed or rewritten", nil
	case r.FailedFees != saved.FailedFees:
		return "failed transaction fees the saved trace read were removed or rewritten", nil
	case r.Rates != saved.Rates:
		return "validator rates the saved trace read were removed or rewritten", nil
	case r.Holes != saved.Holes:
		return "index holes, their addresses or clearances changed", nil
	case r.Channels != saved.Channels:
		return "the IBC channels changed", nil
	case r.Kinds != saved.Kinds:
		return "block event types, attribute keys or transaction inclusions changed", nil
	}
	return flowBlockEventsChanged(tx, snap, ids, height, saved)
}

// The block event tables are the largest the index keeps, and a join of
// every row to its block would hash all of them. So each table is read once
// in full on its own, and the rows of the traced chain's blocks at or after
// height (the days since the as-of, a few) are read through the block height
// index and taken off. A row whose block is gone counts as before height.

// flowBlockEventCountsSQL counts the block event rows of blocks before
// height, as the caller's snapshot sees them.
const flowBlockEventCountsSQL = `SELECT
  (SELECT count(*) FROM block_events) - (SELECT count(*) FROM blocks b JOIN block_events t ON t.block_id = b.id
    WHERE b.chain_id IN @ids AND b.height >= @height) AS block_events,
  (SELECT count(*) FROM block_event_attributes) - (SELECT count(*) FROM blocks b JOIN block_events e ON e.block_id = b.id
    JOIN block_event_attributes t ON t.block_event_id = e.id WHERE b.chain_id IN @ids AND b.height >= @height) AS block_event_attrs`

// flowBlockEventsSQL reads, for each block event table, how many of the rows
// of blocks before height the snapshot snap saw are still there unchanged,
// and how many it did not see. The counts cannot be kept any cheaper without
// journaling the indexer's block event writes.
const flowBlockEventsSQL = `SELECT
  a.seen - b.seen AS block_events, a.unseen - b.unseen AS block_events_unseen,
  c.seen - d.seen AS block_event_attrs, c.unseen - d.unseen AS block_event_attrs_unseen
  FROM (SELECT count(*) FILTER (WHERE v) AS seen, count(*) FILTER (WHERE NOT v) AS unseen
      FROM (SELECT pg_visible_in_snapshot(t.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AS v FROM block_events t) x) a,
    (SELECT count(*) FILTER (WHERE v) AS seen, count(*) FILTER (WHERE NOT v) AS unseen
      FROM (SELECT pg_visible_in_snapshot(t.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AS v
        FROM blocks b JOIN block_events t ON t.block_id = b.id WHERE b.chain_id IN @ids AND b.height >= @height) x) b,
    (SELECT count(*) FILTER (WHERE v) AS seen, count(*) FILTER (WHERE NOT v) AS unseen
      FROM (SELECT pg_visible_in_snapshot(t.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AS v FROM block_event_attributes t) x) c,
    (SELECT count(*) FILTER (WHERE v) AS seen, count(*) FILTER (WHERE NOT v) AS unseen
      FROM (SELECT pg_visible_in_snapshot(t.xmin::text::xid8, CAST(@snap AS pg_snapshot)) AS v
        FROM blocks b JOIN block_events e ON e.block_id = b.id JOIN block_event_attributes t ON t.block_event_id = e.id
        WHERE b.chain_id IN @ids AND b.height >= @height) x) d`

// flowBlockEventsChanged says why the block events the snapshot snap saw
// before height are not what a full trace now reads, or "".
func flowBlockEventsChanged(tx *gorm.DB, snap string, ids []int64, height int64, saved flowSideMarks) (string, error) {
	var r struct {
		BlockEvents, BlockEventAttrs             int64
		BlockEventsUnseen, BlockEventAttrsUnseen int64
	}
	if len(ids) == 0 {
		return "this run has no chain rows to bound the block events by", nil
	}
	if err := tx.Raw(flowBlockEventsSQL, map[string]any{"snap": snap, "height": height, "ids": ids}).Scan(&r).Error; err != nil {
		return "", fmt.Errorf("commission block event marks: %w", err)
	}
	switch {
	case r.BlockEvents != saved.BlockEvents:
		return "block events the saved trace read were removed or rewritten", nil
	case r.BlockEventAttrs != saved.BlockEventAttrs:
		return "block event attributes the saved trace read were removed or rewritten", nil
	case r.BlockEventsUnseen != 0:
		return "block events were added before the as-of", nil
	case r.BlockEventAttrsUnseen != 0:
		return "block event attributes were added before the as-of", nil
	}
	return "", nil
}
