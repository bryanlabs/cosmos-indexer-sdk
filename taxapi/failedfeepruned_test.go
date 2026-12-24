package taxapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
)

// cometRPCError is how our CometBFT node answers a block or block results
// read: HTTP 500 with the reason in the JSON-RPC error's data.
func cometRPCError(data string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":-1,"error":{"code":-32603,"message":"Internal error","data":"` + data + `"}}`))
	}
}

func failedFeeNode(t *testing.T, h http.HandlerFunc) *ledgerNode {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	rpc, err := servicehttp.New(&http.Client{Timeout: 5 * time.Second}, srv.URL)
	require.NoError(t, err)
	return &ledgerNode{rpc: rpc}
}

// A failed transaction in a block our node has pruned has an outcome the node
// can never give: it is counted unknown, so the walk refuses the days before
// it as incomplete, and the build goes on. Before, the 500 was taken for an
// outage and stopped the whole backward build at that one wallet.
func TestLedgerFeesPrunedBlockIsUnknownNotAnOutage(t *testing.T) {
	node := failedFeeNode(t, cometRPCError("height 30000000 is not available, lowest height is 34418001"))
	s, m := correctionTestSQL(t, nil)
	// No fee payer moves: this test is about the node's answer, not the payer.
	s.feeMovesOff = true
	m.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"tx_id", "hash", "height", "code", "resolved"}).AddRow(7, "AB", 30000000, 1, false))
	fees, unknown, err := s.ledgerFees(apiMainnet, []int64{1}, "w", 29999999, 30000000, node)
	require.NoError(t, err)
	require.Equal(t, 1, unknown)
	require.Empty(t, fees)
}

// Any other 500 from the node's RPC is still an outage that stops the walk.
func TestLedgerFeesOtherNode500IsAnOutage(t *testing.T) {
	for _, data := range []string{
		"height 34500000 must be less than or equal to the current blockchain height 34473115",
		"leveldb: closed",
		"",
	} {
		node := failedFeeNode(t, cometRPCError(data))
		s, m := correctionTestSQL(t, nil)
		s.feeMovesOff = true
		m.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"tx_id", "hash", "height", "code", "resolved"}).AddRow(7, "AB", 34500000, 1, false))
		_, unknown, err := s.ledgerFees(apiMainnet, []int64{1}, "w", 34499999, 34500000, node)
		require.Error(t, err, data)
		require.True(t, flowSourceUnavailable(err), "%q: %v", data, err)
		require.Zero(t, unknown)
	}
}

func TestNodeBlockNotHeld(t *testing.T) {
	require.True(t, nodeBlockNotHeld(&servicehttp.StatusError{Code: 500, Data: "height 1 is not available, lowest height is 34418001"}))
	require.False(t, nodeBlockNotHeld(&servicehttp.StatusError{Code: 503, Data: "height 1 is not available, lowest height is 34418001"}))
	require.False(t, nodeBlockNotHeld(&servicehttp.StatusError{Code: 500, Message: "height 1 is not available, lowest height is 34418001"}))
	require.False(t, nodeBlockNotHeld(&servicehttp.StatusError{Code: 500, Data: "failed to load state at height 1"}))
}
