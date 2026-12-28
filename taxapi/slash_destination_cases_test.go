package taxapi

import (
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSlashDestinationUnbondingEligibility(t *testing.T) {
	for _, tc := range []struct {
		name       string
		creation   int64
		mature     bool
		held       bool
		zero       bool
		other      bool
		inferred   bool
		delegated  bool
		oldSource  bool
		incomplete bool
	}{
		{name: "active", creation: 999, incomplete: true},
		{name: "partially_undelegated", creation: 999, delegated: true, incomplete: true},
		{name: "before_known_infraction", creation: 997},
		{name: "mature", creation: 999, mature: true},
		{name: "held_mature", creation: 999, mature: true, held: true, incomplete: true},
		{name: "zero", creation: 999, zero: true},
		{name: "another_delegator", creation: 999, other: true},
		{name: "inferred_height_cannot_exclude_older_destination", creation: 900, inferred: true, incomplete: true},
		{name: "source_predates_infraction", creation: 999, oldSource: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := slashTestCase(1_000_000_000_000, bi(100_000_000-2000))
			if tc.inferred {
				c.Infraction = 0
			}
			sourceHeight := int64(999)
			if tc.oldSource {
				sourceHeight = 997
				c.Burned = bi(100_000_000)
			}
			c.Redelegations = []slashRedelegationEntry{{Address: "r", Dst: "dst", CreationHeight: sourceHeight, CompletionTime: slashTestBlock.Add(time.Hour), InitialBalance: bi(20_000_000), SharesDst: dec(20_000_000)}}
			completion := slashTestBlock.Add(time.Hour)
			if tc.mature {
				completion = slashTestBlock
			}
			balance, address := bi(20_000_000), "r"
			if tc.zero {
				balance.SetInt64(0)
			}
			if tc.other {
				address = "unrelated"
			}
			c.Dst = map[string]*slashDst{"dst": {Tokens: bi(10_000_000_000), Shares: dec(10_000_000_000), Holders: map[string]*big.Int{"r": new(big.Int)},
				Unbonding: []slashUnbondingEntry{{Address: address, CreationHeight: tc.creation, CompletionTime: completion, Balance: balance, InitialBalance: bi(20_000_000), OnHold: tc.held}}}}
			if tc.delegated {
				c.Dst["dst"].Holders["r"] = dec(10_000_000)
			}
			before := balance.String()
			out := c.compute()
			if tc.incomplete {
				require.Equal(t, slashIncomplete, out.Status)
				require.Contains(t, out.Reason, "destination unbonding")
				loss := slashLossFor(t, out, "r")
				require.Equal(t, slashIncomplete, loss.Status)
				require.Zero(t, loss.total().Sign())
			} else {
				require.Equal(t, slashExact, out.Status, out.Reason)
				require.Empty(t, out.Losses)
			}
			require.Equal(t, before, balance.String(), "query inputs must not be mutated")
		})
	}
}
