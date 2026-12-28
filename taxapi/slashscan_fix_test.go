package taxapi

import (
	"database/sql/driver"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func slashScanMock(t *testing.T) (*Server, sqlmock.Sqlmock) {
	t.Helper()
	raw, m, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { raw.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: raw}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	require.NoError(t, err)
	return &Server{db: db}, m
}

func expectSlashMigration(m sqlmock.Sqlmock) {
	m.ExpectQuery("SELECT count.*information_schema.tables").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	m.ExpectExec(`CREATE TABLE "tax_slash_scans"`).WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec(`CREATE INDEX.*tax_slash_scans`).WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectQuery("SELECT count.*information_schema.tables").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	m.ExpectExec(`CREATE TABLE "tax_slash_losses"`).WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec(`CREATE INDEX.*tax_slash_losses`).WillReturnResult(sqlmock.NewResult(0, 0))
}

func slashFloorNode(t *testing.T) *ledgerNode {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"result":{"sync_info":{"earliest_block_height":"2000"}}}`))
		case "/cosmos/staking/v1beta1/validators":
			_, _ = w.Write([]byte(`{"validators":[],"pagination":{}}`))
		default:
			t.Errorf("unexpected local node request: %s", r.URL.Path)
			http.Error(w, "unexpected", 500)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := servicehttp.New(srv.Client(), srv.URL)
	require.NoError(t, err)
	return &ledgerNode{rpc: client, rest: client}
}

type slashLowerBound struct{ seen *int64 }

func (a slashLowerBound) Match(v driver.Value) bool {
	n, ok := v.(int64)
	if ok {
		*a.seen = n
	}
	return ok
}

// Moving the node's floor must not move the lower bound of indexed slash
// selection: an older slash needs an explicit incomplete record, not silence.
func TestSlashRecentIncludesPrunedHistory(t *testing.T) {
	s, m := slashScanMock(t)
	node := slashFloorNode(t)
	expectSlashMigration(m)
	m.ExpectQuery(`SELECT.*FROM "chains"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
	var lo int64 = -1
	m.ExpectQuery("FROM block_events be").WithArgs("missing_signature", "double_sign", "missing_signature", "double_sign", 1, slashLowerBound{&lo}, int64(math.MaxInt64)).WillReturnRows(sqlmock.NewRows([]string{"event_id"}))
	_, err := s.ScanRecentSlashes(apiMainnet, node, nil)
	require.NoError(t, err)
	require.NoError(t, m.ExpectationsWereMet())
	require.Zero(t, lo, "even a slash below the advancing node floor must be selected")
}

// An exact operator-keyed scan may already exist beside an older unknown
// consensus scan. A rerun must retire that alias instead of skipping the height.
func TestSlashRescanRetiresAliasBesideExact(t *testing.T) {
	s, m := slashScanMock(t)
	node := slashFloorNode(t)
	expectSlashMigration(m)
	m.ExpectQuery(`SELECT.*FROM "chains"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
	rows := sqlmock.NewRows([]string{"event_id", "height", "time_stamp", "phase", "type", "key", "value"})
	for _, pair := range [][2]string{{"address", "cons"}, {"reason", "missing_signature"}, {"power", "100"}, {"burned_coins", "100uatom"}} {
		rows.AddRow(1, 1000, slashTestBlock, 0, "slash", pair[0], pair[1])
	}
	m.ExpectQuery("FROM block_events be").WillReturnRows(rows)
	m.ExpectQuery(`SELECT.*FROM "tax_slash_scans"`).WillReturnRows(sqlmock.NewRows([]string{"chain", "height", "validator", "status", "revision"}).AddRow(apiMainnet, 1000, "op", slashExact, slashScanRevision).AddRow(apiMainnet, 1000, "valcons:cons", slashIncomplete, 0))
	m.ExpectQuery(`SELECT.*FROM "tax_validator_consensus"`).WillReturnRows(sqlmock.NewRows([]string{"cons_address", "operator"}).AddRow("cons", "op"))
	m.ExpectBegin()
	m.ExpectExec(`INSERT INTO "tax_validator_consensus"`).WithArgs("cons", "op").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec(`DELETE FROM "tax_slash_losses"`).WithArgs(apiMainnet, 1000, "valcons:cons").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec(`DELETE FROM "tax_slash_scans"`).WithArgs(apiMainnet, 1000, "valcons:cons").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	_, err := s.ScanSlashes(apiMainnet, node, 0, 2000, nil)
	require.NoError(t, err)
	require.NoError(t, m.ExpectationsWereMet(), "the stale incomplete alias must be removed even when the operator is already exact")
}

func TestSlashRecentPrunedSlashStoredIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		revision     int
	}{
		{"missed_scan", "", 0},
		{"obsolete_exact", slashExact, 0},
		{"archive_incomplete", slashIncomplete, slashScanRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m := slashScanMock(t)
			node := slashFloorNode(t)
			expectSlashMigration(m)
			m.ExpectQuery(`SELECT.*FROM "chains"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
			rows := sqlmock.NewRows([]string{"event_id", "height", "time_stamp", "phase", "type", "key", "value"})
			for _, pair := range [][2]string{{"address", "cons"}, {"reason", "missing_signature"}, {"power", "100"}, {"burned_coins", "100uatom"}} {
				rows.AddRow(1, 1000, slashTestBlock, 0, "slash", pair[0], pair[1])
			}
			m.ExpectQuery("FROM block_events be").WillReturnRows(rows)
			done := sqlmock.NewRows([]string{"chain", "height", "validator", "status", "revision"})
			if tc.status != "" {
				done.AddRow(apiMainnet, 1000, "op", tc.status, tc.revision)
			}
			m.ExpectQuery(`SELECT.*FROM "tax_slash_scans"`).WillReturnRows(done)
			m.ExpectQuery(`SELECT.*FROM "tax_validator_consensus"`).WillReturnRows(sqlmock.NewRows([]string{"cons_address", "operator"}).AddRow("cons", "op"))
			var saved SlashScan
			require.NoError(t, s.db.Callback().Create().Before("gorm:create").Register("capture_slash", func(tx *gorm.DB) {
				if sc, ok := tx.Statement.Dest.(*SlashScan); ok {
					saved = *sc
				}
			}))
			if tc.status == "" {
				m.ExpectBegin()
				m.ExpectExec(`INSERT INTO "tax_validator_consensus"`).WithArgs("cons", "op").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectExec(`DELETE FROM "tax_slash_losses"`).WithArgs(apiMainnet, 1000, "valcons:cons").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectExec(`DELETE FROM "tax_slash_scans"`).WithArgs(apiMainnet, 1000, "valcons:cons").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectExec(`DELETE FROM "tax_slash_losses"`).WithArgs(apiMainnet, 1000, "op").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectExec(`INSERT INTO "tax_slash_scans"`).WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectCommit()
			}
			n, err := s.ScanRecentSlashes(apiMainnet, node, nil)
			require.NoError(t, err)
			require.Zero(t, n)
			if tc.status != "" {
				require.Zero(t, saved.Height, "a pruned node must preserve stored archive evidence")
			} else {
				require.Equal(t, int64(1000), saved.Height)
				require.Equal(t, slashIncomplete, saved.Status)
				require.Equal(t, slashScanRevision, saved.Revision)
				require.Contains(t, saved.Detail, "no longer holds")
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestSlashAliasReplacementRollsBackWithFailedSave(t *testing.T) {
	s, m := slashScanMock(t)
	m.ExpectBegin()
	m.ExpectExec(`INSERT INTO "tax_validator_consensus"`).WithArgs("cons", "op").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec(`DELETE FROM "tax_slash_losses"`).WithArgs(apiMainnet, 1000, "valcons:cons").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec(`DELETE FROM "tax_slash_scans"`).WithArgs(apiMainnet, 1000, "valcons:cons").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec(`DELETE FROM "tax_slash_losses"`).WithArgs(apiMainnet, 1000, "op").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec(`INSERT INTO "tax_slash_scans"`).WillReturnError(errors.New("synthetic failed replacement"))
	m.ExpectRollback()
	err := s.storeSlash(SlashScan{Chain: apiMainnet, Height: 1000, Validator: "op", Status: slashExact, Revision: slashScanRevision}, nil, "valcons:cons")
	require.ErrorContains(t, err, "synthetic failed replacement")
	require.NoError(t, m.ExpectationsWereMet())
}

func TestSlashRowsRejectObsoleteExactScan(t *testing.T) {
	s, m := slashScanMock(t)
	raw, err := s.db.DB()
	require.NoError(t, err)
	slashTablesSeen.Store(raw, true)
	t.Cleanup(func() { slashTablesSeen.Delete(raw) })
	m.ExpectQuery(`SELECT.*FROM "tax_slash_scans"`).WillReturnRows(sqlmock.NewRows([]string{"chain", "height", "validator", "status", "revision", "block_time"}).AddRow(apiMainnet, 1000, "op", slashExact, 0, slashTestBlock))
	m.ExpectQuery(`SELECT.*FROM "tax_slash_losses"`).WillReturnRows(sqlmock.NewRows([]string{"chain", "height", "validator", "address", "status", "bonded", "unbonding", "redelegation"}).AddRow(apiMainnet, 1000, "op", "wallet", slashExact, "10", "0", "0"))
	rows, err := s.slashEventRows(apiMainnet, "wallet", slashTestBlock.Add(-1), slashTestBlock.Add(1))
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "0", rows[0].Amount)
	require.Equal(t, slashIncomplete, detailValue(rows[0].Detail, "status"))
	require.Contains(t, detailValue(rows[0].Detail, "slash_note"), "rescan required")
	require.NoError(t, m.ExpectationsWereMet())
}
