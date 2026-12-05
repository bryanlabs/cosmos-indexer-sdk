package taxapi

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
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
// The journal keeps about a day. A run reads it at its start, beside the
// row-id marks, and can add exports taken earlier (taxledger
// -commission-state-journal) to reach saved traces older than that.

// flowJournal is the change journal as a run holds it.
type flowJournal struct {
	install uint64
	// below is the oldest transaction id whose entries are all present.
	below   uint64
	trusted bool
	blocks  []flowJournalBlock
	links   []flowJournalLink
}

type flowJournalBlock struct {
	xid uint64
	// known is false for an entry with no block, or a block since removed.
	known bool
	time  time.Time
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
// when the database has none.
func readFlowJournal(tx *gorm.DB) (*flowJournal, error) {
	var present bool
	if err := tx.Raw(`SELECT to_regclass('report_evidence_log') IS NOT NULL AND to_regclass('report_evidence_link') IS NOT NULL
  AND to_regclass('report_evidence_state') IS NOT NULL AND to_regclass('report_evidence_pruned') IS NOT NULL`).Scan(&present).Error; err != nil {
		return nil, fmt.Errorf("commission change journal: %w", err)
	}
	if !present {
		return nil, nil
	}
	var meta struct {
		Trusted bool
		Install string
		Below   string
	}
	if err := tx.Raw(`SELECT s.trusted, s.install_xid::text AS install, p.below::text AS below
  FROM report_evidence_state s, report_evidence_pruned p`).Scan(&meta).Error; err != nil {
		return nil, fmt.Errorf("commission change journal: %w", err)
	}
	j := &flowJournal{trusted: meta.Trusted}
	var err error
	if j.install, err = strconv.ParseUint(meta.Install, 10, 64); err != nil {
		return nil, fmt.Errorf("commission change journal install: %w", err)
	}
	if j.below, err = strconv.ParseUint(meta.Below, 10, 64); err != nil {
		return nil, fmt.Errorf("commission change journal horizon: %w", err)
	}
	var blocks []struct {
		Xid   string
		Known bool
		Time  *time.Time
	}
	if err := tx.Raw(`SELECT l.xid::text AS xid, b.id IS NOT NULL AS known, b.time_stamp AS time
  FROM report_evidence_log l LEFT JOIN blocks b ON b.id = l.block_id`).Scan(&blocks).Error; err != nil {
		return nil, fmt.Errorf("commission change journal blocks: %w", err)
	}
	for _, b := range blocks {
		x, err := strconv.ParseUint(b.Xid, 10, 64)
		if err != nil {
			return nil, err
		}
		e := flowJournalBlock{xid: x, known: b.Known && b.Time != nil}
		if e.known {
			e.time = b.Time.UTC()
		}
		j.blocks = append(j.blocks, e)
	}
	var links []struct {
		Xid     string
		Address string
	}
	if err := tx.Raw(`SELECT xid::text AS xid, coalesce(address, '') AS address FROM report_evidence_link`).Scan(&links).Error; err != nil {
		return nil, fmt.Errorf("commission change journal links: %w", err)
	}
	for _, l := range links {
		x, err := strconv.ParseUint(l.Xid, 10, 64)
		if err != nil {
			return nil, err
		}
		j.links = append(j.links, flowJournalLink{xid: x, addr: l.Address})
	}
	return j, nil
}

// flowJournalExport is an earlier copy of the journal, with the snapshot it
// was read under.
type flowJournalExport struct {
	flowJournal
	snapshot pgSnapshot
}

// readFlowJournalExport reads a private export: one meta row (snapshot,
// horizon, trusted, install), log rows (xid, block, chain, block time) and
// link rows (xid, address), tab separated. sum is its SHA-256.
func readFlowJournalExport(path, sum string) (*flowJournalExport, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	e := &flowJournalExport{}
	meta := false
	sc := bufio.NewScanner(io.TeeReader(f, h))
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		switch {
		case f[0] == "meta" && len(f) >= 5 && !meta:
			meta = true
			if e.snapshot, err = parsePgSnapshot(f[1]); err != nil {
				return nil, err
			}
			if e.below, err = strconv.ParseUint(f[2], 10, 64); err != nil {
				return nil, err
			}
			e.trusted = f[3] == "true"
			if e.install, err = strconv.ParseUint(f[4], 10, 64); err != nil {
				return nil, err
			}
		case f[0] == "log" && len(f) == 5:
			x, err := strconv.ParseUint(f[1], 10, 64)
			if err != nil {
				return nil, err
			}
			b := flowJournalBlock{xid: x}
			if f[2] != "" && f[4] != "" {
				t, err := time.Parse(time.RFC3339Nano, f[4])
				if err != nil {
					return nil, err
				}
				b.known, b.time = true, t.UTC()
			}
			e.blocks = append(e.blocks, b)
		case f[0] == "link" && len(f) == 3:
			x, err := strconv.ParseUint(f[1], 10, 64)
			if err != nil {
				return nil, err
			}
			e.links = append(e.links, flowJournalLink{xid: x, addr: f[2]})
		default:
			return nil, fmt.Errorf("commission change journal export: unreadable row")
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(sum) {
		return nil, fmt.Errorf("commission change journal export digest mismatch")
	}
	if !meta {
		return nil, fmt.Errorf("commission change journal export has no snapshot")
	}
	return e, nil
}

// extend adds an earlier export. It reaches back to the export's horizon
// only when the journal already holds everything the export could not see:
// the same installation, and no gap between the export's snapshot and what
// the journal kept. Otherwise it returns why the export adds nothing; the
// journal then reaches only as far as it did, and resumes of traces older
// than that trace in full.
func (j *flowJournal) extend(e *flowJournalExport) string {
	switch {
	case !e.trusted:
		return "the export was taken while the journal was not trusted"
	case e.install != j.install:
		return "the journal was reinstalled since the export"
	case j.below > e.snapshot.xmin:
		return "the journal no longer reaches the export"
	}
	j.blocks = append(j.blocks, e.blocks...)
	j.links = append(j.links, e.links...)
	j.below = min(j.below, e.below)
	return ""
}

// flowJournalCheck is what the journal says about one saved trace.
type flowJournalCheck struct {
	reason string
	// active names every address a change since the saved run named.
	active map[string]bool
}

// check reads the entries a saved run could not see. saved.Journal is the
// snapshot the saved run read its marks under; a trace saved before runs
// kept one passes legacy, the oldest transaction that could have written
// after its marks, and every kept entry counts.
func (j *flowJournal) check(saved flowHistoryMarks, legacy uint64, prior time.Time) flowJournalCheck {
	if j == nil {
		return flowJournalCheck{reason: "no change journal to check the saved history against"}
	}
	if !j.trusted {
		return flowJournalCheck{reason: "the change journal is not trusted"}
	}
	after := func(uint64) bool { return true }
	if saved.Journal != "" {
		snap, err := parsePgSnapshot(saved.Journal)
		if err != nil {
			return flowJournalCheck{reason: "saved trace journal snapshot unreadable"}
		}
		if snap.xmin < j.below || snap.xmin < j.install {
			return flowJournalCheck{reason: "the change journal does not reach back to the saved trace"}
		}
		after = func(x uint64) bool { return !snap.visible(x) }
	} else if legacy == 0 || legacy < j.below || legacy < j.install {
		return flowJournalCheck{reason: "the change journal does not reach back to the saved trace"}
	}
	for _, b := range j.blocks {
		if after(b.xid) && (!b.known || b.time.Before(prior)) {
			return flowJournalCheck{reason: "the index changed rows before the saved as-of"}
		}
	}
	out := flowJournalCheck{active: map[string]bool{}}
	for _, l := range j.links {
		if !after(l.xid) {
			continue
		}
		if l.addr == "" {
			return flowJournalCheck{reason: "the index moved rows the change journal cannot name"}
		}
		out.active[l.addr] = true
	}
	return out
}

// flowLegacyJournalFloor is, for a trace saved with row-id marks only, the
// oldest transaction that wrote one of the last taxable rows its marks
// counted. Writers commit block by block, so a write the saved run did not
// see came from that transaction or a later one. It is 0 when it cannot be
// told.
func (s *Server) flowLegacyJournalFloor(taxableID int64) (uint64, error) {
	var r struct {
		Floor int64
		Wrap  bool
	}
	if err := s.db.Raw(`SELECT coalesce(min(xmin::text::bigint), 0) AS floor,
  pg_snapshot_xmax(pg_current_snapshot())::text::bigint >= 4294967296 AS wrap
  FROM taxable_events WHERE id > @id - 50 AND id <= @id`, map[string]any{"id": taxableID}).Scan(&r).Error; err != nil {
		return 0, fmt.Errorf("commission legacy journal floor: %w", err)
	}
	if r.Wrap || r.Floor <= 0 {
		return 0, nil
	}
	return uint64(r.Floor), nil
}
