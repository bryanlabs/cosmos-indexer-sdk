package taxapi

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"
)

// A validator's consensus-key account takes feemarket tips the index never
// sees, so the walk a backward build stores refuses every reached day of it
// as incomplete, and the build never defers it as heavy.
func TestLedgerTargetsRefuseConsensusAccountPostgres(t *testing.T) {
	database := balanceDaysTestDB(t)
	require.NoError(t, database.Exec("CREATE TEMP TABLE tax_validator_consensus (cons_address text PRIMARY KEY, operator text)").Error)
	valcons, err := bech32.ConvertAndEncode("cosmosvalcons", append([]byte{9}, make([]byte, 19)...))
	require.NoError(t, err)
	require.NoError(t, database.Create(&ValidatorConsensus{ConsAddress: valcons, Operator: "op"}).Error)
	s := &Server{db: database, consensus: &consensusAccounts{}}
	tip := heightTime{Height: 1000}
	targets := []heightTime{{Height: 900}, {Height: 1000}, {Height: 1200}}
	out, usable, _, err := s.ledgerTargets("mainnet", nil, testAddress(t, 9), targets, LedgerScan{FeeGrantsFrom: 1}, tip)
	require.NoError(t, err)
	require.Empty(t, usable)
	for i := range 2 {
		require.Equal(t, balanceIncompleteS, out[i].Status)
		require.Equal(t, consensusAccountReason, out[i].Reason)
	}
	require.Equal(t, balanceNotReached, out[2].Status)
	n, err := s.heavyRows("mainnet", testAddress(t, 9))
	require.NoError(t, err)
	require.Zero(t, n)

	// The same account on another chain, and another account on the Hub,
	// are not refused.
	for _, c := range []struct{ chain, addr string }{{"testnet", testAddress(t, 9)}, {"mainnet", testAddress(t, 8)}} {
		yes, err := s.consensusAccount(c.chain, c.addr)
		require.NoError(t, err)
		require.False(t, yes)
	}
}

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
