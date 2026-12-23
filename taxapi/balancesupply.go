package taxapi

import (
	"encoding/json"
	"math/big"
)

// The names below expose, unchanged, how the API decides and decodes a stored
// balance day, so the offline supply check (taxsupply, OPS-809) refuses and
// sums exactly the rows the API serves instead of keeping its own copy.

// Stored balance-day statuses. An exact row has an empty status.
const (
	StoredStatusIncomplete     = balanceIncompleteS
	StoredStatusNotReached     = balanceNotReached
	StoredStatusReindexPending = balanceReindexPending
)

// StoredChainID is the chain id whose state chain's tax_balance_days rows
// hold, or "" when this package does not name one. Earlier Hub chains are
// stored in legacy.balance_days, not tax_balance_days.
func StoredChainID(chain string) string {
	if chainParam(chain) == apiMainnet {
		return apiHubChainID
	}
	return ""
}

// FilteredModules names chain's module accounts whose stored days are never
// served, because the index leaves out their block-level coin movements.
func FilteredModules(chain string) []string {
	if chainParam(chain) != apiMainnet {
		return nil
	}
	return append([]string(nil), hubFilteredModules...)
}

// StoredDayServed reports whether the API serves a stored row of addr with
// status as the rebuilt balance; consensus is whether addr is in
// ConsensusAccounts.
func StoredDayServed(chain, addr, status string, consensus bool) bool {
	return storedDayServed(chain, addr, BalanceDay{Status: status}, consensus)
}

// StoredLiquid is the liquid map of a stored row's holdings text, with the
// amounts as stored. It fails exactly when the API fails to decode the row.
// A wallet with no liquid balance has no liquid key, so the map is nil.
func StoredLiquid(holdings string) (map[string]string, error) {
	if _, err := decodeHoldings(0, holdings); err != nil {
		return nil, err
	}
	var st storedHoldings
	if err := json.Unmarshal([]byte(holdings), &st); err != nil {
		return nil, err
	}
	return st.Liquid, nil
}

// EncodeStoredHoldings is the holdings text the balance build stores for an
// exact row with these maps, for fixtures that must match stored rows.
func EncodeStoredHoldings(liquid, delegations, unbonding map[string]*big.Int) (string, error) {
	return encodeHoldings(ledgerHoldings{Liquid: liquid, Delegations: delegations, Unbonding: unbonding})
}
