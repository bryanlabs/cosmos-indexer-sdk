package taxsupply

import (
	"reflect"
	"testing"
)

func fixture() Input {
	return Input{
		Day: "2026-01-03", Denom: "unit", ExpectedSupply: "900719925474100000000000000000000003",
		InventoryComplete: true, ModuleInventoryComplete: true,
		RequiredModules: []string{"pool", "fees"},
		Accounts: []Account{
			{ID: "wallet", Rows: []Row{
				{Day: "2026-01-04", Liquid: map[string]string{"unit": "999"}},
				{Day: "2026-01-01", Liquid: map[string]string{"unit": "900719925474100000000000000000000000", "other": "123"}},
			}},
			{ID: "pool", Rows: []Row{{Day: "2026-01-02", Liquid: map[string]string{"unit": "3"}}}},
			{ID: "fees", Rows: []Row{{Day: "2026-01-01", Liquid: map[string]string{}}}},
		},
	}
}

func TestExactCarryForward(t *testing.T) {
	in := fixture()
	before := fixture()
	r, err := Check(in)
	if err != nil || r.Status != "matched" || r.AccountsChecked != 3 {
		t.Fatal("exact carry-forward check failed")
	}
	if !reflect.DeepEqual(in, before) {
		t.Fatal("input mutated")
	}
	// A one-base-unit residual above float precision must remain visible.
	in.ExpectedSupply = "900719925474100000000000000000000004"
	r, err = Check(in)
	if err != nil || r.Status != "mismatch" {
		t.Fatal("one-unit mismatch lost")
	}
}

func TestIncompleteNeverMatches(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Input)
		issue  string
	}{
		{"inventory", func(in *Input) { in.InventoryComplete = false }, "account_inventory_unproven"},
		{"module manifest", func(in *Input) { in.ModuleInventoryComplete = false }, "module_inventory_unproven"},
		{"empty manifest", func(in *Input) { in.RequiredModules = nil }, "module_inventory_unproven"},
		// Removing a zero balance module still prevents matching.
		{"missing module", func(in *Input) { in.Accounts = in.Accounts[:2] }, "missing_required_module"},
		{"missing row", func(in *Input) { in.Accounts[2].Rows = nil }, "missing_stored_row"},
		{"missing liquid data", func(in *Input) { in.Accounts[2].Rows[0].Liquid = nil }, "missing_liquid_map"},
		{"future only", func(in *Input) { in.Accounts[2].Rows[0].Day = "2026-01-04" }, "missing_stored_row"},
		{"fence carried", func(in *Input) {
			in.Accounts[2].Rows = append(in.Accounts[2].Rows,
				Row{Day: "2026-01-02", Status: "reindex_pending"},
				Row{Day: "2026-01-04", Liquid: map[string]string{}})
		}, "incomplete_stored_row"},
		{"filtered module", func(in *Input) { in.Accounts[2].Rows[0].Status = "filtered_module" }, "incomplete_stored_row"},
		{"empty accounts", func(in *Input) { in.Accounts = nil }, "missing_accounts"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := fixture()
			tt.change(&in)
			r, err := Check(in)
			if err != nil || r.Status != "incomplete" {
				t.Fatal("incomplete evidence accepted")
			}
			found := false
			for _, issue := range r.Issues {
				if issue == tt.issue {
					found = true
				}
			}
			if !found {
				t.Fatal("missing expected issue")
			}
		})
	}
}

func TestLaterExactRowClearsFence(t *testing.T) {
	in := fixture()
	in.Accounts[2].Rows = []Row{
		{Day: "2026-01-01", Status: "reindex_pending"},
		{Day: "2026-01-03", Liquid: map[string]string{}},
	}
	r, err := Check(in)
	if err != nil || r.Status != "matched" {
		t.Fatal("exact replacement did not clear fence")
	}
}

func TestMalformedEvidenceRejectedWithoutPrivateValues(t *testing.T) {
	tests := []func(*Input){
		func(in *Input) { in.Day = "invalid-private-value" },
		func(in *Input) { in.ExpectedSupply = "1.5" },
		func(in *Input) { in.Accounts = append(in.Accounts, in.Accounts[0]) },
		func(in *Input) { in.RequiredModules = append(in.RequiredModules, "pool") },
		func(in *Input) { in.Accounts[0].Rows = append(in.Accounts[0].Rows, in.Accounts[0].Rows[0]) },
		func(in *Input) { in.Accounts[0].Rows[1].Liquid["unit"] = "-1" },
		func(in *Input) { in.Accounts[0].Rows[1].Liquid["unit"] = "1e3" },
		func(in *Input) { in.Accounts[0].Rows[1].Liquid["unit"] = "+1" },
		func(in *Input) { in.Accounts[0].Rows[1].Liquid["other"] = "not-private-amount" },
	}
	for i, change := range tests {
		in := fixture()
		change(&in)
		r, err := Check(in)
		if err == nil || r.Status != "incomplete" {
			t.Fatalf("malformed case %d accepted", i)
		}
	}
}
