package taxapi

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A daily trace replays the engine and every stop rule from the first day, as
// a full trace does. What it does not repeat is the index reads: the answers
// an earlier run read are kept in files, and an answer is used again only
// when nothing that could change it has changed since. A changed stop
// decision, however it came about, is then simply made again by the same
// code from the same answers a full trace reads, so no decision has to be
// undone and nothing has to record what a decision influenced.
//
// An answer is used again only when all of these hold:
//   - its run's build is accepted and its rule inputs are this run's;
//   - the history before its as-of is unchanged by the same checks a resumed
//     trace makes (flowStateStore.historyChanged), and every slash it saw is
//     unchanged;
//   - its address is named by no change the journal saw, and, for events, by
//     no newly settled slash;
//   - its address is named by no row, fee, signer or event attribute at or
//     after that as-of, or new rows cannot change the answer: a count already
//     at the limit it is read to, or a wallet that has staked before;
//   - it is for exactly the window asked for.
//
// An event list of an address with new rows is used again up to its as-of,
// and only the new days are read (flowNewDays).
//
// Everything else is read from the index: the sweep rule's senders (their own
// rows decide it), self-bonds, slashes, channels and closings always are. An
// opening is read from today's stored balance rows, in bulk, never trusted
// from a file when such a row exists.
//
// A trace that used an earlier run's answers is stored only after the index
// is checked again for changes made while the run went on.

const (
	// flowAnswerRuns is how many earlier runs one process reads from.
	flowAnswerRuns = 4
	// flowAnswerDays is how many as-of folders are searched for them.
	flowAnswerDays = 14
	// flowAnswerStale is how old an abandoned temporary file is when a run
	// removes it.
	flowAnswerStale = 72 * time.Hour
)

// flowAnswerForever ends the window in which a row makes an address active.
// It reaches past this run's as-of because the busy cutoff first counts a
// wallet's rows without a date.
var flowAnswerForever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// flowIndexReads is the index as the answers read it. Tests put a constructed
// ledger behind it.
type flowIndexReads interface {
	memo(addr string, end time.Time) (int, error)
	rows(addr string, limit int, end time.Time) (int64, error)
	// rowsBefore counts only the rows before end, which rows does not when
	// the wallet has few.
	rowsBefore(addr string, limit int, end time.Time) (int64, error)
	hotSenders(addr string, start, end time.Time, limit int) (int, error)
	fanout(addr string, start, end time.Time, limit int) (int, error)
	staked(addr string, end time.Time) (bool, error)
	receiver(addr string, start, end time.Time) (string, error)
	pass(addr, to string, start, end time.Time) (bool, error)
	sweep(addr string, start, end time.Time) (examined, deposits int, err error)
	events(chain, addr string, start, end time.Time) ([]flowEvent, error)
	holdings(chain, addr string, day time.Time, strict bool) (flowHoldings, CommissionFlowHoldingSource, error)
	// stored is the holdings today's stored balance rows give, and for an
	// address they do not serve, why.
	stored(chain string, addrs []string, day time.Time, strict bool) ([]*flowHoldingRead, []string, error)
	slashMarks(chain string, asOf time.Time) ([]flowSlashMark, error)
	// slashLosers is every address with a loss row in [from, to).
	slashLosers(chain string, from, to time.Time) (map[string]bool, error)
	// openSlash is whether addr has a loss that could not be settled in
	// [from, to).
	openSlash(chain, addr string, from, to time.Time) (bool, error)
	// newDays is which rows each address has in [from, to), and newEvents
	// one address's events there. ok is false when they may depend on or
	// change an earlier row, or when a saved list would leave something out.
	newDays(chain string, from, to time.Time) (*flowNewDays, error)
	newEvents(chain, addr string, n *flowNewDays) (out []flowEvent, ok bool, err error)
}

// flowServerReads reads the index through a reader that has no answers.
type flowServerReads struct{ s *Server }

func (r flowServerReads) memo(addr string, end time.Time) (int, error) {
	return r.s.memoDepositSenders(addr, end)
}
func (r flowServerReads) rows(addr string, limit int, end time.Time) (int64, error) {
	return r.s.walletRowsBefore(addr, limit, end)
}
func (r flowServerReads) rowsBefore(addr string, limit int, end time.Time) (int64, error) {
	return r.s.readWalletRowsBefore(addr, limit, end)
}
func (r flowServerReads) hotSenders(addr string, start, end time.Time, limit int) (int, error) {
	return r.s.hotSenders(addr, start, end, limit)
}
func (r flowServerReads) fanout(addr string, start, end time.Time, limit int) (int, error) {
	return r.s.fanoutReceivers(addr, start, end, limit)
}
func (r flowServerReads) staked(addr string, end time.Time) (bool, error) {
	return r.s.staked(addr, end)
}
func (r flowServerReads) receiver(addr string, start, end time.Time) (string, error) {
	return r.s.soleReceiver(addr, start, end)
}
func (r flowServerReads) pass(addr, to string, start, end time.Time) (bool, error) {
	return r.s.passesThrough(addr, to, start, end)
}
func (r flowServerReads) sweep(addr string, start, end time.Time) (int, int, error) {
	return r.s.sweepDepositSenders(addr, start, end)
}
func (r flowServerReads) events(chain, addr string, start, end time.Time) ([]flowEvent, error) {
	return r.s.flowEvents(chain, addr, start, end)
}
func (r flowServerReads) holdings(chain, addr string, day time.Time, strict bool) (flowHoldings, CommissionFlowHoldingSource, error) {
	return r.s.flowHoldingsAt(chain, addr, day, strict)
}
func (r flowServerReads) stored(chain string, addrs []string, day time.Time, strict bool) ([]*flowHoldingRead, []string, error) {
	return r.s.storedFlowClosings(chain, addrs, day, strict)
}

// slashMarks digests each settled slash before asOf with every loss it holds.
func (r flowServerReads) slashMarks(chain string, asOf time.Time) ([]flowSlashMark, error) {
	if !r.s.slashTablesExist() {
		return nil, nil
	}
	var rows []struct {
		BlockTime time.Time
		Status    string
		Revision  int
		Digest    string
	}
	if err := r.s.db.Raw(`SELECT s.block_time, s.status, s.revision,
  md5(jsonb_build_array(s.height, s.validator, extract(epoch FROM s.block_time), s.reason, s.infraction, s.burned, s.status, s.detail, s.revision)::text) || coalesce(l.digest, '') AS digest
FROM tax_slash_scans s LEFT JOIN (
  SELECT height, validator, md5(string_agg(jsonb_build_array(address, extract(epoch FROM block_time), bonded, unbonding, redelegation, status, reason)::text, ',' ORDER BY address)) AS digest
  FROM tax_slash_losses WHERE chain = @chain GROUP BY height, validator) l ON l.height = s.height AND l.validator = s.validator
WHERE s.chain = @chain AND s.block_time < @asof`, map[string]any{"chain": chainParam(chain), "asof": asOf}).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("commission slash marks: %w", err)
	}
	out := make([]flowSlashMark, 0, len(rows))
	for _, s := range rows {
		out = append(out, flowSlashMark{Digest: s.Digest, Time: s.BlockTime.UTC(), Open: s.Status != slashExact || s.Revision != slashScanRevision})
	}
	return out, nil
}

func (r flowServerReads) slashLosers(chain string, from, to time.Time) (map[string]bool, error) {
	var addrs []string
	if err := r.s.db.Raw(`SELECT DISTINCT address FROM tax_slash_losses WHERE chain = ? AND block_time >= ? AND block_time < ?`, chainParam(chain), from, to).Scan(&addrs).Error; err != nil {
		return nil, fmt.Errorf("commission slash losses: %w", err)
	}
	out := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		out[a] = true
	}
	return out, nil
}

func (r flowServerReads) openSlash(chain, addr string, from, to time.Time) (bool, error) {
	rows, err := r.s.slashEventRows(chain, addr, from, to)
	if err != nil {
		return false, err
	}
	for _, e := range rows {
		if detailValue(e.Detail, "status") != slashExact {
			return true, nil
		}
	}
	return false, nil
}

func (r flowServerReads) newDays(chain string, from, to time.Time) (*flowNewDays, error) {
	return r.s.readFlowNewDays(chain, from, to)
}

func (r flowServerReads) newEvents(chain, addr string, n *flowNewDays) ([]flowEvent, bool, error) {
	if n.refunds[addr] {
		return nil, false, nil
	}
	out, err := r.s.newDaysEvents(chain, addr, n)
	return out, err == nil && r.quiet(false), err
}

// CommissionFlowAnswersEvidence says what a trace took from earlier runs.
type CommissionFlowAnswersEvidence struct {
	// Prior is the as-of of each earlier run read from, Refused why others
	// were not.
	Prior   []string       `json:",omitempty"`
	Refused []string       `json:",omitempty"`
	Reused  map[string]int `json:",omitempty"`
	Read    map[string]int `json:",omitempty"`
}

// flowAnswerSource is one earlier run's answers.
type flowAnswerSource struct {
	h    flowAnswerHeader
	recs map[string]*flowAnswerRecord
	// openings are the openings each validator's trace asked for.
	openings map[string][]flowAnswerOpeningKey
	active   func(string) bool
	written  map[string]bool
	losers   map[string]bool
	// days is what the chain did from the as-of on, read when first needed.
	daysMu sync.Mutex
	days   *flowNewDays
}

// touched reports whether new rows or a change to old ones may have changed
// an answer about addr. settled is that new rows alone cannot.
func (src *flowAnswerSource) touched(addr string, settled bool) bool {
	return src.written[addr] || (!settled && src.active(addr))
}

// newDays is what the chain did from src's as-of to end.
func (src *flowAnswerSource) newDays(ix flowIndexReads, chain string, end time.Time) (*flowNewDays, error) {
	src.daysMu.Lock()
	defer src.daysMu.Unlock()
	if src.days == nil {
		n, err := flowRead(func() (*flowNewDays, error) { return ix.newDays(chain, src.h.AsOf, end) })
		if err != nil {
			return nil, err
		}
		src.days = n
	}
	return src.days, nil
}

// flowAnswerStored is what today's stored balance rows say of one opening.
type flowAnswerStored struct {
	data []byte
	// live is that this process read it itself.
	live bool
	// none is that no stored row is in force for the address that day.
	none bool
}

// flowAnswers keeps the index answers of one process and serves them to its
// traces.
type flowAnswers struct {
	dir      string
	st       *flowStateStore
	chain    string
	from     time.Time
	asOf     time.Time
	readOnly bool
	// verify reads every reused answer from the index too and fails the run
	// on a difference.
	verify bool
	logf   func(string, ...any)
	// index makes the reads of one trace's reader.
	index func(*Server) flowIndexReads
	// since says why the index no longer stands as it did when the run
	// began, or "".
	since func() (string, error)

	sources []*flowAnswerSource
	refused []string
	// slashes are this run's own slash marks, and openFrom the first of
	// them that leaves some wallet's loss undecided.
	slashes  []flowSlashMark
	openFrom time.Time

	// off stops every use of saved answers for the rest of the process.
	off atomic.Bool
	// used is that this process has taken an earlier run's answer. It stays
	// set: later traces can meet the same answer in this process's memory.
	used atomic.Bool

	mu     sync.Mutex
	own    map[string]*flowAnswerRecord
	stored map[flowAnswerOpeningKey]flowAnswerStored
	w      *flowAnswerWriter
	// broken is that a write failed: nothing more is saved.
	broken   bool
	seq      int
	asked    map[flowAnswerOpeningKey]bool
	reused   map[string]int
	read     map[string]int
	mismatch error
}

func newFlowAnswers(st *flowStateStore, chain, dir string, from, asOf time.Time, logf func(string, ...any)) (*flowAnswers, error) {
	a := &flowAnswers{dir: dir, st: st, chain: chain, from: from, asOf: asOf, logf: logf,
		own: map[string]*flowAnswerRecord{}, stored: map[flowAnswerOpeningKey]flowAnswerStored{}, asked: map[flowAnswerOpeningKey]bool{}, reused: map[string]int{}, read: map[string]int{}}
	a.index = func(s *Server) flowIndexReads {
		r := s.sharedReader()
		if !a.off.Load() {
			r.flowShared = s.flowShared
		}
		return flowServerReads{r}
	}
	a.since = func() (string, error) {
		if reason, err := st.sinceStart(asOf); err != nil || reason != "" {
			return reason, err
		}
		now, err := a.index(st.s).slashMarks(chain, asOf)
		if err != nil {
			return "", err
		}
		if missing, added := flowSlashesChanged(a.slashes, now); missing || len(added) > 0 {
			return "slashes before the as-of changed during the run", nil
		}
		return "", nil
	}
	return a, nil
}

// flowSlashesChanged compares two sets of slash marks: whether one of saved is
// gone or different, and which of now are new.
func flowSlashesChanged(saved, now []flowSlashMark) (missing bool, added []flowSlashMark) {
	have := make(map[string]int, len(now))
	for _, m := range now {
		have[m.Digest]++
	}
	for _, m := range saved {
		if have[m.Digest] == 0 {
			missing = true
			continue
		}
		have[m.Digest]--
	}
	for _, m := range now {
		if have[m.Digest] > 0 {
			have[m.Digest]--
			added = append(added, m)
		}
	}
	return missing, added
}

// open finds and checks the earlier runs validators are best read from. Any
// run it cannot prove unchanged is left out, and its answers are read again.
func (a *flowAnswers) open(s *Server, validators []string) error {
	ix := a.index(s)
	var err error
	if a.slashes, err = ix.slashMarks(a.chain, a.asOf); err != nil {
		return err
	}
	for _, m := range a.slashes {
		if m.Open && (a.openFrom.IsZero() || m.Time.Before(a.openFrom)) {
			a.openFrom = m.Time
		}
	}
	if !a.readOnly {
		a.sweepAbandoned()
	}
	runs, err := a.findRuns()
	if err != nil {
		return err
	}
	// The newest run that traced each validator, or when it cannot be used
	// the one before.
	want := map[string]bool{}
	for _, v := range validators {
		want[flowValidatorRoot(v)] = true
	}
	checked := 0
	for _, run := range runs {
		use := false
		for _, v := range run.validators {
			use = use || want[v]
		}
		if !use {
			continue
		}
		if checked++; checked > flowAnswerRuns {
			break
		}
		read, err := a.openRun(ix, run)
		if err != nil {
			return err
		}
		for _, v := range read {
			delete(want, v)
		}
	}
	return nil
}

func (a *flowAnswers) refuse(why string) {
	a.refused = append(a.refused, why)
	a.logf("commission answers: %s", why)
}

// sweepAbandoned removes the temporary files of runs that died long ago.
func (a *flowAnswers) sweepAbandoned() {
	old, _ := filepath.Glob(filepath.Join(a.dir, "*", ".writing-*"))
	for _, p := range old {
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() && time.Since(st.ModTime()) > flowAnswerStale {
			_ = os.Remove(p)
		}
	}
}

type flowAnswerRun struct {
	day        time.Time
	paths      []string
	validators []string
}

// findRuns is the earlier runs whose answers are for this run's trace, newest
// first.
func (a *flowAnswers) findRuns() ([]flowAnswerRun, error) {
	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return nil, err
	}
	var days []time.Time
	for _, e := range entries {
		if d, err := time.Parse(time.DateOnly, e.Name()); err == nil && e.IsDir() && !d.After(a.asOf) {
			days = append(days, d)
		}
	}
	sort.Slice(days, func(i, j int) bool { return days[i].After(days[j]) })
	var out []flowAnswerRun
	for i, day := range days {
		if i == flowAnswerDays {
			break
		}
		dir := filepath.Join(a.dir, day.Format(time.DateOnly))
		files, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		runs := map[string]*flowAnswerRun{}
		newest := map[string]time.Time{}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), flowAnswerSuffix) {
				continue
			}
			path := filepath.Join(dir, f.Name())
			file, h, _, err := readFlowAnswerHeader(path)
			if err != nil {
				a.refuse(fmt.Sprintf("one file for %s is unreadable: %v", day.Format(time.DateOnly), err))
				continue
			}
			file.f.Close()
			if !h.AsOf.Equal(day) || !a.accepts(h) {
				continue
			}
			r := runs[h.Run]
			if r == nil {
				r = &flowAnswerRun{day: day}
				runs[h.Run] = r
			}
			r.paths = append(r.paths, path)
			r.validators = append(r.validators, h.Validator)
			if st, err := f.Info(); err == nil && st.ModTime().After(newest[h.Run]) {
				newest[h.Run] = st.ModTime()
			}
		}
		order := make([]string, 0, len(runs))
		for run := range runs {
			order = append(order, run)
		}
		sort.Slice(order, func(i, j int) bool {
			if !newest[order[i]].Equal(newest[order[j]]) {
				return newest[order[i]].After(newest[order[j]])
			}
			return order[i] < order[j]
		})
		for _, run := range order {
			out = append(out, *runs[run])
		}
	}
	return out, nil
}

// accepts is whether answers under h are for this run's trace. Labels are not
// compared: they decide stops, which are decided again, not index answers.
func (a *flowAnswers) accepts(h flowAnswerHeader) bool {
	return h.Schema == flowAnswerSchema && a.st.accept[h.Build] && h.Rules == a.st.tag.Rules && h.Chain == a.chain && h.From.Equal(a.from) && !h.AsOf.After(a.asOf)
}

// openRun checks one earlier run against the index and reads its files. It
// returns the validators whose files were read.
func (a *flowAnswers) openRun(ix flowIndexReads, run flowAnswerRun) ([]string, error) {
	src := &flowAnswerSource{recs: map[string]*flowAnswerRecord{}, openings: map[string][]flowAnswerOpeningKey{}}
	day := run.day.Format(time.DateOnly)
	var read []string
	for _, path := range run.paths {
		f, h, tail, err := readFlowAnswerHeader(path)
		if err != nil {
			a.refuse(fmt.Sprintf("one file for %s is unreadable: %v", day, err))
			continue
		}
		if src.h.Run == "" {
			src.h = h
			if why, err := a.changed(ix, src); err != nil || why != "" {
				f.f.Close()
				if why != "" {
					a.refuse(fmt.Sprintf("answers for %s are not used: %s", day, why))
				}
				return nil, err
			}
		}
		in, err := f.index(tail)
		if err != nil {
			f.f.Close()
			a.refuse(fmt.Sprintf("one file for %s is damaged and not used", day))
			continue
		}
		for _, r := range in.Records {
			if have := src.recs[r.Addr]; have != nil {
				have.merge(r)
			} else {
				src.recs[r.Addr] = r
			}
		}
		src.openings[h.Validator] = append(src.openings[h.Validator], in.Openings...)
		read = append(read, h.Validator)
	}
	if len(src.recs) > 0 {
		a.sources = append(a.sources, src)
		a.logf("commission answers: reading the run for %s, %d addresses", day, len(src.recs))
	}
	return read, nil
}

// changed says why src's history is not what the index holds now, or "", and
// then sets which addresses were touched since.
func (a *flowAnswers) changed(ix flowIndexReads, src *flowAnswerSource) (string, error) {
	marks, prior := src.h.Marks, src.h.AsOf
	marks.Labels = a.st.marks.Labels
	why, err := a.st.historyChanged(marks, a.from, prior)
	if err != nil || why != "" {
		return why, err
	}
	missing, added := flowSlashesChanged(src.h.Slashes, a.slashes)
	if missing {
		return "a settled slash before the saved as-of changed", nil
	}
	if src.active, err = a.st.activeIn(prior, flowAnswerForever); err != nil {
		return "", err
	}
	src.written = a.st.journalActive(marks, a.from, prior)
	if len(added) > 0 {
		first := added[0].Time
		for _, m := range added {
			if m.Time.Before(first) {
				first = m.Time
			}
		}
		if src.losers, err = ix.slashLosers(a.chain, first, a.asOf); err != nil {
			return "", err
		}
	}
	return "", nil
}

// merge adds o's answers to r.
func (r *flowAnswerRecord) merge(o *flowAnswerRecord) {
	for bit := flowAnswerMemo; bit <= flowAnswerPass; bit <<= 1 {
		if o.Have&bit != 0 && r.Have&bit == 0 {
			r.copyFact(bit, o)
		}
	}
	for _, b := range o.Events {
		if r.block(time.Unix(b.Start, 0)) == nil {
			r.Events = append(r.Events, b)
		}
	}
	for _, h := range o.Openings {
		if r.opening(h.Day, h.Strict) == nil {
			r.Openings = append(r.Openings, h)
		}
	}
}

func (r *flowAnswerRecord) copyFact(bit uint8, o *flowAnswerRecord) {
	r.Have |= bit
	switch bit {
	case flowAnswerMemo:
		r.Memo = o.Memo
	case flowAnswerRows:
		r.Rows, r.RowsLimit = o.Rows, o.RowsLimit
	case flowAnswerHot:
		r.Hot, r.HotLimit = o.Hot, o.HotLimit
	case flowAnswerFanout:
		r.Fanout, r.FanoutLimit = o.Fanout, o.FanoutLimit
	case flowAnswerStaked:
		r.Staked = o.Staked
	case flowAnswerReceiver:
		r.Receiver = o.Receiver
	case flowAnswerPass:
		r.Pass, r.PassTo = o.Pass, o.PassTo
	}
}

var errFlowAnswerMismatch = errors.New("a saved commission answer is not what the index gives now")

func (a *flowAnswers) mismatched(kind string) error {
	err := fmt.Errorf("%w: %s", errFlowAnswerMismatch, kind)
	a.mu.Lock()
	if a.mismatch == nil {
		a.mismatch = err
	}
	a.mu.Unlock()
	return err
}

func (a *flowAnswers) count(to map[string]int, kind string) {
	a.mu.Lock()
	to[kind]++
	a.mu.Unlock()
}

// reuse counts an earlier run's answer.
func (a *flowAnswers) reuse(kind string) {
	a.used.Store(true)
	a.count(a.reused, kind)
}

// keep records part, answers about one address, as this process's own and in
// the segment being written.
func (a *flowAnswers) keep(part *flowAnswerRecord) {
	if a.off.Load() {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	own := a.own[part.Addr]
	if own == nil {
		own = &flowAnswerRecord{Addr: part.Addr}
		a.own[part.Addr] = own
	}
	own.merge(part)
	if w := a.writer(); w != nil {
		w.record(part.Addr).merge(part)
	}
}

// writer is the segment being written, or nil when nothing is saved. The
// caller holds a.mu.
func (a *flowAnswers) writer() *flowAnswerWriter {
	if a.readOnly || a.broken {
		return nil
	}
	if a.w == nil {
		w, err := newFlowAnswerWriter(filepath.Join(a.dir, a.asOf.Format(time.DateOnly)))
		if err != nil {
			a.broken = true
			a.logf("commission answers: nothing more is saved: %v", err)
			return nil
		}
		a.w = w
	}
	return a.w
}

// fact answers one stop-rule question about addr over this run's window: from
// this process, from an earlier run when addr is untouched since or rows
// added since cannot change the answer (settled, when set), or from the
// index. same says whether a record answers the same question, get and set
// move the answer, and before, when set, is what a verified answer must equal
// when rows after the as-of moved live's.
func flowAnswerFact[T comparable](a *flowAnswers, kind string, bit uint8, addr string, start, end time.Time, windowed bool, same, settled func(*flowAnswerRecord) bool, get func(*flowAnswerRecord) T, set func(*flowAnswerRecord, T), live func() (T, error), before func() (T, error)) (T, error) {
	if a.off.Load() || !end.Equal(a.asOf) || (windowed && !start.Equal(a.from)) {
		a.count(a.read, kind)
		return live()
	}
	a.mu.Lock()
	if own := a.own[addr]; own != nil && own.Have&bit != 0 && same(own) {
		v := get(own)
		a.mu.Unlock()
		return v, nil
	}
	a.mu.Unlock()
	for _, src := range a.sources {
		rec := src.recs[addr]
		if rec == nil || rec.Have&bit == 0 || !same(rec) || src.touched(addr, settled != nil && settled(rec)) {
			continue
		}
		v := get(rec)
		if a.verify {
			now, err := live()
			if err != nil {
				return now, err
			}
			if now != v && before != nil {
				if now, err = before(); err != nil {
					return now, err
				}
			}
			if now != v {
				return now, a.mismatched(kind)
			}
		}
		a.reuse(kind)
		part := &flowAnswerRecord{Addr: addr}
		part.copyFact(bit, rec)
		a.keep(part)
		return v, nil
	}
	a.count(a.read, kind)
	v, err := live()
	if err != nil {
		return v, err
	}
	part := &flowAnswerRecord{Addr: addr, Have: bit}
	set(part, v)
	a.keep(part)
	return v, nil
}

func flowAnswerAny(*flowAnswerRecord) bool { return true }

func (a *flowAnswers) memo(s *Server, addr string, end time.Time) (int, error) {
	return flowAnswerFact(a, "memo", flowAnswerMemo, addr, a.from, end, false, flowAnswerAny,
		func(r *flowAnswerRecord) bool { return r.Memo >= flowMemoMinSenders },
		func(r *flowAnswerRecord) int { return r.Memo }, func(r *flowAnswerRecord, v int) { r.Memo = v },
		func() (int, error) { return a.index(s).memo(addr, end) }, nil)
}

func (a *flowAnswers) rows(s *Server, addr string, limit int, end time.Time) (int64, error) {
	return flowAnswerFact(a, "rows", flowAnswerRows, addr, a.from, end, false,
		func(r *flowAnswerRecord) bool { return r.RowsLimit == limit },
		func(r *flowAnswerRecord) bool { return r.Rows > int64(limit) },
		func(r *flowAnswerRecord) int64 { return r.Rows }, func(r *flowAnswerRecord, v int64) { r.Rows, r.RowsLimit = v, limit },
		func() (int64, error) { return a.index(s).rows(addr, limit, end) },
		func() (int64, error) { return a.index(s).rowsBefore(addr, limit, end) })
}

func (a *flowAnswers) hotSenders(s *Server, addr string, start, end time.Time, limit int) (int, error) {
	return flowAnswerFact(a, "senders", flowAnswerHot, addr, start, end, true,
		func(r *flowAnswerRecord) bool { return r.HotLimit == limit },
		func(r *flowAnswerRecord) bool { return r.Hot >= limit },
		func(r *flowAnswerRecord) int { return r.Hot }, func(r *flowAnswerRecord, v int) { r.Hot, r.HotLimit = v, limit },
		func() (int, error) { return a.index(s).hotSenders(addr, start, end, limit) }, nil)
}

func (a *flowAnswers) fanout(s *Server, addr string, start, end time.Time, limit int) (int, error) {
	return flowAnswerFact(a, "fanout", flowAnswerFanout, addr, start, end, true,
		func(r *flowAnswerRecord) bool { return r.FanoutLimit == limit },
		func(r *flowAnswerRecord) bool { return r.Fanout > limit },
		func(r *flowAnswerRecord) int { return r.Fanout }, func(r *flowAnswerRecord, v int) { r.Fanout, r.FanoutLimit = v, limit },
		func() (int, error) { return a.index(s).fanout(addr, start, end, limit) }, nil)
}

func (a *flowAnswers) staked(s *Server, addr string, end time.Time) (bool, error) {
	return flowAnswerFact(a, "staked", flowAnswerStaked, addr, a.from, end, false, flowAnswerAny,
		func(r *flowAnswerRecord) bool { return r.Staked },
		func(r *flowAnswerRecord) bool { return r.Staked }, func(r *flowAnswerRecord, v bool) { r.Staked = v },
		func() (bool, error) { return a.index(s).staked(addr, end) }, nil)
}

func (a *flowAnswers) receiver(s *Server, addr string, start, end time.Time) (string, error) {
	return flowAnswerFact(a, "receiver", flowAnswerReceiver, addr, start, end, true, flowAnswerAny, nil,
		func(r *flowAnswerRecord) string { return r.Receiver }, func(r *flowAnswerRecord, v string) { r.Receiver = v },
		func() (string, error) { return a.index(s).receiver(addr, start, end) }, nil)
}

func (a *flowAnswers) pass(s *Server, addr, to string, start, end time.Time) (bool, error) {
	return flowAnswerFact(a, "pass", flowAnswerPass, addr, start, end, true,
		func(r *flowAnswerRecord) bool { return r.PassTo == to }, nil,
		func(r *flowAnswerRecord) bool { return r.Pass }, func(r *flowAnswerRecord, v bool) { r.Pass, r.PassTo = v, to },
		func() (bool, error) { return a.index(s).pass(addr, to, start, end) }, nil)
}

// sweep is always read: the rows of the wallet's senders decide it, and they
// may be active when the wallet is not.
func (a *flowAnswers) sweep(s *Server, addr string, start, end time.Time) (int, int, error) {
	a.count(a.read, "sweep")
	return a.index(s).sweep(addr, start, end)
}

// quiet is whether a read kept no private projection or correction receipt
// that a saved answer would leave out.
func (ix flowServerReads) quiet(corrections bool) bool {
	if j := ix.s.privateProjectionReceipts; j != nil && len(j.receipts()) > 0 {
		return false
	}
	return !corrections || ix.s.sourceCorrectionReceipts == nil || len(ix.s.sourceCorrectionReceipts.receipts()) == 0
}

func flowAnswersCorrected(s *Server, addr string, start, end time.Time) bool {
	return (&dbFlowLoader{s: s}).correctionWallet(addr, start, end)
}

// events is addr's events in [start, end).
func (a *flowAnswers) events(s *Server, chain, addr string, start, end time.Time) ([]flowEvent, error) {
	usable := !a.off.Load() && end.Equal(a.asOf) && chain == a.chain && !flowAnswersCorrected(s, addr, start, end)
	live := func() ([]flowEvent, bool, error) {
		ix := a.index(s)
		out, err := ix.events(chain, addr, start, end)
		if err != nil {
			return nil, false, err
		}
		quiet := true
		if r, ok := ix.(flowServerReads); ok {
			quiet = r.quiet(false)
			s.mergePrefetchReceipts(r.s)
		}
		return out, quiet, nil
	}
	if usable {
		a.mu.Lock()
		var own flowAnswerBlock
		if r := a.own[addr]; r != nil {
			if b := r.block(start); b != nil {
				own = *b
			}
		}
		a.mu.Unlock()
		if own.file != nil {
			if out, _, err := own.events(addr, start); err == nil {
				return out, nil
			}
		}
		out, raw, b, added, err := a.savedEvents(s, addr, start)
		if err != nil {
			return nil, err
		}
		if b != nil {
			if a.verify {
				now, _, err := live()
				if err != nil {
					return nil, err
				}
				if !bytes.Equal(encodeFlowAnswerEvents(addr, start, now), encodeFlowAnswerEvents(addr, start, out)) {
					return nil, a.mismatched("events")
				}
			}
			a.reuse("events")
			if added {
				a.count(a.reused, "events_new_days")
			}
			a.keepEvents(addr, *b, raw)
			return out, nil
		}
	}
	a.count(a.read, "events")
	out, quiet, err := live()
	if err != nil {
		return nil, err
	}
	if usable && quiet && !a.readOnly {
		a.keepEvents(addr, flowAnswerBlockOf(start, out), encodeFlowAnswerEvents(addr, start, out))
	}
	return out, nil
}

// flowAnswerBlockOf is what is known of a list of events without reading it.
func flowAnswerBlockOf(start time.Time, events []flowEvent) flowAnswerBlock {
	b := flowAnswerBlock{Start: start.Unix()}
	for i := range events {
		e := &events[i]
		b.Staked = b.Staked || e.Validator != "" || e.SrcValidator != ""
		b.OpenSlash = b.OpenSlash || (e.Category == apiSlashLoss && detailValue(e.Detail, "status") != slashExact)
	}
	return b
}

func (b *flowAnswerBlock) events(addr string, start time.Time) ([]flowEvent, []byte, error) {
	raw, err := b.file.raw(b)
	if err != nil {
		return nil, nil, err
	}
	out, err := decodeFlowAnswerEvents(raw, addr, start)
	return out, raw, err
}

// savedEvents is addr's events from start as an earlier run read them, when
// nothing has touched those since. added is that the events of the days since
// were read and follow them.
func (a *flowAnswers) savedEvents(s *Server, addr string, start time.Time) (out []flowEvent, raw []byte, b *flowAnswerBlock, added bool, err error) {
	for _, src := range a.sources {
		rec := src.recs[addr]
		if rec == nil {
			continue
		}
		b := rec.block(start)
		if b == nil || b.OpenSlash || src.touched(addr, true) || src.losers[addr] {
			continue
		}
		if !a.openFrom.IsZero() {
			from := a.openFrom
			if start.After(from) {
				from = start
			}
			open, err := flowRead(func() (bool, error) { return a.index(s).openSlash(a.chain, addr, from, a.asOf) })
			if err != nil {
				return nil, nil, nil, false, err
			}
			if open {
				return nil, nil, nil, false, nil
			}
		}
		out, raw, err := b.events(addr, start)
		if err != nil {
			a.count(a.reused, "damaged")
			continue
		}
		if flowRefundOutside(out) {
			return nil, nil, nil, false, nil
		}
		if !src.active(addr) {
			return out, raw, b, false, nil
		}
		ix := a.index(s)
		days, err := src.newDays(ix, a.chain, a.asOf)
		if err != nil {
			return nil, nil, nil, false, err
		}
		tail, ok, err := ix.newEvents(a.chain, addr, days)
		if err != nil {
			return nil, nil, nil, false, err
		}
		if !ok {
			return nil, nil, nil, false, nil
		}
		// The tail's receipts are for its own window and say that nothing
		// applied; answerReceipts writes the one for the whole window.
		out = append(out, tail...)
		whole := flowAnswerBlockOf(start, out)
		return out, encodeFlowAnswerEvents(addr, start, out), &whole, true, nil
	}
	return nil, nil, nil, false, nil
}

// keepEvents writes one compressed event block and keeps where it is.
func (a *flowAnswers) keepEvents(addr string, b flowAnswerBlock, raw []byte) {
	if a.off.Load() {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	own := a.own[addr]
	if own == nil {
		own = &flowAnswerRecord{Addr: addr}
		a.own[addr] = own
	}
	if have := own.block(time.Unix(b.Start, 0)); have != nil {
		return
	}
	w := a.writer()
	if w == nil {
		return
	}
	at, err := w.add(addr, b, raw)
	if err != nil {
		a.broken = true
		w.discard()
		a.logf("commission answers: nothing more is saved: %v", err)
		return
	}
	own.Events = append(own.Events, at)
}

// opening is addr's index holdings at the end of day.
func (a *flowAnswers) opening(s *Server, chain, addr string, day time.Time, strict bool) (flowHoldings, CommissionFlowHoldingSource, error) {
	live := func() (flowHoldings, CommissionFlowHoldingSource, bool, error) {
		ix := a.index(s)
		h, source, err := ix.holdings(chain, addr, day, strict)
		if err != nil {
			return h, source, false, err
		}
		quiet := true
		if r, ok := ix.(flowServerReads); ok {
			quiet = r.quiet(true)
			s.mergePrefetchReceipts(r.s)
		}
		return h, source, quiet, nil
	}
	// A closing is read from the index: nothing is saved for the last day.
	if a.off.Load() || chain != a.chain || !day.AddDate(0, 0, 1).Before(a.asOf) {
		h, source, _, err := live()
		return h, source, err
	}
	k := flowAnswerOpeningKey{Addr: addr, Day: day.Unix(), Strict: strict}
	a.mu.Lock()
	a.asked[k] = true
	now, looked := a.stored[k]
	a.mu.Unlock()
	saved := a.savedOpening(addr, day, strict)
	if !looked {
		if err := a.readStored(s, day, strict, []string{addr}); err != nil {
			return flowHoldings{}, CommissionFlowHoldingSource{}, err
		}
		a.mu.Lock()
		now = a.stored[k]
		a.mu.Unlock()
	}
	data, kind := now.data, "stored openings"
	if data == nil && now.none && saved != nil {
		data, kind = saved.Data, "openings"
	}
	if data != nil {
		if h, source, err := decodeFlowAnswerHoldings(data); err == nil {
			if now.live {
				return h, source, nil
			}
			if a.verify {
				lh, ls, _, err := live()
				if err != nil {
					return lh, ls, err
				}
				if !bytes.Equal(encodeFlowAnswerHoldings(lh, ls), data) {
					return lh, ls, a.mismatched(kind)
				}
			}
			if kind != "openings" {
				// Today's stored row, not an earlier run's answer.
				a.count(a.read, kind)
				return h, source, nil
			}
			a.reuse(kind)
			a.keep(&flowAnswerRecord{Addr: addr, Openings: []flowAnswerOpening{*saved}})
			return h, source, nil
		}
	}
	a.count(a.read, "openings")
	h, source, quiet, err := live()
	if err != nil || !quiet {
		return h, source, err
	}
	raw := encodeFlowAnswerHoldings(h, source)
	a.mu.Lock()
	a.stored[k] = flowAnswerStored{data: raw, live: true}
	a.mu.Unlock()
	// Only an exact opening without stake is saved: a slash changes what a
	// wallet holds staked without naming the wallet anywhere. And only one
	// rebuilt with no stored row in force: a row's amount is the row's, and
	// says nothing of the day once the row is gone.
	if now.none && source.Kind == "ledger_exact" && len(h.Staked) == 0 && len(h.Unbonding) == 0 {
		a.keep(&flowAnswerRecord{Addr: addr, Openings: []flowAnswerOpening{{Day: k.Day, Strict: strict, Data: raw}}})
	}
	return h, source, nil
}

// savedOpening is addr's opening as an earlier run rebuilt it, when the
// wallet is untouched since and its events from the next day name no
// validator, so no slash could have reached it.
func (a *flowAnswers) savedOpening(addr string, day time.Time, strict bool) *flowAnswerOpening {
	for _, src := range a.sources {
		rec := src.recs[addr]
		if rec == nil {
			continue
		}
		o, b := rec.opening(day.Unix(), strict), rec.block(day.AddDate(0, 0, 1))
		if o != nil && b != nil && !b.Staked && !src.touched(addr, false) {
			return o
		}
	}
	return nil
}

// readStored reads what today's stored balance rows give for addrs at day.
// When they cannot be read at all nothing is kept, and each opening is read
// on its own.
func (a *flowAnswers) readStored(s *Server, day time.Time, strict bool, addrs []string) error {
	type answer struct {
		reads []*flowHoldingRead
		why   []string
	}
	got, err := flowRead(func() (answer, error) {
		reads, why, err := a.index(s).stored(a.chain, addrs, day, strict)
		return answer{reads, why}, err
	})
	if err != nil || len(got.reads) != len(addrs) {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, addr := range addrs {
		k := flowAnswerOpeningKey{Addr: addr, Day: day.Unix(), Strict: strict}
		if r := got.reads[i]; r != nil {
			a.stored[k] = flowAnswerStored{data: encodeFlowAnswerHoldings(r.h, r.source)}
		} else {
			a.stored[k] = flowAnswerStored{none: got.why[i] == closingNoRow}
		}
	}
	return nil
}

// begin starts validator's trace: the openings its last trace asked for are
// read from today's stored balance rows, a day's wallets at once.
func (a *flowAnswers) begin(s *Server, validator string, workers int) {
	a.mu.Lock()
	a.asked, a.reused, a.read = map[flowAnswerOpeningKey]bool{}, map[string]int{}, map[string]int{}
	a.mu.Unlock()
	if a.off.Load() {
		return
	}
	type batch struct {
		day    int64
		strict bool
	}
	want := map[batch][]string{}
	root := flowValidatorRoot(validator)
	for _, src := range a.sources {
		if keys := src.openings[root]; len(keys) > 0 {
			a.mu.Lock()
			for _, k := range keys {
				if _, have := a.stored[k]; !have {
					want[batch{k.Day, k.Strict}] = append(want[batch{k.Day, k.Strict}], k.Addr)
				}
			}
			a.mu.Unlock()
			break
		}
	}
	sem := make(chan struct{}, max(1, workers))
	var wg sync.WaitGroup
	for b, addrs := range want {
		for len(addrs) > 0 {
			n := min(len(addrs), flowClosingBatch)
			part := addrs[:n]
			addrs = addrs[n:]
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				_ = a.readStored(s, time.Unix(b.day, 0).UTC(), b.strict, part)
			}()
		}
	}
	wg.Wait()
}

// end finishes validator's trace: what it read is sealed for the next run.
func (a *flowAnswers) end(validator string, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	line := fmt.Sprintf("commission answers: reused %s, read %s", flowAnswerCounts(a.reused), flowAnswerCounts(a.read))
	w := a.w
	a.w = nil
	if w == nil {
		a.logf("%s", line)
		return
	}
	if !ok || a.broken || a.off.Load() {
		w.discard()
		// Its blocks stay readable in this process, but the next segment
		// must hold them again.
		a.own = map[string]*flowAnswerRecord{}
		a.logf("%s, not saved", line)
		return
	}
	for k := range a.asked {
		w.openings = append(w.openings, k)
	}
	sort.Slice(w.openings, func(i, j int) bool {
		x, y := w.openings[i], w.openings[j]
		if x.Addr != y.Addr {
			return x.Addr < y.Addr
		}
		return x.Day < y.Day
	})
	a.seq++
	h := flowAnswerHeader{Schema: flowAnswerSchema, Build: a.st.tag.Build, Rules: a.st.tag.Rules, Chain: a.chain, From: a.from, AsOf: a.asOf, Run: a.st.run, Seq: a.seq, Marks: a.st.marks, Slashes: a.slashes, Validator: flowValidatorRoot(validator)}
	size := w.file.size.Load()
	if err := w.seal(h); err != nil {
		a.broken = true
		w.discard()
		a.logf("%s, nothing more is saved: %v", line, err)
		return
	}
	a.logf("%s, saved %d addresses in %d MiB", line, len(w.recs), size>>20)
}

func flowAnswerCounts(m map[string]int) string {
	if len(m) == 0 {
		return "nothing"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = fmt.Sprintf("%d %s", m[k], k)
	}
	return strings.Join(keys, ", ")
}

// relied is whether a trace made now may rest on an earlier run's answer,
// taken by it or by a trace before it in this process.
func (a *flowAnswers) relied() bool { return a.used.Load() && !a.off.Load() }

func (a *flowAnswers) failed() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mismatch
}

func (a *flowAnswers) evidence() *CommissionFlowAnswersEvidence {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := &CommissionFlowAnswersEvidence{Refused: append([]string(nil), a.refused...), Reused: map[string]int{}, Read: map[string]int{}}
	for _, src := range a.sources {
		e.Prior = append(e.Prior, src.h.AsOf.Format(time.DateOnly))
	}
	for k, v := range a.reused {
		e.Reused[k] = v
	}
	for k, v := range a.read {
		e.Read[k] = v
	}
	return e
}

// answerReceipts keeps the correction receipt of every wallet whose events
// came from a saved answer: the one a read of them keeps.
func (l *dbFlowLoader) answerReceipts(order []*flowWallet, end time.Time) error {
	j := l.s.sourceCorrectionReceipts
	if l.s.flowAnswers == nil || j == nil {
		return nil
	}
	have := map[string]bool{}
	for _, r := range j.receipts() {
		have[r.WalletSHA256+r.Start.String()] = true
	}
	var missing []*flowWallet
	for _, w := range order {
		if !have[privateSHA([]byte(w.Addr))+w.Since.UTC().String()] {
			missing = append(missing, w)
		}
	}
	return l.correctionReceipts(missing, end, func() {})
}

// flowAnswerSave stores traces that relied on an earlier run's answers only
// once the index is known not to have changed under this run. The check reads
// whole tables, so several traces share one.
type flowAnswerSave struct {
	a     *flowAnswers
	save  func(CommissionFlowRun, []CommissionFlow, CommissionFlowEvidence) error
	every time.Duration
	// reset clears what traces left in memory from answers now refused.
	reset func()

	mu    sync.Mutex
	since time.Time
	held  []flowAnswerHeld
	redo  []string
}

type flowAnswerHeld struct {
	run      CommissionFlowRun
	rows     []CommissionFlow
	evidence CommissionFlowEvidence
}

// flowAnswerCheckEvery is how long a finished trace may wait to be stored.
const flowAnswerCheckEvery = 20 * time.Minute

func (q *flowAnswerSave) store(run CommissionFlowRun, rows []CommissionFlow, evidence CommissionFlowEvidence) error {
	if err := q.a.failed(); err != nil {
		return err
	}
	if !q.a.relied() {
		return q.save(run, rows, evidence)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.held) == 0 {
		q.since = time.Now()
	}
	q.held = append(q.held, flowAnswerHeld{run, rows, evidence})
	return nil
}

func (q *flowAnswerSave) due() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.held) > 0 && time.Since(q.since) >= q.every
}

// flush stores the waiting traces, or, when the index changed, drops them to
// be traced again without any saved answer. It returns the validators whose
// traces could not be stored.
func (q *flowAnswerSave) flush() ([]string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.held) == 0 {
		return nil, nil
	}
	reason := "saved answers were already refused"
	if !q.a.off.Load() {
		var err error
		if reason, err = q.a.since(); err != nil {
			lost := q.held
			q.held = nil
			return flowHeldValidators(lost), fmt.Errorf("commission answers could not be checked, %d traces are not stored: %w", len(lost), err)
		}
	}
	held := q.held
	q.held = nil
	if reason != "" {
		q.a.off.Store(true)
		if q.reset != nil {
			q.reset()
		}
		q.a.logf("commission answers: %s: %d traces are made again from the index", reason, len(held))
		for _, h := range held {
			q.redo = append(q.redo, h.run.Validator)
		}
		return nil, nil
	}
	var failed []string
	var errs error
	for _, h := range held {
		if err := q.save(h.run, h.rows, h.evidence); err != nil {
			failed = append(failed, h.run.Validator)
			errs = errors.Join(errs, err)
		}
	}
	return failed, errs
}

func flowHeldValidators(held []flowAnswerHeld) []string {
	out := make([]string, 0, len(held))
	for _, h := range held {
		out = append(out, h.run.Validator)
	}
	return out
}
