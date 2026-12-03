// taxsanctions keeps the sanctions screen (taxapi/sanctions*.go) current:
//
//	-lists   download the OFAC, EU, UK and UN lists and keep the day's copy
//	-scan    read memos and IBC routing instructions for addresses, paced
//	-expose  find the Cosmos Hub wallets linked to a listed address (0 to 3 transfers)
//	-status  print the one-line status only
//
// The tables are created once by the database owner (SanctionsDDL). The API
// only reads them. A list that fails to download keeps its last good copy
// and the run exits non-zero after finishing the other steps; a run that
// finds another holding the lock exits zero.
//
// Env: DB_HOST DB_PORT DB_NAME DB_USER DB_PASS.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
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
	os.Exit(run())
}

func run() int {
	lists := flag.Bool("lists", false, "download the lists and keep the day's copy")
	scan := flag.Bool("scan", false, "read memos and IBC routing instructions for addresses")
	expose := flag.Bool("expose", false, "rewrite the wallet links to listed addresses")
	status := flag.Bool("status", false, "print the status line only")
	budget := flag.Duration("budget", 3*time.Hour, "stop the scan after this long with its progress kept (0 = until current)")
	batch := flag.Int64("batch", 100_000, "ids read per scan query")
	pause := flag.Duration("pause", time.Second, "sleep between scan queries")
	busy := flag.Int("busy", 1000, "do not follow transfers through a wallet with more than this many")
	maxWallets := flag.Int("max-wallets", 50_000, "stop the transfer walk past this many wallets")
	legacy := flag.String("legacy-schema", "legacy", "schema of the cosmoshub-1 to 3 events (empty = cosmoshub-4 only)")
	flag.Parse()
	if !*lists && !*scan && !*expose && !*status {
		flag.Usage()
		return 2
	}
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
		log.Printf("db connect: %v", err)
		return 1
	}
	pool, err := db.DB()
	if err != nil {
		log.Printf("db pool: %v", err)
		return 1
	}
	// One connection: the run's advisory lock is held by its session.
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	defer func() { _ = pool.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	failed := false
	if *lists || *scan || *expose {
		unlock, err := taxapi.SanctionsLock(ctx, db)
		if errors.Is(err, taxapi.ErrSanctionsBusy) {
			log.Printf("sanctions: another run holds the lock")
			return 0
		}
		if err != nil {
			log.Printf("sanctions lock: %v", err)
			return 1
		}
		defer unlock()
	}
	day := time.Now().UTC()
	if *lists {
		err := taxapi.RefreshSanctionsLists(ctx, db, taxapi.SanctionsListOptions{Day: day, Fetch: taxapi.DefaultSanctionsFetch, Logf: log.Printf})
		if err != nil {
			failed = true
			log.Printf("sanctions lists: %v", err)
		}
	}
	if *scan && ctx.Err() == nil {
		began := time.Now()
		current, err := taxapi.ScanSanctionsMentions(ctx, db, taxapi.SanctionsScanOptions{Budget: *budget, Batch: *batch, Pause: *pause, Logf: log.Printf})
		if err != nil {
			failed = true
			log.Printf("sanctions scan FAILED: %v", err)
		} else {
			log.Printf("sanctions scan: current=%t, %s", current, time.Since(began).Round(time.Second))
		}
	}
	if *expose && ctx.Err() == nil {
		began := time.Now()
		res, err := taxapi.ComputeSanctionsExposure(ctx, db, taxapi.SanctionsExposureOptions{
			BusyLimit: *busy, MaxWallets: *maxWallets, Day: day, LegacySchema: *legacy, Logf: log.Printf,
		})
		if err != nil {
			failed = true
			log.Printf("sanctions exposure FAILED: %v", err)
		} else {
			log.Printf("sanctions exposure: %d listed addresses, %d found in Hub data, %d wallets linked, %d busy wallets not followed, capped=%t, %s",
				res.ListedKeys, res.MatchedKeys, res.Wallets, res.NotFollowed, res.Capped, time.Since(began).Round(time.Second))
		}
	}
	line, err := taxapi.SanctionsStatus(context.Background(), db)
	if err != nil {
		log.Printf("sanctions status FAILED: %v", err)
		return 1
	}
	log.Print(line)
	if failed {
		return 1
	}
	return 0
}
