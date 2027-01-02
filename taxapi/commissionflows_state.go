package taxapi

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// flowStateStore keeps each validator's resumable trace on a private volume,
// one file per as-of: <dir>/<validator root>/<as-of>.state. A trace resumes
// from the latest earlier file whose build this run accepts and whose rule
// inputs match; with none it traces in full. A file is written only for a
// run that passed, after its result is stored.
type flowStateStore struct {
	dir    string
	tag    flowStateTag
	accept map[string]bool
	s      *Server
	chain  string
	// rowIDs are the chains rows of chain, read when the run has an as-of.
	rowIDs []int64

	// marks is where the index stood when this run began; every trace it
	// saves carries them.
	marks flowHistoryMarks

	// labels is the label set marks.Labels is the digest of, by address.
	// added caches, per saved digest, the operator labels this run adds to
	// it, or why the difference refuses every resume.
	labels     map[string]flowLabelEntry
	labelSet   []byte
	labelsKept bool
	added      map[string]*flowLabelsAdded

	// history says why the index's history before a saved as-of changed
	// since the saved run began; with no index it refuses every resume.
	history func(saved flowHistoryMarks, from, prior time.Time) (string, error)

	// journal is the change journal as this run began; journalOn says
	// whether resumes are checked against it (every run with an index).
	journal   *flowJournal
	journalOn bool
	// since rechecks, after a resume, what changed while this run went on.
	since flowSinceStart
	// readOnly resumes from the directory but never writes to it: a dry run
	// measures a resume against a full trace without keeping either.
	readOnly bool
	// run tells this store's shared answers from another run's in the
	// same process.
	run string

	mu      sync.Mutex
	active  map[[2]time.Time]*flowActiveSet
	changed map[flowMarksCheck]*flowMarksResult
}

// flowHistoryMarks is where the index stood when a run began: the highest
// row id of each table a trace reads history from, and the digest of the
// labels it classified with. A later row with an earlier timestamp means
// history the saved trace did not see.
type flowHistoryMarks struct {
	TaxableID     int64
	FeeID         int64
	ParserErrorID int64
	Labels        string
	// Journal is the snapshot the marks were read under: the change journal
	// entries it could not see are the writes the run did not see.
	Journal string `json:",omitempty"`
	// AsOfHeight is the first height at or after the trace's as-of, as the
	// index stood when the run began, so a later run can tell whether a
	// journal entry's block was before the saved as-of even if its time
	// was corrected since.
	AsOfHeight int64 `json:",omitempty"`
	// JournalMeta digests the change journal's tables, triggers and
	// functions as the run found them trusted, so a trigger disabled and
	// enabled again between runs refuses the resume.
	JournalMeta string `json:",omitempty" gorm:"-"`
	// Sides is what the run saw of the inputs the change journal does not
	// cover, read under the same snapshot.
	Sides flowSideMarks `gorm:"-"`
}

type flowMarksCheck struct {
	marks       flowHistoryMarks
	from, prior time.Time
}

type flowMarksResult struct {
	once   sync.Once
	reason string
	err    error
	// active names the addresses the change journal saw written since the
	// saved run.
	active map[string]bool
}

// flowSelfBondReader reads every self-bond on the chain by operator account.
type flowSelfBondReader interface {
	selfBonds() (map[string][]flowEvent, error)
}

// flowActiveSet is every address named by a taxable row, a fee or an event
// attribute in one window, read once per process.
type flowActiveSet struct {
	once  sync.Once
	addrs map[string]bool
	err   error
}

// CommissionFlowResumeEvidence says how a stored result was reached: in full
// or from a saved trace, and the digest of the trace it saved in turn.
type CommissionFlowResumeEvidence struct {
	PriorAsOf     string `json:",omitempty"`
	PriorSHA256   string `json:",omitempty"`
	Refused       string `json:",omitempty"`
	LoadedWallets int
	SlashedOnly   int
	Moved         int
	Rechecked     int
	// DependentRechecked is how many of Rechecked were about an address
	// with no rows in the new days whose rules read one that has some.
	DependentRechecked int
	StateSHA256        string `json:",omitempty"`
	// Answers is what a run that saves index answers took from them.
	Answers *CommissionFlowAnswersEvidence `json:",omitempty"`
}

func newFlowStateStore(s *Server, chain, dir, build string, rules string, accept []string, asOf time.Time) (*flowStateStore, error) {
	if dir == "" {
		return nil, nil
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("commission state directory must exist and be private")
	}
	ok := map[string]bool{build: true}
	for _, b := range accept {
		ok[b] = true
	}
	store := &flowStateStore{dir: dir, tag: flowStateTag{Build: build, Rules: rules}, accept: ok, s: s, chain: chain, active: map[[2]time.Time]*flowActiveSet{}, changed: map[flowMarksCheck]*flowMarksResult{}, run: flowRunID()}
	if s == nil {
		return store, nil
	}
	store.history = func(saved flowHistoryMarks, from, prior time.Time) (string, error) {
		return s.flowHistoryChanged(chain, saved, store.marks, from, prior)
	}
	// The row-id marks, the snapshot and the as-of height are read in one
	// snapshot, so every later write is either counted by the marks or
	// invisible to it.
	var ids []int64
	if !asOf.IsZero() {
		var err error
		if ids, err = s.chainRowIDs(chain); err != nil {
			return nil, err
		}
	}
	store.rowIDs = ids
	store.journalOn = true
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(`SELECT (SELECT coalesce(max(id), 0) FROM taxable_events) AS taxable_id,
  (SELECT coalesce(max(id), 0) FROM fees) AS fee_id,
  (SELECT coalesce(max(id), 0) FROM message_parser_errors) AS parser_error_id,
  pg_current_snapshot()::text AS journal`).Scan(&store.marks).Error; err != nil {
			return err
		}
		var err error
		if store.journal, err = readFlowJournal(tx, nil); err != nil {
			return err
		}
		if store.journal != nil {
			store.marks.JournalMeta = store.journal.meta
		}
		if !asOf.IsZero() {
			if store.marks.AsOfHeight, err = flowAsOfHeight(tx, ids, asOf); err != nil {
				return err
			}
		}
		// Last: it fixes the session's time zone and date style for the
		// rest of the transaction.
		store.marks.Sides, err = readFlowSideMarks(tx, ids, store.marks.AsOfHeight)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}); err != nil {
		return nil, fmt.Errorf("commission history marks: %w", err)
	}
	return store, nil
}

// flowLabelEntry is the part of a label its digest covers.
type flowLabelEntry struct{ Address, Kind, Name, Source string }

// setLabels records the digest of the labels this run classifies with.
func (st *flowStateStore) setLabels(labels map[string]AddressLabel) {
	list := make([]flowLabelEntry, 0, len(labels))
	st.labels = make(map[string]flowLabelEntry, len(labels))
	for _, l := range labels {
		e := flowLabelEntry{l.Address, l.Kind, l.Name, l.Source}
		list = append(list, e)
		st.labels[l.Address] = e
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Address < list[j].Address })
	b, _ := json.Marshal(list)
	st.marks.Labels = privateSHA(b)
	st.labelSet = b
}

// historyChanged says why the index's history in [from, prior) is not what
// a run that began at saved saw, or "" when it is: a row added since with
// an earlier timestamp, any new parser error, or other labels. It is read
// once per saved marks and window.
func (st *flowStateStore) historyChanged(saved flowHistoryMarks, from, prior time.Time) (string, error) {
	k := flowMarksCheck{saved, from, prior}
	st.mu.Lock()
	if st.changed == nil {
		st.changed = map[flowMarksCheck]*flowMarksResult{}
	}
	r := st.changed[k]
	if r == nil {
		r = &flowMarksResult{}
		st.changed[k] = r
	}
	st.mu.Unlock()
	r.once.Do(func() {
		if st.history == nil {
			r.reason = "no index to check the saved history against"
			return
		}
		r.reason, r.err = st.history(saved, from, prior)
		if r.err != nil || r.reason != "" || !st.journalOn {
			return
		}
		c := st.journal.check(saved, prior)
		r.reason, r.active = c.reason, c.active
		if r.reason == "" {
			r.err = st.s.db.Transaction(func(tx *gorm.DB) error {
				var err error
				r.reason, err = flowSidesChanged(tx, saved.Journal, st.rowIDs, saved.AsOfHeight, saved.Sides)
				return err
			}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		}
	})
	return r.reason, r.err
}

// journalActive is the addresses the change journal saw written since the
// saved run, once historyChanged passed it.
func (st *flowStateStore) journalActive(saved flowHistoryMarks, from, prior time.Time) map[string]bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if r := st.changed[flowMarksCheck{saved, from, prior}]; r != nil {
		return r.active
	}
	return nil
}

func (s *Server) flowHistoryChanged(chain string, saved, now flowHistoryMarks, from, prior time.Time) (string, error) {
	if saved.Labels != now.Labels {
		return "labels changed", nil
	}
	if saved.TaxableID == 0 || saved.FeeID == 0 {
		return "saved trace has no history marks", nil
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return "", err
	}
	var found struct{ Taxable, Fee, ParserError bool }
	// The memo, staking, busy and deposit rules read an address's rows from
	// before From too, so a taxable row added with any earlier timestamp is
	// history the saved trace did not see.
	if err := s.db.Raw(`SELECT
  EXISTS (SELECT 1 FROM taxable_events WHERE id > @taxable AND timestamp < @prior) AS taxable,
  EXISTS (SELECT 1 FROM fees f JOIN txes x ON x.id = f.tx_id JOIN blocks b ON b.id = x.block_id
    WHERE f.id > @fee AND b.chain_id IN @ids AND b.time_stamp >= @from AND b.time_stamp < @prior) AS fee,
  EXISTS (SELECT 1 FROM message_parser_errors WHERE id > @parser) AS parser_error`,
		map[string]any{"taxable": saved.TaxableID, "fee": saved.FeeID, "parser": saved.ParserErrorID, "ids": ids, "from": from, "prior": prior}).Scan(&found).Error; err != nil {
		return "", fmt.Errorf("commission history marks: %w", err)
	}
	switch {
	case found.Taxable:
		return "taxable rows were added before the saved as-of", nil
	case found.Fee:
		return "fees were added before the saved as-of", nil
	case found.ParserError:
		return "the index recorded a new parser error", nil
	}
	return "", nil
}

func (st *flowStateStore) validatorDir(validator string) string {
	return filepath.Join(st.dir, flowValidatorRoot(validator)[:24])
}

// latest returns the newest saved file for validator before asOf.
func (st *flowStateStore) latest(validator string, asOf time.Time) (string, time.Time, error) {
	entries, err := os.ReadDir(st.validatorDir(validator))
	if errors.Is(err, os.ErrNotExist) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	var days []time.Time
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".state")
		if !ok || !e.Type().IsRegular() {
			continue
		}
		d, err := time.Parse(time.DateOnly, name)
		if err == nil && d.Before(asOf) {
			days = append(days, d)
		}
	}
	if len(days) == 0 {
		return "", time.Time{}, nil
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })
	d := days[len(days)-1]
	return filepath.Join(st.validatorDir(validator), d.Format(time.DateOnly)+".state"), d, nil
}

// activeIn reports the addresses a taxable row, a fee, its grant, a signer
// or an event attribute names in [start, end): every address a full trace
// would read a row for there, so readiness and fees are decided again.
func (st *flowStateStore) activeIn(start, end time.Time) (func(string) bool, error) {
	st.mu.Lock()
	a := st.active[[2]time.Time{start, end}]
	if a == nil {
		a = &flowActiveSet{}
		st.active[[2]time.Time{start, end}] = a
	}
	st.mu.Unlock()
	a.once.Do(func() { a.addrs, a.err = st.s.flowActiveAddresses(st.chain, start, end) })
	if a.err != nil {
		return nil, a.err
	}
	return func(addr string) bool { return a.addrs[addr] }, nil
}

// flowAttributeAddressSQL is the shape of an event attribute value that can
// be an address. The busy cutoff counts the attribute rows naming an
// address, on any chain, so one named in the new days is active even with no
// taxable row there.
const flowAttributeAddressSQL = `^[a-z][a-z0-9]*1[a-z0-9]*$`

func (s *Server) flowActiveAddresses(chain string, start, end time.Time) (map[string]bool, error) {
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return nil, err
	}
	var addrs []string
	if err := s.db.Raw(`
SELECT from_addr FROM taxable_events WHERE timestamp >= @start AND timestamp < @end AND from_addr <> ''
UNION SELECT to_addr FROM taxable_events WHERE timestamp >= @start AND timestamp < @end AND to_addr <> ''
UNION SELECT a.address FROM blocks b
  JOIN txes x ON x.block_id = b.id
  JOIN fees f ON f.tx_id = x.id
  JOIN addresses a ON a.id = f.payer_address_id
  WHERE b.chain_id IN @ids AND b.time_stamp >= @start AND b.time_stamp < @end
UNION SELECT a.address FROM blocks b
  JOIN txes x ON x.block_id = b.id
  JOIN tx_signer_addresses s ON s.tx_id = x.id
  JOIN addresses a ON a.id = s.address_id
  WHERE b.chain_id IN @ids AND b.time_stamp >= @start AND b.time_stamp < @end
UNION SELECT g.granter FROM blocks b
  JOIN txes x ON x.block_id = b.id
  JOIN tax_fee_grants g ON g.tx_id = x.id
  WHERE b.chain_id IN @ids AND b.time_stamp >= @start AND b.time_stamp < @end
UNION SELECT a.value FROM blocks b
  JOIN txes x ON x.block_id = b.id
  JOIN messages m ON m.tx_id = x.id
  JOIN message_events me ON me.message_id = m.id
  JOIN message_event_attributes a ON a.message_event_id = me.id
  WHERE b.time_stamp >= @start AND b.time_stamp < @end AND length(a.value) BETWEEN @minlen AND @maxlen AND a.value ~ @shape
UNION SELECT a.value FROM blocks b
  JOIN block_events be ON be.block_id = b.id
  JOIN block_event_attributes a ON a.block_event_id = be.id
  WHERE b.time_stamp >= @start AND b.time_stamp < @end AND length(a.value) BETWEEN @minlen AND @maxlen AND a.value ~ @shape`,
		map[string]any{"ids": ids, "start": start, "end": end, "minlen": evidenceAddressMinLen, "maxlen": evidenceAddressMaxLen, "shape": flowAttributeAddressSQL}).Scan(&addrs).Error; err != nil {
		return nil, fmt.Errorf("commission active addresses: %w", err)
	}
	depositors, err := s.endedProposalDepositors(chain, ids, start, end)
	if err != nil {
		return nil, fmt.Errorf("commission active depositors: %w", err)
	}
	out := make(map[string]bool, len(addrs)+len(depositors))
	for _, a := range append(addrs, depositors...) {
		out[a] = true
	}
	return out, nil
}

// endedProposalDepositors is every address that deposited on a proposal that
// ended in [start, end). A deposit the chain burned is booked to its
// depositor from the deposit row, and the block that burned it names only
// the proposal.
func (s *Server) endedProposalDepositors(chain string, ids []int64, start, end time.Time) ([]string, error) {
	var ended []string
	if err := s.db.Raw(`
SELECT DISTINCT a.value FROM blocks b
  JOIN block_events be ON be.block_id = b.id
  JOIN block_event_types t ON t.id = be.block_event_type_id AND t.type IN ('active_proposal', 'inactive_proposal')
  JOIN block_event_attributes a ON a.block_event_id = be.id
  JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id AND k.key = 'proposal_id'
  WHERE b.chain_id IN @ids AND b.time_stamp >= @start AND b.time_stamp < @end`,
		map[string]any{"ids": ids, "start": start, "end": end}).Scan(&ended).Error; err != nil || len(ended) == 0 {
		return nil, err
	}
	over := make(map[string]bool, len(ended))
	for _, id := range ended {
		over[id] = true
	}
	var rows []tax.TaxableEvent
	if err := s.scopedTaxEvents(chain).Select("taxable_events.*").
		Where("taxable_events.category = ? AND taxable_events.timestamp < ?", string(tax.CategoryGovDeposit), end).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if id := govDepositProposal(r.Detail); id != "" && over[id] {
			out = append(out, r.FromAddr)
		}
	}
	return out, nil
}

// resumeTrace loads validator's latest saved trace before asOf and resumes it
// to asOf. It returns nil when there is none or the saved trace may not be
// resumed, saying why in the evidence; the caller then traces in full.
// fresh is the full trace the caller would run; the resumed trace takes its
// loader and settings.
func (st *flowStateStore) resumeTrace(fresh *flowTrace, group []string, ev *CommissionFlowResumeEvidence) (*flowTrace, error) {
	load, validator, from, asOf, maxHops := fresh.load, fresh.Validator, fresh.From, fresh.AsOf, fresh.maxHops
	m := fresh.meter
	m.begin("load_state", 0)
	path, prior, err := st.latest(validator, asOf)
	if err != nil || path == "" {
		return nil, err
	}
	ev.PriorAsOf = prior.Format(time.DateOnly)
	tr, sum, err := loadFlowState(path, load)
	if errors.Is(err, errFlowStateSchema) {
		ev.Refused = "saved trace schema changed"
		return nil, nil
	}
	if err != nil {
		ev.Refused = "saved trace unreadable"
		return nil, nil
	}
	ev.PriorSHA256 = sum
	switch {
	case tr.Validator != validator || !tr.From.Equal(from) || !tr.AsOf.Equal(prior):
		ev.Refused = "saved trace window mismatch"
	case tr.maxHops != maxHops:
		ev.Refused = "saved trace hop limit mismatch"
	case !st.accept[tr.stateTag.Build]:
		ev.Refused = "saved trace build not accepted"
	case tr.stateTag.Rules != st.tag.Rules:
		ev.Refused = "saved trace rule inputs changed"
	}
	if ev.Refused != "" {
		return nil, nil
	}
	// The saved trace decided [From, prior) from the index as it then
	// stood; any change to that history is a full trace's to decide. Labels
	// that differ only by operator accounts of validators that began earning
	// commission since are checked against what this trace decided instead.
	marks := tr.marks
	if marks.Labels != st.marks.Labels && marks.Labels != "" {
		added, reason := st.labelsAdded(marks.Labels)
		if reason == "" {
			reason, err = operatorLabelsChangeTrace(tr, load, added, from, prior)
			if err != nil {
				return nil, err
			}
		}
		if reason != "" {
			ev.Refused = reason
			return nil, nil
		}
		marks.Labels = st.marks.Labels
	}
	m.begin("history_check", 0)
	if ev.Refused, err = st.historyChanged(marks, from, prior); err != nil || ev.Refused != "" {
		return nil, err
	}
	m.begin("saved_slashes", 0)
	slashes, err := load.slashes(from, prior)
	if err != nil {
		return nil, err
	}
	if flowEventsDigest(slashes) != tr.savedSlashes {
		ev.Refused = "slashes before the saved as-of changed"
		return nil, nil
	}
	m.begin("index_gap_stops", 0)
	for _, addr := range sortedStopKeys(tr.stops) {
		if tr.stops[addr].Class != flowIndexGap {
			continue
		}
		if _, err := load.events(addr, from, asOf); err == nil {
			ev.Refused = "an index gap the saved trace stopped at is now readable"
			return nil, nil
		} else if now, gap := flowIndexGapStop(err); !gap {
			return nil, err
		} else if now != tr.stops[addr] {
			ev.Refused = "an index gap the saved trace stopped at changed"
			return nil, nil
		}
	}
	// The saved stop facts answer the dependency reads over [from, prior).
	if fl, ok := load.(flowFactLoader); ok {
		fl.seedFacts(from, prior, tr.savedFacts)
	}
	tr.factsPrior = prior
	m.begin("active_addresses", 0)
	active, err := st.activeIn(prior, asOf)
	if err != nil {
		return nil, err
	}
	// An address the journal saw written since the saved run began counts
	// as active too: a row the saved run could not see, in the new days,
	// may be one the as-of window above does not cover.
	if written := st.journalActive(marks, from, prior); len(written) > 0 {
		inWindow := active
		active = func(addr string) bool { return inWindow(addr) || written[addr] }
	}
	rowsActive := active
	// A self-bond is read from its MsgCreateValidator, not a taxable row.
	m.begin("self_bonds", 0)
	if b, ok := load.(flowSelfBondReader); ok {
		bonds, err := b.selfBonds()
		if err != nil {
			return nil, err
		}
		rowActive := active
		active = func(addr string) bool {
			if rowActive(addr) {
				return true
			}
			for _, e := range bonds[addr] {
				if !e.Key.Time.Before(prior) && e.Key.Time.Before(asOf) {
					return true
				}
			}
			return false
		}
	}
	tr.stateTag, tr.marks = st.tag, st.marks
	tr.keepOpen = true
	tr.strict, tr.progress, tr.meter = fresh.strict, fresh.progress, fresh.meter
	// Rules read taxable rows only, so a decision's dependencies are on
	// row-active addresses; the self-bond widening is for addresses' own
	// holdings.
	tr.rowActive = rowsActive
	tr.activeSet = fmt.Sprintf("%s/%d/%d/%d/%s/%d/%s/%s/%s/%s", st.run, marks.TaxableID, marks.FeeID, marks.ParserErrorID, marks.Journal, marks.AsOfHeight, marks.Labels, st.marks.Labels, prior.Format(time.RFC3339), asOf.Format(time.RFC3339))
	stats, err := tr.resume(asOf, group, active)
	if errors.Is(err, errFlowResumeRefused) {
		ev.Refused = strings.TrimPrefix(err.Error(), errFlowResumeRefused.Error()+": ")
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The resumed trace read the new days live; a change to what it relied
	// on while this run went on is a full trace's to decide.
	m.begin("since_start", 0)
	if st.s != nil {
		if ev.Refused, err = st.sinceStart(asOf); err != nil || ev.Refused != "" {
			return nil, err
		}
	}
	ev.LoadedWallets, ev.SlashedOnly, ev.Moved, ev.Rechecked, ev.DependentRechecked = stats.LoadedWallets, stats.SlashedOnly, stats.Moved, stats.Rechecked, stats.DependentRechecked
	return tr, nil
}

// stage writes tr's state beside its final name and returns the temporary
// path and digest; commit renames it into place once the result is stored.
func (st *flowStateStore) stage(tr *flowTrace) (string, string, error) {
	// The label set the trace's digest names is kept before its result is
	// stored, so a stored result never names a checkpoint a later run could
	// not compare labels against.
	if err := st.keepLabels(); err != nil {
		return "", "", err
	}
	dir := st.validatorDir(tr.Validator)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	return tr.stageState(dir)
}

func (st *flowStateStore) commit(tr *flowTrace, tmp string) error {
	return os.Rename(tmp, filepath.Join(st.validatorDir(tr.Validator), tr.AsOf.Format(time.DateOnly)+".state"))
}

// commissionStateRules is the digest of a run's rule inputs that do not move
// with its as-of: the start, the hop limit, the label file, and the source
// corrections with their window end and profile link cleared.
func commissionStateRules(o CommissionFlowBuildOptions, from time.Time) string {
	in := struct {
		From        string
		MaxHops     int
		Labels      string
		Corrections json.RawMessage
		Profile     json.RawMessage
	}{From: from.Format(time.DateOnly), MaxHops: o.MaxHops}
	if o.Labels != nil {
		in.Labels = o.Labels.digest
	}
	if c := o.SourceCorrections; c != nil {
		cc := *c
		cc.AsOf, cc.BaseProfileSHA256 = time.Time{}, ""
		in.Corrections, _ = json.Marshal(cc)
	}
	if p := o.PrivateProfile; p != nil {
		pc := *p
		pc.AsOf = time.Time{}
		in.Profile, _ = json.Marshal(pc)
	}
	b, _ := json.Marshal(in)
	return privateSHA(b)
}

// commissionMatchesWithdrawals compares a trace's commission per month with
// the indexed commission withdrawals in [from, asOf).
func (s *Server) commissionMatchesWithdrawals(validator string, from, asOf time.Time, traced map[string]decimal.Decimal) error {
	var rows []struct {
		Month  string
		Amount decimal.Decimal
	}
	if err := s.db.Raw(`
SELECT to_char(timestamp AT TIME ZONE 'UTC', 'YYYY-MM') AS month, sum(amount::numeric) AS amount
FROM taxable_events
WHERE validator_address = ? AND category = 'commission' AND denom = ? AND timestamp >= ? AND timestamp < ?
GROUP BY 1`, validator, apiUatom, from, asOf).Scan(&rows).Error; err != nil {
		return fmt.Errorf("commission withdrawals: %w", err)
	}
	return compareCommissionMonths(traced, rows)
}

func compareCommissionMonths(traced map[string]decimal.Decimal, indexed []struct {
	Month  string
	Amount decimal.Decimal
}) error {
	want := map[string]decimal.Decimal{}
	for _, r := range indexed {
		want[r.Month] = r.Amount
	}
	months := 0
	for m, v := range traced {
		if !v.Equal(want[m]) {
			months++
		}
	}
	for m, v := range want {
		if _, ok := traced[m]; !ok && !v.IsZero() {
			months++
		}
	}
	if months > 0 {
		return fmt.Errorf("traced commission differs from indexed withdrawals in %d months", months)
	}
	return nil
}

// flowRunID names one state store for the answers shared across a process.
func flowRunID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
