package taxsupply

import (
	"bytes"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/DefiantLabs/cosmos-indexer/taxapi"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

const (
	closeHash = "AA00000000000000000000000000000000000000000000000000000000000001"
	otherHash = "BB00000000000000000000000000000000000000000000000000000000000002"
)

func synthAddr(t *testing.T, hrp string, b byte) string {
	t.Helper()
	a, err := bech32.ConvertAndEncode(hrp, bytes.Repeat([]byte{b}, 20))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func ints(kv ...string) map[string]*big.Int {
	if len(kv) == 0 {
		return nil
	}
	m := map[string]*big.Int{}
	for i := 0; i < len(kv); i += 2 {
		n, _ := new(big.Int).SetString(kv[i+1], 10)
		m[kv[i]] = n
	}
	return m
}

// stored is the holdings text the production balance build writes.
func stored(t *testing.T, liquid, delegations, unbonding map[string]*big.Int) string {
	t.Helper()
	s, err := taxapi.EncodeStoredHoldings(liquid, delegations, unbonding)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func src(label string) Source {
	return Source{ChainID: "cosmoshub-4", Height: 300, BlockHash: closeHash, Label: label}
}

// fixture: wallet 0 carries a 2026-01-01 row forward past a later 2026-01-04
// row; wallet 1 is exact with only delegations (no liquid key); wallet 2 is
// exact and empty on the target day; the mint account has an old blank-status
// row that the API refuses, so its bank balance comes from chain state.
func fixture(t *testing.T) Input {
	t.Helper()
	val := synthAddr(t, "cosmosvaloper", 9)
	mint := taxapi.FilteredModuleAddress("mainnet", "mint")
	in := Input{
		Chain: "mainnet", ChainID: "cosmoshub-4", Day: "2026-01-03", Denom: "uatom",
		Close:             Block{Height: 300, Hash: closeHash, Time: "2026-01-03T23:59:55Z", NextTime: "2026-01-04T00:00:01Z"},
		Build:             Build{FromDay: "2026-01-01", ToDay: "2026-01-05"},
		InventoryComplete: true,
		Supply:            Supply{Amount: "900719925474100000000000000005030", Source: src("bank total supply")},
		Accounts: []Account{
			{Address: synthAddr(t, "cosmos", 1), Rows: []Row{
				{Day: "2026-01-04", Height: 400, AnchorHeight: 500, Holdings: stored(t, ints("uatom", "999"), nil, nil)},
				{Day: "2026-01-01", Height: 100, AnchorHeight: 500, Holdings: stored(t, ints("uatom", "900719925474100000000000000000000", "ibc/X", "123"), ints(val, "70"), ints(val, "8"))},
			}},
			{Address: synthAddr(t, "cosmos", 2), Rows: []Row{
				{Day: "2026-01-02", Height: 200, AnchorHeight: 500, Holdings: stored(t, nil, ints(val, "5"), nil)},
			}},
			{Address: synthAddr(t, "cosmos", 3), Rows: []Row{
				{Day: "2026-01-03", Height: 300, AnchorHeight: 500, Holdings: stored(t, nil, nil, nil)},
			}},
			{Address: mint, Rows: []Row{
				{Day: "2026-01-01", Height: 100, AnchorHeight: 500, Holdings: stored(t, ints("uatom", "777"), nil, nil)},
			}},
		},
	}
	for _, name := range taxapi.FilteredModules("mainnet") {
		bank := map[string]string{}
		switch name {
		case "bonded_tokens_pool":
			bank["uatom"] = "5000"
		case "distribution":
			bank["uatom"], bank["ibc/X"] = "30", "4"
		}
		in.Modules = append(in.Modules, ModuleBalance{Name: name, Address: taxapi.FilteredModuleAddress("mainnet", name), Bank: bank, Source: src("bank balances")})
	}
	return in
}

func hasIssue(r Result, issue string) bool {
	for _, i := range r.Issues {
		if i == issue {
			return true
		}
	}
	return false
}

func TestProductionRowShapes(t *testing.T) {
	val := synthAddr(t, "cosmosvaloper", 9)
	if got := stored(t, nil, nil, nil); got != "{}" {
		t.Fatalf("empty exact holdings encode as %s", got)
	}
	zero := stored(t, nil, ints(val, "5"), nil)
	if strings.Contains(zero, "liquid") || !strings.HasPrefix(zero, `{"delegations":`) {
		t.Fatalf("zero-liquid holdings shape changed: %s", zero)
	}
	if got := stored(t, ints("uatom", "1"), nil, nil); got != `{"liquid":{"uatom":"1"}}` {
		t.Fatalf("liquid holdings shape changed: %s", got)
	}
	for _, h := range []string{"{}", zero} {
		if m, err := taxapi.StoredLiquid(h); err != nil || m != nil {
			t.Fatalf("zero-liquid holdings decode to %v, %v", m, err)
		}
	}
	if len(taxapi.FilteredModules("mainnet")) == 0 || taxapi.FilteredModules("testnet") != nil {
		t.Fatal("filtered module universe changed")
	}
	for _, name := range taxapi.FilteredModules("mainnet") {
		if a := taxapi.FilteredModuleAddress("mainnet", name); a == "" || taxapi.StoredDayServed("mainnet", a, "", false) {
			t.Fatalf("filtered module %s served from stored rows", name)
		}
	}
}

func TestExactCarryForwardMatches(t *testing.T) {
	in := fixture(t)
	before := fixture(t)
	r, err := Check(in)
	if err != nil || r.Status != "matched" || r.AccountsChecked != 3 || r.ModulesChecked != len(taxapi.FilteredModules("mainnet")) {
		t.Fatalf("exact check failed: %+v %v", r, err)
	}
	if r.ChainID != "cosmoshub-4" || r.Day != "2026-01-03" || r.Height != 300 || r.BlockHash != closeHash || len(r.Sources) != 1+len(in.Modules) || r.Sources[0].Figure != "supply" {
		t.Fatalf("provenance not reported: %+v", r)
	}
	if !reflect.DeepEqual(in, before) {
		t.Fatal("input mutated")
	}
	in.Supply.Amount = "900719925474100000000000000005031"
	if r, err = Check(in); err != nil || r.Status != "mismatch" {
		t.Fatal("one-unit mismatch lost")
	}
	in = fixture(t)
	in.Chain = "cosmoshub"
	if r, err = Check(in); err != nil || r.Status != "matched" {
		t.Fatal("chain alias not normalised as the API does")
	}
}

// Defect 1: an old blank-status row of a filtered module account was summed
// and could match. The API refuses it; only chain bank state may stand in.
func TestFilteredModuleBlankStatusRowNeverSummed(t *testing.T) {
	in := fixture(t)
	var kept []ModuleBalance
	for _, m := range in.Modules {
		if m.Name != "mint" {
			kept = append(kept, m)
		}
	}
	in.Modules = kept
	in.Supply.Amount = "900719925474100000000000000005807"
	r, err := Check(in)
	if err != nil || r.Status != "incomplete" || !hasIssue(r, "module_balance_missing") {
		t.Fatalf("refused module row accepted: %+v %v", r, err)
	}
	in = fixture(t)
	in.Supply.Amount = "900719925474100000000000000005807"
	if r, err = Check(in); err != nil || r.Status != "mismatch" {
		t.Fatalf("stored module row added beside its bank balance: %+v %v", r, err)
	}
}

// Defect 2: an exact row the API serves with no liquid key is zero, and a row
// the API cannot decode is incomplete, never zero.
func TestZeroLiquidExactRowCountsAsZero(t *testing.T) {
	in := fixture(t)
	r, err := Check(in)
	if err != nil || r.Status != "matched" || hasIssue(r, "missing_liquid_map") {
		t.Fatalf("zero-liquid exact row not zero: %+v %v", r, err)
	}
	for _, h := range []string{"", "null", `{"liquid":`, `{"liquid":{"uatom":"1e3"}}`} {
		in = fixture(t)
		in.Accounts[1].Rows[0].Holdings = h
		if r, err = Check(in); err != nil || r.Status != "incomplete" || !hasIssue(r, "holdings_undecodable") {
			t.Fatalf("undecodable holdings %q accepted: %+v %v", h, r, err)
		}
	}
}

func TestEveryIssueCode(t *testing.T) {
	row := func(in *Input, i int) *Row { return &in.Accounts[i].Rows[0] }
	module := func(in *Input, name string) *ModuleBalance {
		for i := range in.Modules {
			if in.Modules[i].Name == name {
				return &in.Modules[i]
			}
		}
		t.Fatal("no module " + name)
		return nil
	}
	tests := []struct {
		name   string
		change func(*Input)
		issue  string
	}{
		{"inventory unproven", func(in *Input) { in.InventoryComplete = false }, "account_inventory_unproven"},
		{"no accounts", func(in *Input) { in.Accounts = nil }, "missing_accounts"},
		{"testnet has no reviewed filter", func(in *Input) { in.Chain = "testnet" }, "chain_unsupported"},
		{"unknown chain", func(in *Input) { in.Chain = "juno" }, "chain_unsupported"},
		{"stored chain id", func(in *Input) { in.ChainID = "cosmoshub-3" }, "chain_id_mismatch"},
		{"supply chain id", func(in *Input) { in.Supply.Source.ChainID = "cosmoshub-3" }, "chain_id_mismatch"},
		{"module chain id", func(in *Input) { module(in, "mint").Source.ChainID = "provider" }, "chain_id_mismatch"},
		{"close height", func(in *Input) { in.Close.Height = 0 }, "close_block_invalid"},
		{"close hash", func(in *Input) { in.Close.Hash = "ab" }, "close_block_invalid"},
		{"close time", func(in *Input) { in.Close.Time = "" }, "close_block_invalid"},
		{"close after midnight", func(in *Input) { in.Close.Time = "2026-01-04T00:00:00Z" }, "close_block_not_day_end"},
		{"next before midnight", func(in *Input) { in.Close.NextTime = "2026-01-03T23:59:59Z" }, "close_block_not_day_end"},
		{"supply label", func(in *Input) { in.Supply.Source.Label = "" }, "source_incomplete"},
		{"module hash", func(in *Input) { module(in, "fee_collector").Source.BlockHash = "" }, "source_incomplete"},
		{"supply height", func(in *Input) { in.Supply.Source.Height = 301 }, "height_mismatch"},
		{"module height", func(in *Input) { module(in, "bonded_tokens_pool").Source.Height = 299 }, "height_mismatch"},
		{"supply hash", func(in *Input) { in.Supply.Source.BlockHash = otherHash }, "block_hash_mismatch"},
		{"module hash differs", func(in *Input) { module(in, "distribution").Source.BlockHash = otherHash }, "block_hash_mismatch"},
		{"no built span", func(in *Input) { in.Build.FromDay = "" }, "built_span_missing"},
		{"day after span", func(in *Input) { in.Build.ToDay = "2026-01-02" }, "day_outside_built_span"},
		{"day before span", func(in *Input) { in.Build.FromDay = "2026-01-04" }, "day_outside_built_span"},
		{"append running", func(in *Input) { in.Build.AppendingTo = "2026-01-06" }, "build_unsettled"},
		{"build running", func(in *Input) { in.Build.BuildingFrom = "2026-01-01" }, "build_unsettled"},
		{"row past span", func(in *Input) {
			in.Accounts[2].Rows = append(in.Accounts[2].Rows, Row{Day: "2026-01-06", Height: 600, Holdings: "{}"})
		}, "row_after_built_span"},
		{"not bech32", func(in *Input) { in.Accounts[2].Address = "not-an-address" }, "account_address_invalid"},
		{"upper case", func(in *Input) { in.Accounts[2].Address = strings.ToUpper(in.Accounts[2].Address) }, "account_address_noncanonical"},
		{"other prefix", func(in *Input) { in.Accounts[2].Address = synthAddr(t, "osmo", 3) }, "account_address_noncanonical"},
		{"same address twice", func(in *Input) { in.Accounts = append(in.Accounts, in.Accounts[2]) }, "duplicate_account"},
		{"same payload upper case", func(in *Input) {
			dup := in.Accounts[0]
			dup.Address = strings.ToUpper(dup.Address)
			in.Accounts = append(in.Accounts, dup)
		}, "duplicate_account_encoding"},
		{"same payload other prefix", func(in *Input) {
			in.Accounts = append(in.Accounts, Account{Address: synthAddr(t, "osmo", 1), Rows: in.Accounts[0].Rows})
		}, "duplicate_account_encoding"},
		{"no rows", func(in *Input) { in.Accounts[2].Rows = nil }, "missing_stored_row"},
		{"only a later row", func(in *Input) { row(in, 2).Day = "2026-01-04" }, "missing_stored_row"},
		{"only a row before the span", func(in *Input) {
			in.Build.FromDay = "2026-01-02"
			in.Accounts[0].Rows = in.Accounts[0].Rows[1:]
		}, "missing_stored_row"},
		{"invented status", func(in *Input) { row(in, 2).Status = "filtered_module" }, "unknown_row_status"},
		{"approximate is not a stored status", func(in *Input) { row(in, 2).Status = "approximate" }, "unknown_row_status"},
		{"target row at another height", func(in *Input) { row(in, 2).Height = 299 }, "row_height_mismatch"},
		{"row closes after the day", func(in *Input) { row(in, 1).Height = 301 }, "row_height_mismatch"},
		{"row without height", func(in *Input) { row(in, 1).Height = 0 }, "row_height_mismatch"},
		{"holdings not json", func(in *Input) { row(in, 2).Holdings = "{" }, "holdings_undecodable"},
		{"holdings null", func(in *Input) { row(in, 2).Holdings = "null" }, "holdings_undecodable"},
		{"amount not integer", func(in *Input) { row(in, 2).Holdings = `{"liquid":{"uatom":"1.5"}}` }, "holdings_undecodable"},
		{"negative liquid", func(in *Input) { row(in, 2).Holdings = `{"liquid":{"uatom":"-1"}}` }, "invalid_liquid_amount"},
		{"signed liquid", func(in *Input) { row(in, 2).Holdings = `{"liquid":{"uatom":"+1"}}` }, "invalid_liquid_amount"},
		{"leading zero", func(in *Input) { row(in, 2).Holdings = `{"liquid":{"uatom":"01"}}` }, "invalid_liquid_amount"},
		{"other denom malformed", func(in *Input) { row(in, 2).Holdings = `{"liquid":{"ibc/X":"-2"}}` }, "invalid_liquid_amount"},
		{"empty denom", func(in *Input) { row(in, 2).Holdings = `{"liquid":{"":"2"}}` }, "invalid_liquid_amount"},
		{"module absent", func(in *Input) { in.Modules = in.Modules[1:] }, "module_balance_missing"},
		{"no module balances", func(in *Input) { in.Modules = nil }, "module_balance_missing"},
		{"unfiltered module", func(in *Input) {
			in.Modules = append(in.Modules, ModuleBalance{Name: "not_bonded_tokens_pool", Bank: map[string]string{"uatom": "1"}, Source: src("bank balances")})
		}, "module_balance_unexpected"},
		{"module twice", func(in *Input) { in.Modules = append(in.Modules, in.Modules[0]) }, "module_balance_duplicate"},
		{"module at a wallet address", func(in *Input) { module(in, "mint").Address = in.Accounts[0].Address }, "module_address_mismatch"},
		{"module bank negative", func(in *Input) { module(in, "distribution").Bank["uatom"] = "-30" }, "invalid_bank_amount"},
		{"module bank other denom", func(in *Input) { module(in, "distribution").Bank["ibc/X"] = "4.0" }, "invalid_bank_amount"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := fixture(t)
			tt.change(&in)
			r, err := Check(in)
			if err != nil || r.Status != "incomplete" || !hasIssue(r, tt.issue) {
				t.Fatalf("want incomplete with %s, got %+v %v", tt.issue, r, err)
			}
		})
	}
}

// Rows the API does not serve as exact are unknown: counted, never zero. A
// day containing one is bounded, not matched, and stays bounded while the
// known total is under supply.
func TestUnknownRowsBoundedNeverZero(t *testing.T) {
	cases := map[string]func(*Input){
		"incomplete": func(in *Input) {
			in.Accounts[2].Rows[0].Status, in.Accounts[2].Rows[0].Reason = taxapi.StoredStatusIncomplete, "r"
		},
		"not_reached": func(in *Input) {
			in.Accounts[2].Rows[0].Status, in.Accounts[2].Rows[0].Reason = taxapi.StoredStatusNotReached, "r"
		},
		"reindex_pending": func(in *Input) {
			in.Accounts[2].Rows = []Row{
				{Day: "2026-01-01", Height: 100, Holdings: "{}"},
				{Day: "2026-01-02", Status: taxapi.StoredStatusReindexPending, Reason: "r", Holdings: "{}"},
				{Day: "2026-01-04", Height: 400, Holdings: "{}"},
			}
		},
	}
	for status, change := range cases {
		in := fixture(t)
		change(&in)
		r, err := Check(in)
		if err != nil || r.Status != "bounded" || r.UnknownAccounts != 1 || r.UnknownByStatus[status] != 1 || r.AccountsChecked != 2 {
			t.Fatalf("%s row not bounded: %+v %v", status, r, err)
		}
		// Known total above supply is a mismatch whatever unknowns hold.
		in.Supply.Amount = "900719925474100000000000000005029"
		if r, err = Check(in); err != nil || r.Status != "mismatch" {
			t.Fatalf("%s: known total over supply not a mismatch: %+v %v", status, r, err)
		}
		// Under supply stays bounded: the unknown wallet may hold the rest.
		in.Supply.Amount = "900719925474100000000000000009999"
		if r, err = Check(in); err != nil || r.Status != "bounded" {
			t.Fatalf("%s: unknown counted as zero: %+v %v", status, r, err)
		}
	}
	// A filtered module's production row (incomplete with the filtered
	// reason) is not an unknown: its bank balance stands in.
	in := fixture(t)
	in.Accounts[3].Rows[0].Status = taxapi.StoredStatusIncomplete
	if r, err := Check(in); err != nil || r.Status != "matched" || r.UnknownAccounts != 0 || r.FilteredSkipped != 1 {
		t.Fatalf("filtered module production row: %+v %v", r, err)
	}
}

// owned is the fixture with the chain's holder list for uatom.
func owned(t *testing.T) Input {
	in := fixture(t)
	in.InventoryComplete = false
	in.Owners = &Owners{Complete: true, Source: src("bank denom owners"), Holders: []Holder{
		{Address: in.Accounts[0].Address, Amount: "900719925474100000000000000000000"},
		{Address: taxapi.FilteredModuleAddress("mainnet", "bonded_tokens_pool"), Amount: "5000"},
		{Address: taxapi.FilteredModuleAddress("mainnet", "distribution"), Amount: "30"},
	}}
	return in
}

func TestOwnersCompareEachHolder(t *testing.T) {
	in := owned(t)
	r, err := Check(in)
	if err != nil || r.Status != "incomplete" || len(r.Issues) != 1 || !hasIssue(r, "stored_universe_unproven") || r.OwnersListed != 3 || r.OwnersEqual != 1 {
		t.Fatalf("owners check: %+v %v", r, err)
	}
	in.InventoryComplete = true
	if r, err = Check(in); err != nil || r.Status != "matched" {
		t.Fatalf("owners check with inventory: %+v %v", r, err)
	}
	tests := []struct {
		name   string
		change func(*Input)
		status string
		issue  string
	}{
		{"stored differs", func(in *Input) { in.Owners.Holders[0].Amount = "1" }, "mismatch", ""},
		{"stored balance not a holder", func(in *Input) {
			in.Accounts[2].Rows[0].Holdings = `{"liquid":{"uatom":"1"}}`
		}, "mismatch", ""},
		{"holder with no stored row", func(in *Input) { in.Accounts[0].Rows = nil }, "incomplete", "missing_stored_row"},
		{"holder not exported", func(in *Input) { in.Accounts = in.Accounts[1:] }, "incomplete", "owner_not_exported"},
		{"listing cut short", func(in *Input) { in.Owners.Complete = false }, "incomplete", "owners_listing_incomplete"},
		{"listing short of supply", func(in *Input) { in.Owners.Holders = in.Owners.Holders[:2] }, "incomplete", "owners_do_not_sum_to_supply"},
		{"holder twice", func(in *Input) { in.Owners.Holders = append(in.Owners.Holders, in.Owners.Holders[0]) }, "incomplete", "owner_duplicate"},
		{"holder aliased", func(in *Input) {
			in.Owners.Holders = append(in.Owners.Holders, Holder{Address: synthAddr(t, "osmo", 1), Amount: "0"})
		}, "incomplete", "owner_duplicate_encoding"},
		{"module disagrees", func(in *Input) { in.Owners.Holders[2].Amount = "31" }, "incomplete", "module_owner_disagree"},
		{"module missing from listing", func(in *Input) { in.Owners.Holders = in.Owners.Holders[:2] }, "incomplete", "module_owner_disagree"},
		{"owners at another block", func(in *Input) { in.Owners.Source.BlockHash = otherHash }, "incomplete", "block_hash_mismatch"},
	}
	for _, tt := range tests {
		in := owned(t)
		in.InventoryComplete = true
		tt.change(&in)
		r, err := Check(in)
		if err != nil || r.Status != tt.status || (tt.issue != "" && !hasIssue(r, tt.issue)) {
			t.Fatalf("%s: want %s %s, got %+v %v", tt.name, tt.status, tt.issue, r, err)
		}
	}
	in = owned(t)
	in.InventoryComplete = true
	in.Accounts[0].Rows[1].Status = taxapi.StoredStatusIncomplete
	in.Accounts[0].Rows[1].Holdings = "{}"
	if r, err = Check(in); err != nil || r.Status != "bounded" || r.OwnersUnknown != 1 || r.UnknownAccounts != 1 {
		t.Fatalf("unknown holder not bounded: %+v %v", r, err)
	}
}

func TestLaterExactRowClearsFence(t *testing.T) {
	in := fixture(t)
	in.Accounts[2].Rows = []Row{
		{Day: "2026-01-01", Status: taxapi.StoredStatusReindexPending, Holdings: "{}"},
		{Day: "2026-01-03", Height: 300, Holdings: "{}"},
	}
	if r, err := Check(in); err != nil || r.Status != "matched" {
		t.Fatalf("exact replacement did not clear fence: %+v %v", r, err)
	}
}

func TestMalformedInputRejectedWithoutPrivateValues(t *testing.T) {
	tests := []func(*Input){
		func(in *Input) { in.Day = "invalid-private-value" },
		func(in *Input) { in.Denom = "" },
		func(in *Input) { in.Supply.Amount = "1.5" },
		func(in *Input) { in.Supply.Amount = "" },
		func(in *Input) { in.Build.ToDay = "private" },
		func(in *Input) { in.Accounts[0].Rows[0].Day = "2026-1-4" },
		func(in *Input) { in.Accounts[0].Rows = append(in.Accounts[0].Rows, in.Accounts[0].Rows[0]) },
	}
	for i, change := range tests {
		in := fixture(t)
		change(&in)
		r, err := Check(in)
		if err == nil || r.Status != "incomplete" || strings.Contains(err.Error(), "private") {
			t.Fatalf("malformed case %d accepted", i)
		}
	}
}
