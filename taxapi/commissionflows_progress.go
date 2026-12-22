package taxapi

import (
	"sync/atomic"
	"time"
)

// flowWaits is where a job's wall time went, summed over its traces. It is
// telemetry: nothing reads it back and it is never stored with a result.
type flowWaits struct {
	nanos  [flowWaitKinds]atomic.Int64
	counts [flowCountKinds]atomic.Int64
}

const (
	flowWaitOpening = iota
	flowWaitEvents
	flowWaitStop
	flowWaitClosing
	flowWaitLookAhead
	flowWaitReadAhead
	flowWaitKinds
)

const (
	flowCountReadAheadUsed = iota
	flowCountReadAheadInline
	flowCountReadAheadReleased
	// Closing reads answered from stored balance rows in batches, and
	// those left to the per-wallet read.
	flowCountClosingStored
	flowCountClosingPerWallet
	flowCountKinds
)

func (w *flowWaits) since(kind int, began time.Time) {
	if w != nil {
		w.nanos[kind].Add(int64(time.Since(began)))
	}
}

func (w *flowWaits) count(kind int) {
	if w != nil {
		w.counts[kind].Add(1)
	}
}

func (w *flowWaits) add(kind, n int) {
	if w != nil {
		w.counts[kind].Add(int64(n))
	}
}

func (w *flowWaits) ms(kind int) int64 {
	return w.nanos[kind].Load() / int64(time.Millisecond)
}

// commissionFlowWaits is the job's wall time by what it waited on, in
// milliseconds since the job began, with what became of reads made ahead.
// The first four are time the trace itself spent in each kind of read, so
// they add up to no more than the elapsed time; what is left of the elapsed
// time is applying events. read_ahead_wait_ms is the part of those reads
// spent waiting for a read already running ahead. archive_inline_ms is the
// part spent in archive requests, however they were answered;
// archive_send_ms sums every request sent, ahead ones included, so it can
// exceed the elapsed time.
type commissionFlowWaits struct {
	OpeningMs          int64 `json:"opening_ms"`
	EventsMs           int64 `json:"events_ms"`
	StopCheckMs        int64 `json:"stop_check_ms"`
	ClosingMs          int64 `json:"closing_ms"`
	LookAheadMs        int64 `json:"look_ahead_ms"`
	ReadAheadWaitMs    int64 `json:"read_ahead_wait_ms"`
	ReadAheadUsed      int64 `json:"read_ahead_used"`
	ReadAheadInline    int64 `json:"read_ahead_inline"`
	ReadAheadReleased  int64 `json:"read_ahead_released"`
	ClosingStored      int64 `json:"closing_stored"`
	ClosingPerWallet   int64 `json:"closing_per_wallet"`
	ArchiveInlineMs    int64 `json:"archive_inline_ms"`
	ArchiveSendMs      int64 `json:"archive_send_ms"`
	ArchivePaceMs      int64 `json:"archive_pace_ms"`
	ArchiveRetryMs     int64 `json:"archive_retry_ms"`
	ArchiveAheadSent   int64 `json:"archive_ahead_sent"`
	ArchiveAheadUsed   int64 `json:"archive_ahead_used"`
	ArchiveAheadFailed int64 `json:"archive_ahead_failed"`
	ArchiveAheadUnused int64 `json:"archive_ahead_unused"`
	ArchiveCacheHits   int64 `json:"archive_cache_hits"`
	ArchiveCacheWrites int64 `json:"archive_cache_writes"`
}

func (w *flowWaits) snapshot(a *flowArchive) *commissionFlowWaits {
	if w == nil {
		return nil
	}
	out := &commissionFlowWaits{
		OpeningMs: w.ms(flowWaitOpening), EventsMs: w.ms(flowWaitEvents), StopCheckMs: w.ms(flowWaitStop), ClosingMs: w.ms(flowWaitClosing),
		LookAheadMs: w.ms(flowWaitLookAhead), ReadAheadWaitMs: w.ms(flowWaitReadAhead),
		ReadAheadUsed: w.counts[flowCountReadAheadUsed].Load(), ReadAheadInline: w.counts[flowCountReadAheadInline].Load(), ReadAheadReleased: w.counts[flowCountReadAheadReleased].Load(),
		ClosingStored: w.counts[flowCountClosingStored].Load(), ClosingPerWallet: w.counts[flowCountClosingPerWallet].Load(),
	}
	if a != nil {
		ms := func(n *atomic.Int64) int64 { return n.Load() / int64(time.Millisecond) }
		s := &a.stats
		out.ArchiveInlineMs, out.ArchiveSendMs, out.ArchivePaceMs, out.ArchiveRetryMs = ms(&s.inlineNanos), ms(&s.sendNanos), ms(&s.paceNanos), ms(&s.retryNanos)
		out.ArchiveAheadSent, out.ArchiveAheadUsed, out.ArchiveAheadFailed, out.ArchiveAheadUnused = s.aheadSent.Load(), s.aheadUsed.Load(), s.aheadFailed.Load(), s.aheadDropped.Load()
		out.ArchiveCacheHits, out.ArchiveCacheWrites = s.diskHits.Load(), s.diskWrites.Load()
	}
	return out
}

// This is execution telemetry, never a financial acceptance receipt or a
// bound on the undiscovered graph. Telemetry never includes wallet identifiers.
type commissionFlowProgress struct {
	Version                     string `json:"version"`
	Build                       string `json:"build"`
	Validator                   string `json:"validator"`
	Phase                       string `json:"phase"`
	Sequence                    int    `json:"sequence"`
	ElapsedMilliseconds         int64  `json:"elapsed_ms"`
	AttemptedWallets            int    `json:"attempted_wallets"`
	LoadedWallets               int    `json:"loaded_wallets"`
	ClosingReadCompletedWallets int    `json:"closing_read_completed_wallets"`
	// Archive counters are job-cumulative, not attributed to one root. Minus one means unavailable.
	JobArchiveCallAttempts int64 `json:"job_archive_call_attempts"`
	JobHeaderCacheReuses   int64 `json:"job_header_cache_reuses"`
	// Requests sent again after a failure, and every failed attempt by cause
	// (timeout, status_<code>, decode, transport). Job-cumulative.
	JobArchiveCallRetries   int64            `json:"job_archive_call_retries"`
	JobArchiveFailureCauses map[string]int64 `json:"job_archive_failure_causes,omitempty"`
	PendingEvents           int              `json:"pending_events"`
	AppliedQueuedEvents     int              `json:"applied_queued_events"`
	// How far through [From, AsOf) the applied events have reached, by block
	// time; -1 before the first. Later months hold more wallets, so it runs
	// ahead of the work done.
	EventTimeFraction float64 `json:"event_time_fraction"`
	DiscoveryComplete bool    `json:"discovery_complete"`
	// -1 means unknown, including every phase before discovery completes.
	ClosingRemaining int `json:"closing_remaining"`
	// Where the job's wall time went so far; job-cumulative like the archive
	// counters.
	JobWaits *commissionFlowWaits `json:"job_waits,omitempty"`
}

func (t *flowTrace) reportProgress(phase, _ string, closingRemaining int) {
	if t.progress == nil {
		return
	}
	t.progressSequence++
	p := commissionFlowProgress{
		Validator: t.Validator, Phase: phase, Sequence: t.progressSequence,
		ElapsedMilliseconds: time.Since(t.started).Milliseconds(),
		AttemptedWallets:    len(t.attempted), LoadedWallets: len(t.order),
		ClosingReadCompletedWallets: t.closingReadCompletedWallets,
		PendingEvents:               t.queue.Len(), AppliedQueuedEvents: t.appliedQueuedEvents,
		DiscoveryComplete: t.discoveryComplete, ClosingRemaining: closingRemaining,
		EventTimeFraction: -1,
	}
	if span := t.AsOf.Sub(t.From); !t.frontier.IsZero() && span > 0 {
		p.EventTimeFraction = float64(t.frontier.Sub(t.From)) / float64(span)
	}
	t.progress(p)
}
