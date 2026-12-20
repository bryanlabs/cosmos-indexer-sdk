package taxapi

import (
	"encoding/csv"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMappingsAndIncomeHTTPReadOnly(t *testing.T) {
	s, db, _, _ := assetReviewFixture(t)
	wallet, party := testAddress(t, 90), testAddress(t, 91)
	require.NoError(t, db.Exec("UPDATE taxable_events SET denom = 'uatom', from_addr = ?, to_addr = ?", party, wallet).Error)
	require.NoError(t, db.Exec("SET default_transaction_read_only = on").Error)
	t.Cleanup(func() { _ = db.Exec("SET default_transaction_read_only = off").Error })
	q := url.Values{apiAddress: {wallet}, apiChain: {"cosmoshub"}, apiStart: {"2026-01-01"}, apiEnd: {"2027-01-01"}, apiFormat: {"json"}, "counterparty_labels": {`{"` + party + `":{"name":"Payroll","type":"payroll"}}`}, "account_mapping": {`{"transfer_in":{"code":"2100","name":"Receipt clearing"}}`}}
	rec := httptest.NewRecorder()
	s.handleJournal(rec, httptest.NewRequest("GET", "/journal?"+q.Encode(), nil))
	require.Equal(t, 200, rec.Code)
	var body struct {
		Lines []JournalLine `json:"lines"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Lines, 2)
	require.Equal(t, "Payroll", body.Lines[0].CounterpartyLabel)
	require.Equal(t, "2100", body.Lines[1].AccountCode)
	q.Set(apiFormat, "csv")
	rec = httptest.NewRecorder()
	s.handleJournal(rec, httptest.NewRequest("GET", "/journal?"+q.Encode(), nil))
	require.Equal(t, 200, rec.Code)
	records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	require.NoError(t, err)
	require.Equal(t, []string{"counterparty_label", "counterparty_type", "account_code", "account_name"}, records[0][15:])
	q.Del("counterparty_labels")
	q.Del("account_mapping")
	q.Set(apiFormat, "json")
	rec = httptest.NewRecorder()
	s.handleJournal(rec, httptest.NewRequest("GET", "/journal?"+q.Encode(), nil))
	require.Equal(t, 200, rec.Code)
	require.NotContains(t, rec.Body.String(), "Payroll")
	require.NotContains(t, rec.Body.String(), "account_code")
	// Set up validator income outside the API's read-only execution path.
	require.NoError(t, db.Exec("SET default_transaction_read_only = off").Error)
	operator, err := AccountOperator(wallet)
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE taxable_events SET category = 'reward', from_addr = '', validator_address = ?, reward_trigger = 'claim'", operator).Error)
	require.NoError(t, db.Exec("SET default_transaction_read_only = on").Error)
	rec = httptest.NewRecorder()
	s.handleIncome(rec, httptest.NewRequest("GET", "/income?"+q.Encode(), nil))
	require.Equal(t, 200, rec.Code)
	var income struct {
		Rows    []Row            `json:"rows"`
		Summary []map[string]any `json:"validator_income"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &income))
	require.Len(t, income.Rows, 1)
	require.Len(t, income.Summary, 1)
	require.Equal(t, "self_stake_reward", income.Rows[0].ValidatorIncomeKind)
	q.Set(apiFormat, "csv")
	q.Set("validator_pack", "1")
	rec = httptest.NewRecorder()
	s.handleIncome(rec, httptest.NewRequest("GET", "/income?"+q.Encode(), nil))
	require.Equal(t, 200, rec.Code)
	records, err = csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	require.NoError(t, err)
	require.Equal(t, "validator_income_kind", records[0][14])
	require.Equal(t, "self_stake_reward", records[1][14])
}
