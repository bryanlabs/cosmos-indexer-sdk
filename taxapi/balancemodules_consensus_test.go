package taxapi

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"
)

func TestConsensusAccountsShareTheKeyBytes(t *testing.T) {
	raw := append([]byte{9}, make([]byte, 19)...)
	valcons, err := bech32.ConvertAndEncode("cosmosvalcons", raw)
	require.NoError(t, err)
	set, err := ConsensusAccounts([]string{valcons})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{testAddress(t, 9): true}, set)
	_, err = ConsensusAccounts([]string{"not-bech32"})
	require.Error(t, err)

	row := BalanceDay{Holdings: "{}"}
	require.True(t, storedDayServed("mainnet", testAddress(t, 8), row, false))
	require.False(t, storedDayServed("mainnet", testAddress(t, 9), row, true), "a consensus account's stored day is refused")
	require.False(t, storedDayServed("mainnet", FilteredModuleAddress("mainnet", moduleFeeMarketCollector), row, false), "the feemarket collector is filtered")
	row.Status = balanceIncompleteS
	require.False(t, storedDayServed("mainnet", testAddress(t, 8), row, false))
}

func TestConsensusAccountPostgres(t *testing.T) {
	database := balanceDaysTestDB(t)
	require.NoError(t, database.Exec("CREATE TEMP TABLE IF NOT EXISTS tax_validator_consensus (cons_address text PRIMARY KEY, operator text)").Error)
	raw := append([]byte{9}, make([]byte, 19)...)
	valcons, err := bech32.ConvertAndEncode("cosmosvalcons", raw)
	require.NoError(t, err)
	require.NoError(t, database.Create(&ValidatorConsensus{ConsAddress: valcons, Operator: "op"}).Error)
	for _, s := range []*Server{{db: database}, {db: database, consensus: &consensusAccounts{}}} {
		yes, err := s.consensusAccount("mainnet", testAddress(t, 9))
		require.NoError(t, err)
		require.True(t, yes)
		no, err := s.consensusAccount("mainnet", testAddress(t, 8))
		require.NoError(t, err)
		require.False(t, no)
		other, err := s.consensusAccount("testnet", testAddress(t, 9))
		require.NoError(t, err)
		require.False(t, other, "only the Hub's consensus accounts take feemarket tips")
	}
	// A recorded address that is not bech32 fails the read rather than
	// serving any stored day as exact.
	require.NoError(t, database.Create(&ValidatorConsensus{ConsAddress: "bad", Operator: "op2"}).Error)
	_, err = (&Server{db: database}).consensusAccount("mainnet", testAddress(t, 8))
	require.Error(t, err)
}
