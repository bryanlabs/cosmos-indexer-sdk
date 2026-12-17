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

// AppendDryRun is what a dry run of the next append found. Groups are keyed
// skipped, kept and named.
type AppendDryRun struct {
	Selected int
	Skipped  int
	Summary  string
	Groups   map[string]*AppendDryRunGroup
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
func (s *Server) DryRunBalanceAppend(chain, prefix string, node *ledgerNode, through time.Time, sample, workers int, seed int64, named []string, dir string, logf func(string, ...any)) (AppendDryRun, error) {
	var res AppendDryRun
	if sample < 0 {
		return res, fmt.Errorf("sample size %d is negative", sample)
	}
	s = s.dryRunReader()
	if err := os.Mkdir(dir, 0o700); err != nil {
		return res, err
	}
	sp, err := s.nextAppend(chain, through, logf)
	if err != nil || sp == nil {
		return res, err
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
	if why != "" {
		logf("balance days dry run: %s, so the append builds every address", why)
		return res, nil
	}
	res.Selected, res.Skipped, res.Summary = len(plan.wallets), len(plan.skipped), plan.summary()
	logf("balance days dry run: %s to %s rebuilds %d addresses: %s (planned in %s)", days[0].Format(apiDateLayout), days[len(days)-1].Format(apiDateLayout), len(plan.wallets), plan.summary(), time.Since(started).Round(time.Second))
	for name, list := range map[string][]string{"selected.txt": plan.wallets, "skipped.txt": plan.skipped} {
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

	f, err := os.OpenFile(filepath.Join(dir, "results.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return res, err
	}
	defer f.Close()
	res.Groups = map[string]*AppendDryRunGroup{"skipped": {}, "kept": {}, "named": {}}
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
				if r.Planned == "skipped" && (len(r.Rows) > 0 || r.Deferred > 0) {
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
	for _, name := range []string{"skipped", "kept", "named"} {
		g := res.Groups[name]
		logf("balance days dry run: %s: %d wallets, %d would store rows (%d rows), %d deferred, %d failed to rebuild; against rows stored in the new days: %d identical, %d differ, %d none stored",
			name, g.Wallets, g.WithRows, g.Rows, g.Deferred, g.Errors, g.Identical, g.Differs, g.NoStored)
	}
	if len(failed) > 0 {
		return res, fmt.Errorf("%d skipped stakers would store rows under the full rebuild", len(failed))
	}
	return res, nil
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
