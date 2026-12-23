package taxsupply

import (
	"testing"

	"github.com/DefiantLabs/cosmos-indexer/taxapi"
)

// The three defects found in the first prototype, each as the single
// synthetic row that showed it there. All three failed on that code.

// one is a day with one stored account, the given row, every filtered
// module's bank balance at zero, and supply as given.
func one(t *testing.T, addr string, row Row, supply string) Input {
	in := Input{
		Chain: "mainnet", ChainID: "cosmoshub-4", Day: "2026-01-03", Denom: "uatom",
		Close:             Block{Height: 300, Hash: closeHash, Time: "2026-01-03T23:59:55Z", NextTime: "2026-01-04T00:00:01Z"},
		Build:             Build{FromDay: "2026-01-01", ToDay: "2026-01-05"},
		InventoryComplete: true,
		Supply:            Supply{Amount: supply, Source: src("bank total supply")},
		Accounts:          []Account{{Address: addr, Rows: []Row{row}}},
	}
	for _, name := range taxapi.FilteredModules("mainnet") {
		in.Modules = append(in.Modules, ModuleBalance{Name: name, Address: taxapi.FilteredModuleAddress("mainnet", name), Bank: map[string]string{}, Source: src("bank balances")})
	}
	return in
}

// Defect 1, false pass: a blank-status row of the mint account was summed.
// The API refuses it (storedDayServed), so it must not count.
func TestDefectFilteredModuleBlankRowSummed(t *testing.T) {
	in := one(t, taxapi.FilteredModuleAddress("mainnet", "mint"), Row{Day: "2026-01-01", Height: 100, Holdings: `{"liquid":{"uatom":"777"}}`}, "777")
	if r, err := Check(in); err != nil || r.Status == "matched" {
		t.Fatalf("refused module row summed: %+v %v", r, err)
	}
	in.Supply.Amount = "0"
	if r, err := Check(in); err != nil || r.Status != "matched" || r.FilteredSkipped != 1 {
		t.Fatalf("module bank balance did not stand in: %+v %v", r, err)
	}
}

// Defect 2, false fail: production stores a zero liquid balance by omitting
// the liquid key, which the API serves as zero.
func TestDefectZeroLiquidMissingMap(t *testing.T) {
	in := one(t, synthAddr(t, "cosmos", 1), Row{Day: "2026-01-02", Height: 200, Holdings: `{"delegations":{"v":"5"}}`}, "0")
	if r, err := Check(in); err != nil || r.Status != "matched" || r.AccountsChecked != 1 {
		t.Fatalf("zero liquid not zero: %+v %v", r, err)
	}
}

// Defect 3: the module test used status "filtered_module", which production
// never writes. Production writes "incomplete" with the filtered reason; that
// row is refused and the bank balance stands in. The invented status is not
// a production status and fails the day.
func TestDefectModuleStatusAsProductionWrites(t *testing.T) {
	mint := taxapi.FilteredModuleAddress("mainnet", "mint")
	in := one(t, mint, Row{Day: "2026-01-01", Height: 100, Status: taxapi.StoredStatusIncomplete, Reason: "filtered", Holdings: "{}"}, "5")
	in.Modules[0].Bank["uatom"] = "5"
	if in.Modules[0].Name != "mint" {
		t.Fatal("module order changed")
	}
	if r, err := Check(in); err != nil || r.Status != "matched" || r.UnknownAccounts != 0 {
		t.Fatalf("production module row: %+v %v", r, err)
	}
	in = one(t, synthAddr(t, "cosmos", 1), Row{Day: "2026-01-01", Height: 100, Status: "filtered_module", Holdings: "{}"}, "0")
	if r, err := Check(in); err != nil || r.Status != "incomplete" || !hasIssue(r, "unknown_row_status") {
		t.Fatalf("invented status accepted: %+v %v", r, err)
	}
}
