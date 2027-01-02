package taxapi

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// The trace burns slashed stake itself, from the validator's slash. The
// report's slash_loss row states the same loss, so a trace that also read it
// would book the coins a second time, as spent.
func TestCommissionFlowsLeaveOutReportSlashLosses(t *testing.T) {
	addr := "cosmos1holder"
	base := tax.TaxableEvent{
		BlockHeight: 10, Denom: "uatom", Amount: "7", FromAddr: addr, ValidatorAddress: "cosmosvaloper1v",
	}
	loss, spend := base, base
	loss.Category = apiSlashLoss
	loss.Detail = `{"status":"exact","component":"bonded"}`
	spend.Category = apiTransfer
	spend.ToAddr = "cosmos1other"

	got := commissionFlowEventsFromRows(walletRows{Events: []tax.TaxableEvent{loss, spend}}, addr, "uatom", nil)
	require.Len(t, got, 1)
	require.Equal(t, apiTransfer, got[0].Category)
}

// The flows' read of a wallet does not look for its slashes at all, so it
// skips a lookup for every slash not fully scanned; a report still has them.
func TestFlowReadsLeaveSlashRowsOutPostgres(t *testing.T) {
	s, start, _, end := newDaysLedger(t)
	before, err := s.sharedReader().readFlowEvents(apiMainnet, evWallet, start, end)
	require.NoError(t, err)
	require.NoError(t, SlashLossesMigrate(s.db))
	val, at := flowPGValoper(72), start.AddDate(0, 0, 40)
	require.NoError(t, s.db.Create(&SlashScan{Chain: apiMainnet, Height: 190, Validator: val, BlockTime: at, Reason: "missing_signature", Burned: "100uatom", Status: slashExact, Revision: slashScanRevision, ScannedAt: at}).Error)
	require.NoError(t, s.db.Create(&SlashLoss{Chain: apiMainnet, Height: 190, Validator: val, Address: evWallet, BlockTime: at, Bonded: "1000", Unbonding: "0", Redelegation: "0", Status: slashExact}).Error)
	slashRows := func(storedPayers bool) (n int) {
		input, err := s.sharedReader().readWalletInput(apiMainnet, []string{evWallet}, start, end, false, nil, 0, storedPayers)
		require.NoError(t, err)
		for _, e := range input.Wallets[0].Events {
			if e.Category == apiSlashLoss {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, slashRows(false))
	require.Zero(t, slashRows(true))
	after, err := s.sharedReader().readFlowEvents(apiMainnet, evWallet, start, end)
	require.NoError(t, err)
	require.Equal(t, encodeFlowAnswerEvents(evWallet, start, before), encodeFlowAnswerEvents(evWallet, start, after))
}
