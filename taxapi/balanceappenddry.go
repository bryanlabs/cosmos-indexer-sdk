package taxapi

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// AppendDryRunGroup counts what the full rebuild found for one group of the
// wallets a dry run checked.
type AppendDryRunGroup struct {
	Wallets   int
	WithRows  int
	Rows      int
	Deferred  int
	Errors    int
	Identical int
	Differs   int
	NoStored  int
}

// AppendDryRunPast replays the append of one day the build already covers:
// the plan the append of Day alone would make with the node TipBlocks blocks
// past the day's end, checked against the full rebuild and the rows stored
// for that day.
type AppendDryRunPast struct {
	Day       time.Time
	TipBlocks int64
}

// AppendDryRun is what a dry run of the next append found. Groups are keyed
// skipped, kept and named.
type AppendDryRun struct {
	Selected int
	Skipped  int
	Summary  string
	Groups   map[string]*AppendDryRunGroup
	Preview  *AppendDryRunPreview `json:",omitempty"`
}

// AppendDryRunPreview counts jobs, not unique wallets across groups. All
// slashed unbonders are jobs even when the per-group sample is zero.
type AppendDryRunPreview struct {
	Selected          int `json:"selected"`
	Skipped           int `json:"skipped"`
	SlashedUnbonding  int `json:"slashed_unbonding"`
	SlashedDelegating int `json:"slashed_delegating"`
	MissingSelected   int `json:"missing_selected"`
	WouldRunSkipped   int `json:"would_run_skipped"`
	WouldRunSelected  int `json:"would_run_selected"`
	WouldRunNamed     int `json:"would_run_named"`
	WouldRunSlashed   int `json:"would_run_slashed"`
	WouldRunTotal     int `json:"would_run_total"`
}

// previewAppendPlan is the terminal preview path. Its only reader enumerates
// the slash cohort; it has no wallet walker, scheduler or address-file writer.
func previewAppendPlan(res AppendDryRun, selected []string, sample, named int, dir string, cohort func(map[string]bool) ([]string, []string, int, error), logf func(string, ...any)) (AppendDryRun, error) {
	set := make(map[string]bool, len(selected))
	for _, a := range selected {
		set[a] = true
	}
	unb, dels, missing, err := cohort(set)
	if err != nil {
		return res, err
	}
	p := &AppendDryRunPreview{
		Selected: res.Selected, Skipped: res.Skipped,
		SlashedUnbonding: len(unb), SlashedDelegating: len(dels), MissingSelected: missing,
		WouldRunSkipped: min(sample, res.Skipped), WouldRunSelected: min(sample, res.Selected),
		WouldRunNamed: named, WouldRunSlashed: len(unb) + min(sample, len(dels)),
	}
	p.WouldRunTotal = p.WouldRunSkipped + p.WouldRunSelected + p.WouldRunNamed + p.WouldRunSlashed
	res.Preview = p
	if missing > 0 {
		return res, fmt.Errorf("%d stakers of a slashed validator are not selected", missing)
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return res, err
	}
	if err := writePrivate(filepath.Join(dir, "preview.json"), string(b)+"\n"); err != nil {
		return res, err
	}
	logf("balance days plan preview (no wallet work; archive planning is not capped): %s", b)
	return res, nil
}

// appendDryResult is one checked wallet, as written to results.jsonl.
type appendDryResult struct {
	Group    string       `json:"group"`
	Address  string       `json:"address"`
	Planned  string       `json:"planned"`
	Rows     []BalanceDay `json:"rows"`
	Deferred int64        `json:"deferred,omitempty"`
	Error    string       `json:"error,omitempty"`
	Stored   string       `json:"stored"`
}

// DryRunBalanceAppend plans the next append as AppendBalanceDays would and
// writes nothing to the database. For up to sample of the stakers the plan
// leaves on their stored rows, sample of the wallets it rebuilds, and every
// wallet in named, it runs the rebuild the append runs for a wallet
// (walletDayChange) and records what that would store, and how it compares
// with the rows already stored in the new days. A skipped staker the
// rebuild would store a row for, or would defer, is an error. The plan's
// lists and the results go to new private files in dir, which must not
// exist yet.
//
// With past, the day replayed is past.Day, and the stakers of every
// validator slashed from the start of that day to the tip are checked too:
// each must be selected, and every unbonding one and sample of the
// delegating ones are rebuilt (group slashed). A skipped staker whose
// rebuild differs from the rows stored for the day is an error then too.
func (s *Server) DryRunBalanceAppend(chain, prefix string, node *ledgerNode, through time.Time, past *AppendDryRunPast, sample, workers int, seed int64, named []string, dir string, logf func(string, ...any)) (AppendDryRun, error) {
	return s.dryRunBalanceAppend(chain, prefix, node, through, past, sample, workers, seed, named, dir, logf, false)
}

// PreviewBalanceAppend plans a pinned past-day diagnostic, verifies slash
// selection, and writes aggregate counts only. It never schedules wallet walks.
// This does not bound archive pagination or the work needed to plan the day.
func (s *Server) PreviewBalanceAppend(chain, prefix string, node *ledgerNode, past *AppendDryRunPast, sample int, named []string, dir string, logf func(string, ...any)) (AppendDryRun, error) {
	return s.dryRunBalanceAppend(chain, prefix, node, time.Time{}, past, sample, 0, 0, named, dir, logf, true)
}

func (s *Server) dryRunBalanceAppend(chain, prefix string, node *ledgerNode, through time.Time, past *AppendDryRunPast, sample, workers int, seed int64, named []string, dir string, logf func(string, ...any), preview bool) (AppendDryRun, error) {
	var res AppendDryRun
	if preview && (past == nil || past.Day.IsZero() || !past.Day.Before(time.Now().UTC().Truncate(24*time.Hour)) || past.TipBlocks <= 0) {
		return res, fmt.Errorf("plan preview requires a past day and positive tip blocks")
	}
	if sample < 0 {
		return res, fmt.Errorf("sample size %d is negative", sample)
	}
	s = s.dryRunReader()
	if err := os.Mkdir(dir, 0o700); err != nil {
		return res, err
	}
	var sp *appendSpan
	var err error
	if past != nil {
		s.appendStoredBefore = true
		sp, err = s.pastAppend(chain, *past)
	} else {
		sp, err = s.nextAppend(chain, through, logf)
	}
	if err != nil || sp == nil {
		return res, err
	}
	if past != nil {
		if err := s.pinTip(sp, node); err != nil {
			return res, err
		}
		if preview {
			logf("balance days plan preview: pinned at block %d", s.pinnedTip.Height)
		} else {
			logf("balance days dry run: every rebuild walks back from block %d", s.pinnedTip.Height)
		}
	}
	if sp.finish {
		logf("balance days dry run: a build is unfinished, the next run finishes it")
		return res, nil
	}
	days, ends := sp.days, sp.ends
	started := time.Now()
	plan, why, err := s.appendWallets(chain, prefix, sp.ids, node, sp.scan, sp.build, sp.lo, days, ends)
	if err != nil {
		return res, err
	}
	if why != "" && preview {
		return res, fmt.Errorf("plan preview cannot verify full-build fallback: %s", why)
	}
	if why != "" {
		logf("balance days dry run: %s, so the append builds every address", why)
		return res, nil
	}
	res.Selected, res.Skipped, res.Summary = len(plan.wallets), len(plan.skipped), plan.summary()
	logf("balance days dry run: %s to %s rebuilds %d addresses: %s (planned in %s)", days[0].Format(apiDateLayout), days[len(days)-1].Format(apiDateLayout), len(plan.wallets), plan.summary(), time.Since(started).Round(time.Second))
	if preview {
		return previewAppendPlan(res, plan.wallets, sample, len(named), dir, func(selected map[string]bool) ([]string, []string, int, error) {
			return s.slashedStakers(prefix, sp, node, selected)
		}, logf)
	}
	// skipped-32byte.txt is the skipped stakers that are 32-byte accounts, so
	// that a proof can name them with -days-append-dry-run-wallets.
	for name, list := range map[string][]string{"selected.txt": plan.wallets, "skipped.txt": plan.skipped, "skipped-32byte.txt": plan.skippedLong()} {
		if err := writePrivate(filepath.Join(dir, name), strings.Join(list, "\n")+"\n"); err != nil {
			return res, err
		}
	}
	if err := writePrivate(filepath.Join(dir, "plan.txt"), plan.summary()+"\n"); err != nil {
		return res, err
	}

	selected := make(map[string]bool, len(plan.wallets))
	for _, a := range plan.wallets {
		selected[a] = true
	}
	skippedSet := make(map[string]bool, len(plan.skipped))
	for _, a := range plan.skipped {
		skippedSet[a] = true
	}
	rng := rand.New(rand.NewSource(seed))
	pick := func(list []string) []string {
		idx := rng.Perm(len(list))
		out := make([]string, 0, min(sample, len(list)))
		for _, i := range idx[:min(sample, len(list))] {
			out = append(out, list[i])
		}
		sort.Strings(out)
		return out
	}
	type job struct{ group, addr string }
	var jobs []job
	for _, a := range pick(plan.skipped) {
		jobs = append(jobs, job{"skipped", a})
	}
	for _, a := range pick(plan.wallets) {
		jobs = append(jobs, job{"kept", a})
	}
	for _, a := range named {
		jobs = append(jobs, job{"named", a})
	}
	res.Groups = map[string]*AppendDryRunGroup{"skipped": {}, "kept": {}, "named": {}, "slashed": {}}
	if past != nil {
		unb, dels, missing, err := s.slashedStakers(prefix, sp, node, selected)
		if err != nil {
			return res, err
		}
		logf("balance days dry run: stakers of validators slashed from the start of the day to the tip: %d delegating, %d unbonding, %d not selected", len(dels), len(unb), missing)
		if missing > 0 {
			return res, fmt.Errorf("%d stakers of a slashed validator are not selected", missing)
		}
		for _, a := range append(unb, pick(dels)...) {
			jobs = append(jobs, job{"slashed", a})
		}
	}

	f, err := os.OpenFile(filepath.Join(dir, "results.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return res, err
	}
	defer f.Close()
	var mu sync.Mutex
	enc := json.NewEncoder(f)
	var failed []string
	var writeErr error
	work := make(chan job)
	var wg sync.WaitGroup
	done := 0
	for w := 0; w < max(workers, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range work {
				r := appendDryResult{Group: j.group, Address: j.addr, Planned: "not selected"}
				switch {
				case selected[j.addr]:
					r.Planned = "rebuilt"
				case skippedSet[j.addr]:
					r.Planned = "skipped"
				}
				rows, deferRows, err := s.walletDayChange(chain, sp.ids, node, j.addr, days, ends)
				if err != nil {
					r.Error = err.Error()
				}
				r.Rows, r.Deferred = rows, deferRows
				if err == nil && deferRows == 0 {
					r.Stored, err = s.compareStoredDays(chain, j.addr, days, rows)
					if err != nil {
						r.Error = err.Error()
					}
				}
				mu.Lock()
				g := res.Groups[j.group]
				g.Wallets++
				switch {
				case r.Error != "":
					g.Errors++
				case r.Deferred > 0:
					g.Deferred++
				default:
					if len(r.Rows) > 0 {
						g.WithRows++
						g.Rows += len(r.Rows)
					}
					switch r.Stored {
					case "identical":
						g.Identical++
					case "differs":
						g.Differs++
					default:
						g.NoStored++
					}
				}
				if r.Planned == "skipped" && (len(r.Rows) > 0 || r.Deferred > 0 || r.Stored == "differs") {
					failed = append(failed, j.addr)
				}
				if err := enc.Encode(r); err != nil && writeErr == nil {
					writeErr = err
				}
				if done++; done%100 == 0 {
					logf("balance days dry run: %d of %d wallets rebuilt", done, len(jobs))
				}
				mu.Unlock()
			}
		}()
	}
	for _, j := range jobs {
		work <- j
	}
	close(work)
	wg.Wait()
	if writeErr != nil {
		return res, writeErr
	}
	for _, name := range []string{"skipped", "kept", "named", "slashed"} {
		g := res.Groups[name]
		logf("balance days dry run: %s: %d wallets, %d would store rows (%d rows), %d deferred, %d failed to rebuild; against rows stored in the new days: %d identical, %d differ, %d none stored",
			name, g.Wallets, g.WithRows, g.Rows, g.Deferred, g.Errors, g.Identical, g.Differs, g.NoStored)
	}
	if len(failed) > 0 {
		return res, fmt.Errorf("%d skipped stakers would store rows under the full rebuild", len(failed))
	}
	return res, nil
}

// pastAppend is the span the append of day alone covers, with the build
// taken as ending the day before and the ledger scan, so the tip, cut at
// tipBlocks past the day's end. Every later read through s takes that cut
// scan, the wallet rebuilds included, so the replay sees nothing past it.
func (s *Server) pastAppend(chain string, p AppendDryRunPast) (*appendSpan, error) {
	if p.TipBlocks <= 0 {
		return nil, fmt.Errorf("the tip must be after the end of the day, not %d blocks", p.TipBlocks)
	}
	var build BalanceBuild
	if err := buildFields(s.db).Where("chain = ?", chain).Limit(1).Find(&build).Error; err != nil {
		return nil, err
	}
	day := p.Day.UTC().Truncate(24 * time.Hour)
	if build.ToDay == nil || build.FromDay == nil || day.After(*build.ToDay) || !day.After(*build.FromDay) {
		return nil, fmt.Errorf("%s is not a day after the first of the built span", day.Format(apiDateLayout))
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return nil, err
	}
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return nil, err
	}
	prev := day.AddDate(0, 0, -1)
	last, err := s.dayEndBlock(ids, prev)
	if err != nil {
		return nil, fmt.Errorf("end of %s: %w", prev.Format(apiDateLayout), err)
	}
	end, err := s.dayEndBlock(ids, day)
	if err != nil {
		return nil, fmt.Errorf("end of %s: %w", day.Format(apiDateLayout), err)
	}
	var recorded int64
	if err := s.db.Model(&ValidatorRateSample{}).Where("chain = ? AND height = ?", chain, end.Height).Count(&recorded).Error; err != nil {
		return nil, err
	}
	if recorded == 0 {
		return nil, fmt.Errorf("validator rates at the end of %s are not recorded", day.Format(apiDateLayout))
	}
	if missing, err := s.windowIndexed(ids, last.Height, end.Height); err != nil {
		return nil, err
	} else if missing > 0 {
		return nil, fmt.Errorf("%d blocks of %s are not indexed", missing, day.Format(apiDateLayout))
	}
	if cut := end.Height + p.TipBlocks; scan.FeeGrantsTo > cut {
		scan.FeeGrantsTo = cut
	}
	build.ToDay, build.AppendingTo = &prev, nil
	pinned := scan
	s.pinnedScan = &pinned
	return &appendSpan{build: build, ids: ids, scan: scan, days: []time.Time{day}, ends: []heightTime{end}, lo: last.Height}, nil
}

// pinTip resolves the tip of a replayed day's capped scan once, so every
// rebuild through s walks back from that block, and one that cannot, because
// the node no longer answers at it, fails instead of taking another.
func (s *Server) pinTip(sp *appendSpan, node *ledgerNode) error {
	tip, err := s.ledgerTip(sp.ids, node, sp.scan.FeeGrantsTo)
	if err != nil {
		return err
	}
	s.pinnedTip = &tip
	return nil
}

// slashedStakers is the unbonding and the delegating accounts, at the tip
// the plan read, of every validator slashed after the end of the day before
// sp's days, up to that tip, and how many of them selected leaves out.
func (s *Server) slashedStakers(prefix string, sp *appendSpan, node *ledgerNode, selected map[string]bool) (unbonding, delegating []string, missing int, err error) {
	tip, err := s.ledgerTip(sp.ids, node, sp.scan.FeeGrantsTo)
	if err != nil {
		return nil, nil, 0, err
	}
	slashes, err := s.ledgerSlashes(sp.ids, sp.lo, tip.Height, node, tip.Height, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	vals := map[string]bool{}
	for _, sl := range slashes {
		vals[sl.Validator] = true
	}
	return slashedStakerLists(prefix, vals, func(v string) ([]stakerShares, []string, error) {
		ds, unb, err := node.stakers(v, tip.Height)
		if err != nil {
			return nil, nil, fmt.Errorf("stakers of %s at height %d: %w", v, tip.Height, err)
		}
		return ds, unb, nil
	}, selected)
}

// slashedStakerLists is the unbonding and the delegating accounts of vals,
// as read gives them, each once, and how many of them selected leaves out. A
// wallet unbonding from any of vals is listed as unbonding, whatever it
// delegates to, since every unbonding one is rebuilt.
func slashedStakerLists(prefix string, vals map[string]bool, read func(v string) ([]stakerShares, []string, error), selected map[string]bool) (unbonding, delegating []string, missing int, err error) {
	seen := map[string]bool{}
	note := func(addr string, list *[]string) {
		acct, ok := accountOf(prefix, addr)
		if !ok || seen[acct] {
			return
		}
		seen[acct] = true
		*list = append(*list, acct)
		if !selected[acct] {
			missing++
		}
	}
	vs := make([]string, 0, len(vals))
	for v := range vals {
		vs = append(vs, v)
	}
	sort.Strings(vs)
	var dels []string
	for _, v := range vs {
		ds, unb, err := read(v)
		if err != nil {
			return nil, nil, 0, err
		}
		for _, a := range unb {
			note(a, &unbonding)
		}
		for _, d := range ds {
			dels = append(dels, d.addr)
		}
	}
	for _, a := range dels {
		note(a, &delegating)
	}
	sort.Strings(unbonding)
	sort.Strings(delegating)
	return unbonding, delegating, missing, nil
}

// dryRunReader is the server a dry run plans and rebuilds through: the
// rebuild workers' reader, which records nothing, such as a failed
// transaction's fee outcome read from the node, whatever connection it has.
func (s *Server) dryRunReader() *Server { return s.balanceReader() }

// compareStoredDays compares rows, what a rebuild would store for addr over
// days, with the rows stored there now, ignoring the anchor each was walked
// from: "identical", "differs", or "none" when nothing is stored there.
func (s *Server) compareStoredDays(chain, addr string, days []time.Time, rows []BalanceDay) (string, error) {
	var stored []BalanceDay
	if err := s.db.Where("chain = ? AND address = ? AND day BETWEEN ? AND ?", chain, addr, days[0].Format(apiDateLayout), days[len(days)-1].Format(apiDateLayout)).Order("day").Find(&stored).Error; err != nil {
		return "", err
	}
	if len(stored) == 0 {
		if len(rows) == 0 {
			return "identical", nil
		}
		return "none", nil
	}
	if len(stored) != len(rows) {
		return "differs", nil
	}
	for i := range rows {
		a, b := rows[i], stored[i]
		if !a.Day.Equal(b.Day) || a.Height != b.Height || a.Status != b.Status || a.Reason != b.Reason || !sameJSON(a.Holdings, b.Holdings) {
			return "differs", nil
		}
	}
	return "identical", nil
}

func writePrivate(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
