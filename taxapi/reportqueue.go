package taxapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ReportBuild is the claim one process holds on a pending report job: who
// builds it, since when, and that the builder is still alive. A pending job
// with no live claim was left by a process that stopped, and the next poll of
// it starts it again.
type ReportBuild struct {
	Key   string `gorm:"primaryKey"`
	Owner string
	// Large builds wait in order for a build slot; the others have their own.
	Large bool
	// Attempts counts the times this build was started and its process
	// stopped without finishing or releasing it.
	Attempts    int
	QueuedAt    time.Time
	StartedAt   *time.Time
	HeartbeatAt time.Time
}

const (
	// reportSmallRows is the largest wallet history, in event and fee rows,
	// that never waits behind a large one.
	reportSmallRows = 5000
	// DefaultReportBuilds is how many large reports build at once.
	DefaultReportBuilds = 2
	// reportSmallBuilds is how many small reports build at once.
	reportSmallBuilds = 4

	reportHeartbeatEvery = 10 * time.Second
	// reportClaimStale is how long a claim outlives its last heartbeat.
	reportClaimStale = 60 * time.Second
	// reportOrphanAge is how long a pending job nobody polls and nobody
	// builds stays pending before it is failed.
	reportOrphanAge   = 10 * time.Minute
	reportSweepEvery  = 2 * time.Minute
	reportMaxAttempts = 3

	reportStateQueued   = "queued"
	reportStateBuilding = "building"

	// reportInterrupted is the error of a build that a restart stopped. A job
	// failed with it starts again on the next request, unlike other failures.
	reportInterrupted = "The report build was interrupted by a restart of the tax service. Run the report again."
	// reportGaveUp is the error of a build whose process stopped under it
	// reportMaxAttempts times.
	reportGaveUp = "This report could not be finished after several tries. Choose a shorter period, or try again later."
	// reportCrashed is the error of a build that panicked.
	reportCrashed = "The report could not be built because of an internal error. Please try again later."
)

// errBuildLost is a finished build whose claim another process took over; its
// result is dropped, as the new holder writes its own.
var errBuildLost = errors.New("report build claim lost")

// reportBuilds is a process's report build queue. Its zero value is ready to
// use.
type reportBuilds struct {
	once  sync.Once
	owner string
	limit int64
	large *semaphore.Weighted
	small *semaphore.Weighted
	// waiting ends when the process stops, which releases every build that
	// has not started.
	waiting  context.Context
	stopWait context.CancelFunc

	mu       sync.Mutex
	stopping bool
	keys     map[string]struct{}
	running  sync.WaitGroup
}

func (b *reportBuilds) init() {
	b.once.Do(func() {
		id := make([]byte, 12)
		_, _ = rand.Read(id)
		b.owner = hex.EncodeToString(id)
		if b.limit <= 0 {
			b.limit = DefaultReportBuilds
		}
		b.large = semaphore.NewWeighted(b.limit)
		b.small = semaphore.NewWeighted(reportSmallBuilds)
		b.waiting, b.stopWait = context.WithCancel(context.Background())
		b.keys = map[string]struct{}{}
	})
}

// SetReportBuilds sets how many large reports build at once. It must be
// called before the server serves; zero or less keeps DefaultReportBuilds.
func (s *Server) SetReportBuilds(n int64) { s.builds.limit = n }

// enter registers a build of this process, or says that the process is
// stopping and starts no more.
func (b *reportBuilds) enter(key string) bool {
	b.init()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopping {
		return false
	}
	b.keys[key] = struct{}{}
	b.running.Add(1)
	return true
}

func (b *reportBuilds) leave(key string) {
	b.mu.Lock()
	delete(b.keys, key)
	b.mu.Unlock()
	b.running.Done()
}

func (b *reportBuilds) held() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	keys := make([]string, 0, len(b.keys))
	for k := range b.keys {
		keys = append(keys, k)
	}
	return keys
}

// claimReportBuildSQL takes the claim on a key when nobody holds it or its
// holder stopped sending heartbeats. It returns no row when it is held. All
// times are the database's, so the clocks of two pods never matter.
const claimReportBuildSQL = `INSERT INTO report_builds (key, owner, large, attempts, queued_at, heartbeat_at)
VALUES (?, ?, ?, 0, clock_timestamp(), clock_timestamp())
ON CONFLICT (key) DO UPDATE SET owner = EXCLUDED.owner, large = EXCLUDED.large,
 attempts = report_builds.attempts + CASE WHEN report_builds.started_at IS NULL THEN 0 ELSE 1 END,
 queued_at = EXCLUDED.queued_at, started_at = NULL, heartbeat_at = EXCLUDED.heartbeat_at
WHERE report_builds.heartbeat_at < clock_timestamp() - make_interval(secs => ?)
RETURNING attempts`

// claimReportBuild marks the job pending and takes the claim on it, in one
// transaction. It is false when another build of the key is alive, and when
// the build was given up, which leaves the job failed.
func (s *Server) claimReportBuild(job *ReportJob, large bool) (bool, error) {
	s.builds.init()
	claimed := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var attempts []int
		if err := tx.Raw(claimReportBuildSQL, job.Key, s.builds.owner, large, reportClaimStale.Seconds()).Scan(&attempts).Error; err != nil {
			return err
		}
		job.Status, job.Error = ReportJobPending, ""
		if len(attempts) == 0 {
			return nil
		}
		if attempts[0] >= reportMaxAttempts {
			job.Status, job.Error = ReportJobFailed, reportGaveUp
			if err := tx.Delete(&ReportBuild{}, "key = ?", job.Key).Error; err != nil {
				return err
			}
		}
		claimed = job.Status == ReportJobPending
		return upsertReportJob(tx, job)
	})
	if err != nil {
		return false, err
	}
	if job.Status == ReportJobFailed {
		reportBuildResult(reportResultFailed)
		log.Printf("report build given up: its process stopped %d times while building it", reportMaxAttempts)
	}
	return claimed, nil
}

func upsertReportJob(tx *gorm.DB, job *ReportJob) error {
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{apiStatus, apiError, apiChain, apiAddresses, apiFormat, "updated_at"}),
	}).Create(job).Error
}

// startReportBuild queues one build of a job this process has not already in
// flight. The job then reads as pending wherever the build runs.
func (s *Server) startReportBuild(job *ReportJob, addresses []string, build func() (map[string]any, error)) error {
	key := job.Key
	job.Status, job.Error = ReportJobPending, ""
	if _, already := inFlight.LoadOrStore(key, struct{}{}); already {
		return nil
	}
	if !s.builds.enter(key) {
		// This process is stopping: leave the job for the next one.
		inFlight.Delete(key)
		return upsertReportJob(s.db, job)
	}
	started := false
	defer func() {
		if !started {
			s.builds.leave(key)
			inFlight.Delete(key)
		}
	}()
	rows, err := s.historyRows(addresses)
	if err != nil {
		return err
	}
	large := rows > reportSmallRows
	claimed, err := s.claimReportBuild(job, large)
	if err != nil || !claimed {
		return err
	}
	started = true
	go func() {
		defer inFlight.Delete(key)
		defer s.builds.leave(key)
		s.runReportBuild(key, rows, large, build)
	}()
	return nil
}

// runReportBuild waits for a build slot and for room among the heavy reads,
// builds, and stores the result.
func (s *Server) runReportBuild(key string, rows int64, large bool, build func() (map[string]any, error)) {
	b := &s.builds
	slots := b.small
	if large {
		slots = b.large
	}
	if slots.Acquire(b.waiting, 1) != nil {
		s.releaseReportBuild(key)
		return
	}
	defer slots.Release(1)
	leave, err := s.reads.enter(b.waiting, rows)
	if err != nil {
		s.releaseReportBuild(key)
		return
	}
	defer leave()
	if err := s.db.Exec(`UPDATE report_builds SET started_at = clock_timestamp() WHERE key = ? AND owner = ?`, key, b.owner).Error; err != nil {
		log.Printf("report build start not recorded: %v", err)
	}
	reportBuildsRunning.Add(1)
	defer reportBuildsRunning.Add(-1)
	began := time.Now()
	updates, err := runBuild(build)
	result := reportResultReady
	if err != nil {
		result = reportFailureResult(err)
		updates = map[string]any{apiStatus: ReportJobFailed, apiError: err.Error(), apiCSV: ""}
	}
	if err := s.finishReportBuild(key, updates); err != nil {
		if errors.Is(err, errBuildLost) {
			result = reportResultInterrupted
		} else {
			// The claim goes stale and the next poll builds it again.
			result = reportResultFailed
			log.Printf("report build result not stored: %v", err)
		}
	}
	reportBuildResult(result)
	if result == reportResultFailed && err != nil {
		log.Printf("report build failed after %s: %v", time.Since(began).Round(time.Millisecond), err)
	}
}

// runBuild runs a build and turns a panic in it into its error, so one bad
// report never stops the reports of everyone else.
func runBuild(build func() (map[string]any, error)) (updates map[string]any, err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("report build panic: %v\n%s", p, debug.Stack())
			updates, err = nil, errors.New(reportCrashed)
		}
	}()
	return build()
}

// finishReportBuild stores a build's result and drops its claim, only while
// this process still holds the claim.
func (s *Server) finishReportBuild(key string, updates map[string]any) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		dropped := tx.Delete(&ReportBuild{}, "key = ? AND owner = ?", key, s.builds.owner)
		if dropped.Error != nil {
			return dropped.Error
		}
		if dropped.RowsAffected == 0 {
			return errBuildLost
		}
		return tx.Model(&ReportJob{}).Where(apiKey, key).Updates(updates).Error
	})
}

// releaseReportBuild gives a build back that did not start. Its job stays
// pending and the next poll, on another process, starts it.
func (s *Server) releaseReportBuild(key string) {
	reportBuildResult(reportResultInterrupted)
	if err := s.db.Delete(&ReportBuild{}, "key = ? AND owner = ?", key, s.builds.owner).Error; err != nil {
		log.Printf("report build not released: %v", err)
	}
}

// reportBuildAlive says whether a pending job is being built, and sets its
// place in the queue. A large build waits behind every large build queued
// before it, running ones included.
func (s *Server) reportBuildAlive(job *ReportJob) (bool, error) {
	var build struct {
		Large   bool
		Started bool
		Ahead   int
	}
	found := s.db.Raw(`SELECT b.large, b.started_at IS NOT NULL AS started,
 (SELECT count(*) FROM report_builds a WHERE a.large = b.large AND a.key <> b.key AND a.queued_at < b.queued_at
   AND a.heartbeat_at >= clock_timestamp() - make_interval(secs => ?)) AS ahead
FROM report_builds b WHERE b.key = ? AND b.heartbeat_at >= clock_timestamp() - make_interval(secs => ?)`,
		reportClaimStale.Seconds(), job.Key, reportClaimStale.Seconds()).Scan(&build)
	if found.Error != nil {
		return false, found.Error
	}
	if found.RowsAffected == 0 {
		// A build of this process whose heartbeats could not be written.
		_, mine := inFlight.Load(job.Key)
		return mine, nil
	}
	job.BuildState = reportStateBuilding
	if !build.Started {
		job.BuildState, job.QueueAhead = reportStateQueued, build.Ahead
	}
	return true, nil
}

// reportJobInterrupted says that a job was left by a process that stopped:
// pending with no live build, which the caller has checked, or failed by the
// sweep.
func reportJobInterrupted(job *ReportJob) bool {
	return job.Status == ReportJobPending || job.Status == ReportJobFailed && job.Error == reportInterrupted
}

// StartReportBuilds keeps this process's build claims alive and fails the
// pending jobs a stopped process left that nobody polls.
func (s *Server) StartReportBuilds(logf func(string, ...any)) {
	s.builds.init()
	go func() {
		heartbeat := time.NewTicker(reportHeartbeatEvery)
		sweep := time.NewTicker(reportSweepEvery)
		defer heartbeat.Stop()
		defer sweep.Stop()
		for {
			select {
			case <-heartbeat.C:
				if err := s.heartbeatReportBuilds(); err != nil {
					logf("report build heartbeat: %v", err)
				}
			case <-sweep.C:
				if n, err := s.sweepReportJobs(); err != nil {
					logf("report build sweep: %v", err)
				} else if n > 0 {
					logf("report build sweep: %d interrupted reports failed", n)
				}
			}
		}
	}()
}

func (s *Server) heartbeatReportBuilds() error {
	keys := s.builds.held()
	if len(keys) == 0 {
		return nil
	}
	return s.db.Exec(`UPDATE report_builds SET heartbeat_at = clock_timestamp() WHERE owner = ? AND key IN ?`, s.builds.owner, keys).Error
}

// sweepReportJobs fails every job left pending for reportOrphanAge with no
// live build, and drops the claims it held.
func (s *Server) sweepReportJobs() (int64, error) {
	var failed int64
	err := s.db.Transaction(func(tx *gorm.DB) error {
		swept := tx.Exec(`UPDATE report_jobs j SET status = ?, error = ?, updated_at = clock_timestamp()
WHERE j.status = ? AND j.updated_at < clock_timestamp() - make_interval(secs => ?)
 AND NOT EXISTS (SELECT 1 FROM report_builds b WHERE b.key = j.key AND b.heartbeat_at >= clock_timestamp() - make_interval(secs => ?))`,
			ReportJobFailed, reportInterrupted, ReportJobPending, reportOrphanAge.Seconds(), reportClaimStale.Seconds())
		if swept.Error != nil {
			return swept.Error
		}
		failed = swept.RowsAffected
		return tx.Exec(`DELETE FROM report_builds WHERE heartbeat_at < clock_timestamp() - make_interval(secs => ?)`, reportOrphanAge.Seconds()).Error
	})
	if err == nil {
		reportBuildCounts[reportResultInterrupted].Add(failed)
	}
	return failed, err
}

// StopReportBuilds starts no more builds, gives the waiting ones back to the
// next process and waits for the running ones until ctx ends. One still
// running then is given back too, and its result is dropped.
func (s *Server) StopReportBuilds(ctx context.Context) {
	b := &s.builds
	b.init()
	b.mu.Lock()
	b.stopping = true
	b.mu.Unlock()
	b.stopWait()
	done := make(chan struct{})
	go func() {
		b.running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	if err := s.db.Delete(&ReportBuild{}, "owner = ?", b.owner).Error; err != nil {
		log.Printf("report builds not released: %v", err)
	}
}

const (
	reportResultReady       = "ready"
	reportResultRefused     = "refused"
	reportResultFailed      = "failed"
	reportResultInterrupted = "interrupted"
)

var reportBuildResults = []string{reportResultReady, reportResultRefused, reportResultFailed, reportResultInterrupted}

var reportBuildCounts = func() map[string]*atomic.Int64 {
	counts := map[string]*atomic.Int64{}
	for _, r := range reportBuildResults {
		counts[r] = new(atomic.Int64)
	}
	return counts
}()

var reportBuildsRunning atomic.Int64

func reportBuildResult(result string) { reportBuildCounts[result].Add(1) }

// reportFailureResult separates a report the service refuses for a reason the
// user can act on from one that broke.
func reportFailureResult(err error) string {
	var required assetReviewRequired
	var invalid assetReviewInputError
	var readiness reportReadinessRequired
	var tooLarge reportTooLarge
	if errors.As(err, &required) || errors.As(err, &invalid) || errors.As(err, &readiness) || errors.As(err, &tooLarge) ||
		errors.Is(err, errAwaitingCorrection) || errors.Is(err, errReportHistoryChanged) {
		return reportResultRefused
	}
	return reportResultFailed
}

// writeReportMetrics writes the report build and heavy read metrics in the
// Prometheus text format.
func (s *Server) writeReportMetrics(w io.Writer) {
	fmt.Fprintln(w, "# HELP tax_report_builds_total Report builds ended, by result. refused is a report the user has to act on; interrupted is a build given back or left by a restart.")
	fmt.Fprintln(w, "# TYPE tax_report_builds_total counter")
	for _, r := range reportBuildResults {
		fmt.Fprintf(w, "tax_report_builds_total{result=%q} %d\n", r, reportBuildCounts[r].Load())
	}
	s.builds.init()
	running := reportBuildsRunning.Load()
	writeGauge(w, "tax_report_builds_running", "Report builds running in this process.", running)
	writeGauge(w, "tax_report_builds_waiting", "Report builds waiting for their turn in this process.", max(int64(len(s.builds.held()))-running, 0))
	s.reads.write(w)
}

func writeGauge(w io.Writer, name, help string, v int64) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, v)
}

// historyRows is about how many event and fee rows the wallets have over all
// time, each wallet counted up to the most one report may hold. It decides
// only what waits for what, never what a report contains, so a count is kept
// for historyRowsFor.
func (s *Server) historyRows(addresses []string) (int64, error) {
	var total int64
	for _, addr := range addresses {
		n, err := s.reads.rowsOf(strings.TrimSpace(addr), s.countHistoryRows)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

const historyRowsSQL = `SELECT (SELECT count(*) FROM (SELECT 1 FROM taxable_events WHERE from_addr = @addr LIMIT @most) sent)
 + (SELECT count(*) FROM (SELECT 1 FROM taxable_events WHERE to_addr = @addr LIMIT @most) received)
 + (SELECT count(*) FROM (SELECT 1 FROM fees WHERE payer_address_id = (SELECT id FROM addresses WHERE address = @addr) LIMIT @most) paid)`

func (s *Server) countHistoryRows(addr string) (int64, error) {
	var n int64
	err := s.db.Raw(historyRowsSQL, map[string]any{"addr": addr, "most": s.reads.budget() + 1}).Scan(&n).Error
	return n, err
}
