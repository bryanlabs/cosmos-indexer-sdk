package taxapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// writeTaxErrorProblem answers err through the problem middleware, as a
// handler does, and returns the status and the problem body.
func writeTaxErrorProblem(t *testing.T, err error) (int, Problem) {
	t.Helper()
	rec := httptest.NewRecorder()
	withProblems(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeTaxError(w, err) })).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/schedule-d", nil))
	var p Problem
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p), rec.Body.String())
	return rec.Code, p
}

func TestWriteTaxErrorDeadlineIsGatewayTimeout(t *testing.T) {
	for name, err := range map[string]error{
		"context deadline":        fmt.Errorf("read snapshot: %w", context.DeadlineExceeded),
		"statement timeout":       fmt.Errorf("query: %w", &pgconn.PgError{Code: pgQueryCanceled, Message: "canceling statement due to statement timeout"}),
		"wrapped commission read": &CommissionReadFailure{wrappedErr: context.DeadlineExceeded},
	} {
		code, p := writeTaxErrorProblem(t, err)
		require.Equal(t, http.StatusGatewayTimeout, code, name)
		require.Equal(t, "upstream_timeout", p.Code, name)
		require.Equal(t, err.Error(), p.Detail, name)
	}
	for name, err := range map[string]error{
		"user cancel": &pgconn.PgError{Code: pgQueryCanceled, Message: "canceling statement due to user request"},
		"client gone": fmt.Errorf("read: %w", context.Canceled),
		"plain":       errors.New("boom"),
	} {
		code, p := writeTaxErrorProblem(t, err)
		require.Equal(t, http.StatusInternalServerError, code, name)
		require.Equal(t, "internal_error", p.Code, name)
	}
}

// TestWriteTaxErrorRealTimeoutsPostgres runs both timeouts against a real
// server, so the driver's own error values are the ones mapped.
func TestWriteTaxErrorRealTimeoutsPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN for native Postgres timeout mapping")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })

	stmt := database.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout = 50").Error; err != nil {
			return err
		}
		return tx.Exec("SELECT pg_sleep(2)").Error
	})
	require.Error(t, stmt)
	code, p := writeTaxErrorProblem(t, stmt)
	require.Equal(t, http.StatusGatewayTimeout, code, stmt.Error())
	require.Contains(t, p.Detail, "statement timeout")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	deadline := database.WithContext(ctx).Exec("SELECT pg_sleep(2)").Error
	require.Error(t, deadline)
	code, _ = writeTaxErrorProblem(t, deadline)
	require.Equal(t, http.StatusGatewayTimeout, code, deadline.Error())
}
