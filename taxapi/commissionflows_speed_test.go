package taxapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The wall-time counters only watch the trace: with them on, every seed
// traces to the same digest with the same loader calls in the same order.
func TestFlowWaitCountersLeaveTraceUnchanged(t *testing.T) {
	for seed := int64(1); seed <= 6; seed++ {
		asOf := flowTestStart.AddDate(0, 3, 0)
		base, group := randomFlowLedger(seed, 300)
		plain := &recordingFlowLedger{fakeFlowLedger: base}
		a := newFlowTrace(flowTestValidator, flowTestStart, asOf, plain)
		require.NoError(t, a.run(group))

		base2, _ := randomFlowLedger(seed, 300)
		timed := &recordingFlowLedger{fakeFlowLedger: base2}
		b := newFlowTrace(flowTestValidator, flowTestStart, asOf, timed)
		b.waits = &flowWaits{}
		var last commissionFlowProgress
		b.progress = func(p commissionFlowProgress) {
			p.JobWaits = b.waits.snapshot(nil)
			last = p
		}
		require.NoError(t, b.run(group))
		require.Equal(t, flowTraceDigest(a), flowTraceDigest(b), "seed %d", seed)
		require.Equal(t, plain.calls, timed.calls, "seed %d", seed)
		require.NotNil(t, last.JobWaits)
		w := b.waits.snapshot(nil)
		require.LessOrEqual(t, w.OpeningMs+w.EventsMs+w.StopCheckMs+w.ClosingMs, time.Since(b.started).Milliseconds()+1, "the trace's own reads cannot add up to more than the elapsed time")
		raw, err := json.Marshal(last)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"job_waits":{"opening_ms":`)
	}
	var none *flowWaits
	none.since(flowWaitOpening, time.Now())
	none.count(flowCountReadAheadUsed)
	require.Nil(t, none.snapshot(nil))
	raw, err := json.Marshal(commissionFlowProgress{})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "job_waits", "a job that does not count leaves the progress file as it was")
}

func TestFlowWaitCountersNameWhereTimeWent(t *testing.T) {
	w := &flowWaits{}
	began := time.Now().Add(-1500 * time.Millisecond)
	w.since(flowWaitOpening, began)
	w.since(flowWaitStop, began)
	w.since(flowWaitStop, began)
	w.count(flowCountReadAheadUsed)
	w.count(flowCountReadAheadInline)
	w.count(flowCountReadAheadInline)
	a := &flowArchive{}
	a.stats.aheadSent.Add(9)
	a.stats.aheadUsed.Add(7)
	a.stats.diskHits.Add(3)
	a.stats.retryNanos.Add(int64(2 * time.Second))
	s := w.snapshot(a)
	require.InDelta(t, 1500, s.OpeningMs, 200)
	require.InDelta(t, 3000, s.StopCheckMs, 400)
	require.Zero(t, s.EventsMs)
	require.EqualValues(t, 1, s.ReadAheadUsed)
	require.EqualValues(t, 2, s.ReadAheadInline)
	require.EqualValues(t, 9, s.ArchiveAheadSent)
	require.EqualValues(t, 7, s.ArchiveAheadUsed)
	require.EqualValues(t, 3, s.ArchiveCacheHits)
	require.EqualValues(t, 2000, s.ArchiveRetryMs)
}

func TestCommissionTraceWorkersRefusesTwoPrivateTracesAtOnce(t *testing.T) {
	for _, c := range []struct {
		private             bool
		workers, validators int
		want                int
		refused             bool
	}{
		{private: true, workers: 0, validators: 324, want: 1},
		{private: true, workers: 1, validators: 324, want: 1},
		{private: true, workers: 4, validators: 1, want: 4},
		{private: true, workers: 4, validators: 0, want: 4},
		{private: true, workers: 2, validators: 2, refused: true},
		{private: true, workers: 4, validators: 324, refused: true},
		{private: false, workers: 4, validators: 324, want: 4},
	} {
		got, err := commissionTraceWorkers(c.private, c.workers, c.validators)
		if c.refused {
			require.Error(t, err, "%+v", c)
			continue
		}
		require.NoError(t, err, "%+v", c)
		require.Equal(t, c.want, got, "%+v", c)
	}
}

// A trace's balance read without labels and prices gives the trace the same
// holdings, source and refusals as the read with them, and asks the price and
// label services nothing.
func TestFlowAmountsOnlyBalanceLeavesTraceHoldingsUnchanged(t *testing.T) {
	var hits atomic.Int64
	services := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer services.Close()
	s := NewServer(nil, NewOracle(services.URL, services.URL), DefaultNativeAsset)
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	n := func(v int64) *big.Int { return big.NewInt(v) }
	for name, h := range map[string]ledgerHoldings{
		"exact": {Height: 77, Liquid: map[string]*big.Int{"uatom": n(1234567), "ibc/ABCDEF": n(5), "factory/x/y": n(9)},
			Delegations: map[string]*big.Int{"validator-a": n(500), "validator-b": n(700)}, Unbonding: map[string]*big.Int{"validator-a": n(40)}},
		"approximate": {Height: 78, Liquid: map[string]*big.Int{"uatom": n(1)},
			Delegations: map[string]*big.Int{"validator-a": n(500)}, DelegationError: map[string]*big.Int{"validator-a": n(2)},
			Unbonding: map[string]*big.Int{"validator-b": n(40)}, UnbondingError: map[string]*big.Int{"validator-b": n(1)}},
		"too far off": {Height: 79, Liquid: map[string]*big.Int{"uatom": n(1)},
			Delegations: map[string]*big.Int{"validator-a": n(500)}, DelegationError: map[string]*big.Int{"validator-a": new(big.Int).Add(balanceMaxError, n(1))}},
		"empty":     {Height: 80},
		"no height": {Liquid: map[string]*big.Int{"uatom": n(3)}},
	} {
		full := HistoricalBalance{Height: h.Height, Lines: []BalanceLine{}}
		s.fillBalanceLinesWith(apiMainnet, nil, &full, h, day, false)
		before := hits.Load()
		bare := HistoricalBalance{Height: h.Height, Lines: []BalanceLine{}}
		s.fillBalanceLinesWith(apiMainnet, nil, &bare, h, day, true)
		require.Equal(t, before, hits.Load(), "%s: the amounts-only read asks no service", name)
		require.Equal(t, full.Status, bare.Status, name)
		require.Equal(t, full.Reason, bare.Reason, name)
		require.Len(t, bare.Lines, len(full.Lines), name)
		for i := range full.Lines {
			f, b := full.Lines[i], bare.Lines[i]
			require.Equal(t, []any{f.Bucket, f.Validator, f.Denom, f.AmountBase, f.Approximate, f.MaxErrorBase}, []any{b.Bucket, b.Validator, b.Denom, b.AmountBase, b.Approximate, b.MaxErrorBase}, name)
		}
		for _, strict := range []bool{true, false} {
			wantH, wantSource, wantErr := flowHistoricalHoldings(full, s.native.Denom, strict)
			gotH, gotSource, gotErr := flowHistoricalHoldings(bare, s.native.Denom, strict)
			require.Equal(t, fmt.Sprint(wantErr), fmt.Sprint(gotErr), "%s strict %t", name, strict)
			require.Equal(t, wantSource, gotSource, "%s strict %t", name, strict)
			require.Equal(t, fmt.Sprintf("%s %v %v", wantH.Liquid, wantH.Staked, wantH.Unbonding), fmt.Sprintf("%s %v %v", gotH.Liquid, gotH.Staked, gotH.Unbonding), "%s strict %t", name, strict)
		}
	}
	require.True(t, flowHoldingsAmountsOnly, "the trace reads amounts only")
}

func outageTestTrace(t *testing.T, queryErr error) (*Server, *dbFlowLoader) {
	t.Helper()
	raw, m, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, m.ExpectationsWereMet()); raw.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: raw}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	require.NoError(t, err)
	m.ExpectQuery("taxable_events.to_addr AS address").WillReturnError(queryErr)
	s := &Server{db: db, native: DefaultNativeAsset}
	return s, &dbFlowLoader{s: s, chain: apiMainnet, private: true, mu: &sync.Mutex{}, labels: map[string]AddressLabel{}, chans: map[string]string{}, targets: map[string]flowStop{}, waits: &flowWaits{}, nodeDown: &atomic.Bool{}}
}

// A trace that fails on a finding stores its error row, as before. A trace
// that fails while a source it reads is unavailable stores nothing and ends
// the job, so the next run traces the root again.
func TestFlowTraceOutageStoresNothing(t *testing.T) {
	from, asOf := flowTestStart, flowTestStart.AddDate(0, 3, 0)
	var saved []CommissionFlowRun
	save := func(run CommissionFlowRun, rows []CommissionFlow, _ CommissionFlowEvidence) error {
		saved = append(saved, run)
		return nil
	}
	finding := errors.New("receivers cannot be read")

	s, loader := outageTestTrace(t, finding)
	_, err := s.traceCommissionSaved(apiMainnet, loader, flowTestValidator, from, asOf, save)
	require.Error(t, err)
	require.False(t, CommissionSourceDown(err))
	require.Len(t, saved, 1, "a finding is stored")
	require.Equal(t, flowStatusError, saved[0].Status)

	for name, arrange := range map[string]func(*dbFlowLoader) error{
		"our node was unreachable for a read the trace papers over": func(l *dbFlowLoader) error { l.nodeDown.Store(true); return finding },
		"the archive never answered a request": func(l *dbFlowLoader) error {
			l.archive = &flowArchive{}
			l.archive.gaveUp.Store(true)
			return finding
		},
		"the failing read is itself the outage": func(*dbFlowLoader) error {
			return fmt.Errorf("slashing params: %w", &servicehttp.StatusError{Code: http.StatusBadGateway})
		},
		"the archive gave up on this read": func(*dbFlowLoader) error {
			return fmt.Errorf("opening: %w", &flowSourceUnavailableError{msg: "commission archive block request failed after 40 attempts: timeout"})
		},
		"the private read ran past its deadline": func(*dbFlowLoader) error {
			return &CommissionReadFailure{wrappedErr: fmt.Errorf("receivers: %w", context.DeadlineExceeded)}
		},
		"postgres cancelled the statement at its timeout": func(*dbFlowLoader) error {
			return &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}
		},
		"the database connection dropped": func(*dbFlowLoader) error {
			return &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
		},
		"the database closed the connection part way through an answer": func(*dbFlowLoader) error {
			return io.ErrUnexpectedEOF
		},
	} {
		saved = nil
		probe := &dbFlowLoader{nodeDown: &atomic.Bool{}}
		queryErr := arrange(probe)
		s, loader := outageTestTrace(t, queryErr)
		loader.archive = probe.archive
		loader.nodeDown = probe.nodeDown
		var phases []string
		loader.progress = func(p commissionFlowProgress) { phases = append(phases, p.Phase) }
		_, err := s.traceCommissionSaved(apiMainnet, loader, flowTestValidator, from, asOf, save)
		require.Error(t, err, name)
		require.True(t, CommissionSourceDown(err), name)
		require.Empty(t, saved, "%s: nothing is stored", name)
		require.Equal(t, "source_unavailable", phases[len(phases)-1], name)
	}
}

// Once a source has been down in this job, the next wallet read ends the
// trace at once instead of tracing for hours a result that cannot be stored.
func TestFlowLoaderStopsReadingAfterAnOutage(t *testing.T) {
	l := &dbFlowLoader{nodeDown: &atomic.Bool{}, mu: &sync.Mutex{}}
	require.False(t, l.sourceDown())
	l.nodeDown.Store(true)
	_, known, err := l.holdingsAt("wallet", flowTestStart)
	require.False(t, known)
	require.True(t, flowSourceUnavailable(err))
	require.False(t, (&dbFlowLoader{}).sourceDown(), "a loader without the flag never reports an outage")
}

// A database that cannot answer just now is an outage; an answer that refuses
// the read is a finding and is stored as before.
func TestFlowDatabaseUnavailableNamesOutagesNotAnswers(t *testing.T) {
	outages := []error{
		context.DeadlineExceeded,
		fmt.Errorf("events: %w", context.Canceled),
		&CommissionReadFailure{wrappedErr: context.DeadlineExceeded},
		driver.ErrBadConn,
		sql.ErrConnDone,
		&pgconn.PgError{Code: "57014"},
		&pgconn.PgError{Code: "57P01"},
		&pgconn.PgError{Code: "08006"},
		&pgconn.PgError{Code: "53300"},
		&pgconn.PgError{Code: "55P03"},
		fmt.Errorf("read: %w", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}),
		io.ErrUnexpectedEOF,
		fmt.Errorf("events: %w", io.EOF),
	}
	for _, err := range outages {
		require.True(t, flowDatabaseUnavailable(err), "%v", err)
		require.True(t, flowSourceUnavailable(err), "%v", err)
	}
	findings := []error{
		nil,
		errors.New("commission closing requires exact archive state"),
		&pgconn.PgError{Code: "22P02"},
		&pgconn.PgError{Code: "42703"},
		&pgconn.PgError{Code: "23505"},
	}
	for _, err := range findings {
		require.False(t, flowDatabaseUnavailable(err), "%v", err)
	}
}

// A channel whose stored chain cannot be read because the database is down
// marks the job's sources down instead of naming the chain by its channel.
func TestFlowChannelChainDatabaseOutageMarksSourceDown(t *testing.T) {
	raw, m, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, m.ExpectationsWereMet()); raw.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: raw}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	require.NoError(t, err)
	m.ExpectQuery("ibc_channels").WillReturnError(&pgconn.PgError{Code: "57P01"})
	l := &dbFlowLoader{s: &Server{db: db}, chain: apiMainnet, mu: &sync.Mutex{}, chans: map[string]string{}, nodeDown: &atomic.Bool{}}
	l.channelChain("transfer", "channel-0")
	require.True(t, l.sourceDown())
}

// A database deadline on the last day-boundary read keeps its kind, so the
// trace counts it as an outage rather than storing it as a finding.
func TestDayEndBlockKeepsADatabaseDeadline(t *testing.T) {
	day := flowTestStart
	s, m := correctionTestSQL(t, nil)
	for _, v := range []int{2, 1, 1} {
		m.ExpectQuery("SELECT height").WillReturnRows(sqlmock.NewRows([]string{"height", "time_stamp"}).AddRow(v, day.AddDate(0, 0, v-1)))
	}
	m.ExpectQuery("SELECT height").WillReturnError(context.DeadlineExceeded)
	_, err := s.dayEndBlock([]int64{1}, day)
	require.Error(t, err)
	require.True(t, flowSourceUnavailable(err), "%v", err)
}

// A failed transaction's fee outcome left unknown only because the node
// could not answer is an outage, never an unknown fee.
func TestLedgerFeesNodeOutageIsAnOutage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	rpc, err := servicehttp.New(&http.Client{Timeout: 5 * time.Second}, srv.URL)
	require.NoError(t, err)
	s, m := correctionTestSQL(t, nil)
	m.ExpectQuery("to_regclass").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	m.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"tx_id", "hash", "height", "code", "resolved"}).AddRow(7, "AB", 30000000, 1, false))
	_, unknown, err := s.ledgerFees(apiMainnet, []int64{1}, "w", 29999999, 30000000, &ledgerNode{rpc: rpc})
	require.Error(t, err)
	require.True(t, flowSourceUnavailable(err), "%v", err)
	require.Zero(t, unknown)
}

// An archive answer whose state does not decode stays a stored finding, even
// though the decoder reports a truncated message.
func TestFlowArchiveTruncatedStateStaysAFinding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"response":{"code":0,"height":"12","value":"CgQ="}}}`))
	}))
	defer srv.Close()
	a, err := newFlowArchive(srv.URL)
	require.NoError(t, err)
	var resp banktypes.QueryAllBalancesResponse
	err = a.query("w", 12, "/cosmos.bank.v1beta1.Query/AllBalances", flowArchiveBalancesRequest("w", nil), &resp)
	require.Error(t, err)
	require.False(t, flowSourceUnavailable(err), "%v", err)
}
