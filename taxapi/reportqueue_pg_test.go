package taxapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// queueServer is a second process on the harness's database: its own claim
// owner, slots and gate.
func (h *evidenceHarness) queueServer(builds int64, rows map[string]int64) *Server {
	s := &Server{db: h.db}
	s.SetReportBuilds(builds)
	s.reads.counts = map[string]historyRowCount{}
	for addr, n := range rows {
		s.reads.counts[addr] = historyRowCount{rows: n, at: time.Now()}
	}
	return s
}

func (h *evidenceHarness) job(key string) ReportJob {
	h.t.Helper()
	var job ReportJob
	require.NoError(h.t, h.db.Where("key = ?", key).First(&job).Error)
	return job
}

func (h *evidenceHarness) claims() int64 {
	h.t.Helper()
	var n int64
	require.NoError(h.t, h.db.Model(&ReportBuild{}).Count(&n).Error)
	return n
}

func (h *evidenceHarness) waitStatus(key, status string) ReportJob {
	h.t.Helper()
	require.Eventually(h.t, func() bool { return h.job(key).Status == status }, 20*time.Second, 10*time.Millisecond, "%s never became %s", key, status)
	return h.job(key)
}

func (h *evidenceHarness) alive(s *Server, key string) ReportJob {
	h.t.Helper()
	job := h.job(key)
	alive, err := s.reportBuildAlive(&job)
	require.NoError(h.t, err)
	require.True(h.t, alive, key)
	return job
}

func readyUpdates() map[string]any {
	return map[string]any{apiStatus: ReportJobReady, apiCSV: "built", apiError: ""}
}

func TestReportBuildsRunInOrderPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	s := h.queueServer(1, map[string]int64{"big": reportSmallRows + 1, "tiny": reportSmallRows})
	var mu sync.Mutex
	var order []string
	gates := map[string]chan struct{}{}
	start := func(key, wallet string) {
		gates[key] = make(chan struct{})
		gate := gates[key]
		require.NoError(t, s.startReportBuild(&ReportJob{Key: key, Chain: apiMainnet}, []string{wallet}, func() (map[string]any, error) {
			mu.Lock()
			order = append(order, key)
			mu.Unlock()
			<-gate
			return readyUpdates(), nil
		}))
	}
	keys := []string{t.Name() + "1", t.Name() + "2", t.Name() + "3", t.Name() + "4"}
	for i, key := range keys {
		start(key, "big")
		if i == 0 {
			require.Eventually(t, func() bool { return h.alive(s, key).BuildState == reportStateBuilding }, 10*time.Second, 5*time.Millisecond)
		} else {
			require.Eventually(t, func() bool { return s.reads.waiting.Load() == 0 }, time.Second, time.Millisecond)
			time.Sleep(20 * time.Millisecond)
		}
	}
	for i, key := range keys[1:] {
		job := h.alive(s, key)
		require.Equal(t, reportStateQueued, job.BuildState)
		require.Equal(t, i+1, job.QueueAhead)
	}

	// Starting a queued one again joins it instead of queueing it twice.
	require.NoError(t, s.startReportBuild(&ReportJob{Key: keys[1]}, []string{"big"}, nil))
	require.EqualValues(t, 4, h.claims())

	// A small report does not wait behind the large ones.
	small := t.Name() + "small"
	start(small, "tiny")
	close(gates[small])
	h.waitStatus(small, ReportJobReady)
	require.Equal(t, ReportJobPending, h.job(keys[0]).Status)

	for i, key := range keys {
		close(gates[key])
		require.Equal(t, "built", h.waitStatus(key, ReportJobReady).CSV)
		if i+1 < len(keys) {
			require.Eventually(t, func() bool { return h.alive(s, keys[i+1]).BuildState == reportStateBuilding }, 10*time.Second, 5*time.Millisecond)
		}
	}
	require.Equal(t, []string{keys[0], small, keys[1], keys[2], keys[3]}, order)
	require.Zero(t, h.claims())
}

// A stopping process finishes the build it can, gives back the ones it did
// not start, and the next process builds those on their next poll.
func TestReportBuildsHandedOverOnStopPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	rows := map[string]int64{"big": reportSmallRows + 1}
	old, next := h.queueServer(1, rows), h.queueServer(1, rows)
	finish := make(chan struct{})
	running, waiting := t.Name()+"running", t.Name()+"waiting"
	require.NoError(t, old.startReportBuild(&ReportJob{Key: running}, []string{"big"}, func() (map[string]any, error) {
		<-finish
		return readyUpdates(), nil
	}))
	require.Eventually(t, func() bool { return h.alive(old, running).BuildState == reportStateBuilding }, 10*time.Second, 5*time.Millisecond)
	require.NoError(t, old.startReportBuild(&ReportJob{Key: waiting}, []string{"big"}, func() (map[string]any, error) {
		return nil, fmt.Errorf("a released build must not run")
	}))
	time.AfterFunc(200*time.Millisecond, func() { close(finish) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	old.StopReportBuilds(ctx)
	require.Equal(t, ReportJobReady, h.job(running).Status)
	require.Equal(t, ReportJobPending, h.job(waiting).Status)

	job := h.job(waiting)
	alive, err := next.reportBuildAlive(&job)
	require.NoError(t, err)
	require.False(t, alive, "nobody builds it any more")

	// The stopping process starts nothing; the job waits for the next one.
	require.NoError(t, old.startReportBuild(&job, []string{"big"}, func() (map[string]any, error) { return nil, fmt.Errorf("must not run") }))
	require.Zero(t, h.claims())
	require.NoError(t, next.startReportBuild(&job, []string{"big"}, func() (map[string]any, error) { return readyUpdates(), nil }))
	h.waitStatus(waiting, ReportJobReady)
}

// A build that outlasts the stop is given back, and its late result does not
// overwrite the next process's.
func TestReportBuildLateResultDroppedPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	old, next := h.queueServer(1, map[string]int64{"big": 9999}), h.queueServer(1, map[string]int64{"big": 9999})
	finish := make(chan struct{})
	key := t.Name()
	require.NoError(t, old.startReportBuild(&ReportJob{Key: key}, []string{"big"}, func() (map[string]any, error) {
		<-finish
		return map[string]any{apiStatus: ReportJobReady, apiCSV: "late"}, nil
	}))
	require.Eventually(t, func() bool { return h.alive(old, key).BuildState == reportStateBuilding }, 10*time.Second, 5*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	old.StopReportBuilds(ctx)
	inFlight.Delete(key)
	require.NoError(t, next.startReportBuild(&ReportJob{Key: key}, []string{"big"}, func() (map[string]any, error) { return readyUpdates(), nil }))
	require.Equal(t, "built", h.waitStatus(key, ReportJobReady).CSV)
	close(finish)
	old.builds.running.Wait()
	require.Equal(t, "built", h.job(key).CSV)
}

// A job a killed process left pending is built again by the next poll, with
// every readiness and fingerprint check, and one that keeps killing its
// process is given up.
func TestReportJobLeftByAKillIsPickedUpPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	pricing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"usd":2,"found":true}`))
	}))
	defer pricing.Close()
	h.server = NewServer(h.db, NewOracle(pricing.URL, ""), NativeAsset{Denom: apiUatom, Decimals: 6, Symbol: "ATOM"})
	start, end := time.Time{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	poll := func(resync bool) *ReportJob {
		job, err := h.server.getOrStartReportJob(apiMainnet, h.addrs, start, end, "", "2026-01-01", apiSumm, resync, nil, nil)
		require.NoError(t, err)
		return job
	}
	key := poll(false).Key
	want := h.waitStatus(key, ReportJobReady)
	require.Eventually(t, func() bool { _, busy := inFlight.Load(key); return !busy }, 5*time.Second, time.Millisecond)

	kill := func(attempts int, heartbeat string) {
		h.exec(`UPDATE report_jobs SET status = 'pending', csv = '' WHERE key = ?`, key)
		h.exec(`DELETE FROM report_builds`)
		if heartbeat != "" {
			h.exec(`INSERT INTO report_builds (key, owner, large, attempts, queued_at, started_at, heartbeat_at) VALUES (?, 'gone', false, ?, now(), now(), now() - ?::interval)`, key, attempts, heartbeat)
		}
	}

	// Another process still building it is left to it.
	kill(0, "20 seconds")
	job := poll(false)
	require.Equal(t, ReportJobPending, job.Status)
	require.Equal(t, reportStateBuilding, job.BuildState)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, ReportJobPending, h.job(key).Status)

	// Its heartbeats stopped, or it is from before claims existed.
	for _, heartbeat := range []string{"2 minutes", ""} {
		kill(0, heartbeat)
		require.Equal(t, ReportJobPending, poll(false).Status)
		got := h.waitStatus(key, ReportJobReady)
		require.Equal(t, want.CSV, got.CSV)
		require.Equal(t, want.ReviewFingerprint, got.ReviewFingerprint)
		require.Equal(t, want.ReadinessJSON, got.ReadinessJSON)
		require.Eventually(t, func() bool { _, busy := inFlight.Load(key); return !busy }, 5*time.Second, time.Millisecond)
	}

	kill(reportMaxAttempts-1, "2 minutes")
	job = poll(false)
	require.Equal(t, ReportJobFailed, job.Status)
	require.Equal(t, reportGaveUp, job.Error)
	require.Equal(t, ReportJobFailed, poll(false).Status, "a build given up is not started by a poll")
	require.Equal(t, ReportJobPending, poll(true).Status, "the user may still ask again")
	h.waitStatus(key, ReportJobReady)
}

func TestReportSweepFailsOnlyLeftJobsPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	for key, age := range map[string]string{"left": "11 minutes", "fresh": "9 minutes", "built": "11 minutes", "stale": "11 minutes"} {
		h.exec(`INSERT INTO report_jobs (key, status, updated_at) VALUES (?, 'pending', now() - ?::interval)`, key, age)
	}
	h.exec(`INSERT INTO report_builds (key, owner, queued_at, heartbeat_at) VALUES ('built', 'a', now() - interval '11 minutes', now()), ('stale', 'b', now(), now() - interval '11 minutes')`)
	n, err := h.server.sweepReportJobs()
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	for key, status := range map[string]string{"left": ReportJobFailed, "stale": ReportJobFailed, "fresh": ReportJobPending, "built": ReportJobPending} {
		require.Equal(t, status, h.job(key).Status, key)
	}
	left := h.job("left")
	require.Equal(t, reportInterrupted, left.Error)
	require.True(t, reportJobInterrupted(&left), "the next request builds it again")
	require.EqualValues(t, 1, h.claims())
}

func TestReportBuildPanicAndHeartbeatPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	s := h.queueServer(1, map[string]int64{"big": 9999})
	require.NoError(t, s.startReportBuild(&ReportJob{Key: t.Name()}, []string{"big"}, func() (map[string]any, error) { panic("bad row") }))
	require.Equal(t, reportCrashed, h.waitStatus(t.Name(), ReportJobFailed).Error)

	finish := make(chan struct{})
	key := t.Name() + "slow"
	require.NoError(t, s.startReportBuild(&ReportJob{Key: key}, []string{"big"}, func() (map[string]any, error) { <-finish; return readyUpdates(), nil }))
	h.exec(`UPDATE report_builds SET heartbeat_at = now() - interval '1 hour'`)
	require.NoError(t, s.heartbeatReportBuilds())
	var age float64
	require.NoError(t, h.db.Raw(`SELECT extract(epoch FROM clock_timestamp() - heartbeat_at) FROM report_builds WHERE key = ?`, key).Row().Scan(&age))
	require.Less(t, age, 5.0)
	close(finish)
	h.waitStatus(key, ReportJobReady)
}
