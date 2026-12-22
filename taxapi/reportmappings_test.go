package taxapi

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReportMappingsStrictValidation(t *testing.T) {
	addr := testAddress(t, 75)
	valid := `{"` + addr + `":{"name":"Treasury","type":"own_cold_wallet"}}`
	labels, err := counterpartyLabelsFromQuery(url.Values{"counterparty_labels": {valid}})
	require.NoError(t, err)
	require.Equal(t, "Treasury", labels[addr].Name)
	for name, raw := range map[string]string{
		"null": "null", "empty": "", "array": "[]", "trailing": valid + " {}",
		"duplicate address":  `{"` + addr + `":{"name":"A","type":"vendor"},"` + addr + `":{"name":"B","type":"vendor"}}`,
		"duplicate field":    `{"` + addr + `":{"name":"A","name":"B","type":"vendor"}}`,
		"unknown field":      `{"` + addr + `":{"name":"A","type":"vendor","entity_id":"x"}}`,
		"missing name":       `{"` + addr + `":{"type":"vendor"}}`,
		"field case":         `{"` + addr + `":{"Name":"A","type":"vendor"}}`,
		"unpaired surrogate": `{"` + addr + `":{"name":"A\ud800","type":"vendor"}}`,
		"null entry":         `{"` + addr + `":null}`,
		"null field":         `{"` + addr + `":{"name":null,"type":"vendor"}}`,
		"bad checksum":       `{"cosmos1bad":{"name":"A","type":"vendor"}}`,
		"operator key":       `{"` + testValoper(t, 75) + `":{"name":"A","type":"vendor"}}`,
		"bad type":           `{"` + addr + `":{"name":"A","type":"anything"}}`,
		"control":            `{"` + addr + `":{"name":"A\nB","type":"vendor"}}`,
		"bidi":               `{"` + addr + `":{"name":"A\u202eB","type":"vendor"}}`,
		"long name":          `{"` + addr + `":{"name":"` + strings.Repeat("a", 121) + `","type":"vendor"}}`,
		"oversize":           strings.Repeat(" ", maxReportMappingBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := counterpartyLabelsFromQuery(url.Values{"counterparty_labels": {raw}})
			require.Error(t, err)
		})
	}
	_, err = counterpartyLabelsFromQuery(url.Values{"counterparty_labels": {valid, valid}})
	require.Error(t, err)
	many := map[string]CounterpartyLabel{}
	for i := 0; i < 257; i++ {
		many[strings.Repeat("x", i+1)] = CounterpartyLabel{"A", "vendor"}
	}
	b, _ := json.Marshal(many)
	_, err = counterpartyLabelsFromQuery(url.Values{"counterparty_labels": {string(b)}})
	require.Error(t, err)
}

func TestReportLabelsAreResponseLocalAndCSVSafe(t *testing.T) {
	from, to := testAddress(t, 76), testAddress(t, 77)
	rows := []Row{{Time: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), Category: apiTransfer, Direction: apiOut, From: from, To: to, Symbol: "ATOM", Denom: "uatom", Amount: d(2), ValueUSD: d(20)}}
	labels := CounterpartyLabels{to: {Name: "=HYPERLINK(\"bad\")", Type: "vendor"}}
	annotated := applyCounterpartyLabels(rows, labels)
	require.Nil(t, rows[0].ToLabel)
	require.Equal(t, labels[to].Name, annotated[0].ToLabel.Name)
	require.Nil(t, applyCounterpartyLabels(rows, nil)[0].ToLabel)
	lines := applyJournalMappings(mustBuildJournal(t, annotated, undisclosedAlways), nil, true)
	require.Len(t, lines, 2)
	for _, l := range lines {
		require.Equal(t, labels[to].Name, l.CounterpartyLabel)
		require.Equal(t, "vendor", l.CounterpartyType)
	}
	var journal bytes.Buffer
	require.NoError(t, WriteJournalCSV(&journal, lines))
	records, err := csv.NewReader(&journal).ReadAll()
	require.NoError(t, err)
	require.Equal(t, []string{"counterparty_label", "counterparty_type"}, records[0][15:])
	require.True(t, strings.HasPrefix(records[1][15], "'="))
	for _, rec := range records {
		require.Len(t, rec, len(records[0]))
	}
	var generic, preview, base bytes.Buffer
	require.NoError(t, WriteCSV(&generic, apiGeneric, annotated))
	require.NoError(t, WritePreviewCSV(&preview, apiSumm, annotated))
	require.NoError(t, WritePreviewCSV(&base, apiSumm, rows))
	for _, text := range []string{generic.String(), preview.String()} {
		require.Contains(t, text, "vendor")
		require.Contains(t, text, "HYPERLINK")
	}
	overlaid, err := labelPreviewCSV(base.String(), labels)
	require.NoError(t, err)
	require.Contains(t, overlaid, "To Label")
	require.NotContains(t, base.String(), "To Label")
	plain, err := labelPreviewCSV(base.String(), nil)
	require.NoError(t, err)
	require.Equal(t, base.String(), plain)
	other, err := labelPreviewCSV(base.String(), CounterpartyLabels{from: {Name: "Different report", Type: "payroll"}})
	require.NoError(t, err)
	require.NotContains(t, other, "HYPERLINK")
	require.NotContains(t, other, "vendor")
	// Labels never change balances or posting accounts.
	plainLines := mustBuildJournal(t, rows, undisclosedAlways)
	for i, l := range lines {
		require.Equal(t, plainLines[i].Account, l.Account)
		require.Equal(t, plainLines[i].Debit, l.Debit)
		require.Equal(t, plainLines[i].Credit, l.Credit)
	}
}

func TestJournalAccountMappingPreservesDefaults(t *testing.T) {
	rows := []Row{{Time: time.Now(), Category: apiReward, Direction: "in", Symbol: "ATOM", Amount: d(2), ValueUSD: d(20)}}
	base := mustBuildJournal(t, rows, undisclosedAlways)
	var before, after bytes.Buffer
	require.NoError(t, WriteJournalCSV(&before, base))
	require.NoError(t, WriteJournalCSV(&after, applyJournalMappings(base, nil, false)))
	require.Equal(t, before.String(), after.String())
	mapping, err := accountMappingFromQuery(url.Values{"account_mapping": {`{"reward":{"code":"4100","name":"Staking Revenue"},"Digital Assets":{"code":"1200","name":"Crypto Assets"}}`}})
	require.NoError(t, err)
	mapped := applyJournalMappings(base, mapping, false)
	require.Equal(t, "1200", mapped[0].AccountCode)
	require.Equal(t, "4100", mapped[1].AccountCode)
	require.Empty(t, base[0].AccountCode)
	var out bytes.Buffer
	require.NoError(t, WriteJournalCSV(&out, mapped))
	records, err := csv.NewReader(&out).ReadAll()
	require.NoError(t, err)
	require.Equal(t, []string{"account_code", "account_name"}, records[0][15:])
	for i, l := range mapped {
		require.Equal(t, base[i].Account, l.Account)
		require.Equal(t, base[i].Debit, l.Debit)
		require.Equal(t, base[i].Credit, l.Credit)
	}
	for _, raw := range []string{
		`{"unknown":{"code":"1","name":"x"}}`,
		`{"fee":{"code":"","name":"x"}}`,
		`{"fee":{"code":"1","name":"x","side":"credit"}}`,
		`{"fee":{"code":"1","name":"x"},"Expense: Transaction Fees":{"code":"2","name":"y"}}`,
		`{"fee":{"code":"1","code":"2","name":"x"}}`,
	} {
		_, err := accountMappingFromQuery(url.Values{"account_mapping": {raw}})
		require.Error(t, err)
	}
}

func TestReportMappingHandlersValidateBeforeDatabase(t *testing.T) {
	for _, handler := range []func(http.ResponseWriter, *http.Request){(&Server{}).handleJournal, (&Server{}).handleEvents, (&Server{}).handleReportJob} {
		req := httptest.NewRequest(http.MethodGet, "/?address=placeholder&counterparty_labels=null", nil)
		rec := httptest.NewRecorder()
		handler(rec, req)
		require.Equal(t, 400, rec.Code)
	}
}
