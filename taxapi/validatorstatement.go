package taxapi

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// ValidatorStatementMonth is one month of a validator operator's statement:
// what the operator earned in commission and what its delegators withdrew
// in rewards through it, with the number of distinct delegators paid.
//
// PriceMissingDays counts calendar days in the month with at least one reward
// or commission row that had no reference price; PriceMissingEvents counts the
// rows. Both are zero when every row was priced. Incomplete marks a month the
// methodology replay has not finished rewriting yet.
type ValidatorStatementMonth struct {
	Month               string          `json:"month"`
	Symbol              string          `json:"symbol"`
	CommissionAmount    decimal.Decimal `json:"commission_amount"`
	CommissionUSD       decimal.Decimal `json:"commission_usd"`
	DelegatorRewards    decimal.Decimal `json:"delegator_rewards_amount"`
	DelegatorRewardsUSD decimal.Decimal `json:"delegator_rewards_usd"`
	RewardEvents        int64           `json:"reward_events"`
	UniqueDelegators    int64           `json:"unique_delegators"`
	PriceMissingDays    int             `json:"price_missing_days"`
	PriceMissingEvents  int64           `json:"price_missing_events"`
	Incomplete          bool            `json:"incomplete"`
	commissionFX        decimal.Decimal
	rewardsFX           decimal.Decimal
}

type validatorDayAgg struct {
	Day      time.Time
	Category string
	Denom    string
	Amount   string
	Events   int64
}

// statementAggregates is everything a statement reads from taxable_events:
// the per-day sums, the distinct reward recipients per month, and the
// distinct reward recipients over the whole period.
type statementAggregates struct {
	Days              []validatorDayAgg
	DelegatorsByMonth map[string]int64
	Delegators        int64
}

const (
	// Rows a statement reads from taxable_events come off the table heap,
	// because no index holds the amount or the recipient. Reads spread over
	// all of history measured 5.7 to 5.9 microseconds a row on production
	// (9.6 million rows in 54 seconds, 11.9 million in 70), so the time
	// limit is reached near 14 million rows, about 12 million as the
	// planner estimates them. Above this estimate the request is refused at
	// once instead of scanning until the limit. Months the statement
	// summary holds are not read from the heap and do not count.
	// TAX_STATEMENT_MAX_ROWS overrides it; a negative value turns the check
	// off.
	defaultStatementMaxRows = 12_000_000
	// The edge gives up at 120 seconds. The database work is cancelled
	// before that so an abandoned request does not keep scanning.
	defaultStatementTimeout = 90 * time.Second
	statementBuildSlots     = 3

	statementPartDay   = 0
	statementPartMonth = 1
	statementPartTotal = 2
)

// statementSlots bounds how many statements read the heap at once. The
// endpoint is public and one large statement is a multi-gigabyte read.
var statementSlots = make(chan struct{}, statementBuildSlots)

// statementTooLarge is returned when the planner expects more rows than a
// statement can summarise on request.
type statementTooLarge struct {
	Rows  int64
	Limit int64
}

func (e statementTooLarge) Error() string {
	return fmt.Sprintf("This validator has about %s reward and commission records in the chosen period, more than a statement can summarise on request (limit %s). Choose a shorter period, such as one year or one month.",
		approxCount(e.Rows), approxCount(e.Limit))
}

// statementRefreshing is returned instead of statementTooLarge when the
// period fits the limit once the summary holds the months it is recomputing
// after a correction to earlier records: the request can succeed in a few
// minutes as it is, so the caller is told to wait, not to shorten it.
type statementRefreshing struct {
	Rows       int64
	Limit      int64
	Months     int
	RetryAfter time.Duration
}

func (e statementRefreshing) Error() string {
	return fmt.Sprintf("This validator's reward and commission history is being updated after a correction to earlier records (%d month(s) in the chosen period are being recomputed), so its statement cannot be read right now. Try again in about %d minutes.",
		e.Months, e.retryMinutes())
}

func (e statementRefreshing) retryMinutes() int {
	return int((e.RetryAfter + time.Minute - 1) / time.Minute)
}

// statementOverLimit says why a read over the row limit is refused. When
// months being recomputed by the refresh are what puts it over, and the
// period fits without them, it is statementRefreshing with the refresh's
// expected wait; otherwise the period itself is too large.
func statementOverLimit(tx *gorm.DB, val string, plan statementReadPlan, estimate, limit int64, now time.Time) error {
	tooLarge := statementTooLarge{Rows: estimate, Limit: limit}
	if !plan.Summary || len(plan.Dirty) == 0 {
		return tooLarge
	}
	clean, err := plan.withoutDirty().liveRowEstimate(tx, val)
	if err != nil {
		return err
	}
	if clean > limit {
		return tooLarge
	}
	st, err := readStatementRefreshState(tx, val, plan.Dirty)
	if err != nil {
		return err
	}
	return statementRefreshing{Rows: estimate, Limit: limit, Months: len(plan.Dirty), RetryAfter: st.wait(now)}
}

// The statement refresh (CronJob cosmos-tax-statement-refresh) runs every
// statementRefreshCadence; a run that is still going when a slot passes is
// followed by the next one as soon as it ends. Recent runs after a
// correction took 16 to 20 minutes, and are stopped at 30. The largest
// validators go first, and one of them took about two minutes for 23
// months, so statementRefreshOne is the allowance for one validator.
const (
	statementRefreshCadence  = 15 * time.Minute
	statementRefreshRun      = 20 * time.Minute
	statementRefreshDeadline = 30 * time.Minute
	statementRefreshOne      = 5 * time.Minute
	statementRefreshMaxWait  = time.Hour
)

// statementRefreshState is what the database says about the refresh, read in
// the request's snapshot.
type statementRefreshState struct {
	// Unclaimed: a changed month of this validator waits for the next run.
	Unclaimed bool
	// OldestDirty is the age of the oldest of those changed months' marks.
	OldestDirty time.Duration
	// ClaimHeld: a run claimed changed months and has not finished them;
	// ClaimAge is how long ago (statement_state is not written otherwise
	// while a claim is held).
	ClaimHeld bool
	ClaimAge  time.Duration
}

func readStatementRefreshState(tx *gorm.DB, val string, months []string) (statementRefreshState, error) {
	var st statementRefreshState
	var oldest, claimAge float64
	if err := tx.Raw(`SELECT COALESCE(bool_or(NOT claimed), false), COALESCE(EXTRACT(EPOCH FROM clock_timestamp() - min(logged_at)), 0)
		FROM statement_dirty WHERE validator_address = ? AND to_char(month, 'YYYY-MM-DD') IN ?`, val, months).Row().Scan(&st.Unclaimed, &oldest); err != nil {
		return st, err
	}
	if err := tx.Raw(`SELECT claim_horizon IS NOT NULL, COALESCE(EXTRACT(EPOCH FROM clock_timestamp() - updated_at), 0) FROM statement_state`).Row().Scan(&st.ClaimHeld, &claimAge); err != nil {
		return st, err
	}
	st.OldestDirty = time.Duration(oldest * float64(time.Second))
	st.ClaimAge = time.Duration(claimAge * float64(time.Second))
	return st, nil
}

// wait is how long until the refresh has recomputed this validator's
// changed months, rounded up to a whole minute, between one minute and an
// hour.
func (st statementRefreshState) wait(now time.Time) time.Duration {
	running := st.ClaimHeld && st.ClaimAge < statementRefreshDeadline
	var wait time.Duration
	switch {
	case running && !st.Unclaimed:
		// The running refresh holds every changed month; it ends within
		// its usual run time.
		wait = max(statementRefreshRun-st.ClaimAge, statementRefreshOne)
	case !running && st.OldestDirty > statementRefreshCadence+statementRefreshDeadline:
		// A month has waited longer than a whole refresh cycle: the refresh
		// is held up (it waits for long transactions to end), so no better
		// guess than one full cycle.
		wait = statementRefreshCadence + statementRefreshRun
	default:
		// The next run takes them: right after the running one ends if a
		// slot passed meanwhile, else at the next slot.
		next := nextRefreshSlot(now)
		if running {
			began := now.Add(-st.ClaimAge)
			end := now.Add(max(statementRefreshRun-st.ClaimAge, 0))
			next = nextRefreshSlot(began)
			if next.Before(end) {
				next = end
			} else {
				next = nextRefreshSlot(end)
			}
		}
		wait = next.Sub(now) + statementRefreshOne
	}
	wait = min(max(wait, time.Minute), statementRefreshMaxWait)
	return (wait + time.Minute - 1).Truncate(time.Minute)
}

// nextRefreshSlot is the first schedule slot after t.
func nextRefreshSlot(t time.Time) time.Time {
	return t.Truncate(statementRefreshCadence).Add(statementRefreshCadence)
}

func approxCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return decimal.NewFromInt(n).Div(decimal.NewFromInt(1_000_000)).Round(1).String() + " million"
	case n >= 1_000:
		return decimal.NewFromInt(n).Div(decimal.NewFromInt(1_000)).Round(0).String() + " thousand"
	}
	return decimal.NewFromInt(n).String()
}

// SetStatementSummary turns reading finished months from the statement
// summary on or off. It is on by default and has no effect until the
// taxstatement Job has built the summary.
func (s *Server) SetStatementSummary(on bool) { s.statementSummaryOff = !on }

// SetStatementLimits overrides the statement row limit and time limit. A
// zero value keeps the default; a negative maxRows turns the row check off.
func (s *Server) SetStatementLimits(maxRows int64, timeout time.Duration) {
	s.statementMaxRows, s.statementTimeout = maxRows, timeout
}

func (s *Server) statementRowLimit() int64 {
	if s.statementMaxRows != 0 {
		return s.statementMaxRows
	}
	return defaultStatementMaxRows
}

func (s *Server) statementTimeLimit() time.Duration {
	if s.statementTimeout > 0 {
		return s.statementTimeout
	}
	return defaultStatementTimeout
}

const statementScope = "validator_address = @validator AND category IN ('reward','commission') AND timestamp >= @start AND timestamp < @end"

// statementRowEstimate asks the planner how many rows the statement would
// read. It costs a few milliseconds and no table access; validators large
// enough to matter are in the column statistics, so the estimate is close.
// EXPLAIN plans with the bound values, so no cached generic plan is involved.
func statementRowEstimate(tx *gorm.DB, val string, start, end time.Time) (int64, error) {
	var plan string
	if err := tx.Raw("EXPLAIN (FORMAT JSON) SELECT 1 FROM taxable_events WHERE "+statementScope,
		sql.Named("validator", val), sql.Named("start", start), sql.Named("end", end)).Row().Scan(&plan); err != nil {
		return 0, err
	}
	return planRows(plan)
}

// planRows reads the top node's row estimate from EXPLAIN (FORMAT JSON).
func planRows(plan string) (int64, error) {
	var parsed []struct {
		Plan struct {
			Rows float64 `json:"Plan Rows"`
		} `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(plan), &parsed); err != nil || len(parsed) == 0 {
		return 0, fmt.Errorf("unreadable statement plan: %w", err)
	}
	return int64(parsed[0].Plan.Rows), nil
}

// The three results a statement needs used to be three queries, each
// reading the validator's rows from the heap again. They are the same three
// aggregates here, over one read of those rows and one snapshot. The
// recipient counts go through one de-duplicated (month, recipient) set
// instead of two sorts of every row; a NULL recipient is not counted, as
// COUNT(DISTINCT to_addr) did not count it.
const statementAggregateSQL = `WITH ev AS MATERIALIZED (
	SELECT date_trunc('day', timestamp) AS day, category, denom, amount, to_addr
	FROM taxable_events
	WHERE ` + statementScope + `
), pairs AS MATERIALIZED (
	SELECT date_trunc('month', day) AS month, to_addr
	FROM ev WHERE category = 'reward' GROUP BY 1, 2
)
SELECT 0 AS part, day, '' AS month, category, denom, SUM(amount::numeric)::text AS amount, COUNT(*) AS events, 0::bigint AS delegators
FROM ev GROUP BY day, category, denom
UNION ALL
SELECT 1, NULL, to_char(month, 'YYYY-MM'), '', '', '', 0, COUNT(to_addr)
FROM pairs GROUP BY month
UNION ALL
SELECT 2, NULL, '', '', '', '', 0, COUNT(*)
FROM (SELECT to_addr FROM pairs WHERE to_addr IS NOT NULL GROUP BY to_addr) d
ORDER BY 1, 2`

// statementReadSettings applies the session settings of a statement read to
// tx. The driver caches prepared statements; a generic plan cannot see the
// validator or the period and would plan the read badly. The rows are spread
// over the whole table: a bitmap scan reads them in page order with
// read-ahead and parallel workers, where a plain index scan fetches one page
// at a time and measured four times slower. Days and months are UTC.
func statementReadSettings(tx *gorm.DB) error {
	for _, setting := range []string{
		"SET LOCAL plan_cache_mode = force_custom_plan",
		"SET LOCAL work_mem = '64MB'",
		"SET LOCAL enable_indexscan = off",
		"SET LOCAL effective_io_concurrency = 128",
		"SET LOCAL TimeZone = 'UTC'",
	} {
		if err := tx.Exec(setting).Error; err != nil {
			return err
		}
	}
	return nil
}

func scanStatementAggregates(tx *gorm.DB, sqlText string, args ...any) (statementAggregates, error) {
	agg := statementAggregates{DelegatorsByMonth: map[string]int64{}}
	var rows []struct {
		Part       int
		Day        *time.Time
		Month      string
		Category   string
		Denom      string
		Amount     string
		Events     int64
		Delegators int64
	}
	if err := tx.Raw(sqlText, args...).Scan(&rows).Error; err != nil {
		return agg, err
	}
	for _, r := range rows {
		switch r.Part {
		case statementPartDay:
			if r.Day == nil {
				return agg, errors.New("statement day row without a day")
			}
			agg.Days = append(agg.Days, validatorDayAgg{Day: *r.Day, Category: r.Category, Denom: r.Denom, Amount: r.Amount, Events: r.Events})
		case statementPartMonth:
			agg.DelegatorsByMonth[r.Month] = r.Delegators
		case statementPartTotal:
			agg.Delegators = r.Delegators
		}
	}
	return agg, nil
}

// readStatementAggregates reads the aggregates from taxable_events alone, in
// one statement. Cancelling ctx cancels the query.
func (s *Server) readStatementAggregates(ctx context.Context, val string, start, end time.Time) (statementAggregates, error) {
	var agg statementAggregates
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := statementReadSettings(tx); err != nil {
			return err
		}
		var err error
		agg, err = scanStatementAggregates(tx, statementAggregateSQL, sql.Named("validator", val), sql.Named("start", start), sql.Named("end", end))
		return err
	}, statementReadOnly())
	return agg, err
}

// statementRead is one statement's aggregates with how they were read.
type statementRead struct {
	SelfStake []validatorDayAgg
	Agg       statementAggregates
	Plan      statementReadPlan
	Estimate  int64
}

// readStatement reads the aggregates in one snapshot: finished months from
// the summary when it can be trusted in that snapshot, everything else from
// taxable_events (planStatementRead). With measure false it only plans and
// sizes the read. The row limit applies to the rows read from
// taxable_events. If the summary is dropped under the read, the read is
// repeated from taxable_events alone.
func (s *Server) readStatement(ctx context.Context, val string, start, end time.Time, measure bool) (statementRead, error) {
	var out statementRead
	run := func(useSummary bool) error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// Hold the table identity/schema stable between catalog trust and
			// the aggregate read. This does not block ordinary DML writers.
			if err := tx.Exec("LOCK TABLE taxable_events IN ACCESS SHARE MODE").Error; err != nil {
				return err
			}
			if err := statementReadSettings(tx); err != nil {
				return err
			}
			var err error
			if out.Plan, err = planStatementRead(tx, val, start, end, useSummary); err != nil {
				return err
			}
			if out.Estimate, err = out.Plan.liveRowEstimate(tx, val); err != nil {
				return err
			}
			if limit := s.statementRowLimit(); limit > 0 && out.Estimate > limit {
				return statementOverLimit(tx, val, out.Plan, out.Estimate, limit, nowUTC())
			}
			selfEstimate, err := statementSelfStakeEstimate(tx, val, start, end)
			if err != nil {
				return err
			}
			if limit := s.statementRowLimit(); limit > 0 && out.Estimate+selfEstimate > limit {
				return statementTooLarge{Rows: out.Estimate + selfEstimate, Limit: limit}
			}
			if !measure {
				return nil
			}
			out.SelfStake, err = readStatementSelfStake(tx, val, start, end)
			if err != nil {
				return err
			}
			if !out.Plan.Summary {
				out.Agg, err = scanStatementAggregates(tx, statementAggregateSQL, sql.Named("validator", val), sql.Named("start", start), sql.Named("end", end))
				return err
			}
			sqlText, args := out.Plan.statementSummarySQL(val)
			out.Agg, err = scanStatementAggregates(tx, sqlText, args...)
			return err
		}, statementReadOnly())
	}
	err := run(!s.statementSummaryOff)
	if err != nil && ctx.Err() == nil && summaryGone(err) {
		err = run(false)
	}
	return out, err
}

// statementCoverage tells the reader how much of history the statement can
// see. IndexStart is the first indexed event on the chain; anything earlier
// is not in the database at all. ReplayCursor is set while a methodology
// replay is still rewriting reward rows: months at or after it may be missing
// validator attribution and are flagged incomplete.
type statementCoverage struct {
	IndexStart   *time.Time `json:"index_start"`
	IndexEnd     *time.Time `json:"index_end"`
	ReplayCursor *time.Time `json:"replay_cursor,omitempty"`
	Complete     bool       `json:"complete"`
	Note         string     `json:"note"`
}

var (
	coverageMu     sync.Mutex
	coverageCached statementCoverage
	coverageAt     time.Time
)

// coverage is cheap (three index-only lookups) but the statement page polls
// it on every request, so it is cached for a minute.
func (s *Server) statementCoverage() statementCoverage {
	coverageMu.Lock()
	defer coverageMu.Unlock()
	if time.Since(coverageAt) < time.Minute {
		return coverageCached
	}
	var c statementCoverage
	var bounds struct {
		Start *time.Time
		End   *time.Time
	}
	_ = s.db.Table(apiTaxableEvents).Select("MIN(timestamp) AS start, MAX(timestamp) AS \"end\"").Scan(&bounds).Error
	c.IndexStart, c.IndexEnd = bounds.Start, bounds.End
	// The replay rewrites reward rows written by the staking and distribution
	// messages listed in rowsFor; LSM reward rows (MsgWithdrawAllTokenizeShareRecordReward)
	// keep an empty trigger and are not part of it, so the cursor must look
	// past them or the statement would report the replay as never finishing.
	// The earliest legacy rows come off the partial index in timestamp order;
	// joining only that slice to message types keeps this under a second.
	var cursor struct{ Cursor *time.Time }
	_ = s.db.Raw(`SELECT MIN(x.timestamp) AS cursor FROM (
			SELECT te.timestamp, te.message_id FROM taxable_events te
			WHERE te.category = 'reward' AND COALESCE(te.reward_trigger, '') = ''
			ORDER BY te.timestamp LIMIT 20000) x
		JOIN messages m ON m.id = x.message_id
		JOIN message_types mt ON mt.id = m.message_type_id
		WHERE mt.message_type IN ?`, replayedMessageTypes).Scan(&cursor).Error
	c.ReplayCursor = cursor.Cursor
	c.Complete = c.ReplayCursor == nil
	coverageCached, coverageAt = c, time.Now()
	return c
}

// statementNote describes block coverage from the index coverage snapshot
// (which years are fully indexed) and adds the replay caveat when one runs.
func (s *Server) statementNote(c statementCoverage) string {
	if c.IndexStart == nil {
		return "No events indexed yet."
	}
	note := fmt.Sprintf("Earliest indexed event: %s.", c.IndexStart.UTC().Format(apiDateLayout))
	if sc := s.indexCoverage(); sc != nil {
		if snap := sc.Snapshot(); snap != nil {
			note = snap.Note
		}
	}
	if c.ReplayCursor != nil {
		note += fmt.Sprintf(" Reward rows from %s on are still being rewritten under methodology %s, so months from %s are incomplete until the replay finishes.",
			c.ReplayCursor.UTC().Format(apiDateLayout), MethodologyVersion, c.ReplayCursor.UTC().Format(apiMonthLayout))
	}
	return note
}

// GET /validator-statement?validator=cosmosvaloper...&chain=&start=&end=&format=csv|json
//
// Aggregated in the database by day, category and denom, with the distinct
// reward recipients per month and overall, in one statement that reads the
// validator's rows once (readStatementAggregates). A period too large to
// read on request is refused with 422 before any row is read (503 while
// it is too large only because of months being recomputed), and the
// database work is cancelled when the time limit passes or the caller goes
// away (504).
func (s *Server) handleValidatorStatement(w http.ResponseWriter, r *http.Request) {
	fx, ok := s.reportingFX(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	withPack, err := validatorPackFromQuery(q)
	if err != nil {
		writeTaxError(w, err)
		return
	}
	val := strings.TrimSpace(q.Get(apiValidator))
	if !strings.HasPrefix(val, "cosmosvaloper1") {
		http.Error(w, "validator (cosmosvaloper address) required", http.StatusBadRequest)
		return
	}
	if hrp, _, err := bech32.DecodeAndConvert(val); err != nil || hrp != "cosmosvaloper" {
		http.Error(w, "the operator address failed its checksum; check it for a typo", http.StatusBadRequest)
		return
	}
	chain := chainParam(q.Get(apiChain))
	start := dateParam(q.Get(apiStart), time.Time{})
	end := dateParam(q.Get(apiEnd), nowUTC().AddDate(0, 0, 1))
	began := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), s.statementTimeLimit())
	defer cancel()

	// The gate's queries run on a DB-only facade bound to the request, so
	// they stop with it too (see withReadSnapshot for the facade).
	if err := (&Server{db: s.db.WithContext(ctx)}).requireClassificationReady(chain, []string{val}, start, end); err != nil {
		if ctx.Err() != nil {
			writeStatementError(ctx, w, val, s.statementTimeLimit(), err)
			return
		}
		writeTaxError(w, err)
		return
	}
	readyTook := time.Since(began)
	monikers := s.oracle.ValidatorMonikers()
	moniker, known := monikers[val]
	if !known {
		// Not a current validator. It may still be a past one with rows, so the
		// database has the final say; an address with neither is a 404 rather
		// than an empty statement that looks like a quiet validator.
		var found bool
		if err := s.db.WithContext(ctx).Raw("SELECT EXISTS (SELECT 1 FROM taxable_events WHERE validator_address = ? AND validator_address <> '')", val).Row().Scan(&found); err != nil {
			writeStatementError(ctx, w, val, s.statementTimeLimit(), err)
			return
		}
		if !found {
			http.Error(w, "no validator with this operator address on the chain, now or in the indexed history", http.StatusNotFound)
			return
		}
	}

	// Size the read before taking a slot, so a period that is too large is
	// refused at once even while other statements are being built.
	if _, err := s.readStatement(ctx, val, start, end, false); err != nil {
		writeStatementError(ctx, w, val, s.statementTimeLimit(), err)
		return
	}
	select {
	case statementSlots <- struct{}{}:
	case <-ctx.Done():
		writeStatementError(ctx, w, val, s.statementTimeLimit(), ctx.Err())
		return
	}
	queryBegan := time.Now()
	read, err := s.readStatement(ctx, val, start, end, true)
	<-statementSlots
	if err != nil {
		writeStatementError(ctx, w, val, s.statementTimeLimit(), err)
		return
	}
	agg, estimate := read.Agg, read.Estimate
	queryTook := time.Since(queryBegan)
	aggs, delegatorsByMonth := agg.Days, agg.DelegatorsByMonth

	// One oracle call per day and denom not yet cached; fetch them together
	// so a long period on a fresh process does not make them one at a time.
	priced := make([]tax.TaxableEvent, 0, len(aggs))
	for _, a := range aggs {
		priced = append(priced, tax.TaxableEvent{Category: a.Category, Denom: a.Denom, Timestamp: a.Day})
	}
	priceBegan := time.Now()
	s.prewarmPrices(chain, priced, nil)
	defer func() {
		//nolint:gosec // val passed the bech32 checksum, so it carries no control characters
		log.Printf("validator-statement %s %s..%s: %s, about %d rows read, %d day groups, readiness %s, query %s, prices %s, total %s",
			val, start.Format(apiDateLayout), end.Format(apiDateLayout), read.Plan.describe(), estimate, len(aggs),
			readyTook.Round(time.Millisecond), queryTook.Round(time.Millisecond), time.Since(priceBegan).Round(time.Millisecond), time.Since(began).Round(time.Millisecond))
	}()

	cov := s.statementCoverage()
	cov.Note = s.statementNote(cov)
	period := s.periodCoverage(start, end)
	var blocks *IndexCoverage
	if sc := s.indexCoverage(); sc != nil {
		blocks = sc.Snapshot()
	}
	cursorMonth := ""
	if cov.ReplayCursor != nil {
		cursorMonth = cov.ReplayCursor.UTC().Format(apiMonthLayout)
	}

	meta := s.oracle.Denoms(chain)
	months := map[string]*ValidatorStatementMonth{}
	missingDays := map[string]map[string]bool{}
	for _, a := range aggs {
		month := a.Day.UTC().Format(apiMonthLayout)
		m := months[month]
		if m == nil {
			m = &ValidatorStatementMonth{Month: month, Symbol: s.native.Symbol, UniqueDelegators: delegatorsByMonth[month], Incomplete: (cursorMonth != "" && month >= cursorMonth) || (blocks != nil && !blocks.MonthCovered(month))}
			months[month] = m
			missingDays[month] = map[string]bool{}
		}
		row := s.buildRow(chain, meta, a.Day, "", a.Category, "in", a.Denom, a.Amount, "", "")
		if fx.enabled() {
			p, err := fx.at(a.Day.UTC().Format(apiDateLayout))
			if err != nil {
				writeFXError(w, err)
				return
			}
			value := p.value(row.ValueUSD)
			if a.Category == apiCommission {
				m.commissionFX = m.commissionFX.Add(value)
			} else {
				m.rewardsFX = m.rewardsFX.Add(value)
			}
		}
		if row.Symbol != "" && a.Denom == s.native.Denom {
			m.Symbol = row.Symbol
		}
		if row.PriceMissing {
			missingDays[month][a.Day.UTC().Format(apiDateLayout)] = true
			m.PriceMissingEvents += a.Events
		}
		if a.Denom != s.native.Denom {
			// Non-native reward denoms are rare on the Hub; fold their USD value
			// in and keep the amount column native-only.
			if a.Category == apiCommission {
				m.CommissionUSD = m.CommissionUSD.Add(row.ValueUSD)
			} else {
				m.DelegatorRewardsUSD = m.DelegatorRewardsUSD.Add(row.ValueUSD)
				m.RewardEvents += a.Events
			}
			continue
		}
		if a.Category == apiCommission {
			m.CommissionAmount = m.CommissionAmount.Add(row.Amount)
			m.CommissionUSD = m.CommissionUSD.Add(row.ValueUSD)
		} else {
			m.DelegatorRewards = m.DelegatorRewards.Add(row.Amount)
			m.DelegatorRewardsUSD = m.DelegatorRewardsUSD.Add(row.ValueUSD)
			m.RewardEvents += a.Events
		}
	}
	keys := make([]string, 0, len(months))
	for k := range months {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]ValidatorStatementMonth, 0, len(keys))
	for _, k := range keys {
		months[k].PriceMissingDays = len(missingDays[k])
		out = append(out, *months[k])
	}
	totals := statementTotals(out, period, s.native.Symbol)
	totals.UniqueDelegators = agg.Delegators
	pack := s.validatorPack(chain, out, totals, read.SelfStake)

	if q.Get(apiFormat) == apiCSV {
		w.Header().Set(apiContentType, apiCSVContentType)
		w.Header().Set(apiContentDisposition, "attachment; filename=validator-statement.csv")
		cw := csv.NewWriter(w)
		header := []string{apiValidator, apiMoniker, "month", apiSymbol, "commission_amount", "commission_usd", "delegator_rewards_amount", "delegator_rewards_usd", "reward_events", "unique_delegators", "price_missing_days", "price_missing_events", "incomplete"}
		if fx.enabled() {
			header = append(header[:6], append([]string{"commission_" + fx.suffix()}, header[6:]...)...)
			header = append(header[:9], append([]string{"delegator_rewards_" + fx.suffix()}, header[9:]...)...)
			header = append(header, "reporting_currency", "fx_convention")
		}
		if withPack {
			header = append(header, validatorPackColumns...)
		}
		_ = cw.Write(header)
		packMonths := append(pack.Months, pack.Total)
		for i, m := range append(out, totals) {
			inc := apiFalse
			if m.Incomplete {
				inc = apiTrue
			}
			record := []string{val, spreadsheetLabel(moniker), m.Month, m.Symbol, m.CommissionAmount.String(), m.CommissionUSD.StringFixed(2), m.DelegatorRewards.String(), m.DelegatorRewardsUSD.StringFixed(2), decimal.NewFromInt(m.RewardEvents).String(), decimal.NewFromInt(m.UniqueDelegators).String(), itoa(m.PriceMissingDays), decimal.NewFromInt(m.PriceMissingEvents).String(), inc}
			if fx.enabled() {
				record = append(record[:6], append([]string{m.commissionFX.StringFixed(2)}, record[6:]...)...)
				record = append(record[:9], append([]string{m.rewardsFX.StringFixed(2)}, record[9:]...)...)
				record = append(record, fx.currency, fxConvention)
			}
			if withPack {
				record = append(record, packMonths[i].csvCells()...)
			}
			_ = cw.Write(record)
		}
		cw.Flush()
		return
	}
	monthsJSON := make([]map[string]any, 0, len(out))
	for _, m := range out {
		monthsJSON = append(monthsJSON, m.reportingJSON(fx))
	}
	body := map[string]any{
		apiValidator: val, apiMoniker: moniker, apiChain: publicChain(chain),
		"jurisdiction":        s.jurisdictionLabel(chain, val),
		apiMethodologyVersion: MethodologyVersion,
		"recognition_policy":  RecognitionPolicyDefault,
		"coverage":            cov,
		"index_coverage":      period,
		apiNote:               "Commission is the operator's own withdrawn commission. Delegator rewards are rewards actually withdrawn by delegators through this validator (claims and auto-withdrawals), not rewards accrued. Unique delegators counts distinct withdrawing addresses, including the operator. validator_pack separates rewards whose delegator is the operator account (self stake), not a matching moniker or withdraw address. Legacy delegator rewards still include self stake. Operator income is commission plus self-stake rewards. External counts exclude the operator. Amount columns are native-only and USD includes every denom. USD figures are rounded to cents, each month and the total from unrounded row values; rows with no reference price are counted at zero, and price_missing_days and price_missing_events say how many.",
		"validator_pack":      pack,
		"months":              monthsJSON,
		apiTotal:              totals.reportingJSON(fx),
	}
	if fx.enabled() {
		w.Header().Set(apiContentType, apiJSONContentType)
	}
	fx.metadata(body)
	writeJSON(w, body)
}

// writeStatementError answers a failed statement read: 503 with Retry-After
// while months the summary is recomputing after a correction are what puts
// the period over the row limit, 422 for a period too large to read on
// request, 504 when the time limit passed or the caller went away, 500
// otherwise.
func writeStatementError(ctx context.Context, w http.ResponseWriter, val string, limit time.Duration, err error) {
	var tooLarge statementTooLarge
	var refreshing statementRefreshing
	switch {
	case errors.As(err, &refreshing):
		w.Header().Set("Retry-After", fmt.Sprint(int64(refreshing.RetryAfter/time.Second)))
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case errors.As(err, &tooLarge):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	case ctx.Err() != nil:
		log.Printf("validator-statement %s: stopped after the %s limit: %v", val, limit, err) //nolint:gosec // val passed the bech32 checksum
		http.Error(w, fmt.Sprintf("The statement did not finish within %d seconds and was stopped. Choose a shorter period, such as one year or one month.", int(limit.Seconds())), http.StatusGatewayTimeout)
	default:
		log.Printf("validator-statement %s: %v", val, err) //nolint:gosec // val passed the bech32 checksum
		http.Error(w, "could not read the validator statement", http.StatusInternalServerError)
	}
}

// statementMonthJSON is a statement month as the JSON body sends it: the USD
// columns in cents with two decimals, as the CSV prints them. The outer fields
// take the place of the embedded decimal ones in the JSON encoding.
type statementMonthJSON struct {
	ValidatorStatementMonth
	CommissionUSD       string `json:"commission_usd"`
	DelegatorRewardsUSD string `json:"delegator_rewards_usd"`
}

// centsUSD rounds the USD columns to cents. Totals are summed from the
// unrounded months first, so the total row equals the CSV total and may differ
// from the sum of the rounded months by a cent.
func (m ValidatorStatementMonth) centsUSD() statementMonthJSON {
	return statementMonthJSON{ValidatorStatementMonth: m, CommissionUSD: m.CommissionUSD.StringFixed(2), DelegatorRewardsUSD: m.DelegatorRewardsUSD.StringFixed(2)}
}

func (m ValidatorStatementMonth) reportingJSON(fx *reportingFX) map[string]any {
	out := jsonObject(m.centsUSD())
	if fx.enabled() {
		out["commission_"+fx.suffix()] = m.commissionFX.StringFixed(2)
		out["delegator_rewards_"+fx.suffix()] = m.rewardsFX.StringFixed(2)
	}
	return out
}

// statementTotals sums the month rows as they print, in cents, so the printed
// months add up to the printed total. A month entirely inside an index gap
// has no rows to flag, so the total is also incomplete whenever the period
// itself is not complete.
func statementTotals(months []ValidatorStatementMonth, period PeriodCoverage, symbol string) ValidatorStatementMonth {
	totals := ValidatorStatementMonth{Month: apiTotalLabel, Symbol: symbol, Incomplete: !period.Complete}
	for _, m := range months {
		totals.CommissionAmount = totals.CommissionAmount.Add(m.CommissionAmount)
		totals.CommissionUSD = totals.CommissionUSD.Add(m.CommissionUSD.Round(2))
		totals.commissionFX = totals.commissionFX.Add(m.commissionFX.Round(2))
		totals.rewardsFX = totals.rewardsFX.Add(m.rewardsFX.Round(2))
		totals.DelegatorRewards = totals.DelegatorRewards.Add(m.DelegatorRewards)
		totals.DelegatorRewardsUSD = totals.DelegatorRewardsUSD.Add(m.DelegatorRewardsUSD.Round(2))
		totals.RewardEvents += m.RewardEvents
		totals.PriceMissingDays += m.PriceMissingDays
		totals.PriceMissingEvents += m.PriceMissingEvents
		totals.Incomplete = totals.Incomplete || m.Incomplete
	}
	return totals
}
