package tax

import (
	"testing"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/stretchr/testify/require"
)

// The relay fee is booked only when the router names it and the bank paid it.
func TestSkipFeeNeedsRouterEventAndPayment(t *testing.T) {
	_, log := protocolFixture(t, "skip-recv-forward")
	rows := skipFeeEvents(log)
	require.Len(t, rows, 1)
	require.Equal(t, string(CategoryTransfer), rows[0].Category)
	require.Equal(t, "64176960684932", rows[0].Amount)

	unpaid := &txlog.LogMessage{}
	for _, ev := range log.Events {
		if ev.Type == eventWasm {
			unpaid.Events = append(unpaid.Events, ev)
		}
	}
	require.Empty(t, skipFeeEvents(unpaid), "a named fee the bank did not pay is not a receipt")

	unnamed := &txlog.LogMessage{}
	for _, ev := range log.Events {
		if ev.Type != eventWasm {
			unnamed.Events = append(unnamed.Events, ev)
		}
	}
	require.Empty(t, skipFeeEvents(unnamed), "a payment the router does not name as its fee is left alone")
}
