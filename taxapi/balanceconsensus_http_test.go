package taxapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"
)

// A stored day is served through the fast decode and encode paths only after
// the same refusal check: once the wallet is recorded as a validator's
// consensus-key account, or for the feemarket fee collector, the stored day
// is refused as incomplete on /balance and /balance-statement, never served
// as exact.
func TestStoredDayRefusedForTipFedAccountsHTTPPostgres(t *testing.T) {
	s, wallet, _ := fxHTTPFixture(t)
	day := "2026-05-20"
	get := func(path, addr string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		q := url.Values{apiAddress: {addr}, apiDate: {day}, "dates": {day}}
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path+"?"+q.Encode(), nil))
		return rr
	}
	statement := func(addr string) map[string]any {
		rr := get("/balance-statement", addr)
		require.Equal(t, http.StatusOK, rr.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		return body["balances"].([]any)[0].(map[string]any)
	}

	// Before the wallet is recorded, its stored day is served as exact.
	rr := get("/balance", wallet)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Contains(t, rr.Body.String(), `"status":"exact"`)
	require.Equal(t, balanceExact, statement(wallet)["status"])

	_, raw, err := bech32.DecodeAndConvert(wallet)
	require.NoError(t, err)
	valcons, err := bech32.ConvertAndEncode("cosmosvalcons", raw)
	require.NoError(t, err)
	require.NoError(t, s.db.Create(&ValidatorConsensus{ConsAddress: valcons, Operator: "fixture"}).Error)

	collector := FilteredModuleAddress(apiMainnet, moduleFeeMarketCollector)
	require.NotEmpty(t, collector)
	from := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	require.NoError(t, s.db.Create(&BalanceDay{Chain: apiMainnet, Address: collector, Day: from, Height: 100, AnchorHeight: 102, Holdings: `{"liquid":{"uatom":"5000"}}`}).Error)

	// A refused stored day is walked again, and the walk refuses it after
	// naming the tip, so the fixture gets a scan row, indexed blocks and a
	// node that answers only its latest height.
	require.NoError(t, s.db.AutoMigrate(&LedgerScan{}))
	require.NoError(t, s.db.Exec("UPDATE blocks SET block_events_indexed = true").Error)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cosmos/base/tendermint/v1beta1/blocks/latest" {
			_, _ = w.Write([]byte(`{"block":{"header":{"height":"102"}}}`))
			return
		}
		http.Error(w, "the walk must refuse before reading state", http.StatusServiceUnavailable)
	}))
	t.Cleanup(node.Close)
	t.Setenv("NODE_REST_API", node.URL)
	t.Setenv("NODE_RPC_API", "")

	for _, addr := range []string{wallet, collector} {
		rr = get("/balance", addr)
		require.Equal(t, http.StatusConflict, rr.Code, strings.ReplaceAll(rr.Body.String(), addr, "[fixture]"))
		require.Contains(t, rr.Body.String(), "the balance on "+day+" cannot be rebuilt exactly: ")
		require.NotContains(t, rr.Body.String(), `"status":"exact"`)
		b := statement(addr)
		require.Equal(t, balanceIncompleteS, b["status"])
		require.Empty(t, b["holdings"], "a refused day carries no holdings")
	}
	require.Contains(t, get("/balance", wallet).Body.String(), consensusAccountReason)
	require.Equal(t, consensusAccountReason, statement(wallet)["reason"])
	require.Equal(t, filteredModuleReason(moduleFeeMarketCollector), statement(collector)["reason"])
}
