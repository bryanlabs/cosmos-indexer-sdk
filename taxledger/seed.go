package main

import (
	"crypto/sha256"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"

	"github.com/DefiantLabs/cosmos-indexer/taxapi"
	"gorm.io/gorm"
)

// unseededDays writes the accounts with no stored balance day at all that a
// candidate holder list names, or that the blocks indexed between two block
// ids name, to a new private file, and logs their count and the file's
// digest, which a -days-rebuild -days-seed run then pins. It only reads.
func unseededDays(db *gorm.DB, chain, outPath, candidatesPath string, afterID, throughID int64) {
	if candidatesPath == "" && afterID < 0 {
		log.Fatal("-days-unseeded needs -days-unseeded-candidates or -days-unseeded-after-block-id")
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	seen := map[string]bool{}
	var listed []string
	add := func(a string) {
		if !seen[a] {
			seen[a] = true
			listed = append(listed, a)
		}
	}
	if candidatesPath != "" {
		raw, err := os.ReadFile(candidatesPath)
		if err != nil {
			log.Fatal(err)
		}
		for n, line := range strings.Fields(string(raw)) {
			if !strings.HasPrefix(line, "cosmos1") {
				log.Fatalf("-days-unseeded-candidates: line %d is not an account address", n+1)
			}
			add(line)
		}
		log.Printf("unseeded: %d candidate holders listed", len(seen))
	}
	if afterID >= 0 {
		late, err := srv.LateIndexedAddresses("cosmos", afterID, throughID)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("unseeded: blocks with id %d to %d name %d accounts", afterID+1, throughID, len(late))
		for _, a := range late {
			add(a)
		}
	}
	sort.Strings(listed)
	out, err := srv.UnseededAddresses(chain, listed)
	if err != nil {
		log.Fatalf("unseeded: %v", err)
	}
	text := ""
	if len(out) > 0 {
		text = strings.Join(out, "\n") + "\n"
	}
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
	log.Printf("unseeded: %d of %d accounts have no stored day, sha256 %x", len(out), len(listed), sha256.Sum256([]byte(text)))
	fmt.Println(len(out))
}

// backfillSupply sums the built span into the supply rollup and prints what
// it read: counts, timings and the last day's wallet and status counts.
func backfillSupply(db *gorm.DB, chain string, pages int64, write bool) {
	if write {
		if err := taxapi.BalanceHistoryMigrate(db); err != nil {
			log.Fatalf("migrate: %v", err)
		}
	}
	srv := taxapi.NewServer(db, nil, taxapi.DefaultNativeAsset)
	out, err := srv.BackfillSupplyRollup(chain, pages, write, log.Printf)
	if err != nil {
		log.Fatalf("supply rollup backfill: %v", err)
	}
	liquid := sha256.Sum256([]byte(out.Last.Liquid))
	fmt.Printf("{\"days\":%d,\"statements\":%d,\"pages\":%d,\"rows\":%d,\"wallets\":%d,\"longest_ms\":%d,\"written\":%v,\"last_day\":%q,\"last_wallets\":%d,\"last_statuses\":%s,\"last_liquid_sha\":\"%x\"}\n",
		out.Days, out.Statements, out.Pages, out.Rows, out.Wallets, out.Longest.Milliseconds(), out.Written, out.Last.Day.Format("2006-01-02"), out.Last.Wallets, out.Last.Statuses, liquid[:8])
}
