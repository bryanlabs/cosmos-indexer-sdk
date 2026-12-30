package taxapi

import (
	"fmt"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// Heights on cosmoshub-4 where the events the balance ledger reads changed
// shape. Both were read from the chain. Gaia v6 (SDK 0.44) began emitting
// coin_received and coin_spent at block 8695000; block 8694999 has none, so
// before it a wallet's liquid movements show only as transfer events, a
// delegation's bond as the delegate event and nothing at all on a failed
// transaction's fee. Gaia v15 (SDK 0.47) began naming the delegator on
// delegate and unbond events at block 19639600; before it the ledger reads
// whose stake moved from the same message (attributeRedelegations), or, with
// TAX_BALANCE_UNNAMED_STAKING on, from the wallet's staking rows.
const (
	hubCoinEventsFrom       = 8695000
	hubHoldsFrom            = 14470501
	hubStakingDelegatorFrom = 19639600
)

// unbondHoldsFrom is the first height on chain at which a matured unbonding
// can be held back and paid later: Gaia v9 brought Interchain Security to the
// Hub. An empty queue visit below it paid nothing and owed nothing.
func unbondHoldsFrom(chain string) int64 {
	if chainParam(chain) == apiMainnet {
		return hubHoldsFrom
	}
	return 0
}

func coinEventsFrom(chain string) int64 {
	if chainParam(chain) == apiMainnet {
		return hubCoinEventsFrom
	}
	return 0
}

// shareRecordsNamedFrom is the first height on chain from which every message
// that moves a share record's delegation names the record's account (on
// cosmoshub-4 the redemption's reward withdrawal names it from SDK 0.47 on),
// or 0 where that holds throughout. Below it a share record's walk is refused
// (ledgerWalker.undo), and the balance append keeps every 32-byte staker.
func shareRecordsNamedFrom(chain string) int64 {
	if chainParam(chain) == apiMainnet {
		return hubStakingDelegatorFrom
	}
	return 0
}

// stakingCategories are the taxable rows that record a wallet's own staking
// principal, written from the message, so they name the delegator on every
// SDK.
var stakingCategories = []string{string(tax.CategoryDelegate), string(tax.CategoryUndelegate), string(tax.CategoryRedelegate), string(tax.CategoryCancelUnbonding)}

// preCoinEventsReason refuses a date whose walk back would cross blocks with
// no coin events. It returns "" when the date can be rebuilt.
func preCoinEventsReason(chain string, height int64) string {
	if chainParam(chain) != apiMainnet || height+1 >= hubCoinEventsFrom {
		return ""
	}
	return fmt.Sprintf("balances before block %d (Gaia v6, 2021-12-14) cannot be rebuilt yet: the chain emitted no coin_received or coin_spent events before then, and rebuilding from its transfer events is not deployed", hubCoinEventsFrom)
}
