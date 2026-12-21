// Package taxsupply checks privately exported daily bank balances offline.
// It does not discover accounts, fetch chain state, or certify export coverage.
package taxsupply

import (
	"fmt"
	"math/big"
	"sort"
	"time"
)

// Row is a stored balance-day change point. Liquid is the stored holdings'
// liquid map in integer base units. Delegations, unbonding and rewards must
// NOT be added: their bank tokens already reside in module accounts.
type Row struct {
	Day    string
	Status string
	Liquid map[string]string
}

// Account is one distinct bank account, including module accounts. ID is an
// opaque private identifier. The same account must never appear under aliases.
// Empty balances require an explicit exact row, not an absent row.
type Account struct {
	ID   string
	Rows []Row
}

// Input must describe one chain, denomination and UTC day-end from a consistent
// private export. RequiredModules is a reviewed, chain/version-specific manifest
// of module account IDs, not merely the modules seen in the exported rows.
// InventoryComplete includes ordinary accounts and deferred/missing wallets;
// ModuleInventoryComplete attests that the required manifest itself is complete.
// Neither assertion can be established by this primitive.
type Input struct {
	Day                     string
	Denom                   string
	ExpectedSupply          string
	InventoryComplete       bool
	ModuleInventoryComplete bool
	RequiredModules         []string
	Accounts                []Account
}

// Result deliberately omits amounts and account identifiers. Matched means
// only that the supplied exact inputs reconcile under the caller's coverage
// assertions, not that chain coverage was independently proven.
type Result struct {
	Status          string // incomplete, mismatch, matched
	Issues          []string
	AccountsChecked int
}

func day(s string) (time.Time, error) { return time.Parse("2006-01-02", s) }

func amount(s string) (*big.Int, bool) {
	if s == "" {
		return nil, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return nil, false
		}
	}
	n, ok := new(big.Int).SetString(s, 10)
	return n, ok
}

// Check selects the latest row on or before Day for every account. A status
// row stays in force until a later exact row replaces it. Future rows cannot
// clear a fence. Malformed input returns an error without echoing private data;
// missing/incomplete evidence returns incomplete even if its partial sum matches.
func Check(in Input) (Result, error) {
	r := Result{Status: "incomplete"}
	target, err := day(in.Day)
	if err != nil || in.Denom == "" {
		return r, fmt.Errorf("invalid target day or denomination")
	}
	expected, ok := amount(in.ExpectedSupply)
	if !ok {
		return r, fmt.Errorf("invalid expected supply")
	}
	issues := map[string]bool{}
	if !in.InventoryComplete {
		issues["account_inventory_unproven"] = true
	}
	if !in.ModuleInventoryComplete || len(in.RequiredModules) == 0 {
		issues["module_inventory_unproven"] = true
	}
	required := map[string]bool{}
	for _, id := range in.RequiredModules {
		if id == "" || required[id] {
			return r, fmt.Errorf("invalid or duplicate required module")
		}
		required[id] = true
	}
	seen := map[string]bool{}
	total := new(big.Int)
	for _, a := range in.Accounts {
		if a.ID == "" || seen[a.ID] {
			return r, fmt.Errorf("invalid or duplicate account")
		}
		seen[a.ID] = true
		dates := map[string]bool{}
		var selected *Row
		var selectedDay time.Time
		for i := range a.Rows {
			row := &a.Rows[i]
			d, e := day(row.Day)
			if e != nil || dates[row.Day] {
				return r, fmt.Errorf("invalid or duplicate stored day")
			}
			dates[row.Day] = true
			if !d.After(target) && (selected == nil || d.After(selectedDay)) {
				selected, selectedDay = row, d
			}
		}
		if selected == nil {
			issues["missing_stored_row"] = true
			continue
		}
		if selected.Status != "" {
			issues["incomplete_stored_row"] = true
			continue
		}
		if selected.Liquid == nil {
			issues["missing_liquid_map"] = true
			continue
		}
		// Validate all liquid amounts, including other denominations, so malformed
		// evidence cannot silently be accepted as an exact stored row.
		for denom, s := range selected.Liquid {
			n, valid := amount(s)
			if denom == "" || !valid {
				return r, fmt.Errorf("invalid liquid amount")
			}
			if denom == in.Denom {
				total.Add(total, n)
			}
		}
		r.AccountsChecked++
	}
	for id := range required {
		if !seen[id] {
			issues["missing_required_module"] = true
		}
	}
	if len(in.Accounts) == 0 {
		issues["missing_accounts"] = true
	}
	for issue := range issues {
		r.Issues = append(r.Issues, issue)
	}
	sort.Strings(r.Issues)
	if len(r.Issues) != 0 {
		return r, nil
	}
	r.Status = "mismatch"
	if total.Cmp(expected) == 0 {
		r.Status = "matched"
	}
	return r, nil
}
