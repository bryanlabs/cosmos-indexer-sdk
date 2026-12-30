// taxapid serves the tax query/export API over the database the tax indexer
// writes, using the wasm-indexer oracle for USD pricing + denom resolution.
//
// Env: DB_HOST DB_PORT DB_NAME DB_USER DB_PASS, ORACLE_URL (wasm-indexer base,
// e.g. http://wasm-indexer:8080), NODE_REST_API (chain REST host, also used by
// /balance; fallback for denom metadata the oracle doesn't have), LISTEN
// (default :8082). NATIVE_DENOM/NATIVE_DECIMALS/NATIVE_SYMBOL configure this
// deployment's chain-native asset (default uatom/6/ATOM for cosmoshub;
// override per chain when deploying an additional chain, see INF-208).
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/viper"

	indexerDB "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/DefiantLabs/cosmos-indexer/taxapi"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func nativeAssetFromEnv() taxapi.NativeAsset {
	native := taxapi.DefaultNativeAsset
	if d := os.Getenv("NATIVE_DENOM"); d != "" {
		native.Denom = d
	}
	if s := os.Getenv("NATIVE_SYMBOL"); s != "" {
		native.Symbol = s
	}
	if dec := os.Getenv("NATIVE_DECIMALS"); dec != "" {
		if n, err := strconv.Atoi(dec); err == nil {
			native.Decimals = n
		} else {
			log.Printf("NATIVE_DECIMALS is not an integer, keeping default %d", native.Decimals)
		}
	}
	return native
}

func startLedgerArchive(probe string) error {
	config := viper.New()
	config.SetConfigType("toml")
	if err := config.ReadConfig(strings.NewReader(probe)); err != nil {
		return errors.New("cannot read the archive configuration")
	}
	origin := config.GetString("probe.rpc")
	if origin == "" {
		return errors.New("the archive configuration has no RPC endpoint")
	}
	return taxapi.StartLedgerArchive(origin, os.Getenv, log.Printf)
}

// How long a stopping process waits for its running report builds and then for
// its open requests.
const (
	stopBuildsWait   = 18 * time.Second
	stopRequestsWait = 8 * time.Second
)

func main() {
	// The readiness counts and the wallet scopes are small index lookups whose
	// estimated cost crosses jit_above_cost. JIT compiling each took about
	// 0.8 s for 5 ms of work, five times per /events request.
	db, err := indexerDB.PostgresDbConnect(
		env("DB_HOST", "localhost"),
		env("DB_PORT", "5432"),
		env("DB_NAME", "indexer"),
		env("DB_USER", "postgres"),
		env("DB_PASS", "postgres"),
		env("DB_LOG_LEVEL", "warn"),
		"jit=off",
	)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}

	// Own the balance-snapshot table (the SDK now serves /balance, replacing the
	// legacy cosmos-tax-cli). Live reads come from NODE_REST_API.
	if err := db.AutoMigrate(&taxapi.BalanceSnapshot{}); err != nil {
		log.Printf("balance table migrate: %v", err)
	}
	// WASM contract indexing intake (INF-209): user submissions + admin triage.
	if err := db.AutoMigrate(&taxapi.WasmSubmission{}); err != nil {
		log.Printf("wasm submission table migrate: %v", err)
	}
	// Delegator-report widget for validators (INF-210): API keys + usage log.
	if err := db.AutoMigrate(&taxapi.ValidatorKey{}, &taxapi.ValidatorReportUsage{}); err != nil {
		log.Printf("validator key table migrate: %v", err)
	}
	// Durable async report cache: computed once, served instantly until newer
	// on-chain activity, a max age, or a resync request invalidates it.
	if err := db.AutoMigrate(&taxapi.ReportJob{}, &taxapi.ReportBuild{}); err != nil {
		log.Fatalf("report job table migrate: %v", err)
	}
	// Each transaction's index in its block, which the report replay orders
	// a block's transactions by. A new empty table; the indexer and a fill Job
	// write it.
	if err := db.AutoMigrate(&models.TxBlockPosition{}); err != nil {
		log.Fatalf("transaction position table migrate: %v", err)
	}
	// Release watcher runs (taxwatch CronJob) served at /chain/releases.
	if err := db.AutoMigrate(&taxapi.ChainReleaseCheck{}); err != nil {
		log.Printf("chain release table migrate: %v", err)
	}

	// Validator jurisdiction attestations: operator-signed memos found in txes.
	if err := taxapi.AttestationsMigrate(db); err != nil {
		log.Printf("attestation table migrate: %v", err)
	}

	// Finds a wallet's block events. A no-op once built; the first build on a
	// large database takes hours, so build it by hand before deploying there.
	if err := taxapi.BlockEventsMigrate(db); err != nil {
		log.Printf("block event index migrate: %v", err)
	}

	// Finds messages of unreviewed types and a wallet's transactions for the
	// report gates. The attribute value index also takes hours on a large
	// database, and startup waits on a build in progress.
	if err := taxapi.ReadinessMigrate(db); err != nil {
		log.Printf("readiness index migrate: %v", err)
	}

	// Fee outcomes, fee grant use, and validator consensus keys the past-date
	// balance ledger reads.
	if err := taxapi.BalanceHistoryMigrate(db); err != nil {
		log.Printf("balance ledger table migrate: %v", err)
	}
	if err := taxapi.CommissionFlowsMigrate(db); err != nil {
		log.Printf("commission flow tables migrate: %v", err)
	}
	// Covering indexes for the commission fee and payout id lookups.
	if err := taxapi.LookupIndexesMigrate(db); err != nil {
		log.Printf("lookup index migrate: %v", err)
	}

	oracle := taxapi.NewOracle(env("ORACLE_URL", "http://wasm-indexer:8080"), os.Getenv("NODE_REST_API"))
	srv := taxapi.NewServer(db, oracle, nativeAssetFromEnv())
	// Validator statements: the largest period (in planner-estimated rows) read
	// on request, and how long one may run before it is stopped. Unset keeps
	// the defaults in taxapi; a negative row limit turns the size check off.
	statementRows, _ := strconv.ParseInt(os.Getenv("TAX_STATEMENT_MAX_ROWS"), 10, 64)
	statementTimeout, _ := time.ParseDuration(os.Getenv("TAX_STATEMENT_TIMEOUT"))
	srv.SetStatementLimits(statementRows, statementTimeout)
	// The statement summary (filled by the taxstatement Job) is read whenever
	// it is installed, built and passes its checks. TAX_STATEMENT_SUMMARY=off
	// makes every statement read live rows only.
	srv.SetStatementSummary(os.Getenv("TAX_STATEMENT_SUMMARY") != "off")
	// Reports: the largest wallet history, in rows, built on request. Unset
	// keeps taxapi.DefaultReportRowCap; zero or a negative value turns it off.
	reportRows := int64(taxapi.DefaultReportRowCap)
	if v, err := strconv.ParseInt(os.Getenv("TAX_REPORT_MAX_ROWS"), 10, 64); err == nil {
		reportRows = v
	}
	srv.SetReportRowCap(reportRows)
	// How many large reports build at once, and how many event and fee rows the
	// large reads hold together. Unset keeps the defaults in taxapi.
	builds, _ := strconv.ParseInt(os.Getenv("TAX_REPORT_BUILDS"), 10, 64)
	srv.SetReportBuilds(builds)
	readRows, _ := strconv.ParseInt(os.Getenv("TAX_REPORT_READ_ROWS"), 10, 64)
	srv.SetReportReadRows(readRows)
	srv.StartReportBuilds(log.Printf)
	// TAX_POOL_PAYOUT_TREATMENT is how reports treat the coins the Gaia v11
	// upgrade paid for Gravity DEX pool coins. Only taxable_swap, the default,
	// is built; anything else is refused rather than read as the default.
	treatment, ok := tax.ParsePoolPayoutTreatment(os.Getenv("TAX_POOL_PAYOUT_TREATMENT"))
	if !ok {
		log.Fatalf("TAX_POOL_PAYOUT_TREATMENT must be %s", tax.PoolPayoutTaxableSwap)
	}
	srv.SetPoolPayoutTreatment(treatment)
	// Balance history reads what the serving node no longer holds from the
	// archive RPC in LEDGER_ARCHIVE_PROBE, the archive Secret's probe.toml, at
	// LEDGER_ARCHIVE_RPS calls a second (LEDGER_ARCHIVE_BURST at once). Either
	// unset reads the serving node only. The origin is a credential and is
	// never logged.
	if probe := os.Getenv("LEDGER_ARCHIVE_PROBE"); probe != "" {
		if err := startLedgerArchive(probe); err != nil {
			log.Printf("balance history archive off: %v", err)
		}
	}
	srv.StartAttestationScanner(2*time.Minute, log.Printf)
	srv.StartBalanceLedgerSweeper("mainnet", 10*time.Minute, log.Printf)
	srv.WarmCommissionFlows("mainnet")
	// Trims the report evidence journal (installed by taxevidence -install)
	// past the report age limit. Without the journal every view of a cached
	// report runs the full check.
	srv.StartEvidenceJournalPrune(time.Hour, log.Printf)
	// Per-year block coverage for /index-coverage and the coverage warning
	// on reports. TAX_COVERAGE_REQUIRE_BLOCK_EVENTS=true counts a block only
	// once its block events are indexed too; reports read transactions only,
	// so transactions alone are the default.
	coverageEvery := 10 * time.Minute
	if d, err := time.ParseDuration(os.Getenv("TAX_COVERAGE_INTERVAL")); err == nil && d >= time.Minute {
		coverageEvery = d
	}
	srv.StartIndexCoverage(coverageEvery, os.Getenv("TAX_COVERAGE_REQUIRE_BLOCK_EVENTS") == "true", log.Printf)
	// The earlier Hub chains (cosmoshub-1 to 3) in the legacy schema join
	// reports once legacy.eras marks them published; the state is reread
	// every TAX_LEGACY_ERAS_INTERVAL. TAX_LEGACY_ERAS=off never reads them.
	if os.Getenv("TAX_LEGACY_ERAS") != "off" {
		erasEvery := 5 * time.Minute
		if d, err := time.ParseDuration(os.Getenv("TAX_LEGACY_ERAS_INTERVAL")); err == nil && d >= 10*time.Second {
			erasEvery = d
		}
		srv.StartLegacyEras(erasEvery, log.Printf)
	}

	listen := env("LISTEN", ":8082")
	log.Printf("tax-api listening on %s", listen)
	httpServer := &http.Server{
		Addr:              listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// asset_decisions rides in the query string; a full set of user
		// prices (taxapi.MaxAssetDecisionsJSONBytes, URL-encoded) needs more
		// than the 1 MiB default.
		MaxHeaderBytes: 8 << 20,
	}
	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-stop.Done()
		// The pod's stop delay has passed and it has 30 seconds left. Finish
		// the reports being built if they fit in it; the next pod builds the
		// rest again when their pages ask.
		builds, cancelBuilds := context.WithTimeout(context.Background(), stopBuildsWait)
		srv.StopReportBuilds(builds)
		cancelBuilds()
		requests, cancelRequests := context.WithTimeout(context.Background(), stopRequestsWait)
		defer cancelRequests()
		if err := httpServer.Shutdown(requests); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()
	if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
	<-stopped
}
