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
