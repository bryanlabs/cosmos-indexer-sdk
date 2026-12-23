package taxapi

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWalkBackResultClasses(t *testing.T) {
	same := func(a, b string) (bool, error) { return a == b, nil }
	clean := BalanceDay{Holdings: `{"liquid":{"uatom":"5"}}`}
	refused := BalanceDay{Status: balanceIncompleteS, Reason: consensusAccountReason, Holdings: "{}"}
	other := BalanceDay{Status: balanceIncompleteS, Reason: "a slash the walk cannot attribute", Holdings: "{}"}
	for _, c := range []struct {
		name   string
		at     *BalanceDay
		stored BalanceDay
		want   string
	}{
		{"same holdings", &clean, clean, "identical"},
		{"consensus account refused, stored row exact", &refused, clean, "consensus_refused"},
		{"consensus account refused, stored row refused alike", &refused, refused, "identical"},
		{"another refusal", &other, clean, "differs"},
		{"no walk row", nil, clean, "differs"},
		{"other liquid", &BalanceDay{Holdings: `{"liquid":{"uatom":"6"}}`}, clean, "differs"},
		{"bounds only", &BalanceDay{Holdings: `{"delegations":{"v":"3"},"delegation_error":{"v":"1"}}`}, BalanceDay{Holdings: `{"delegations":{"v":"3"}}`}, "bound_only"},
	} {
		got, err := walkBackResult(c.at, c.stored, same)
		require.NoError(t, err, c.name)
		require.Equal(t, c.want, got, c.name)
	}
}
