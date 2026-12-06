package taxapi

import (
	"fmt"

	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

// hubFilteredModules are the module accounts whose block-level coin
// movements the cosmoshub-4 indexer's block event filter leaves out (the
// deployed block-filters.json excludes coin_spent, coin_received or transfer
// events naming them, since every block's mint, fee and reward flows pass
// through them). A balance walked back from their indexed events misses
// those movements, so it is refused rather than rebuilt.
var hubFilteredModules = []string{
	"mint",
	"fee_collector",
	"distribution",
	stakingtypes.BondedPoolName,
	"consumer_rewards_pool",
}

// filteredModuleAccount names the module account addr is when its block
// movements are left out of the index on chain, or returns "".
func filteredModuleAccount(chain, addr string) string {
	if chainParam(chain) != apiMainnet {
		return ""
	}
	for _, name := range hubFilteredModules {
		if a := moduleAccount(name); a != "" && a == addr {
			return name
		}
	}
	return ""
}

// filteredModuleReason is the incomplete reason a filtered module account's
// days carry.
func filteredModuleReason(name string) string {
	return fmt.Sprintf("this is the %s module account; the index leaves out its block-level coin movements (every block's mint, fee and reward flows), so its balance cannot be rebuilt from indexed events", name)
}

// FilteredModuleAddress is the address of the named module account when the
// index filters its block movements on chain, or "".
func FilteredModuleAddress(chain, name string) string {
	a := moduleAccount(name)
	if a == "" || filteredModuleAccount(chain, a) != name {
		return ""
	}
	return a
}

// storedDayServed reports whether a stored balance day is served as the
// rebuilt balance. A filtered module account's stored day can predate the
// refusal, so it is walked again, and ledgerTargets marks it incomplete.
func storedDayServed(chain, addr string, row BalanceDay) bool {
	return row.Status == "" && filteredModuleAccount(chain, addr) == ""
}
