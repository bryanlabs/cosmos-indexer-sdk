package taxapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	dbpkg "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// Every write in these tests goes to a new schema on an explicitly opted-in
// loopback-only PostgreSQL server. No production DSN or live node is used.
func fxHTTPFixture(t *testing.T) (*Server, string, string) {
	t.Helper()
	if os.Getenv("COSMOS_TAX_TEST_ISOLATED_DSN") == "" {
		t.Skip("set COSMOS_TAX_TEST_ISOLATED_DSN to a disposable loopback PostgreSQL server")
	}
	database := isolatedAPIFixtureDB(t)
	require.NoError(t, dbpkg.MigrateModels(database))
	require.NoError(t, database.AutoMigrate(&tax.TaxableEvent{}, &ReportJob{}, &ReportBuild{}, &FailedTxFee{}, &FeeGrantUse{}, &BalanceBuild{}, &BalanceDay{}, &ValidatorKey{}, &ValidatorReportUsage{}, &ValidatorConsensus{}))
	wallet, val := testAddress(t, 71), flowPGValoper(71)
	require.NoError(t, database.Exec("INSERT INTO addresses(id,address) VALUES(1,?)", wallet).Error)
	for _, q := range []string{
		"INSERT INTO chains(id,chain_id) VALUES(1,'cosmoshub-4')",
		"INSERT INTO blocks(id,chain_id,proposer_cons_address_id,height,time_stamp,tx_indexed) VALUES(1,1,1,100,'2026-05-20T23:59:59Z',true),(2,1,1,101,'2026-05-21T23:59:59Z',true),(3,1,1,102,'2026-05-22T00:00:00Z',true)",
		"INSERT INTO txes(id,block_id,hash,code,memo) VALUES(1,1,'FXA',0,''),(2,2,'FXB',0,'')",
		"INSERT INTO message_types(id,message_type) VALUES(1,'/cosmos.distribution.v1beta1.MsgWithdrawDelegatorReward')",
		"INSERT INTO messages(id,tx_id,message_type_id,message_index) VALUES(1,1,1,0),(2,2,1,0)",
	} {
		require.NoError(t, database.Exec(q).Error)
	}
	for i := 0; i < 3; i++ {
		msg, day, hash, height := uint(1), 20, "FXA", int64(100)
		if i == 2 {
			msg, day, hash, height = 2, 21, "FXB", 101
		}
		row := tax.TaxableEvent{MessageID: msg, SubIndex: i, Category: apiReward, ToAddr: wallet, Amount: "1234567", Denom: apiUatom, BlockHeight: height, Timestamp: time.Date(2026, 5, day, 12, 0, 0, 0, time.UTC), TxHash: hash, ValidatorAddress: val, RewardTrigger: "claim"}
		require.NoError(t, database.Omit(apiMessage).Create(&row).Error)
	}
	from, to := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 5, 21, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.Create(&BalanceBuild{Chain: apiMainnet, FromDay: &from, ToDay: &to}).Error)
	require.NoError(t, database.Create(&BalanceDay{Chain: apiMainnet, Address: wallet, Day: from, Height: 100, AnchorHeight: 102, Holdings: `{"liquid":{"uatom":"1003000"}}`}).Error)
	require.NoError(t, database.Create(&ValidatorKey{ValidatorName: "Fixture", APIKey: "fx-fixture-only"}).Error)
	prices := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/denoms" {
			_, _ = w.Write([]byte(`{"denoms":{"uatom":{"symbol":"ATOM","decimals":6}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"usd":2,"found":true}`))
	}))
	t.Cleanup(prices.Close)
	t.Setenv("NODE_REST_API", prices.URL)
	t.Setenv("NODE_RPC_API", prices.URL)
	oracle := NewOracle(prices.URL, "")
	oracle.validators = map[string]string{val: "Fixture"}
	oracle.validatorsAt = time.Now()
	return &Server{db: database, native: DefaultNativeAsset, oracle: oracle, fx: fxFixtureOracle(t)}, wallet, val
}

func fxHTTPCall(t *testing.T, s *Server, path string, q url.Values) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path+"?"+q.Encode(), nil))
	// Redact fixture identifiers from any failure diagnostics.
	if rr.Code != 200 {
		text := rr.Body.String()
		for _, key := range []string{apiAddress, apiValidator, "api_key"} {
			if v := q.Get(key); v != "" {
				text = strings.ReplaceAll(text, v, "[fixture]")
			}
		}
		t.Log(text)
	}
	require.Equal(t, 200, rr.Code, "endpoint %s", path)
	return rr
}
func fxHTTPJSON(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	// Non-USD JSON branches must not fall back to text/plain sniffing.
	if strings.Contains(rr.Body.String(), `"reporting_currency"`) {
		require.Contains(t, rr.Header().Get(apiContentType), apiJSONContentType)
	}
	var out map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	return out
}

func TestFXReportEndpointsPostgres(t *testing.T) {
	s, wallet, _ := fxHTTPFixture(t)
	for _, ccy := range []string{"USD", "CHF", "EUR", "GBP"} {
		t.Run(ccy, func(t *testing.T) {
			q := url.Values{apiAddress: {wallet}, apiStart: {"2026-05-20"}, apiEnd: {"2026-05-22"}, "reporting_currency": {ccy}, apiFormat: {apiGeneric}, apiDate: {"2026-05-21"}, "api_key": {"fx-fixture-only"}}
			suffix := strings.ToLower(ccy)
			expected := map[string]string{"USD": "7.41", "CHF": "6.18", "EUR": "5.94", "GBP": "5.43"}[ccy]
			// Events use raw USD values before conversion even when USD cells have
			// already been rounded for presentation.
			rr := fxHTTPCall(t, s, "/events", q)
			records, err := fxReadCSV(rr.Body.String())
			require.NoError(t, err)
			require.Len(t, records, 4)
			idx := fxIndex(records[0])
			_, has := idx["value_"+suffix]
			require.True(t, has)
			if ccy != "USD" {
				require.Equal(t, idx["value_usd"]+1, idx["value_"+suffix])
				require.Equal(t, ccy, records[1][idx["reporting_currency"]])
				require.Equal(t, map[string]string{"CHF": "0.8", "EUR": "0.8", "GBP": "0.6"}[ccy], records[1][idx["fx_rate"]])
			}
			// Income and the compact delegator report total the printed row
			// cells (OPS-894): a filer adding the rows gets the total.
			rr = fxHTTPCall(t, s, "/income", q)
			records, err = fxReadCSV(rr.Body.String())
			require.NoError(t, err)
			idx = fxIndex(records[0])
			printed := decimal.Zero
			for _, rec := range records[1:4] {
				printed = printed.Add(decimal.RequireFromString(rec[idx["value_"+suffix]]))
			}
			require.Equal(t, expected, printed.StringFixed(2))
			require.Equal(t, expected, decimal.RequireFromString(records[4][idx["value_"+suffix]]).StringFixed(2))
			rr = fxHTTPCall(t, s, "/delegator-report", q)
			body := fxHTTPJSON(t, rr)
			require.Equal(t, expected, body["rewards_"+suffix])
			if ccy != "USD" {
				require.Equal(t, ccy, body["reporting_currency"])
				require.Len(t, body["fx_rates"], 2)
			}
			q.Set(apiFormat, "json")
			body = fxHTTPJSON(t, fxHTTPCall(t, s, "/journal", q))
			lines := body["lines"].([]any)
			require.Len(t, lines, 6)
			journalIncome := decimal.Zero
			for _, line := range lines {
				m := line.(map[string]any)
				if m["account"] == acctStakingIncome {
					journalIncome = journalIncome.Add(decimal.RequireFromString(m["credit_"+suffix].(string)))
				}
			}
			require.Equal(t, expected, journalIncome.StringFixed(2), "journal staking income must tie to the income report total")
			if ccy != "USD" {
				totals := body["trial_balance"].(map[string]any)
				require.Equal(t, totals["debit_"+suffix], totals["credit_"+suffix])
				require.Equal(t, totals["debit_usd"], totals["credit_usd"])
				require.Equal(t, ccy, body["reporting_currency"])
			}
			q.Set(apiFormat, apiCSV)
			records, err = fxReadCSV(fxHTTPCall(t, s, "/journal", q).Body.String())
			require.NoError(t, err)
			idx = fxIndex(records[0])
			last := records[len(records)-1]
			require.Equal(t, last[idx["debit_"+suffix]], last[idx["credit_"+suffix]])
			q.Set(apiFormat, "json")
			body = fxHTTPJSON(t, fxHTTPCall(t, s, "/positions", q))
			positions := body["positions"].([]any)
			require.Len(t, positions, 1)
			p := positions[0].(map[string]any)
			require.NotNil(t, p["market_value_"+suffix])
			require.NotNil(t, p["cost_basis_"+suffix])
			require.NotNil(t, p["unrealized_gain_"+suffix])
			q.Set(apiFormat, apiCSV)
			records, err = fxReadCSV(fxHTTPCall(t, s, "/positions", q).Body.String())
			require.NoError(t, err)
			idx = fxIndex(records[0])
			require.Equal(t, p["market_value_"+suffix], records[1][idx["market_value_"+suffix]])
			// Omitting reporting_currency and explicit USD give the same transport.
			q.Set("reporting_currency", "USD")
			explicit := fxHTTPCall(t, s, "/events", q).Body.String()
			q.Del("reporting_currency")
			require.Equal(t, explicit, fxHTTPCall(t, s, "/events", q).Body.String())
		})
	}
}

func TestFXBalanceEndpointsPostgres(t *testing.T) {
	s, wallet, _ := fxHTTPFixture(t)
	for _, ccy := range []string{"USD", "CHF", "EUR", "GBP"} {
		q := url.Values{apiAddress: {wallet}, apiDate: {"2026-05-20"}, "dates": {"2026-05-20"}, "reporting_currency": {ccy}}
		suffix := strings.ToLower(ccy)
		balances := fxHTTPJSON(t, fxHTTPCall(t, s, "/balance-statement", q))["balances"].([]any)
		b := balances[0].(map[string]any)
		require.Equal(t, "2.01", b["total_usd"], "USD snapshot presentation stays authoritative and unchanged")
		expected := map[string]string{"USD": "2.01", "CHF": "1.60", "EUR": "1.60", "GBP": "1.20"}[ccy]
		require.Equal(t, expected, b["total_"+suffix])
		holding := b["holdings"].([]any)[0].(map[string]any)
		if ccy != "USD" {
			require.Equal(t, expected, holding["value_"+suffix])
			require.Equal(t, "2026-05-20", b["fx_fixing_date"])
		}
		single := fxHTTPJSON(t, fxHTTPCall(t, s, "/balance", q))
		require.Equal(t, expected, single["total_"+suffix])
		q.Set(apiFormat, apiCSV)
		records, err := fxReadCSV(fxHTTPCall(t, s, "/balance-statement", q).Body.String())
		require.NoError(t, err)
		require.Len(t, records, 3)
		idx := fxIndex(records[0])
		require.Equal(t, expected, records[1][idx["value_"+suffix]])
		require.Equal(t, expected, records[2][idx["value_"+suffix]])
	}
}

func TestFXValidatorStatementPostgres(t *testing.T) {
	s, wallet, val := fxHTTPFixture(t)
	require.NoError(t, s.db.Omit(apiMessage).Create(&tax.TaxableEvent{MessageID: 2, SubIndex: 9, Category: apiCommission, ToAddr: wallet, Amount: "9000000", Denom: apiUatom, BlockHeight: 101, Timestamp: time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC), TxHash: "FXB", ValidatorAddress: val}).Error)
	for _, ccy := range []string{"USD", "CHF", "EUR", "GBP"} {
		q := url.Values{apiValidator: {val}, apiStart: {"2026-05-20"}, apiEnd: {"2026-05-22"}, "reporting_currency": {ccy}}
		body := fxHTTPJSON(t, fxHTTPCall(t, s, "/validator-statement", q))
		total := body["total"].(map[string]any)
		month := body["months"].([]any)[0].(map[string]any)
		suffix := strings.ToLower(ccy)
		commission := map[string]string{"USD": "18.00", "CHF": "16.20", "EUR": "14.40", "GBP": "18.00"}[ccy]
		reward := map[string]string{"USD": "7.41", "CHF": "6.17", "EUR": "5.93", "GBP": "5.43"}[ccy]
		require.Equal(t, commission, total["commission_"+suffix])
		require.Equal(t, reward, total["delegator_rewards_"+suffix])
		require.Equal(t, total["commission_"+suffix], month["commission_"+suffix])
		q.Set(apiFormat, apiCSV)
		records, err := fxReadCSV(fxHTTPCall(t, s, "/validator-statement", q).Body.String())
		require.NoError(t, err)
		require.Len(t, records, 3)
		idx := fxIndex(records[0])
		require.Equal(t, commission, records[1][idx["commission_"+suffix]])
		require.Equal(t, reward, records[1][idx["delegator_rewards_"+suffix]])
		require.Equal(t, commission, records[2][idx["commission_"+suffix]])
		require.Equal(t, reward, records[2][idx["delegator_rewards_"+suffix]])
		if ccy != "USD" {
			require.Equal(t, "validator,moniker,month,symbol,commission_amount,commission_usd,commission_"+suffix+",delegator_rewards_amount,delegator_rewards_usd,delegator_rewards_"+suffix+",reward_events,unique_delegators,price_missing_days,price_missing_events,incomplete,reporting_currency,fx_convention", strings.Join(records[0], ","))
			require.Equal(t, idx["commission_usd"]+1, idx["commission_"+suffix])
			require.Equal(t, idx["delegator_rewards_usd"]+1, idx["delegator_rewards_"+suffix])
			require.Equal(t, ccy, body["reporting_currency"])
		}
	}
}

func TestFXFailuresAreAtomicPostgres(t *testing.T) {
	s, wallet, val := fxHTTPFixture(t)
	// A supported currency with no historical fixing cannot become a zero.
	for _, path := range []string{"/events", "/income", "/journal", "/positions", "/delegator-report", "/balance-statement", "/validator-statement"} {
		q := url.Values{apiAddress: {wallet}, apiValidator: {val}, apiStart: {"2026-05-20"}, apiEnd: {"2026-05-22"}, apiDate: {"2026-05-20"}, "dates": {"2026-05-20"}, "api_key": {"fx-fixture-only"}, apiFormat: {apiGeneric}, "reporting_currency": {"JPY"}}
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", fmt.Sprintf("%s?%s", path, q.Encode()), nil))
		require.Equal(t, 422, rr.Code, "endpoint %s", path)
		require.Contains(t, rr.Body.String(), "no ECB fixing")
		require.NotContains(t, rr.Header().Get("Content-Type"), "text/csv")
	}
}
