package poolpayout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Protection is which wallets the site's accounts database says a run must
// leave alone. A payout changes a wallet's balances from its first pool
// deposit on, so a wallet is protected whatever period its report or close
// covers. LookupProtected is the only way to get one.
type Protection struct {
	accounts map[string]bool
	bySource map[string]map[string]bool
	allowed  map[string]bool
	// Absent are the optional tables the site has not made yet.
	Absent []string
}

// protectedSource is one kind of record that names wallets. A record can name
// wallets its report no longer lists (a close keeps the report as it was), so
// what it keeps of its own is read as well.
type protectedSource struct {
	name string
	// tables are what the query reads. The site makes them on first use, so an
	// absent one has no record, except in a required source.
	tables   []string
	required bool
	query    string
}

const namedIn = "(regexp_matches(%s::text, 'cosmos1[0-9a-z]+', 'gi'))[1]"

var protectedSources = []protectedSource{
	{name: "saved report", tables: []string{"saved_reports"}, required: true, query: "SELECT unnest(addresses) FROM saved_reports"},
	{name: "entity", tables: []string{"tax_entities"}, required: true, query: "SELECT unnest(addresses) FROM tax_entities"},
	{name: "close", tables: []string{"saved_report_closes"}, query: `SELECT unnest(r.addresses) FROM saved_report_closes c JOIN saved_reports r ON r.id = c.report_id
 UNION ALL SELECT ` + fmt.Sprintf(namedIn, "query") + ` FROM saved_report_closes`},
	{name: "shared report", tables: []string{"tax_report_shares"}, query: `SELECT unnest(r.addresses) FROM tax_report_shares s JOIN saved_reports r ON r.id = s.report_id
 UNION ALL SELECT ` + fmt.Sprintf(namedIn, "snapshot") + ` FROM tax_report_shares`},
	{name: "scheduled close", tables: []string{"tax_close_schedules", "tax_close_package_runs"}, query: `SELECT unnest(r.addresses) FROM tax_close_schedules s JOIN saved_reports r ON r.id = s.report_id
 UNION ALL SELECT unnest(e.addresses) FROM tax_close_schedules s JOIN tax_entities e ON e.id = s.entity_id
 UNION ALL SELECT unnest(r.addresses) FROM tax_close_package_runs p JOIN saved_reports r ON r.id IN (p.report_id, p.package_report_id)
 UNION ALL SELECT ` + fmt.Sprintf(namedIn, "manifest") + ` FROM tax_close_package_runs`},
}

// LookupProtected reads, in one read-only transaction on the site's accounts
// database, every wallet in a saved or shared report, a period close, a
// scheduled close or an entity. allowed are the protected wallets the operator
// lists to be stored all the same. Anything it cannot read is an error.
func LookupProtected(ctx context.Context, site *sql.DB, allowed map[string]bool) (*Protection, error) {
	if site == nil {
		return nil, fmt.Errorf("the site's accounts database is required to look up protected wallets")
	}
	p := &Protection{accounts: map[string]bool{}, bySource: map[string]map[string]bool{}, allowed: allowed}
	err := inTx(ctx, site, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(tx *sql.Tx) error {
		for _, s := range protectedSources {
			p.bySource[s.name] = map[string]bool{}
			var absent []string
			for _, table := range s.tables {
				var there bool
				if err := tx.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&there); err != nil {
					return err
				}
				if !there {
					absent = append(absent, table)
				}
			}
			if s.required && len(absent) > 0 {
				return fmt.Errorf("it has no table %s", strings.Join(absent, ", "))
			}
			if len(absent) > 0 && len(absent) < len(s.tables) {
				return fmt.Errorf("it has only some of the tables of a %s", s.name)
			}
			if p.Absent = append(p.Absent, absent...); len(absent) > 0 {
				continue
			}
			wallets, err := queryStrings(ctx, tx, "SELECT DISTINCT coalesce(w, '') FROM ("+s.query+") AS x(w)")
			if err != nil {
				return fmt.Errorf("%s: %w", s.name, err)
			}
			for _, w := range wallets {
				if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
					p.accounts[w], p.bySource[s.name][w] = true, true
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("protected wallets: the site's accounts database: %w", err)
	}
	return p, nil
}

// Protects reports whether a run must leave the wallet alone.
func (p *Protection) Protects(addr string) bool { return p.accounts[addr] && !p.allowed[addr] }

// Count is how many of the accounts are protected, and how many of those the
// operator allowed.
func (p *Protection) Count(accounts []string) (protected, allowed int) {
	for _, a := range accounts {
		if p.accounts[a] {
			protected++
			if p.allowed[a] {
				allowed++
			}
		}
	}
	return protected, allowed
}

// Summary counts the site's wallets by the kind of record that names them.
func (p *Protection) Summary() string {
	parts := []string{fmt.Sprintf("%d wallets", len(p.accounts))}
	for _, s := range protectedSources {
		parts = append(parts, fmt.Sprintf("%d by %s", len(p.bySource[s.name]), s.name))
	}
	if len(p.Absent) > 0 {
		parts = append(parts, "not made yet: "+strings.Join(p.Absent, " "))
	}
	return strings.Join(parts, ", ")
}

// digest pins the holders left out and the ones allowed in, not wallets that
// hold no pool coin.
func (p *Protection) digest(holders []*Holder) string {
	var lines strings.Builder
	for _, h := range holders {
		if p.accounts[h.Address] {
			fmt.Fprintln(&lines, h.Address, p.allowed[h.Address])
		}
	}
	return sha([]byte(lines.String()))
}

// guard looks the accounts up again and refuses when one is protected now.
func guard(ctx context.Context, site *sql.DB, allowed map[string]bool, accounts []string) error {
	now, err := LookupProtected(ctx, site, allowed)
	if err != nil {
		return err
	}
	if protected, ok := now.Count(accounts); protected > ok {
		return fmt.Errorf("%d of the accounts are %w", protected-ok, errProtected)
	}
	return nil
}

var errProtected = errors.New("in a saved, shared or scheduled report, a close or an entity")
