package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestCoverageSpan(t *testing.T) {
	write := func(body string) string {
		p := filepath.Join(t.TempDir(), "c.json")
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}
	year := func(complete int) string {
		if complete == 1 {
			return `{"year":2021,"expected_blocks":10,"tx_indexed_blocks":10,"block_events_indexed_blocks":10,"tx_complete":true,"block_events_complete":true,"chains":[{"chain_id":"cosmoshub-4"}]}`
		}
		return `{"year":2021,"expected_blocks":10,"tx_indexed_blocks":10,"block_events_indexed_blocks":9,"tx_complete":true,"block_events_complete":false,"chains":[{"chain_id":"cosmoshub-4"}]}`
	}
	doc := func(y string) string {
		return `{"chain":"cosmoshub-4","status":"ready","criterion":"tx_indexed","complete":true,"computed_at":"2026-12-22T23:08:56Z","indexed_range":{"first_height":101,"last_height":110,"blocks":10},"years":[` + y + `]}`
	}
	lo, hi, _, note, err := coverageSpan(write(doc(year(1))), false)
	require.NoError(t, err)
	require.Equal(t, int64(100), lo)
	require.Equal(t, int64(110), hi)
	require.Contains(t, note, "both flags complete")

	_, _, _, _, err = coverageSpan(write(doc(year(0))), false)
	require.ErrorContains(t, err, "-assume-block-events")
	_, _, _, note, err = coverageSpan(write(doc(year(0))), true)
	require.NoError(t, err)
	require.Contains(t, note, "ASSUMED")

	_, _, _, _, err = coverageSpan(write(strings.Replace(doc(year(1)), `"blocks":10`, `"blocks":9`, 1)), false)
	require.ErrorContains(t, err, "9 blocks over 10 heights")
	_, _, _, _, err = coverageSpan(write(strings.Replace(doc(year(1)), `"ready"`, `"partial"`, 1)), false)
	require.Error(t, err)
}

func TestExplainGuard(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	g := newExplainGuard(db, 1000, nil)
	ctx := context.Background()

	m.ExpectQuery(`EXPLAIN \(FORMAT JSON\) SELECT 1 FROM blocks WHERE id = \$1`).WithArgs(5).
		WillReturnRows(sqlmock.NewRows([]string{"plan"}).AddRow(`[{"Plan":{"Node Type":"Index Only Scan","Relation Name":"blocks","Schema":"public","Index Name":"blocks_pkey","Plan Rows":1}}]`))
	require.NoError(t, g.check(ctx, db, "SELECT 1 FROM blocks WHERE id = $1", []any{5}))

	m.ExpectQuery(`EXPLAIN \(FORMAT JSON\) SELECT count`).
		WillReturnRows(sqlmock.NewRows([]string{"plan"}).AddRow(`[{"Plan":{"Node Type":"Aggregate","Plans":[{"Node Type":"Seq Scan","Relation Name":"blocks","Schema":"public","Plan Rows":29000000}]}}]`))
	m.ExpectQuery(`SELECT coalesce\(\(SELECT reltuples`).WithArgs("public.blocks").
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(29e6))
	err = g.check(ctx, db, "SELECT count(*) FROM blocks", nil)
	require.ErrorContains(t, err, "sequential scan of public.blocks")

	// A small table may be scanned; its size is read once.
	m.ExpectQuery(`EXPLAIN \(FORMAT JSON\) SELECT id FROM chains`).
		WillReturnRows(sqlmock.NewRows([]string{"plan"}).AddRow(`[{"Plan":{"Node Type":"Seq Scan","Relation Name":"chains","Schema":"public","Plan Rows":3}}]`))
	m.ExpectQuery(`SELECT coalesce`).WithArgs("public.chains").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(3))
	require.NoError(t, g.check(ctx, db, "SELECT id FROM chains", nil))
	m.ExpectQuery(`EXPLAIN \(FORMAT JSON\) SELECT id FROM chains`).
		WillReturnRows(sqlmock.NewRows([]string{"plan"}).AddRow(`[{"Plan":{"Node Type":"Seq Scan","Relation Name":"chains","Schema":"public","Plan Rows":3}}]`))
	require.NoError(t, g.check(ctx, db, "SELECT id FROM chains", nil))

	// Writes are not explained.
	require.NoError(t, g.check(ctx, db, "SET LOCAL statement_timeout = 1", nil))
	require.Equal(t, 4, g.explains)
	require.Len(t, g.refusals, 1)
	require.NoError(t, m.ExpectationsWereMet())
}
