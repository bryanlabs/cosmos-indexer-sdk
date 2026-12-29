package taxapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func wasmPublicFixture() WasmSubmission {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return WasmSubmission{ID: 7, Chain: "cosmoshub", ContractAddress: "synthetic-contract", Kind: "capability_gap", Status: WasmSubmissionUnderReview, Contact: "synthetic@example.invalid", Note: "PRIVATE_FIXTURE", StatusReason: "PRIVATE_REASON", CreatedAt: at, UpdatedAt: at}
}

func wasmFixtureRows(sub WasmSubmission) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "chain", "contract_address", "kind", "status", "contact", "note", "status_reason", "created_at", "updated_at"}).AddRow(sub.ID, sub.Chain, sub.ContractAddress, sub.Kind, sub.Status, sub.Contact, sub.Note, sub.StatusReason, sub.CreatedAt, sub.UpdatedAt)
}

func requireWasmPublicFields(t *testing.T, body []byte, sub WasmSubmission) {
	t.Helper()
	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	require.Len(t, got, 7)
	for _, key := range []string{"id", "chain", "contract_address", "kind", "status", "created_at", "updated_at"} {
		require.Contains(t, got, key)
	}
	require.Equal(t, float64(sub.ID), got["id"])
	require.Equal(t, sub.Chain, got["chain"])
	require.Equal(t, sub.ContractAddress, got["contract_address"])
	require.Equal(t, sub.Kind, got["kind"])
	require.Equal(t, sub.Status, got["status"])
	require.Equal(t, sub.CreatedAt.Format(time.RFC3339Nano), got["created_at"])
	require.Equal(t, sub.UpdatedAt.Format(time.RFC3339Nano), got["updated_at"])
	require.NotContains(t, string(body), "PRIVATE")
	require.NotContains(t, string(body), "example.invalid")
}

func TestWasmPublicSerialization(t *testing.T) {
	for _, status := range []string{WasmSubmissionSubmitted, WasmSubmissionUnderReview, WasmSubmissionApproved, WasmSubmissionDeclined} {
		sub := wasmPublicFixture()
		sub.Status = status
		data, err := json.Marshal(publicWasmSubmission(sub))
		require.NoError(t, err)
		requireWasmPublicFields(t, data, sub)
	}
}

func TestWasmPublicStatusHandler(t *testing.T) {
	for _, found := range []bool{true, false} {
		t.Run(map[bool]string{true: "submission", false: "coverage_only"}[found], func(t *testing.T) {
			s, mock := correctionTestSQL(t, nil)
			mock.ExpectQuery("SELECT DISTINCT").WillReturnRows(sqlmock.NewRows([]string{"category"}).AddRow("nft_sale").AddRow("swap"))
			rows := wasmFixtureRows(wasmPublicFixture())
			if !found {
				rows = sqlmock.NewRows([]string{"id"})
			}
			mock.ExpectQuery("SELECT .*wasm_submissions").WillReturnRows(rows)
			w := httptest.NewRecorder()
			s.handleWasmSubmissionStatus(w, httptest.NewRequest(http.MethodGet, "/wasm/submissions/status?contract_address=synthetic-contract", nil))
			require.Equal(t, http.StatusOK, w.Code)
			var body struct {
				Coverage   wasmCoverage    `json:"coverage"`
				Submission json.RawMessage `json:"submission"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.True(t, body.Coverage.Classified)
			require.Equal(t, []string{"nft_sale", "swap"}, body.Coverage.Capabilities)
			if found {
				requireWasmPublicFields(t, body.Submission, wasmPublicFixture())
			} else {
				require.Empty(t, body.Submission)
			}
		})
	}
}

func TestWasmPublicCreateHandler(t *testing.T) {
	originalLimiter := wasmLimiter
	wasmLimiter = newLimiter(submissionRateLimit, submissionRateWindow)
	t.Cleanup(func() { wasmLimiter = originalLimiter })

	s, mock := correctionTestSQL(t, nil)
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO .*wasm_submissions").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	mock.ExpectCommit()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/wasm/submissions", strings.NewReader(`{"chain":"cosmoshub","contract_address":"synthetic-inf811-create","kind":"capability_gap","contact":"synthetic@example.invalid","note":"PRIVATE_FIXTURE"}`))
	s.handleCreateWasmSubmission(w, r)
	require.Equal(t, http.StatusCreated, w.Code)
	var got PublicWasmSubmission
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, WasmSubmissionSubmitted, got.Status)
	requireWasmPublicFields(t, w.Body.Bytes(), WasmSubmission{ID: 7, Chain: got.Chain, ContractAddress: "synthetic-inf811-create", Kind: "capability_gap", Status: WasmSubmissionSubmitted, CreatedAt: got.CreatedAt, UpdatedAt: got.UpdatedAt})
}

func TestWasmPrivateAdminHandlers(t *testing.T) {
	s, mock := correctionTestSQL(t, nil)
	sub := wasmPublicFixture()
	mock.ExpectQuery("SELECT .*wasm_submissions").WillReturnRows(wasmFixtureRows(sub))
	w := httptest.NewRecorder()
	s.handleListWasmSubmissions(w, httptest.NewRequest(http.MethodGet, "/wasm/submissions", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var body struct {
		Submissions []WasmSubmission `json:"submissions"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, []WasmSubmission{sub}, body.Submissions)
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "wasm_submissions" SET "status"=\$1,"status_reason"=\$2,"updated_at"=\$3 WHERE id = \$4`).
		WithArgs(WasmSubmissionDeclined, "PRIVATE_REASON", sqlmock.AnyArg(), 7).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	r := httptest.NewRequest(http.MethodPatch, "/wasm/submissions/7", strings.NewReader(`{"status":"declined","reason":"PRIVATE_REASON"}`))
	r.SetPathValue("id", "7")
	updated := httptest.NewRecorder()
	s.handleUpdateWasmSubmission(updated, r)
	require.Equal(t, http.StatusNoContent, updated.Code)
}
