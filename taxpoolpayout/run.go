package main

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	indexerDB "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/poolpayout"
)

func connect() (*sql.DB, error) {
	db, err := indexerDB.PostgresDbConnect(env("DB_HOST", "localhost"), env("DB_PORT", "5432"), env("DB_NAME", "indexer"),
		env("DB_USER", "postgres"), env("DB_PASS", "postgres"), "warn")
	if err != nil {
		return nil, err
	}
	return db.DB()
}

// connectAccounts opens the site's accounts database, where saved reports,
// closes and entities are. It has no default: a wrong one protects nobody.
func connectAccounts() (*sql.DB, error) {
	host, name, user := env("ACCOUNTS_DB_HOST", ""), env("ACCOUNTS_DB_NAME", ""), env("ACCOUNTS_DB_USER", "")
	if host == "" || name == "" || user == "" {
		return nil, fmt.Errorf("set ACCOUNTS_DB_HOST, ACCOUNTS_DB_NAME and ACCOUNTS_DB_USER to the site's accounts database, which says which wallets are protected")
	}
	at := url.URL{
		Scheme: "postgres", User: url.UserPassword(user, env("ACCOUNTS_DB_PASS", "")), Host: net.JoinHostPort(host, env("ACCOUNTS_DB_PORT", "5432")),
		Path: "/" + name, RawQuery: url.Values{"sslmode": {"disable"}, "search_path": {env("ACCOUNTS_DB_SCHEMA", "public")}}.Encode(),
	}
	return sql.Open("pgx", at.String())
}

func paths(list string) (out []string) {
	for _, p := range strings.Split(list, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func undo(ctx context.Context, o options) error {
	rb, err := poolpayout.ReadRollback(o.undo)
	if err != nil {
		return err
	}
	db, err := connect()
	if err != nil {
		return err
	}
	var site *sql.DB
	if !o.undoProtected {
		if site, err = connectAccounts(); err != nil {
			return err
		}
		defer site.Close()
	}
	done, err := poolpayout.Undo(ctx, db, site, rb, poolpayout.UndoOptions{KeepStale: o.keepStale, Protected: o.undoProtected})
	if err != nil {
		return err
	}
	if done.AlreadyGone {
		fmt.Println("undo: none of the run's rows are stored")
	} else {
		fmt.Printf("undo: %d events, %d rows removed, %d reports restored, %d reports marked stale\n", done.Events, done.Rows, len(done.Restored), done.Marked)
		if err := settle(ctx, db, done.Accounts, done.Restored, o.settle); err != nil {
			return err
		}
	}
	removed, used, err := poolpayout.RemoveLookups(ctx, db, rb)
	if err != nil {
		return err
	}
	fmt.Printf("undo: %d of %d added event types and attribute keys removed\n", removed, len(rb.Types)+len(rb.Keys))
	if len(used) > 0 {
		fmt.Printf("undo: %d of them are still used, by a later run: %s. After undoing that run, repeat this undo to remove them\n", len(used), strings.Join(used, ", "))
	}
	return nil
}

func settle(ctx context.Context, db *sql.DB, accounts []string, restored []int64, wait time.Duration) error {
	marked, pending, err := poolpayout.SettleReports(ctx, db, accounts, restored, time.Now().Add(time.Minute), wait)
	if err != nil {
		return err
	}
	fmt.Printf("reports: %d finished meanwhile and marked stale, %d still building\n", marked, pending)
	if pending > 0 {
		return fmt.Errorf("the run is committed, but %d reports still being built may show the rows from before it until they are a day old", pending)
	}
	return nil
}

func printPlan(p *poolpayout.Plan, protection *poolpayout.Protection) {
	for _, r := range p.Pools {
		state := "adds up"
		if !r.OK() {
			state = "REFUSED: " + strings.Join(r.Failures, "; ")
		}
		fmt.Printf("pool %d: %d holders, %d unsigned, %d paid, %d refunded, holders cover %s of supply, events %.12s, %s\n",
			r.Pool.ID, r.Holders, r.Unsigned, r.Paid, r.Refunded, r.Coverage(), p.PoolDigests[r.Pool.ID], state)
	}
	events, attrs := p.Events()
	fmt.Printf("selected: %d accounts, %d movements, %d events, %d attributes\n", len(p.Accounts), len(p.Slots), events, attrs)
	fmt.Printf("left out: %d protected, %d with a refused pool's coins, %d not selected\n", p.Protected, p.RefusedPool, p.Unselected)
	if protection == nil {
		fmt.Println("protected wallets: NOT LOOKED UP; this plan cannot be written")
	} else {
		fmt.Printf("protected wallets on the site: %s; %d of the selected accounts are protected and allowed\n", protection.Summary(), p.Allowed)
	}
	fmt.Printf("plan digest: %s\n", p.Digest)
}

func printStatus(s poolpayout.Status) {
	fmt.Printf("database: %d events stored, %d to add, %d stored outside this selection, %d of the block's own events\n", s.Stored, s.Missing, s.Other, s.OwnEvents)
	fmt.Printf("database: %d ready reports to mark stale, new lookup rows: %s\n", s.Reports, strings.Join(s.NewLookups, ", "))
}
