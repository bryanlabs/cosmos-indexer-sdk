// balancecheck rebuilds wallets' balances at past dates with the API's ledger
// and prints one JSON line per wallet and date, for comparison against archive
// state.
//
//	balancecheck -dates 2025-12-31,2026-03-31 < addresses.txt
//
// With -heights it instead rebuilds the raw holdings after each block and,
// with -expect, compares them with the state a balanceexpect file records
// for the same wallets and heights. It then writes each wallet's holdings
// and differences to -out (created 0600) and prints only counts, so no
// wallet or balance reaches the terminal.
//
//	balancecheck -no-migrate -pre-v6 -unnamed-staking -heights 5200790,8700000 \
//	    -expect expected.jsonl -out private/rebuilt.jsonl < addresses.txt
//
// -pre-v6 and -unnamed-staking switch on the Hub ledger before Gaia v6 and
// before Gaia v15 for this run only, as TAX_BALANCE_PRE_V6_TRANSFERS and
// TAX_BALANCE_UNNAMED_STAKING do for the API. -no-migrate skips the balance
// history migration, for a read only connection. -fee-payer-moves reads fee
// payer moves from a file (tx_id, indexed payer id, payer id per line) in
// place of the tax_fee_payer_moves table, so a read only check can prove
// them against a database that does not hold them yet.
//
// On the production database add -read-only: every connection is read only
// with a 60 second statement limit, every SELECT is explained first and one
// that would scan a large table sequentially is refused (-max-seq-rows), and
// the plans go to -plan-log. The rebuild needs every block from the target
// to the tip indexed, which the API counts live, a scan of every block row
// since the target. -coverage-max-count bounds that count; above it the
// check fails instead. -coverage-from takes the span from the API's own
// /index-coverage answer (saved to a file) instead, so only blocks after its
// last height are counted. Its range counts tx_indexed only; the span is
// taken when every year on cosmoshub-4 also counts every block's events, or
// with -assume-block-events, which the output then says.
//
// Env: the same DB_* and NODE_REST_API as taxapid, ORACLE_URL for prices.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	indexerDB "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/taxapi"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	dates := flag.String("dates", "", "comma-separated YYYY-MM-DD days")
	heightList := flag.String("heights", "", "comma-separated block heights; rebuilds raw holdings after each instead of -dates")
	expect := flag.String("expect", "", "with -heights: a balanceexpect JSONL file to compare against")
	outPath := flag.String("out", "", "with -heights: private JSONL output of the rebuilt holdings and differences")
	noMigrate := flag.Bool("no-migrate", false, "skip the balance history migration")
	preV6 := flag.Bool("pre-v6", false, "rebuild Hub balances before Gaia v6 from transfer events")
	unnamed := flag.Bool("unnamed-staking", false, "attribute Hub staking events before Gaia v15 from the staking rows")
	flag.BoolVar(&opts.readOnly, "read-only", false, "read only connections with a 60 s statement limit and an explain before every read; implies -no-migrate")
	flag.Float64Var(&opts.maxSeqRows, "max-seq-rows", 100_000, "with -read-only: refuse a plan that scans a table of more rows than this sequentially")
	flag.StringVar(&opts.planLog, "plan-log", "", "with -read-only: private file for each statement's plan shape")
	flag.Int64Var(&opts.maxCount, "coverage-max-count", 0, "most block heights to count live for coverage; 0 is no bound")
	flag.StringVar(&opts.coverageFrom, "coverage-from", "", "a saved /index-coverage answer whose indexed range is taken as counted")
	flag.BoolVar(&opts.assumeBlockEvents, "assume-block-events", false, "with -coverage-from: accept a tx_indexed span as having block events indexed")
	movesPath := flag.String("fee-payer-moves", "", "read fee payer moves from this file instead of tax_fee_payer_moves")
	flag.Parse()
	var moves []taxapi.FeePayerMove
	if *movesPath != "" {
		var err error
		if moves, err = taxapi.ReadFeePayerMoves(*movesPath); err != nil {
			log.Fatalf("fee payer moves: %v", err)
		}
		log.Printf("fee payer moves: %d from the file", len(moves))
	}
	if *heightList != "" {
		if *outPath == "" {
			log.Fatal("-heights needs -out")
		}
		var heights []int64
		for _, h := range strings.Split(*heightList, ",") {
			n, err := strconv.ParseInt(strings.TrimSpace(h), 10, 64)
			if err != nil {
				log.Fatalf("bad height %q", h)
			}
			heights = append(heights, n)
		}
		srv := connect(*noMigrate, *preV6, *unnamed)
		if *movesPath != "" {
			srv.UseFeePayerMovePreview(moves)
		}
		checkHeights(srv, heights, *expect, *outPath)
		return
	}
	var days []time.Time
	for _, d := range strings.Split(*dates, ",") {
		t, err := time.Parse("2006-01-02", strings.TrimSpace(d))
		if err != nil {
			log.Fatalf("bad date %q", d)
		}
		days = append(days, t)
	}
	srv := connect(*noMigrate, *preV6, *unnamed)
	if *movesPath != "" {
		srv.UseFeePayerMovePreview(moves)
	}
	enc := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		addr := strings.TrimSpace(sc.Text())
		if addr == "" {
			continue
		}
		start := time.Now()
		out, err := srv.HistoricalBalances("mainnet", addr, days)
		if err != nil {
			_ = enc.Encode(map[string]any{"address": addr, "error": err.Error()})
			continue
		}
		for _, b := range out {
			_ = enc.Encode(map[string]any{"address": addr, "balance": b, "seconds": time.Since(start).Seconds()})
		}
	}
}

type options struct {
	readOnly          bool
	maxSeqRows        float64
	planLog           string
	maxCount          int64
	coverageFrom      string
	assumeBlockEvents bool
}

var (
	opts  options
	guard *explainGuard
)

func connect(noMigrate, preV6, unnamed bool) *taxapi.Server {
	var runtime []string
	if opts.readOnly {
		runtime = []string{"default_transaction_read_only=on", "statement_timeout=60000"}
		noMigrate = true
	}
	db, err := indexerDB.PostgresDbConnect(env("DB_HOST", "localhost"), env("DB_PORT", "5432"), env("DB_NAME", "cosmostax"), env("DB_USER", "postgres"), env("DB_PASS", "postgres"), "warn", runtime...)
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	if opts.readOnly {
		sqlDB, err := db.DB()
		if err != nil {
			log.Fatalf("db: %v", err)
		}
		var planLog io.Writer
		if opts.planLog != "" {
			f, err := os.OpenFile(opts.planLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				log.Fatalf("plan log: %v", err)
			}
			planLog = f
		}
		guard = newExplainGuard(sqlDB, opts.maxSeqRows, planLog)
		db.ConnPool = &explainPool{inner: sqlDB, g: guard}
		db.Statement.ConnPool = db.ConnPool
		var ro string
		if err := db.Raw("SHOW default_transaction_read_only").Scan(&ro).Error; err != nil || ro != "on" {
			log.Fatalf("the connection is not read only (%q, %v)", ro, err)
		}
	}
	if !noMigrate {
		if err := taxapi.BalanceHistoryMigrate(db); err != nil {
			log.Fatalf("migrate: %v", err)
		}
	}
	srv := taxapi.NewServer(db, taxapi.NewOracle(env("ORACLE_URL", "http://wasm-indexer:8080"), os.Getenv("NODE_REST_API")), taxapi.DefaultNativeAsset)
	if preV6 || unnamed {
		srv.SetEarlyHubLedger(preV6, unnamed)
	}
	if opts.maxCount > 0 {
		srv.SetLedgerCoverageCountLimit(opts.maxCount)
		fmt.Printf("coverage: at most %d block heights counted live per window\n", opts.maxCount)
	}
	if opts.coverageFrom != "" {
		lo, hi, at, note, err := coverageSpan(opts.coverageFrom, opts.assumeBlockEvents)
		if err != nil {
			log.Fatalf("coverage-from: %v", err)
		}
		if err := srv.RememberIndexedSpan("mainnet", lo, hi, at); err != nil {
			log.Fatalf("coverage-from: %v", err)
		}
		fmt.Printf("coverage: heights %d to %d taken as indexed from the API's coverage answer computed %s (%s); only heights above %d are counted\n", lo+1, hi, at.UTC().Format(time.RFC3339), note, hi)
	}
	return srv
}

// coverageSpan reads a saved /index-coverage answer for cosmoshub-4: ready,
// complete, one indexed range. It returns the span as (lo, hi], lo one below
// the first indexed height.
func coverageSpan(path string, assumeBlockEvents bool) (int64, int64, time.Time, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, time.Time{}, "", err
	}
	var c struct {
		Chain        string `json:"chain"`
		Status       string `json:"status"`
		Criterion    string `json:"criterion"`
		Complete     bool   `json:"complete"`
		ComputedAt   string `json:"computed_at"`
		IndexedRange *struct {
			FirstHeight int64 `json:"first_height"`
			LastHeight  int64 `json:"last_height"`
			Blocks      int64 `json:"blocks"`
		} `json:"indexed_range"`
		Years []struct {
			Year                int   `json:"year"`
			Expected            int64 `json:"expected_blocks"`
			TxIndexed           int64 `json:"tx_indexed_blocks"`
			BlockEventsIndexed  int64 `json:"block_events_indexed_blocks"`
			TxComplete          bool  `json:"tx_complete"`
			BlockEventsComplete bool  `json:"block_events_complete"`
			Chains              []struct {
				ChainID string `json:"chain_id"`
			} `json:"chains"`
		} `json:"years"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return 0, 0, time.Time{}, "", err
	}
	r := c.IndexedRange
	switch {
	case c.Chain != "cosmoshub-4":
		return 0, 0, time.Time{}, "", fmt.Errorf("chain %q", c.Chain)
	case c.Status != "ready" || !c.Complete || r == nil:
		return 0, 0, time.Time{}, "", fmt.Errorf("the coverage answer is not ready and complete")
	case r.Blocks != r.LastHeight-r.FirstHeight+1:
		return 0, 0, time.Time{}, "", fmt.Errorf("the indexed range has %d blocks over %d heights", r.Blocks, r.LastHeight-r.FirstHeight+1)
	}
	// The range counts the criterion; each year also counts both flags. A
	// year in which every block has each flag has every block with both.
	years, eventsOK := 0, true
	for _, y := range c.Years {
		hub4 := false
		for _, ch := range y.Chains {
			hub4 = hub4 || ch.ChainID == "cosmoshub-4"
		}
		if !hub4 {
			continue
		}
		years++
		if !y.TxComplete || y.TxIndexed != y.Expected {
			return 0, 0, time.Time{}, "", fmt.Errorf("year %d is missing tx_indexed blocks", y.Year)
		}
		if !y.BlockEventsComplete || y.BlockEventsIndexed != y.Expected {
			eventsOK = false
		}
	}
	if years == 0 {
		eventsOK = false
	}
	if c.Criterion != "tx_indexed and block_events_indexed" && !eventsOK && !assumeBlockEvents {
		return 0, 0, time.Time{}, "", fmt.Errorf("the answer counts %q and its years do not show every block's events indexed; pass -assume-block-events to accept it", c.Criterion)
	}
	at, err := time.Parse(time.RFC3339, c.ComputedAt)
	if err != nil {
		return 0, 0, time.Time{}, "", fmt.Errorf("computed_at %q", c.ComputedAt)
	}
	note := fmt.Sprintf("tx_indexed over the range, both flags complete in each of its %d years", years)
	if !eventsOK {
		note = "tx_indexed over the range; block events ASSUMED indexed, not counted"
	}
	return r.FirstHeight - 1, r.LastHeight, at, note, nil
}

// checkHeights rebuilds every wallet on stdin at each height, compares with
// the expected states and prints counts only. Each wallet is numbered in the
// order read, and the counts name wallets by that number.
func checkHeights(srv *taxapi.Server, heights []int64, expectPath, outPath string) {
	want := map[string]taxapi.HeightHoldings{}
	if expectPath != "" {
		f, err := os.Open(expectPath)
		if err != nil {
			log.Fatalf("expect: %v", err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			var h taxapi.HeightHoldings
			if err := json.Unmarshal(sc.Bytes(), &h); err != nil {
				log.Fatalf("expect line: %v", err)
			}
			want[fmt.Sprintf("%s@%d", h.Address, h.Height)] = h
		}
		if err := sc.Err(); err != nil {
			log.Fatalf("expect: %v", err)
		}
		_ = f.Close()
	}
	out, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		log.Fatalf("out: %v", err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)
	var matched, differ, refused, unexpected, failed int
	sc := bufio.NewScanner(os.Stdin)
	n := 0
	for sc.Scan() {
		addr := strings.TrimSpace(sc.Text())
		if addr == "" {
			continue
		}
		n++
		start := time.Now()
		got, err := srv.HoldingsAtHeights("mainnet", addr, heights)
		if err != nil {
			failed++
			_ = enc.Encode(map[string]any{"wallet": n, "address": addr, "error": err.Error()})
			fmt.Printf("wallet %d: error (see -out)\n", n)
			continue
		}
		for _, g := range got {
			line := map[string]any{"wallet": n, "rebuilt": g, "seconds": time.Since(start).Seconds()}
			verdict := "no expected state"
			w, ok := want[fmt.Sprintf("%s@%d", addr, g.Height)]
			switch {
			case g.Status != "":
				refused++
				verdict = "refused"
			case !ok:
				unexpected++
			default:
				line["expected"] = w
				if d := taxapi.HoldingsMismatch(g, w); len(d) > 0 {
					differ++
					line["differences"] = d
					verdict = fmt.Sprintf("%d differences", len(d))
				} else {
					matched++
					verdict = "match"
				}
			}
			_ = enc.Encode(line)
			fmt.Printf("wallet %d height %d: %s\n", n, g.Height, verdict)
		}
	}
	fmt.Printf("matched %d, differ %d, refused %d, no expected state %d, errors %d\n", matched, differ, refused, unexpected, failed)
	if guard != nil {
		fmt.Printf("reads explained %d, refused for a sequential scan %d\n", guard.explains, len(guard.refusals))
		for _, r := range guard.refusals {
			fmt.Println("  " + r)
		}
	}
}
