package main

import (
	"errors"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi"
	"gorm.io/gorm"
)

func validateStaleFlags(dry, baseline, long bool, hold, release, reason, by string, other bool) error {
	ops := 0
	for _, on := range []bool{dry, baseline, long, hold != "", release != ""} {
		if on {
			ops++
		}
	}
	switch {
	case ops > 1 || (ops == 1 && !baseline && other):
		return errors.New("-days-stale-dry-run, -days-stale-baseline, -days-stale-long, -days-hold-add and -days-hold-release each run on their own")
	case hold != "" && (strings.TrimSpace(reason) == "" || strings.TrimSpace(by) == ""):
		return errors.New("-days-hold-add needs -days-hold-reason and -days-hold-by")
	case hold == "" && (reason != "" || by != ""):
		return errors.New("-days-hold-reason and -days-hold-by belong to -days-hold-add")
	}
	return nil
}

// dryRunStale prints what the next run would queue, as counts.
func dryRunStale(db *gorm.DB, chain string, opts taxapi.StaleOptions) {
	p, err := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset).StaleDryRun(chain, "cosmos", opts)
	if err != nil {
		log.Fatalf("balance days: %v", err)
	}
	if p.NoStart {
		log.Print("changed history: no start is stored, so the next run only sets one and queues nothing new")
	} else {
		log.Printf("changed history: %d blocks and %d transactions of stored days changed since %s", p.Blocks, p.Txes, p.Since.UTC().Format(time.RFC3339))
	}
	log.Printf("changed history: queue of %d accounts, %d from earlier runs and %d new", p.Total(), p.Queued, p.Found)
	log.Printf("changed history: %d to walk and rebuild where they differ, %d of them without a stored day", p.Rebuild, p.First)
	why := make([]string, 0, len(p.Held))
	for r := range p.Held {
		why = append(why, r)
	}
	sort.Strings(why)
	for _, r := range why {
		log.Printf("changed history: %d held: %s", p.Held[r], r)
	}
	log.Printf("changed history: %d changes name no block; nothing was written", p.Unnamed)
}

// holdDays sets or releases permanent holds from a list file and prints
// counts only.
func holdDays(db *gorm.DB, chain, add, release, reason, by string) {
	path := add + release
	raw, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	if err := taxapi.BalanceHoldMigrate(db); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	srv, listed := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset), strings.Fields(string(raw))
	if add != "" {
		r, err := srv.HoldBalanceDays(chain, "cosmos", listed, reason, by)
		if err != nil {
			log.Fatalf("balance days hold: %v", err)
		}
		log.Printf("balance days: %d accounts listed, %d newly held, %d held before", r.Listed, r.Changed, r.Listed-r.Changed)
		return
	}
	r, err := srv.ReleaseBalanceDays(chain, "cosmos", listed)
	if err != nil {
		log.Fatalf("balance days release: %v", err)
	}
	log.Printf("balance days: %d accounts listed, %d released, %d were not held", r.Listed, r.Changed, r.Listed-r.Changed)
}
