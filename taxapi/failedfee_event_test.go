package taxapi

import (
	"strconv"
	"strings"
	"testing"
)

// A Gaia v7 to v17 failed transaction that paid its fee carries the ante's
// tx fee event and no coin_spent; one turned away in the ante carries no
// events; a zero fee names an empty fee; one whose ante passed but whose
// fee-market post handler deducted nothing carries only acc_seq and
// signature. Only the first is charged.
func TestFailedTxChargedFromFeeEvent(t *testing.T) {
	dir := t.TempDir()
	const height = 10351000
	paid, plainPaid, rejected, zero, undeducted, spent, zeroCoin, garbled := "tx-paid", "tx-plain-paid", "tx-rejected", "tx-zero", "tx-undeducted", "tx-spent", "tx-zero-coin", "tx-garbled"
	h := strconv.FormatInt(height, 10)
	writeCached(t, dir, height, "block", map[string]any{
		"block": map[string]any{
			"header": map[string]any{"height": h},
			"data":   map[string]any{"txs": []string{b64(paid), b64(plainPaid), b64(rejected), b64(zero), b64(undeducted), b64(spent), b64(zeroCoin), b64(garbled)}},
		},
	})
	sigEvents := []event{
		{Type: "tx", Attributes: []attr{{b64("acc_seq"), b64(backTestSigner + "/7")}}},
		{Type: "tx", Attributes: []attr{{b64("signature"), b64("c2ln")}}},
	}
	writeCached(t, dir, height, "block_results", map[string]any{
		"height": h,
		"begin_block_events": []event{
			{Type: "coin_received", Attributes: []attr{{b64("receiver"), b64(backTestGranter)}, {b64("amount"), b64("1uatom")}}},
		},
		"txs_results": []map[string]any{
			{"code": 11, "codespace": "sdk", "events": append([]event{{Type: "tx", Attributes: []attr{{b64("fee"), b64("2500uatom")}}}}, sigEvents...)},
			{"code": 11, "codespace": "sdk", "events": []event{{Type: "tx", Attributes: []attr{{"fee", "300uatom,2uosmo"}}}}},
			{"code": 11, "codespace": "sdk"},
			{"code": 11, "codespace": "sdk", "events": append([]event{{Type: "tx", Attributes: []attr{{b64("fee"), ""}}}}, sigEvents...)},
			{"code": 11, "codespace": "sdk", "events": sigEvents},
			{"code": 11, "codespace": "sdk", "events": append(sigEvents,
				event{Type: "coin_spent", Attributes: []attr{{"spender", backTestSigner}, {"amount", "900uatom"}}},
				event{Type: "tx", Attributes: []attr{{"fee", "1000uatom"}}})},
			{"code": 11, "codespace": "sdk", "events": append([]event{{Type: "tx", Attributes: []attr{{"fee", "0uatom"}}}}, sigEvents...)},
			{"code": 11, "codespace": "sdk", "events": append([]event{{Type: "tx", Attributes: []attr{{"fee", "some uatom"}}}}, sigEvents...)},
		},
	})
	node := &ledgerNode{cache: dir}
	charges, err := node.failedTxCharges(height, false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		paid:       "2500uatom",
		plainPaid:  "300uatom,2uosmo",
		rejected:   "",
		zero:       "",
		undeducted: "",
		spent:      "900uatom",
	}
	want[zeroCoin] = ""
	if got, ok := charges[txHash(garbled)]; ok {
		t.Errorf("unreadable fee event settled as %q", got)
	}
	for raw, w := range want {
		got, ok := charges[txHash(raw)]
		if !ok || got != w {
			t.Errorf("%s: charged %q (settled %v), want %q", raw, got, ok, w)
		}
	}
}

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
	if FilteredModuleAddress("mainnet", "distribution") != moduleAccount("distribution") || FilteredModuleAddress("mainnet", "not_bonded_tokens_pool") != "" || FilteredModuleAddress("testnet", "mint") != "" {
		t.Fatal("module names resolve to the wrong filtered accounts")
	}
	if got := filteredModuleAccount("mainnet", moduleAccount("not_bonded_tokens_pool")); got != "" {
		t.Fatalf("not_bonded_tokens_pool movements are indexed, refused as %q", got)
	}
	if got := filteredModuleAccount("mainnet", backTestSigner); got != "" {
		t.Fatalf("a wallet refused as %q", got)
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
	if storedDayServed("mainnet", moduleAccount("distribution"), clean, false) {
		t.Fatal("a stored distribution account day served as rebuilt")
	}
	if !storedDayServed("mainnet", backTestSigner, clean, false) || !storedDayServed("testnet", moduleAccount("distribution"), clean, false) {
		t.Fatal("an ordinary stored day not served")
	}
	if storedDayServed("mainnet", backTestSigner, BalanceDay{Status: balanceIncompleteS}, false) || storedDayServed("mainnet", moduleAccount("mint"), BalanceDay{Status: balanceIncompleteS}, false) {
		t.Fatal("an incomplete stored day served")
	}
	if storedDayServed("mainnet", backTestSigner, clean, true) {
		t.Fatal("a consensus account's stored day served as rebuilt")
	}
	if storedDayServed("mainnet", moduleAccount("feemarket-fee-collector"), clean, false) {
		t.Fatal("a stored feemarket collector day served as rebuilt")
	}
}
