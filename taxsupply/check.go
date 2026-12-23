// Package taxsupply checks privately exported daily bank balances offline.
// It does not read the database or chain state itself; the taxsupplyverify
// command fills Input from both. Which stored rows count, and how their holdings decode, comes from taxapi,
// the code that serves them.
package taxsupply

import (
	"crypto/sha256"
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

// Holder is one account the chain's bank lists as holding the denomination
// at the closing block, with its bank amount.
type Holder struct {
	Address string
	Amount  string
}

// Owners is the chain's own list of every holder of the denomination at the
// closing block (bank DenomOwners), an inventory independent of the stored
// rows. Complete says the listing was read to its last page.
type Owners struct {
	Holders  []Holder
	Complete bool
	Source   Source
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
// and UTC day. InventoryComplete asserts that Accounts lists every stored
// account, deferred wallets included; this package cannot establish it.
//
// Owners, when given, is the chain's independent holder inventory. Every
// holder is then compared with its stored liquid balance, and every stored
// account given with a balance must be a holder. Without InventoryComplete
// that leaves stored accounts never given unchecked (stored_universe_unproven).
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
	Owners            *Owners
	Accounts          []Account
	// TipPayees are the account addresses of validators' consensus keys.
	// The fee market pays each transaction's tip to the block proposer's
	// consensus address as an account, in transaction events the index does
	// not keep, so these accounts are named in Differences.
	TipPayees []string
	// ConsensusAccounts is taxapi.ConsensusAccounts as the API reads it:
	// the stored days of these accounts are refused, so they count as
	// unknown. A tip payee missing from it is an issue, since the API would
	// serve that account's stored days.
	ConsensusAccounts []string
}

// SourceUsed is the provenance of one independent figure in a result.
type SourceUsed struct {
	Figure string
	Source
}

// Result omits addresses and per-account amounts. Status is one of:
//
//   - matched: every account is known and the figures reconcile exactly
//     under the inventory assertion.
//   - bounded: everything known reconciles, but UnknownAccounts stored rows
//     in force say the balance is not known (incomplete, not reached, or
//     fenced for reindex). They are never counted as zero, so the day is not
//     fully reconciled.
//   - mismatch: a difference unknown rows cannot explain.
//   - incomplete: evidence is missing or inconsistent; Issues says which.
//
// Difference is supply minus the computed total, an aggregate, and is set
// only for a sum mismatch.
type Result struct {
	Status          string
	Issues          []string
	AccountsChecked int
	ModulesChecked  int
	FilteredSkipped int
	UnknownAccounts int
	UnknownByStatus map[string]int

	OwnersListed           int
	OwnersEqual            int
	OwnersDiffer           int
	OwnersDifferTipPayee   int
	OwnersUnknown          int
	OwnersWithoutStoredRow int
	OwnersNotGiven         int
	StoredHoldingNotOwner  int
	ModuleOwnerDisagree    int

	// Differences describes up to maxDifferences holders whose stored
	// balance differs, without their address or amounts.
	Differences []Difference
	// MissingRowHashes are address hashes of holders with no stored row in
	// the built span, up to maxDifferences.
	MissingRowHashes []string
	// OwnersGapSign and OwnersGapDigits describe the listed holders' total
	// against supply: -1 under, +1 over, and the gap's decimal digits.
	OwnersGapSign   int
	OwnersGapDigits int

	Difference string
	ChainID    string
	Day        string
	Height     int64
	BlockHash  string
	Sources    []SourceUsed
}

// UnknownConsensusAccount is the UnknownByStatus key of a validator
// consensus-key account, whose stored days the API refuses whatever their
// status.
const UnknownConsensusAccount = "consensus_account"

// maxDifferences caps Result.Differences.
const maxDifferences = 500

// Difference characterises one holder whose stored liquid balance differs
// from the chain's: a hash of the address (first 16 hex of SHA-256), its
// account byte length (20 for a key or module account, 32 for a derived
// one), the stored row used, which side is larger, and how many decimal
// digits the gap has.
type Difference struct {
	AddressHash     string
	AccountBytes    int
	RowDay          string
	RowHeight       int64
	RowAnchorHeight int64
	StoredLarger    bool
	GapDigits       int
	TipPayee        bool
}

func addressHash(addr string) string {
	sum := sha256.Sum256([]byte(addr))
	return hex.EncodeToString(sum[:8])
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

// coinAmount is denom's amount in coins. Any malformed entry fails the whole
// map. An absent denomination is zero.
func coinAmount(coins map[string]string, denom string) (*big.Int, bool) {
	out := new(big.Int)
	for d, s := range coins {
		n, ok := amount(s)
		if d == "" || !ok {
			return nil, false
		}
		if d == denom {
			out = n
		}
	}
	return out, true
}

// unknownStatuses are the stored statuses that say the balance is not known.
// Each account in force under one is counted, never taken as zero.
var unknownStatuses = map[string]bool{
	taxapi.StoredStatusIncomplete:     true,
	taxapi.StoredStatusNotReached:     true,
	taxapi.StoredStatusReindexPending: true,
}

// decision is one stored account's decision at the target day.
type decision struct {
	known  bool
	liquid *big.Int
	row    Row
	bytes  int
}

// Check selects, for every account, its latest row from the built span's
// first day through Day, as the API does, and decides it as the API would
// serve it. A filtered module's rows are refused whatever their status (a
// blank one can predate the refusal); its bank balance from chain state at
// the closing block stands in. Without Owners the liquid amounts are summed
// against total supply; with Owners each holder is compared one to one.
// Malformed input returns an error without echoing private data.
func Check(in Input) (Result, error) {
	r := Result{Status: "incomplete", ChainID: in.ChainID, Day: in.Day, Height: in.Close.Height, BlockHash: in.Close.Hash, UnknownByStatus: map[string]int{}}
	target, err := day(in.Day)
	if err != nil || in.Denom == "" {
		return r, fmt.Errorf("invalid target day or denomination")
	}
	expected, ok := amount(in.Supply.Amount)
	if !ok {
		return r, fmt.Errorf("invalid expected supply")
	}
	issues := map[string]bool{}
	differs := false
	switch {
	case in.InventoryComplete:
	case in.Owners == nil:
		issues["account_inventory_unproven"] = true
	default:
		issues["stored_universe_unproven"] = true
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
	// canonical records addr's account bytes in seen and returns the issue
	// when addr is not the one lower-case account-prefix encoding of bytes
	// not seen before.
	canonical := func(addr string, seen map[string]string, dup string) string {
		_, bz, err := bech32.DecodeAndConvert(addr)
		if err != nil {
			return "account_address_invalid"
		}
		if prev, ok := seen[string(bz)]; ok {
			if prev == addr {
				return dup
			}
			return dup + "_encoding"
		}
		seen[string(bz)] = addr
		if c, err := bech32.ConvertAndEncode(prefix, bz); err != nil || c != addr {
			return "account_address_noncanonical"
		}
		return ""
	}
	consensus := map[string]bool{}
	for _, a := range in.ConsensusAccounts {
		consensus[a] = true
	}
	for _, a := range in.TipPayees {
		if !consensus[a] {
			issues["consensus_account_unrecorded"] = true
		}
	}
	payloads := map[string]string{}
	decided := map[string]decision{}
	missing := map[string]bool{}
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
		if issue := canonical(a.Address, payloads, "duplicate_account"); issue != "" {
			issues[issue] = true
			continue
		}
		if _, isModule := filtered[a.Address]; isModule {
			if taxapi.StoredDayServed(in.Chain, a.Address, "", false) {
				return r, fmt.Errorf("filtered module served from stored rows")
			}
			r.FilteredSkipped++
			continue
		}
		if consensus[a.Address] {
			if taxapi.StoredDayServed(in.Chain, a.Address, "", true) {
				return r, fmt.Errorf("consensus account served from stored rows")
			}
			decided[a.Address] = decision{}
			r.UnknownAccounts++
			r.UnknownByStatus[UnknownConsensusAccount]++
			continue
		}
		switch {
		case selected == nil:
			missing[a.Address] = true
			if in.Owners == nil {
				issues["missing_stored_row"] = true
			}
			continue
		case unknownStatuses[selected.Status]:
			decided[a.Address] = decision{}
			r.UnknownAccounts++
			r.UnknownByStatus[selected.Status]++
			continue
		case !taxapi.StoredDayServed(in.Chain, a.Address, selected.Status, false):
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
		n, ok := coinAmount(liquid, in.Denom)
		if !ok {
			issues["invalid_liquid_amount"] = true
			continue
		}
		_, bz, _ := bech32.DecodeAndConvert(a.Address)
		decided[a.Address] = decision{known: true, liquid: n, row: *selected, bytes: len(bz)}
		total.Add(total, n)
		r.AccountsChecked++
	}

	named, supplied := map[string]bool{}, map[string]*big.Int{}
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
		n, ok := coinAmount(m.Bank, in.Denom)
		if !ok {
			issues["invalid_bank_amount"] = true
			continue
		}
		supplied[m.Name] = n
		total.Add(total, n)
		r.ModulesChecked++
	}
	for _, name := range filtered {
		if supplied[name] == nil {
			issues["module_balance_missing"] = true
		}
	}

	if o := in.Owners; o != nil {
		source("owners", o.Source)
		if !o.Complete {
			issues["owners_listing_incomplete"] = true
		}
		listed := new(big.Int)
		tip := map[string]bool{}
		for _, a := range in.TipPayees {
			tip[a] = true
		}
		seen := map[string]string{}
		holders := map[string]bool{}
		for _, h := range o.Holders {
			if issue := canonical(h.Address, seen, "owner_duplicate"); issue != "" {
				issues[strings.Replace(issue, "account_", "owner_", 1)] = true
				continue
			}
			n, ok := amount(h.Amount)
			if !ok {
				issues["owner_amount_invalid"] = true
				continue
			}
			holders[h.Address] = true
			listed.Add(listed, n)
			r.OwnersListed++
			if name, isModule := filtered[h.Address]; isModule {
				if m := supplied[name]; m != nil && m.Cmp(n) != 0 {
					r.ModuleOwnerDisagree++
					issues["module_owner_disagree"] = true
				}
				continue
			}
			acc, ok := decided[h.Address]
			switch {
			case missing[h.Address]:
				r.OwnersWithoutStoredRow++
				issues["missing_stored_row"] = true
				if len(r.MissingRowHashes) < maxDifferences {
					r.MissingRowHashes = append(r.MissingRowHashes, addressHash(h.Address))
				}
			case !ok:
				r.OwnersNotGiven++
				issues["owner_not_exported"] = true
			case !acc.known:
				r.OwnersUnknown++
			case acc.liquid.Cmp(n) == 0:
				r.OwnersEqual++
			default:
				r.OwnersDiffer++
				differs = true
				if tip[h.Address] {
					r.OwnersDifferTipPayee++
				}
				if len(r.Differences) < maxDifferences {
					gap := new(big.Int).Sub(acc.liquid, n)
					r.Differences = append(r.Differences, Difference{
						AddressHash: addressHash(h.Address), AccountBytes: acc.bytes,
						RowDay: acc.row.Day, RowHeight: acc.row.Height, RowAnchorHeight: acc.row.AnchorHeight,
						StoredLarger: gap.Sign() > 0, GapDigits: len(new(big.Int).Abs(gap).String()), TipPayee: tip[h.Address],
					})
				}
			}
		}
		// The bank's holders add up to its supply; if they do not, the
		// listing is not the whole inventory.
		if gap := new(big.Int).Sub(listed, expected); gap.Sign() != 0 {
			issues["owners_do_not_sum_to_supply"] = true
			r.OwnersGapSign, r.OwnersGapDigits = gap.Sign(), len(new(big.Int).Abs(gap).String())
		}
		for name, n := range supplied {
			if n.Sign() > 0 && !holders[taxapi.FilteredModuleAddress(in.Chain, name)] {
				r.ModuleOwnerDisagree++
				issues["module_owner_disagree"] = true
			}
		}
		for addr, acc := range decided {
			if acc.known && acc.liquid.Sign() > 0 && !holders[addr] {
				r.StoredHoldingNotOwner++
				differs = true
			}
		}
	}

	for issue := range issues {
		r.Issues = append(r.Issues, issue)
	}
	sort.Strings(r.Issues)
	switch {
	case differs:
		r.Status = "mismatch"
	case len(r.Issues) != 0:
	case in.Owners != nil && r.UnknownAccounts == 0:
		r.Status = "matched"
	case in.Owners != nil:
		r.Status = "bounded"
	case r.UnknownAccounts == 0 && total.Cmp(expected) == 0:
		r.Status = "matched"
	case r.UnknownAccounts == 0 || total.Cmp(expected) > 0:
		// Unknown balances are never negative, so a known total above
		// supply is wrong whatever they hold.
		r.Status = "mismatch"
		r.Difference = new(big.Int).Sub(expected, total).String()
	default:
		r.Status = "bounded"
	}
	return r, nil
}
