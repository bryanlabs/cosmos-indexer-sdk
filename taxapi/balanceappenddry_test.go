package taxapi

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type failedFeeRPC struct{}

func (failedFeeRPC) RoundTrip(r *http.Request) (*http.Response, error) {
	b := `{"result":{"block":{"header":{"height":"121"},"data":{"txs":["eA=="]}}}}`
	if strings.Contains(r.URL.Path, "results") {
		b = `{"result":{"height":"121","txs_results":[{"code":5,"events":[{"type":"tx","attributes":[{"key":"fee","value":"7uatom"}]}]}]}}`
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b)), Header: http.Header{}}, nil
}

// The dry run's reader reads a failed transaction's fee outcome from the
// node and counts it without recording it, even on a connection that could
// write: the mock fails any statement it does not expect.
func TestDryRunReaderRecordsNoFeeOutcome(t *testing.T) {
	raw, m, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, m.ExpectationsWereMet()); raw.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: raw}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	require.NoError(t, err)
	writable := &Server{db: db, native: DefaultNativeAsset}
	reader := writable.dryRunReader()
	require.True(t, reader.readOnlyLedger)

	rpc, err := servicehttp.New(&http.Client{Transport: failedFeeRPC{}}, "http://node")
	require.NoError(t, err)
	hash := fmt.Sprintf("%X", sha256.Sum256([]byte("x")))
	got, outage, err := reader.resolveFailedFees("testnet", []ledgerFeeRow{{TxID: 1, Hash: hash, Height: 121, Code: 5}}, &ledgerNode{rpc: rpc})
	require.NoError(t, err)
	require.NoError(t, outage)
	require.Equal(t, map[uint]string{1: "7uatom"}, got, "the outcome read from the node is counted")
}

func TestDryRunRejectsNegativeSample(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out")
	_, err := (&Server{}).DryRunBalanceAppend("mainnet", "cosmos", nil, time.Now(), nil, -1, 1, 1, nil, dir, t.Logf)
	require.ErrorContains(t, err, "sample size -1 is negative")
	require.NoDirExists(t, dir, "nothing is written before the sample is checked")
}
