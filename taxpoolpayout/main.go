// taxpoolpayout stores the coins the Gaia v11 upgrade at cosmoshub-4 16596000
// paid for Gravity DEX pool coins, which the chain moved without emitting an
// event (package poolpayout). It proves each pool adds up first and refuses
// one that does not.
//
//	(default)      dry run: prove the pools, compare with the database in a
//	               read-only transaction, print counts and the plan digest
//	-no-db         prove the pools and print the plan without a database
//	-write         store the plan; needs -digest from the dry run and a new
//	               -rollback file, and does nothing when all of it is stored
//	-undo FILE     remove exactly what the run that wrote FILE added
//
// Selection: -pool N, -limit N (the first N accounts of the pool, or of all),
// -accounts FILE, or -all. An account is always stored whole, and runs can be
// made in any order: the last one leaves what a single -all leaves.
//
// A wallet in a saved or shared report, a period close, a scheduled close or an
// entity, of any period, is left out. The site's accounts database says which;
// without it only -no-db runs. -allow-protected lists the ones to store all the
// same. -undo removes nothing once one of its wallets has become protected,
// unless -undo-protected.
//
// Output is counts and digests, never an address or an amount. Env: DB_HOST
// DB_PORT DB_NAME DB_USER DB_PASS, and ACCOUNTS_DB_HOST ACCOUNTS_DB_PORT
// ACCOUNTS_DB_NAME ACCOUNTS_DB_USER ACCOUNTS_DB_PASS for the site's.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/poolpayout"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type options struct {
	files                                      poolpayout.InputFiles
	holders, after                             string
	allow, accounts, digest, rollback, undo    string
	pool, limit                                int
	all, noDB, write, keepStale, undoProtected bool
	settle                                     time.Duration
}

func main() {
	var o options
	flag.StringVar(&o.files.Pools, "pools", "", "pools file: supplies and reserves at 16595999 and 16596000")
	flag.StringVar(&o.files.Indexes, "indexes", "", "each pool's next batch and message index")
	flag.StringVar(&o.holders, "holders", "", "comma-separated files of balances, sequence and public key at 16595999, one account a line, and of addresses that must be among them")
	flag.StringVar(&o.after, "after", "", "comma-separated files of balances at 16596000, one account a line")
	flag.StringVar(&o.files.Delta, "delta", "", "what the block's own transactions and events moved")
	flag.StringVar(&o.allow, "allow-protected", "", "file of protected wallets to store all the same, one a line")
	flag.IntVar(&o.pool, "pool", 0, "only accounts holding this pool's coin")
	flag.IntVar(&o.limit, "limit", 0, "only the first N accounts")
	flag.StringVar(&o.accounts, "accounts", "", "only the accounts in this file")
	flag.BoolVar(&o.all, "all", false, "every account of every pool that adds up")
	flag.BoolVar(&o.noDB, "no-db", false, "print the plan without a database")
	flag.BoolVar(&o.write, "write", false, "store the plan")
	flag.StringVar(&o.digest, "digest", "", "the plan digest a dry run printed (-write)")
	flag.StringVar(&o.rollback, "rollback", "", "new rollback file (-write)")
	flag.StringVar(&o.undo, "undo", "", "rollback file of the run to remove")
	flag.BoolVar(&o.keepStale, "keep-reports-stale", false, "leave the reports a removed run marked stale as they are (-undo)")
	flag.BoolVar(&o.undoProtected, "undo-protected", false, "remove the rows of wallets that have become protected too (-undo)")
	flag.DurationVar(&o.settle, "settle", 65*time.Minute, "longest wait for reports being built when the run commits; one untouched for an hour is not waited for")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, o)
	stop()
	if err != nil {
		log.Fatalf("pool payout: %v", err)
	}
}

func run(ctx context.Context, o options) error {
	if o.undo != "" {
		return undo(ctx, o)
	}
	if !o.all && o.pool == 0 && o.limit == 0 && o.accounts == "" {
		return fmt.Errorf("choose accounts with -pool, -limit, -accounts or -all")
	}
	if o.write && (o.noDB || o.digest == "" || o.rollback == "") {
		return fmt.Errorf("-write needs a database, -digest and -rollback")
	}
	o.files.Holders, o.files.After = paths(o.holders), paths(o.after)
	in, err := poolpayout.ReadInputs(o.files)
	if err != nil {
		return err
	}
	var allowed map[string]bool
	if o.allow != "" {
		if allowed, _, err = poolpayout.ReadAddresses(o.allow); err != nil {
			return fmt.Errorf("allowed accounts: %w", err)
		}
	}
	var site *sql.DB
	var protection *poolpayout.Protection
	if !o.noDB {
		if site, err = connectAccounts(); err != nil {
			return err
		}
		defer site.Close()
		if protection, err = poolpayout.LookupProtected(ctx, site, allowed); err != nil {
			return err
		}
	}
	sel := poolpayout.Selection{Pool: o.pool, Limit: o.limit}
	if o.accounts != "" {
		if sel.Accounts, sel.AccountsDigest, err = poolpayout.ReadAddresses(o.accounts); err != nil {
			return fmt.Errorf("accounts: %w", err)
		}
	}
	plan, err := poolpayout.BuildPlan(in, sel, protection)
	if plan != nil {
		printPlan(plan, protection)
	}
	if err != nil {
		return err
	}
	if o.noDB {
		return nil
	}
	if o.write && plan.Digest != o.digest {
		return fmt.Errorf("the plan digest is not the one given; nothing written")
	}
	db, err := connect()
	if err != nil {
		return err
	}
	status, err := poolpayout.Check(ctx, db, plan)
	if err != nil {
		return err
	}
	printStatus(status)
	if !o.write {
		fmt.Println("dry run: nothing written")
		return nil
	}
	start := time.Now()
	_, rb, err := poolpayout.Apply(ctx, db, site, plan, o.rollback)
	if err != nil {
		return err
	}
	if rb == nil {
		fmt.Println("write: everything is already stored; nothing written")
		return nil
	}
	fmt.Printf("write: %d events, %d rows, %d reports marked stale, %s\n", len(rb.Events), rb.Rows, len(rb.Reports), time.Since(start).Round(time.Millisecond))
	return settle(ctx, db, rb.Accounts(), nil, o.settle)
}
