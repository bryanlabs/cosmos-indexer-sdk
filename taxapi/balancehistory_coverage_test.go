package taxapi

import (
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func coverageTestServer(t *testing.T) (*Server, sqlmock.Sqlmock) {
	t.Helper()
	raw, m, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, m.ExpectationsWereMet()); raw.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: raw}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	require.NoError(t, err)
	return &Server{db: db}, m
}

func expectBlockCount(m sqlmock.Sqlmock, from, hi, n int64) {
	m.ExpectQuery(`SELECT count\(\*\) FROM "blocks"`).WithArgs(int64(1), from, hi).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(n))
}

// The commission trace reads balances through facades made per read
// (prefetchReader, sharedReader). They share the Server's verified windows, so
// a window is counted once and only its new tail after that, with the same
// answer a fresh count gives.
func TestWindowIndexedSharedAcrossReadFacades(t *testing.T) {
	s, m := coverageTestServer(t)
	ids := []int64{1}

	expectBlockCount(m, 100, 1000, 900)
	missing, err := s.prefetchReader().windowIndexed(ids, 100, 1000)
	require.NoError(t, err)
	require.Zero(t, missing)

	// Another facade: no query for a window inside the verified one.
	missing, err = s.sharedReader().windowIndexed(ids, 100, 1000)
	require.NoError(t, err)
	require.Zero(t, missing)
	missing, err = s.prefetchReader().windowIndexed(ids, 100, 900)
	require.NoError(t, err)
	require.Zero(t, missing)
	missing, err = s.windowIndexed(ids, 100, 1000)
	require.NoError(t, err)
	require.Zero(t, missing)

	// A longer window counts only its tail.
	expectBlockCount(m, 1000, 1010, 10)
	missing, err = s.sharedReader().windowIndexed(ids, 100, 1010)
	require.NoError(t, err)
	require.Zero(t, missing)

	// An incomplete window is never remembered: it is counted every time.
	expectBlockCount(m, 50, 1010, 958)
	missing, err = s.sharedReader().windowIndexed(ids, 50, 1010)
	require.NoError(t, err)
	require.EqualValues(t, 2, missing)
	expectBlockCount(m, 50, 1010, 960)
	missing, err = s.prefetchReader().windowIndexed(ids, 50, 1010)
	require.NoError(t, err)
	require.Zero(t, missing)
}

// A read snapshot does not see blocks indexed after it began (a failed block
// retried later), so it uses only windows verified before it began.
func TestWindowIndexedSnapshotUsesOnlyEarlierVerification(t *testing.T) {
	s, m := coverageTestServer(t)
	ids := []int64{1}
	began := time.Now()
	old := &Server{db: s.db, ledgerCovShared: s.ledgerCoverageMemory(), ledgerCovSince: began}

	expectBlockCount(m, 100, 1000, 900)
	missing, err := s.windowIndexed(ids, 100, 1000)
	require.NoError(t, err)
	require.Zero(t, missing)

	// Verified after the old snapshot began: it counts in its own snapshot.
	expectBlockCount(m, 100, 1000, 899)
	missing, err = old.windowIndexed(ids, 100, 1000)
	require.NoError(t, err)
	require.EqualValues(t, 1, missing)

	// Its facades inherit the snapshot start.
	expectBlockCount(m, 100, 1000, 899)
	missing, err = old.prefetchReader().windowIndexed(ids, 100, 1000)
	require.NoError(t, err)
	require.EqualValues(t, 1, missing)

	// A snapshot that began after the verification uses it.
	later := &Server{db: s.db, ledgerCovShared: s.ledgerCoverageMemory(), ledgerCovSince: time.Now().Add(time.Millisecond)}
	time.Sleep(2 * time.Millisecond)
	missing, err = later.sharedReader().windowIndexed(ids, 100, 1000)
	require.NoError(t, err)
	require.Zero(t, missing)
}

// A span counted over several chain rows does not prove a shorter one, and a
// span counted for one set of rows says nothing about another set.
func TestWindowIndexedSpanReuseNeedsOneChainRow(t *testing.T) {
	s, mock := coverageTestServer(t)
	q := `SELECT COUNT\(DISTINCT\("height"\)\) FROM "blocks"`
	mock.ExpectQuery(q).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(4))
	missing, err := s.windowIndexed([]int64{1, 2}, 100, 104)
	require.NoError(t, err)
	require.Zero(t, missing)
	mock.ExpectQuery(q).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	missing, err = s.windowIndexed([]int64{1, 2}, 100, 102)
	require.NoError(t, err)
	require.EqualValues(t, 1, missing)
	mock.ExpectQuery(`SELECT count\(\*\) FROM "blocks"`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	missing, err = s.windowIndexed([]int64{3}, 100, 102)
	require.NoError(t, err)
	require.EqualValues(t, 1, missing)
	require.NoError(t, mock.ExpectationsWereMet())
}

// Over one chain row a span verified from a lower start proves a later
// window's start, so only the blocks past it are counted and the span grows.
func TestWindowIndexedCoveringSpanOverOneChainRow(t *testing.T) {
	s, m := coverageTestServer(t)
	expectBlockCount(m, 100, 1000, 900)
	missing, err := s.windowIndexed([]int64{1}, 100, 1000)
	require.NoError(t, err)
	require.Zero(t, missing)
	missing, err = s.windowIndexed([]int64{1}, 200, 1000)
	require.NoError(t, err)
	require.Zero(t, missing)
	expectBlockCount(m, 1000, 1010, 10)
	missing, err = s.windowIndexed([]int64{1}, 300, 1010)
	require.NoError(t, err)
	require.Zero(t, missing)
	missing, err = s.windowIndexed([]int64{1}, 100, 1005)
	require.NoError(t, err)
	require.Zero(t, missing)
	// A window starting below every verified span is counted in full, and a
	// hole found there is reported and not remembered.
	expectBlockCount(m, 50, 1010, 959)
	missing, err = s.windowIndexed([]int64{1}, 50, 1010)
	require.NoError(t, err)
	require.EqualValues(t, 1, missing)
	expectBlockCount(m, 50, 1010, 960)
	missing, err = s.windowIndexed([]int64{1}, 50, 1010)
	require.NoError(t, err)
	require.Zero(t, missing)
	require.NoError(t, m.ExpectationsWereMet())
}

// Over several chain rows each height counts once, so a height indexed under
// two rows cannot stand in for a missing one.
func TestWindowIndexedCountsDistinctHeightsAcrossChainRows(t *testing.T) {
	s, m := coverageTestServer(t)
	m.ExpectQuery(`SELECT COUNT\(DISTINCT\("height"\)\) FROM "blocks"`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	missing, err := s.windowIndexed([]int64{1, 2}, 100, 103)
	require.NoError(t, err)
	require.EqualValues(t, 1, missing)
	require.NoError(t, m.ExpectationsWereMet())
}

// A check tool seeds the span a coverage statement already proved and caps
// what is left to count live: only the tail above the span is counted, and a
// window over the cap fails without reading blocks.
func TestRememberedSpanAndCountLimit(t *testing.T) {
	s, m := coverageTestServer(t)
	m.ExpectQuery(`SELECT "id" FROM "chains"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
	require.NoError(t, s.RememberIndexedSpan("mainnet", 99, 900, time.Now()))
	s.SetLedgerCoverageCountLimit(150)

	expectBlockCount(m, 900, 1000, 100)
	missing, err := s.windowIndexed([]int64{1}, 100, 1000)
	require.NoError(t, err)
	require.Zero(t, missing)

	// Below the seeded span the window is 900 heights, over the cap.
	_, err = s.prefetchReader().windowIndexed([]int64{1}, 50, 950)
	require.ErrorContains(t, err, "over this run's limit of 150")
}
