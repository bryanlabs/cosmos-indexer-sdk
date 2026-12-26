package main

import (
	"context"
	"database/sql"
	"fmt"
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

func undo(ctx context.Context, o options) error {
	rb, err := poolpayout.ReadRollback(o.undo)
	if err != nil {
		return err
	}
	db, err := connect()
	if err != nil {
		return err
	}
	done, err := poolpayout.Undo(ctx, db, rb, o.keepStale)
	if err != nil {
		return err
	}
	if done.AlreadyGone {
		fmt.Println("undo: none of the run's rows are stored")
	} else {
		fmt.Printf("undo: %d events, %d rows removed, %d reports restored, %d reports marked stale\n", done.Events, done.Rows, done.Restored, done.Marked)
		if err := settle(ctx, db, done.Accounts, o.settle); err != nil {
			return err
		}
	}
	removed, err := poolpayout.RemoveLookups(ctx, db, rb)
	if err != nil {
		return err
	}
	fmt.Printf("undo: %d of %d added event types and attribute keys removed\n", removed, len(rb.Types)+len(rb.Keys))
	return nil
}

func settle(ctx context.Context, db *sql.DB, accounts []string, wait time.Duration) error {
	marked, pending, err := poolpayout.SettleReports(ctx, db, accounts, time.Now().Add(time.Minute), wait)
	if err != nil {
		return err
	}
	fmt.Printf("reports: %d finished meanwhile and marked stale, %d still building\n", marked, pending)
	if pending > 0 {
		return fmt.Errorf("the run is committed, but %d reports still being built may show the rows from before it until they are a day old", pending)
	}
	return nil
}

func printPlan(p *poolpayout.Plan) {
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
	fmt.Printf("plan digest: %s\n", p.Digest)
}

func printStatus(s poolpayout.Status) {
	fmt.Printf("database: %d events stored, %d to add, %d stored outside this selection, %d of the block's own events\n", s.Stored, s.Missing, s.Other, s.OwnEvents)
	fmt.Printf("database: %d ready reports to mark stale, new lookup rows: %s\n", s.Reports, strings.Join(s.NewLookups, ", "))
}
