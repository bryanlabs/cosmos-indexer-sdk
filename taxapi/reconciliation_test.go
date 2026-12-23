package taxapi

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReconciliationIdentityResidualAndMissingBalances(t *testing.T) {
	addr := testAddress(t, 85)
	start, end := summaryDay(2025, 1, 1), summaryDay(2026, 1, 1)
	balance := func(status, amount string) HistoricalBalance {
		return HistoricalBalance{Status: status, Lines: []BalanceLine{{Bucket: apiLiquid, Denom: apiUatom, AmountBase: amount}}}
	}
	cases := []struct{ name, openStatus, closeStatus, close, flowStatus, status, residual string }{
		{"exact", balanceExact, balanceExact, "105", balanceExact, balanceExact, "0"},
		{"residual", balanceExact, balanceExact, "106", balanceExact, balanceApproximate, "1"},
		{"approximate anchor", balanceApproximate, balanceExact, "105", balanceExact, balanceApproximate, "0"},
		{"legacy", balanceExact, balanceExact, "105", balanceApproximate, balanceApproximate, "0"},
		{"missing opening", balanceIncompleteS, balanceExact, "105", balanceExact, "unavailable", ""},
		{"missing closing", balanceExact, balanceNotReached, "105", balanceExact, "unavailable", ""},
		{"missing flows", balanceExact, balanceExact, "105", "unavailable", "unavailable", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := buildReconciliation(addr, apiUatom, start, end, balance(c.openStatus, "100"), balance(c.closeStatus, c.close), d(12), d(7), c.flowStatus, "")
			require.Equal(t, c.status, r.Status)
			if c.residual != "" {
				require.NotNil(t, r.Closing)
				require.Equal(t, "105", *r.Closing)
				require.Equal(t, c.residual, *r.Residual)
			} else {
				require.Nil(t, r.Closing)
				require.Nil(t, r.Residual)
			}
			if c.openStatus == balanceIncompleteS {
				require.Nil(t, r.Opening)
			}
			if c.closeStatus == balanceNotReached {
				require.Nil(t, r.OnChainClosing)
			}
			if c.flowStatus == "unavailable" {
				require.Nil(t, r.Inflows)
				require.Nil(t, r.Outflows)
			}
			b, err := json.Marshal(r)
			require.NoError(t, err)
			require.NotContains(t, string(b), "total_usd")
		})
	}
	// Arbitrarily large integer balances do not pass through floats.
	big := "1234567890123456789012345678901234567890"
	r := buildReconciliation(addr, apiUatom, start, end, balance(balanceExact, big), balance(balanceExact, big), d(7), d(7), balanceExact, "")
	require.Equal(t, big, *r.Closing)
	require.Equal(t, "0", *r.Residual)
}

func TestReconciliationLegacyBalanceDaysPostgres(t *testing.T) {
	s := refundCachePGFixture(t)
	legacyCoverageFixture(s)
	schema := legacyTestSchema(t, s)
	addr := testAddress(t, 87)
	legacyExec(t, s, schema, "UPDATE L.eras SET published = true WHERE era = 3")
	require.NoError(t, s.db.Exec("INSERT INTO "+schema+".balance_days VALUES ('cosmoshub-3',?,'2019-12-11',1,?::jsonb),('cosmoshub-3',?,'2019-12-20',2,?::jsonb)", addr, `{"liquid":{"uatom":"100"}}`, addr, `{"liquid":{"uatom":"85"}}`).Error)
	require.NoError(t, s.db.Exec("INSERT INTO "+schema+".reconciliation VALUES ('cosmoshub-3',?,'liquid','closed')", addr).Error)
	require.NoError(t, s.db.Exec("INSERT INTO "+schema+".taxable_events (chain_id,height,phase,tx_index,msg_index,sub_index,category,amount,denom,from_addr,to_addr,timestamp) VALUES ('cosmoshub-3',2,2,0,0,0,'transfer','10','uatom',?,'merchant','2019-12-20')", addr).Error)
	require.NoError(t, s.db.Exec("INSERT INTO "+schema+".tx_inclusions VALUES ('cosmoshub-3',2,0,'TEST','5uatom',?,true)", addr).Error)
	require.NoError(t, s.RefreshLegacyEras(context.Background()))
	t.Setenv("NODE_REST_API", "")
	require.NoError(t, s.db.Exec("SET default_transaction_read_only = on").Error)
	t.Cleanup(func() { _ = s.db.Exec("SET default_transaction_read_only = off").Error })
	rec := httptest.NewRecorder()
	s.handleReconciliation(rec, httptest.NewRequest("GET", "/reconciliation-statement?address="+addr+"&start=2019-12-20&end=2019-12-21", nil))
	require.Equal(t, 200, rec.Code)
	var body struct {
		Wallets []Reconciliation `json:"wallets"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Wallets, 1)
	r := body.Wallets[0]
	require.Equal(t, balanceApproximate, r.Status)
	require.Equal(t, "85", *r.Closing)
	require.Equal(t, "0", *r.Residual)
	require.Equal(t, hub3ChainID, r.ClosingBalance.ChainID)
}

func TestReconciliationInputStrictDatesAndWalletScope(t *testing.T) {
	addr := testAddress(t, 86)
	q := url.Values{apiAddress: {addr}, apiStart: {"2025-01-01"}, apiEnd: {"2026-01-01"}}
	_, err := parseReconciliation(q)
	require.NoError(t, err)
	for _, change := range []url.Values{
		{apiStart: {"2025-02-29"}}, {apiEnd: {"2024-01-01"}}, {apiStart: {"2018-01-01"}}, {apiEnd: {"2040-01-01"}},
		{apiStart: {"2025-01-01", "2025-01-02"}}, {apiAddresses: {addr}}, {apiAddress: {addr + "," + addr}},
		{apiAddress: {"bad"}}, {apiFormat: {"xml"}},
	} {
		clone := url.Values{}
		for k, v := range q {
			clone[k] = v
		}
		for k, v := range change {
			clone[k] = v
		}
		_, err := parseReconciliation(clone)
		require.Error(t, err)
	}
	rec := httptest.NewRecorder()
	(&Server{}).handleReconciliation(rec, httptest.NewRequest("GET", "/reconciliation-statement?start=bad", nil))
	require.Equal(t, 400, rec.Code)
}

func TestReconciliationEarlyStakingBankFlowsPostgres(t *testing.T) {
	sc := newSegScenario(t)
	s, addr := sc.s, sc.wallets[0]
	s.SetEarlyHubLedger(true, true)
	for _, sql := range []string{
		"UPDATE chains SET chain_id = 'cosmoshub-4'",
		"UPDATE tax_ledger_scans SET chain = 'mainnet'",
		"CREATE TEMP TABLE taxable_events (message_id bigint,block_height bigint,category text,amount text,denom text,from_addr text,to_addr text,validator_address text,detail text,sub_index int)",
		// Before v6 the completion emits only its staking block event.
		"DELETE FROM block_event_attributes WHERE block_event_id IN (SELECT id FROM block_events WHERE block_id = 200 AND block_event_type_id IN (SELECT id FROM block_event_types WHERE type = 'coin_received'))",
	} {
		require.NoError(t, s.db.Exec(sql).Error)
	}
	validator := testValoper(t, 88)
	message := sc.f.next + 2
	sc.f.msg(150, fxe("delegate", "validator", validator, "amount", "55uatom"))
	require.NoError(t, s.db.Exec("INSERT INTO taxable_events VALUES (?,150,'delegate','55','uatom',?,?,?,'',0)", message, addr, validator, validator).Error)
	operator, err := AccountOperator(addr)
	require.NoError(t, err)
	// The chain names the signer on the message, as the staking module's
	// message event and the self bond's coin_spent do.
	sc.f.msg(165, fxe("create_validator", "validator", operator, "amount", "25uatom"), fxe("message", "sender", addr))
	in, out, status, err := s.nativeBankFlows(apiMainnet, addr, 123, 243)
	require.NoError(t, err)
	require.Equal(t, balanceExact, status)
	require.Equal(t, "2789", in.String(), "completion is counted exactly once")
	require.Equal(t, "400", out.String(), "fees, attributed delegation and self bond are outflows")
	s.SetEarlyHubLedger(true, false)
	_, _, status, err = s.nativeBankFlows(apiMainnet, addr, 123, 243)
	require.Error(t, err)
	require.Equal(t, "unavailable", status)
}

func TestReconciliationBankFlowsAndReadOnlyEndpointPostgres(t *testing.T) {
	sc := newSegScenario(t)
	s, addr := sc.s, sc.wallets[0]
	in, out, status, err := s.nativeBankFlows(segChain, addr, 123, 243)
	require.NoError(t, err)
	require.Equal(t, balanceExact, status)
	require.Equal(t, "2789", in.String())
	require.Equal(t, "320", out.String())
	// Stored daily state is the independent closing source. No node read should
	// be made for these built dates, and the API may not write to the database.
	from, to := summaryDay(2025, 3, 1), summaryDay(2025, 3, 6)
	require.NoError(t, s.db.Save(&BalanceBuild{Chain: segChain, FromDay: &from, ToDay: &to}).Error)
	require.NoError(t, s.db.Create([]BalanceDay{
		{Chain: segChain, Address: addr, Day: from, Height: 123, AnchorHeight: 250, Holdings: `{"liquid":{"uatom":"989250"}}`},
		{Chain: segChain, Address: addr, Day: to, Height: 243, AnchorHeight: 250, Holdings: `{"liquid":{"uatom":"991719"}}`},
		{Chain: segChain, Address: sc.wallets[1], Day: from, Height: 123, AnchorHeight: 250, Holdings: `{"liquid":{"uatom":"1001200"}}`},
		{Chain: segChain, Address: sc.wallets[1], Day: to, Height: 243, AnchorHeight: 250, Holdings: `{"liquid":{"uatom":"1000513"}}`},
	}).Error)
	t.Setenv("NODE_REST_API", "http://127.0.0.1:1")
	t.Setenv("NODE_RPC_API", "http://127.0.0.1:1")
	require.NoError(t, s.db.Exec("SET default_transaction_read_only = on").Error)
	t.Cleanup(func() { _ = s.db.Exec("SET default_transaction_read_only = off").Error })
	endpoint := "/reconciliation-statement?chain=testnet&address=" + addr + "&start=2025-03-02&end=2025-03-07"
	rec := httptest.NewRecorder()
	s.handleReconciliation(rec, httptest.NewRequest("GET", endpoint, nil))
	require.Equal(t, 200, rec.Code, "read-only endpoint must use stored daily balances without network")
	var body struct {
		Wallets []Reconciliation `json:"wallets"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Wallets, 1)
	r := body.Wallets[0]
	require.Equal(t, balanceExact, r.Status)
	require.Equal(t, "0", *r.Residual)
	require.Equal(t, "991719", *r.Closing)
	require.Equal(t, int64(123), r.OpeningBalance.Height)
	require.Equal(t, int64(243), r.ClosingBalance.Height)
	csvRec := httptest.NewRecorder()
	s.handleReconciliation(csvRec, httptest.NewRequest("GET", endpoint+"&format=csv", nil))
	require.Equal(t, 200, csvRec.Code)
	records, err := csv.NewReader(strings.NewReader(csvRec.Body.String())).ReadAll()
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Len(t, records[1], len(records[0]))
	require.Equal(t, "0", records[1][10])
	// A named hole affects only its wallet, not the other wallet's statement.
	multi := strings.Replace(endpoint, "address="+addr, "addresses="+addr+","+sc.wallets[1], 1)
	multiRec := httptest.NewRecorder()
	s.handleReconciliation(multiRec, httptest.NewRequest("GET", multi, nil))
	require.Equal(t, 200, multiRec.Code)
	require.NoError(t, json.Unmarshal(multiRec.Body.Bytes(), &body))
	require.Len(t, body.Wallets, 2)
	require.Equal(t, balanceExact, body.Wallets[0].Status)
	require.Equal(t, "unavailable", body.Wallets[1].Status)
	require.Nil(t, body.Wallets[1].Closing)
	require.Nil(t, body.Wallets[1].Residual)
	// Reusing a successful result for a different wallet is forbidden.
	other := buildReconciliation(sc.wallets[1], apiUatom, time.Now(), time.Now(), HistoricalBalance{Status: balanceIncompleteS}, HistoricalBalance{Status: balanceNotReached}, d(0), d(0), "unavailable", "")
	require.Nil(t, other.Opening)
	require.Nil(t, other.OnChainClosing)
	require.Nil(t, other.Residual)
}
