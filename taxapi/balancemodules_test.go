package taxapi

import (
	"strings"
	"testing"
)

func TestFilteredModuleAccountsRefused(t *testing.T) {
	for _, name := range hubFilteredModules {
		addr := moduleAccount(name)
		if got := filteredModuleAccount("mainnet", addr); got != name {
			t.Fatalf("%s module account read as %q", name, got)
		}
		if got := filteredModuleAccount("testnet", addr); got != "" {
			t.Fatalf("%s module account refused on the testnet: %q", name, got)
		}
		if r := filteredModuleReason(name); !strings.Contains(r, name) {
			t.Fatalf("reason %q does not name %s", r, name)
		}
	}
	if got := filteredModuleAccount("mainnet", moduleAccount("not_bonded_tokens_pool")); got != "" {
		t.Fatalf("not_bonded_tokens_pool movements are indexed, refused as %q", got)
	}
}

func TestLedgerTargetsRefuseFilteredModule(t *testing.T) {
	s := &Server{}
	tip := heightTime{Height: 1000}
	targets := []heightTime{{Height: 900}, {Height: 1200}}
	out, usable, _, err := s.ledgerTargets("mainnet", nil, moduleAccount("distribution"), targets, LedgerScan{FeeGrantsFrom: 1}, tip)
	if err != nil {
		t.Fatal(err)
	}
	if len(usable) != 0 {
		t.Fatalf("usable targets %v for a filtered module account", usable)
	}
	if out[0].Status != balanceIncompleteS || !strings.Contains(out[0].Reason, "distribution module account") {
		t.Fatalf("day before tip: %+v", out[0])
	}
	if out[1].Status != balanceNotReached {
		t.Fatalf("day after tip: %+v", out[1])
	}
}

func TestStoredDayOfFilteredModuleNotServed(t *testing.T) {
	clean := BalanceDay{Holdings: `{"liquid":{"uatom":"1"}}`}
	if storedDayServed("mainnet", moduleAccount("distribution"), clean) {
		t.Fatal("a stored distribution account day served as rebuilt")
	}
	if !storedDayServed("testnet", moduleAccount("distribution"), clean) {
		t.Fatal("an ordinary stored day not served")
	}
	if storedDayServed("mainnet", moduleAccount("mint"), BalanceDay{Status: balanceIncompleteS}) {
		t.Fatal("an incomplete stored day served")
	}
}
