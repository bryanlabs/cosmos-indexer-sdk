// Package taxsupply checks privately exported daily bank balances offline.
// It does not discover accounts, fetch chain state, or certify export coverage.
// Which stored rows count, and how their holdings decode, comes from taxapi,
// the code that serves them.
package taxsupply

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// Row is one tax_balance_days row as stored. Holdings is the jsonb text the
// balance build wrote; only its liquid map is summed. Delegations, unbonding
// and rewards are never added: their bank tokens sit in module accounts.
type Row struct {
	Day          string
	Height       int64
	AnchorHeight int64
	Status       string
	Reason       string
	Holdings     string
}

// Account is one stored address (tax_balance_days.address) and its rows.
type Account struct {
	Address string
	Rows    []Row
}

// Source says where an independent figure was read: the chain id, the height
// and block hash it was read at, and a label naming the source.
type Source struct {
	ChainID   string
	Height    int64
	BlockHash string
	Label     string
}

// Supply is the chain's bank total supply of the denomination.
type Supply struct {
	Amount string
	Source Source
}

// ModuleBalance is a filtered module account's bank balances read from chain
// state, never from stored rows. Bank holds bank coins only.
type ModuleBalance struct {
	Name    string
	Address string
	Bank    map[string]string
	Source  Source
}

// Block is the block the stored rows close the day at, from the same indexed
// blocks the balance build used: the last block before the next UTC midnight.
// NextTime is the time of the block after it.
type Block struct {
	Height   int64
	Hash     string
	Time     string
	NextTime string
}

// Build is the chain's tax_balance_builds row, read in the same snapshot as
// the rows.
type Build struct {
	FromDay      string
	ToDay        string
	BuildingFrom string
	AppendingTo  string
}

// Input is one chain (the stored chain key, such as "mainnet"), denomination
// and UTC day. InventoryComplete asserts that Accounts lists every bank
// account other than the filtered modules, deferred wallets included; this
// package cannot establish it.
type Input struct {
	Chain             string
	ChainID           string
	Day               string
	Denom             string
	Close             Block
	Build             Build
	InventoryComplete bool
	Supply            Supply
	Modules           []ModuleBalance
	Accounts          []Account
}

// SourceUsed is the provenance of one independent figure in a result.
type SourceUsed struct {
	Figure string
	Source
}

// Result omits amounts and addresses. Matched means only that the supplied
// rows and figures reconcile under the inventory assertion.
type Result struct {
	Status          string
	Issues          []string
	AccountsChecked int
	ModulesChecked  int
	ChainID         string
	Day             string
	Height          int64
	BlockHash       string
	Sources         []SourceUsed
}

func day(s string) (time.Time, error) { return time.Parse("2006-01-02", s) }

// amount accepts only the text big.Int.String writes for a non-negative
// integer, which is all the balance build and a bank query emit.
func amount(s string) (*big.Int, bool) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return nil, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return nil, false
		}
	}
	return new(big.Int).SetString(s, 10)
}

func blockHash(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32
}

// sumCoins adds denom's amount from coins to total. Any malformed entry fails
// the whole map. An absent denomination is zero.
func sumCoins(total *big.Int, coins map[string]string, denom string) bool {
	add := new(big.Int)
	for d, s := range coins {
		n, ok := amount(s)
		if d == "" || !ok {
			return false
		}
		if d == denom {
			add = n
		}
	}
	total.Add(total, add)
	return true
}

// Check selects, for every account, its latest row from the built span's
// first day through Day, as the API does, and sums the liquid amounts the
// API would serve, with each filtered module's bank balance in place of its
// refused rows. Malformed input returns an error without echoing private
// data; missing, refused or inconsistent evidence returns incomplete.
func Check(in Input) (Result, error) {
	r := Result{Status: "incomplete", ChainID: in.ChainID, Day: in.Day, Height: in.Close.Height, BlockHash: in.Close.Hash}
	target, err := day(in.Day)
	if err != nil || in.Denom == "" {
		return r, fmt.Errorf("invalid target day or denomination")
	}
	expected, ok := amount(in.Supply.Amount)
	if !ok {
		return r, fmt.Errorf("invalid expected supply")
	}
	issues := map[string]bool{}
	if !in.InventoryComplete {
		issues["account_inventory_unproven"] = true
	}
	if len(in.Accounts) == 0 {
		issues["missing_accounts"] = true
	}

	if want := taxapi.StoredChainID(in.Chain); want == "" {
		issues["chain_unsupported"] = true
	} else if in.ChainID != want {
		issues["chain_id_mismatch"] = true
	}
	cutoff := target.AddDate(0, 0, 1)
	closeAt, e1 := time.Parse(time.RFC3339Nano, in.Close.Time)
	nextAt, e2 := time.Parse(time.RFC3339Nano, in.Close.NextTime)
	if in.Close.Height <= 0 || !blockHash(in.Close.Hash) || e1 != nil || e2 != nil {
		issues["close_block_invalid"] = true
	} else if !closeAt.Before(cutoff) || nextAt.Before(cutoff) {
		issues["close_block_not_day_end"] = true
	}
	source := func(figure string, s Source) {
		r.Sources = append(r.Sources, SourceUsed{Figure: figure, Source: s})
		switch {
		case s.ChainID == "" || s.Height <= 0 || !blockHash(s.BlockHash) || s.Label == "":
			issues["source_incomplete"] = true
		case s.ChainID != in.ChainID:
			issues["chain_id_mismatch"] = true
		case s.Height != in.Close.Height:
			issues["height_mismatch"] = true
		case !strings.EqualFold(s.BlockHash, in.Close.Hash):
			issues["block_hash_mismatch"] = true
		}
	}
	source("supply", in.Supply.Source)

	var from, to time.Time
	if in.Build.FromDay == "" || in.Build.ToDay == "" {
		issues["built_span_missing"] = true
	} else {
		var e3, e4 error
		from, e3 = day(in.Build.FromDay)
		to, e4 = day(in.Build.ToDay)
		if e3 != nil || e4 != nil {
			return r, fmt.Errorf("invalid built span")
		}
		if target.Before(from) || target.After(to) {
			issues["day_outside_built_span"] = true
		}
	}
	if in.Build.BuildingFrom != "" || in.Build.AppendingTo != "" {
		issues["build_unsettled"] = true
	}

	total := new(big.Int)
	filtered := map[string]string{}
	for _, name := range taxapi.FilteredModules(in.Chain) {
		filtered[taxapi.FilteredModuleAddress(in.Chain, name)] = name
	}
	prefix := sdk.GetConfig().GetBech32AccountAddrPrefix()
	payloads := map[string]string{}
	for _, a := range in.Accounts {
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
			if !to.IsZero() && d.After(to) {
				issues["row_after_built_span"] = true
			}
			if !d.Before(from) && !d.After(target) && (selected == nil || d.After(selectedDay)) {
				selected, selectedDay = row, d
			}
		}
		_, bz, err := bech32.DecodeAndConvert(a.Address)
		if err != nil {
			issues["account_address_invalid"] = true
			continue
		}
		if prev, dup := payloads[string(bz)]; dup {
			if prev == a.Address {
				issues["duplicate_account"] = true
			} else {
				issues["duplicate_account_encoding"] = true
			}
			continue
		}
		payloads[string(bz)] = a.Address
		if canonical, err := bech32.ConvertAndEncode(prefix, bz); err != nil || canonical != a.Address {
			issues["account_address_noncanonical"] = true
			continue
		}
		if !taxapi.StoredDayServed(in.Chain, a.Address, "") {
			continue
		}
		switch {
		case selected == nil:
			issues["missing_stored_row"] = true
			continue
		case selected.Status == taxapi.StoredStatusReindexPending:
			issues["reindex_pending"] = true
			continue
		case selected.Status == taxapi.StoredStatusIncomplete || selected.Status == taxapi.StoredStatusNotReached:
			issues["incomplete_stored_row"] = true
			continue
		case selected.Status != "":
			issues["unknown_row_status"] = true
			continue
		}
		if selected.Height <= 0 || selected.Height > in.Close.Height || (selectedDay.Equal(target) && selected.Height != in.Close.Height) {
			issues["row_height_mismatch"] = true
			continue
		}
		liquid, err := taxapi.StoredLiquid(selected.Holdings)
		if err != nil || !strings.HasPrefix(strings.TrimSpace(selected.Holdings), "{") {
			issues["holdings_undecodable"] = true
			continue
		}
		if !sumCoins(total, liquid, in.Denom) {
			issues["invalid_liquid_amount"] = true
			continue
		}
		r.AccountsChecked++
	}

	named, supplied := map[string]bool{}, map[string]bool{}
	for _, m := range in.Modules {
		source("module:"+m.Name, m.Source)
		dup := named[m.Name]
		named[m.Name] = true
		switch {
		case dup:
			issues["module_balance_duplicate"] = true
			continue
		case taxapi.FilteredModuleAddress(in.Chain, m.Name) == "":
			issues["module_balance_unexpected"] = true
			continue
		case m.Address != taxapi.FilteredModuleAddress(in.Chain, m.Name):
			issues["module_address_mismatch"] = true
			continue
		}
		supplied[m.Name] = true
		if !sumCoins(total, m.Bank, in.Denom) {
			issues["invalid_bank_amount"] = true
			continue
		}
		r.ModulesChecked++
	}
	for _, name := range filtered {
		if !supplied[name] {
			issues["module_balance_missing"] = true
		}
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
