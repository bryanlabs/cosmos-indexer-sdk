package poolpayout

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// Everything here names its rows by id or by the block, so no statement scans
// a large table except RemoveLookups, which runs on its own.

const (
	insertChunk    = 5000
	lockKey        = 819_16596000
	sessionLimits  = "SET LOCAL statement_timeout = '300s'; SET LOCAL lock_timeout = '5s'; SET LOCAL TimeZone = 'UTC'; SET LOCAL DateStyle = 'ISO, YMD'"
	reportReady    = "ready"
	reportPending  = "pending"
	rollbackFormat = 1
)

// staleReport is the computed_through that has a ready report rebuilt on its
// next view (taxapi staleReportTime).
var staleReport = time.Unix(0, 0).UTC()

// Status is how the database stands against a plan.
type Status struct {
	BlockID int64
	// Stored and Missing count the plan's events; Other counts stored events
	// of accepted pools the plan does not select.
	Stored, Missing, Other int
	// OwnEvents counts the block's events that are not rebuilt and OwnDigest
	// is their sha256; no run changes either.
	OwnEvents int
	OwnDigest string
	// Reports counts the ready reports of the plan's accounts that a run
	// would mark stale.
	Reports int
	// NewLookups are the event types and attribute keys a run would add.
	NewLookups []string
}

// Rollback is what undoing one run needs. It is written and synced before the
// run commits. It holds no address and no amount.
type Rollback struct {
	Format     int       `json:"format"`
	Plan       string    `json:"plan"`
	Height     int64     `json:"height"`
	BlockID    int64     `json:"block_id"`
	Events     []int64   `json:"events"`
	Rows       int64     `json:"rows"`
	RowsDigest string    `json:"rows_digest"`
	OwnDigest  string    `json:"own_digest"`
	Types      []Lookup  `json:"types,omitempty"`
	Keys       []Lookup  `json:"keys,omitempty"`
	Reports    []Report  `json:"reports,omitempty"`
	WrittenAt  time.Time `json:"written_at"`
	// accounts are the ones the run stored rows of. They are not in the file.
	accounts []string
}

// Accounts are the accounts the run stored rows of. A rollback read from its
// file has none.
func (rb *Rollback) Accounts() []string { return rb.accounts }

// Lookup is an event type or attribute key row a run added.
type Lookup struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// Report is a ready report a run marked stale, as it was before.
type Report struct {
	ID              int64  `json:"id"`
	ComputedThrough string `json:"computed_through"`
	UpdatedAt       string `json:"updated_at"`
}

func blockID(ctx context.Context, tx *sql.Tx) (int64, error) {
	b := tax.GaiaV11ForcedWithdrawal
	var id int64
	var indexed bool
	err := tx.QueryRowContext(ctx, `SELECT b.id, b.block_events_indexed FROM blocks b JOIN chains c ON c.id = b.chain_id
 WHERE c.chain_id = $1 AND b.height = $2`, b.ChainID, b.Height).Scan(&id, &indexed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("block %d is not indexed", b.Height)
	}
	if err == nil && !indexed {
		return 0, fmt.Errorf("the events of block %d are not indexed", b.Height)
	}
	return id, err
}

// storedEvents reads the block's rebuilt events by index.
func storedEvents(ctx context.Context, tx *sql.Tx, block int64) (map[uint64]Event, error) {
	rows, err := tx.QueryContext(ctx, `SELECT be.index, t.type, k.key, a.value FROM block_events be
 JOIN block_event_types t ON t.id = be.block_event_type_id
 LEFT JOIN block_event_attributes a ON a.block_event_id = be.id
 LEFT JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id
 WHERE be.block_id = $1 AND be.lifecycle_position = 0 AND be.index >= $2
 ORDER BY be.index, a.index`, block, int64(tax.GaiaV11ForcedWithdrawal.Emitted))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uint64]Event{}
	for rows.Next() {
		var index int64
		var kind string
		var key, value *string
		if err := rows.Scan(&index, &kind, &key, &value); err != nil {
			return nil, err
		}
		e, ok := out[uint64(index)]
		if !ok {
			e = Event{Index: uint64(index), Type: kind}
		}
		if key != nil && value != nil {
			e.Attrs = append(e.Attrs, Attr{*key, *value})
		}
		out[uint64(index)] = e
	}
	return out, rows.Err()
}

// ownEvents digests the block's rows that are not rebuilt.
func ownEvents(ctx context.Context, tx *sql.Tx, block int64) (n int, digest string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT count(DISTINCT id), encode(sha256(convert_to(coalesce(string_agg(line, E'\n' ORDER BY line), ''), 'UTF8')), 'hex') FROM (
 SELECT be.id, be::text || coalesce(a::text, '') AS line FROM block_events be LEFT JOIN block_event_attributes a ON a.block_event_id = be.id
 WHERE be.block_id = $1 AND NOT (be.lifecycle_position = 0 AND be.index >= $2)) own`, block, int64(tax.GaiaV11ForcedWithdrawal.Emitted)).Scan(&n, &digest)
	return n, digest, err
}

// compare splits the plan into slots already stored and slots missing. A
// stored rebuilt event that is not exactly the one the accepted pools give is
// refused: it came from other inputs and must be rolled back first.
func compare(plan *Plan, stored map[uint64]Event) (missing []Slot, st Status, err error) {
	for index, e := range stored {
		want, ok := plan.Known[index]
		if !ok || !sameEvent(want, e) {
			return nil, st, fmt.Errorf("the block already stores rebuilt events that these inputs do not give; roll that run back first")
		}
	}
	for _, s := range plan.Slots {
		have := 0
		for _, e := range s.Events {
			if _, ok := stored[e.Index]; ok {
				have++
			}
		}
		switch have {
		case 0:
			missing = append(missing, s)
			st.Missing += len(s.Events)
		case len(s.Events):
			st.Stored += have
		default:
			return nil, st, fmt.Errorf("the block stores part of a coin movement; roll that run back first")
		}
	}
	st.Other = len(stored) - st.Stored
	return missing, st, nil
}

func sameEvent(a, b Event) bool {
	if a.Index != b.Index || a.Type != b.Type || len(a.Attrs) != len(b.Attrs) {
		return false
	}
	for i := range a.Attrs {
		if a.Attrs[i] != b.Attrs[i] {
			return false
		}
	}
	return true
}

func owners(slots []Slot) []string {
	seen := map[string]bool{}
	for _, s := range slots {
		if s.Owner != "" {
			seen[s.Owner] = true
		}
	}
	return sortedKeys(seen)
}

const affectedReports = `status = $1 AND string_to_array(addresses, ',') && $2::text[]`

// Check reads how the database stands against the plan and writes nothing.
func Check(ctx context.Context, db *sql.DB, plan *Plan) (Status, error) {
	var st Status
	err := inTx(ctx, db, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(tx *sql.Tx) error {
		block, err := blockID(ctx, tx)
		if err != nil {
			return err
		}
		stored, err := storedEvents(ctx, tx, block)
		if err != nil {
			return err
		}
		missing, got, err := compare(plan, stored)
		if err != nil {
			return err
		}
		st = got
		st.BlockID = block
		if st.OwnEvents, st.OwnDigest, err = ownEvents(ctx, tx, block); err != nil {
			return err
		}
		types, keys := names(missing)
		for _, l := range []struct {
			table, column string
			names         []string
		}{{"block_event_types", "type", types}, {"block_event_attribute_keys", "key", keys}} {
			have, err := lookups(ctx, tx, l.table, l.column, l.names)
			if err != nil {
				return err
			}
			for _, n := range l.names {
				if _, ok := have[n]; !ok {
					st.NewLookups = append(st.NewLookups, l.column+" "+n)
				}
			}
		}
		return tx.QueryRowContext(ctx, "SELECT count(*) FROM report_jobs WHERE computed_through > $3 AND "+affectedReports,
			reportReady, owners(missing), staleReport).Scan(&st.Reports)
	})
	return st, err
}

// Apply stores the plan's missing events in one transaction, marks the ready
// reports of their accounts stale, and checks both before committing. The
// rollback file is written, synced and read back before the commit. With
// nothing missing it writes nothing and no file.
//
// It looks the accounts up in the site's accounts database once more right
// before the commit, and stores nothing when one has become protected since
// the plan was built.
func Apply(ctx context.Context, db, site *sql.DB, plan *Plan, rollbackPath string) (Status, *Rollback, error) {
	var st Status
	var rb *Rollback
	if plan.protection == nil {
		return st, nil, fmt.Errorf("the plan was built without looking up protected wallets")
	}
	err := inTx(ctx, db, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(tx *sql.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		block, err := blockID(ctx, tx)
		if err != nil {
			return err
		}
		stored, err := storedEvents(ctx, tx, block)
		if err != nil {
			return err
		}
		missing, got, err := compare(plan, stored)
		if err != nil {
			return err
		}
		st = got
		st.BlockID = block
		if st.OwnEvents, st.OwnDigest, err = ownEvents(ctx, tx, block); err != nil {
			return err
		}
		if len(missing) == 0 {
			return nil
		}
		out := &Rollback{accounts: owners(missing), Format: rollbackFormat, Plan: plan.Digest, Height: tax.GaiaV11ForcedWithdrawal.Height, BlockID: block, OwnDigest: st.OwnDigest, WrittenAt: time.Now().UTC()}
		if err := insertSlots(ctx, tx, block, missing, out); err != nil {
			return err
		}
		if out.Reports, err = markStale(ctx, tx, out.accounts); err != nil {
			return err
		}
		st.Reports = len(out.Reports)

		after, err := storedEvents(ctx, tx, block)
		if err != nil {
			return err
		}
		for _, s := range missing {
			for _, e := range s.Events {
				if !sameEvent(e, after[e.Index]) {
					return fmt.Errorf("a stored event differs from the plan")
				}
			}
		}
		if len(after) != len(stored)+st.Missing {
			return fmt.Errorf("the block has %d rebuilt events, expected %d", len(after), len(stored)+st.Missing)
		}
		if _, own, err := ownEvents(ctx, tx, block); err != nil || own != st.OwnDigest {
			return errors.Join(err, fmt.Errorf("the block's own events changed"))
		}
		if out.Rows, out.RowsDigest, err = rowsDigest(ctx, tx, out.Events); err != nil {
			return err
		}
		if err := guard(ctx, site, plan.protection.allowed, out.accounts); err != nil {
			return fmt.Errorf("nothing written: %w", err)
		}
		if err := writeRollback(rollbackPath, out); err != nil {
			return fmt.Errorf("rollback file: %w", err)
		}
		rb = out
		return nil
	})
	if err != nil {
		return st, nil, err
	}
	return st, rb, nil
}

func names(slots []Slot) (types, keys []string) {
	t, k := map[string]bool{}, map[string]bool{}
	for _, s := range slots {
		for _, e := range s.Events {
			t[e.Type] = true
			for _, a := range e.Attrs {
				k[a.Key] = true
			}
		}
	}
	return sortedKeys(t), sortedKeys(k)
}

func lookups(ctx context.Context, tx *sql.Tx, table, column string, names []string) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, "+column+" FROM "+table+" WHERE "+column+" = ANY($1::text[])", names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[name] = id
	}
	return out, rows.Err()
}

func ensureLookups(ctx context.Context, tx *sql.Tx, table, column string, names []string) (map[string]int64, []Lookup, error) {
	have, err := lookups(ctx, tx, table, column, names)
	if err != nil {
		return nil, nil, err
	}
	var added []Lookup
	for _, n := range names {
		if _, ok := have[n]; ok {
			continue
		}
		var id int64
		if err := tx.QueryRowContext(ctx, "INSERT INTO "+table+" ("+column+") VALUES ($1) RETURNING id", n).Scan(&id); err != nil {
			return nil, nil, err
		}
		have[n] = id
		added = append(added, Lookup{ID: id, Name: n})
	}
	return have, added, nil
}

// insertSlots stores the slots in index order with ids taken in that order:
// balance reads replay a block's events by id.
func insertSlots(ctx context.Context, tx *sql.Tx, block int64, slots []Slot, rb *Rollback) error {
	types, keys := names(slots)
	typeIDs, addedTypes, err := ensureLookups(ctx, tx, "block_event_types", "type", types)
	if err != nil {
		return err
	}
	keyIDs, addedKeys, err := ensureLookups(ctx, tx, "block_event_attribute_keys", "key", keys)
	if err != nil {
		return err
	}
	rb.Types, rb.Keys = addedTypes, addedKeys
	var events []Event
	for _, s := range slots {
		events = append(events, s.Events...)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Index < events[j].Index })
	for start := 0; start < len(events); start += insertChunk {
		chunk := events[start:min(start+insertChunk, len(events))]
		ids, err := nextIDs(ctx, tx, "block_events", len(chunk))
		if err != nil {
			return err
		}
		indexes, kinds := make([]int64, len(chunk)), make([]int64, len(chunk))
		var eventIDs, attrIndexes, attrKeys []int64
		var values []string
		for i, e := range chunk {
			indexes[i], kinds[i] = int64(e.Index), typeIDs[e.Type]
			for j, a := range e.Attrs {
				eventIDs = append(eventIDs, ids[i])
				attrIndexes = append(attrIndexes, int64(j))
				attrKeys = append(attrKeys, keyIDs[a.Key])
				values = append(values, a.Value)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO block_events (id, index, lifecycle_position, block_id, block_event_type_id)
 SELECT id, index, 0, $1, kind FROM unnest($2::bigint[], $3::bigint[], $4::bigint[]) AS v(id, index, kind)`, block, ids, indexes, kinds); err != nil {
			return err
		}
		attrIDs, err := nextIDs(ctx, tx, "block_event_attributes", len(values))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO block_event_attributes (id, block_event_id, value, index, block_event_attribute_key_id)
 SELECT id, event, value, index, key FROM unnest($1::bigint[], $2::bigint[], $3::text[], $4::bigint[], $5::bigint[]) AS v(id, event, value, index, key)`,
			attrIDs, eventIDs, values, attrIndexes, attrKeys); err != nil {
			return err
		}
		rb.Events = append(rb.Events, ids...)
	}
	return nil
}

func nextIDs(ctx context.Context, tx *sql.Tx, table string, n int) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT nextval(pg_get_serial_sequence($1, 'id')) FROM generate_series(1, $2)", table, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]int64, 0, n)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// markStale has the ready reports of the accounts rebuilt on their next view.
// Nothing else of a report changes: its rows stay as they were served.
func markStale(ctx context.Context, tx *sql.Tx, accounts []string) ([]Report, error) {
	rows, err := tx.QueryContext(ctx, `WITH hit AS (SELECT id, computed_through, updated_at FROM report_jobs WHERE computed_through > $3 AND `+affectedReports+` FOR UPDATE)
UPDATE report_jobs r SET computed_through = $3 FROM hit WHERE r.id = hit.id RETURNING hit.id, hit.computed_through::text, coalesce(hit.updated_at::text, '')`,
		reportReady, accounts, staleReport)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		var r Report
		if err := rows.Scan(&r.ID, &r.ComputedThrough, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, rows.Err()
}

// SettleReports waits until no report of the accounts that was being built
// when a run committed is still pending, marking stale each one that finishes
// meanwhile: it may have read the rows from before the run. A pending report
// untouched for an hour is one its builder abandoned and is not waited for.
// computed_through is when a build started, so committed may be a little late
// (clocks differ) but never early. restored are the reports an undo put back:
// they are from before the run and stay as they are.
func SettleReports(ctx context.Context, db *sql.DB, accounts []string, restored []int64, committed time.Time, wait time.Duration) (marked, pending int, err error) {
	deadline := time.Now().Add(wait)
	for {
		err = inTx(ctx, db, nil, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM report_jobs WHERE updated_at > now() - interval '1 hour' AND "+affectedReports, reportPending, accounts).Scan(&pending); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, "UPDATE report_jobs SET computed_through = $3 WHERE computed_through > $3 AND computed_through <= $4 AND NOT id = ANY($5::bigint[]) AND "+affectedReports,
				reportReady, accounts, staleReport, committed, append([]int64{}, restored...))
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			marked += int(n)
			return err
		})
		if err != nil || pending == 0 || time.Now().After(deadline) {
			return marked, pending, err
		}
		select {
		case <-ctx.Done():
			return marked, pending, ctx.Err()
		case <-time.After(min(5*time.Second, wait)):
		}
	}
}

// rowsDigest digests the events' rows and their attributes' exactly as stored,
// a chunk of events at a time.
func rowsDigest(ctx context.Context, tx *sql.Tx, events []int64) (int64, string, error) {
	var total int64
	all := ""
	for start := 0; start < len(events); start += insertChunk {
		var n int64
		var digest string
		if err := tx.QueryRowContext(ctx, `SELECT count(*), encode(sha256(convert_to(coalesce(string_agg(line, E'\n' ORDER BY kind, id), ''), 'UTF8')), 'hex') FROM (
 SELECT 0 AS kind, id, t::text AS line FROM block_events t WHERE id = ANY($1::bigint[])
 UNION ALL SELECT 1, id, t::text FROM block_event_attributes t WHERE block_event_id = ANY($1::bigint[])) stored`,
			events[start:min(start+insertChunk, len(events))]).Scan(&n, &digest); err != nil {
			return 0, "", err
		}
		total += n
		all += digest
	}
	return total, sha([]byte(all)), nil
}

// UndoOptions change what Undo does by default.
type UndoOptions struct {
	// KeepStale leaves the reports the run marked stale as they are, for when
	// something else may have changed their wallets since.
	KeepStale bool
	// Protected removes the rows of protected wallets too, without looking
	// them up.
	Protected bool
}

// Undone is what Undo did.
type Undone struct {
	Events, Rows int64
	// Restored are the reports back as they were before the run. Marked counts
	// the ones rebuilt after it, which are marked stale.
	Restored []int64
	Marked   int64
	// AlreadyGone is set when none of the run's rows were stored.
	AlreadyGone bool
	Accounts    []string
}

// Undo removes exactly the rows one run added, after checking they are still
// what it stored, and puts the reports it marked back as they were, except one
// that also covers a wallet whose rows a later run stored and that stands. The
// lookup rows go last (RemoveLookups).
//
// A wallet can have been saved or closed since the run, with its rows in the
// figures. Undo looks that up in the site's accounts database and removes
// nothing then, unless o.Protected.
func Undo(ctx context.Context, db, site *sql.DB, rb *Rollback, o UndoOptions) (Undone, error) {
	var out Undone
	err := inTx(ctx, db, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(tx *sql.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		block, err := blockID(ctx, tx)
		if err != nil {
			return err
		}
		if block != rb.BlockID {
			return fmt.Errorf("the rollback file is for another copy of the block")
		}
		n, digest, err := rowsDigest(ctx, tx, rb.Events)
		if err != nil {
			return err
		}
		if n == 0 {
			out.AlreadyGone = true
			return nil
		}
		if n != rb.Rows || digest != rb.RowsDigest {
			return fmt.Errorf("the stored rows are not the ones this run added; nothing removed")
		}
		if out.Accounts, err = queryStrings(ctx, tx, paidQuery+"be.id = ANY($1::bigint[]) ORDER BY 1", rb.Events); err != nil {
			return err
		}
		if !o.Protected {
			if err := guard(ctx, site, nil, out.Accounts); err != nil {
				return fmt.Errorf("nothing removed: %w", err)
			}
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM block_event_attributes WHERE block_event_id = ANY($1::bigint[])", rb.Events)
		if err != nil {
			return err
		}
		attrs, _ := res.RowsAffected()
		if res, err = tx.ExecContext(ctx, "DELETE FROM block_events WHERE id = ANY($1::bigint[]) AND block_id = $2 AND lifecycle_position = 0 AND index >= $3",
			rb.Events, block, int64(tax.GaiaV11ForcedWithdrawal.Emitted)); err != nil {
			return err
		}
		out.Events, _ = res.RowsAffected()
		if out.Rows = attrs + out.Events; out.Rows != rb.Rows {
			return fmt.Errorf("removed %d rows, expected %d", out.Rows, rb.Rows)
		}
		if _, own, err := ownEvents(ctx, tx, block); err != nil || own != rb.OwnDigest {
			return errors.Join(err, fmt.Errorf("the block's own events are not what they were when the run was made"))
		}
		if res, err = tx.ExecContext(ctx, "UPDATE report_jobs SET computed_through = $3 WHERE computed_through > $3 AND "+affectedReports, reportReady, out.Accounts, staleReport); err != nil {
			return err
		}
		out.Marked, _ = res.RowsAffected()
		if o.KeepStale || len(rb.Reports) == 0 {
			return nil
		}
		ids := make([]int64, len(rb.Reports))
		through, updated := make([]string, len(rb.Reports)), make([]string, len(rb.Reports))
		for i, r := range rb.Reports {
			ids[i], through[i], updated[i] = r.ID, r.ComputedThrough, r.UpdatedAt
		}
		later, err := accountsPaidLater(ctx, tx, block, rb.Events)
		if err != nil {
			return err
		}
		restored, err := tx.QueryContext(ctx, `UPDATE report_jobs r SET computed_through = v.through::timestamptz
 FROM unnest($1::bigint[], $2::text[], $3::text[]) AS v(id, through, updated)
 WHERE r.id = v.id AND r.status = $4 AND r.computed_through = $5 AND coalesce(r.updated_at::text, '') = v.updated
 AND NOT string_to_array(r.addresses, ',') && $6::text[] RETURNING r.id`,
			ids, through, updated, reportReady, staleReport, append([]string{}, later...))
		if err != nil {
			return err
		}
		defer restored.Close()
		for restored.Next() {
			var id int64
			if err := restored.Scan(&id); err != nil {
				return err
			}
			out.Restored = append(out.Restored, id)
		}
		return restored.Err()
	})
	return out, err
}

const paidQuery = `SELECT DISTINCT a.value FROM block_events be JOIN block_event_attributes a ON a.block_event_id = be.id
 JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id WHERE k.key = 'withdrawer' AND `

// accountsPaidLater are the accounts a run made after the one with these events
// stores rows of. A report from before this run is from before those rows too,
// while one that an earlier run's rows were already in was made with them. Runs
// hold the lock, so a later one's rows have the higher ids.
func accountsPaidLater(ctx context.Context, tx *sql.Tx, block int64, events []int64) ([]string, error) {
	return queryStrings(ctx, tx, paidQuery+"be.block_id = $1 AND be.lifecycle_position = 0 AND be.index >= $2 AND be.id > $3",
		block, int64(tax.GaiaV11ForcedWithdrawal.Emitted), slices.Max(events))
}

// foreignKeyViolation is the SQLSTATE of a delete something still refers to.
const foreignKeyViolation = "23503"

// RemoveLookups deletes the event types and attribute keys a run added, now
// that nothing names them. Postgres checks the foreign key by reading the
// whole attribute table (7.6 GB in production), so it runs after the rows are
// already gone. A row something else uses, such as a later run, stays and is
// named in used; undoing this run once more after that one removes it.
func RemoveLookups(ctx context.Context, db *sql.DB, rb *Rollback) (removed int, used []string, err error) {
	err = inTx(ctx, db, nil, func(tx *sql.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		removed, used = 0, nil
		for _, l := range []struct {
			table, column string
			rows          []Lookup
		}{{"block_event_attribute_keys", "key", rb.Keys}, {"block_event_types", "type", rb.Types}} {
			for _, r := range l.rows {
				if _, err := tx.ExecContext(ctx, "SAVEPOINT lookup"); err != nil {
					return err
				}
				res, err := tx.ExecContext(ctx, "DELETE FROM "+l.table+" WHERE id = $1 AND "+l.column+" = $2", r.ID, r.Name)
				var state interface{ SQLState() string }
				if errors.As(err, &state) && state.SQLState() == foreignKeyViolation {
					if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT lookup"); err != nil {
						return err
					}
					used = append(used, l.column+" "+r.Name)
					continue
				}
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				removed += int(n)
			}
		}
		return nil
	})
	return removed, used, err
}

func queryStrings(ctx context.Context, tx *sql.Tx, q string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func lock(ctx context.Context, tx *sql.Tx) error {
	var ok bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock($1)", int64(lockKey)).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("another run is in progress")
	}
	return nil
}

func inTx(ctx context.Context, db *sql.DB, opts *sql.TxOptions, f func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, sessionLimits); err != nil {
		return err
	}
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// writeRollback writes a new file, never over an old one, syncs it and its
// folder, and reads it back.
func writeRollback(path string, rb *Rollback) error {
	data, err := json.Marshal(rb)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return err
	}
	check, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if sha(check) != sha(data) {
		return fmt.Errorf("readback mismatch")
	}
	return nil
}

// ReadRollback reads a rollback file.
func ReadRollback(path string) (*Rollback, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rb Rollback
	if err := json.Unmarshal(data, &rb); err != nil {
		return nil, fmt.Errorf("not a rollback file of this tool")
	}
	if rb.Format != rollbackFormat || rb.Height != tax.GaiaV11ForcedWithdrawal.Height || len(rb.Events) == 0 || rb.RowsDigest == "" {
		return nil, fmt.Errorf("not a rollback file of this tool")
	}
	return &rb, nil
}
