package taxapi

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestSlashAliasMappingStoredAtomically(t *testing.T) {
	s, m := slashScanMock(t)
	m.ExpectBegin()
	// The mapping learned at h-1 must survive removal from the current
	// validator set. It must commit or roll back with the scan itself.
	m.ExpectExec(`INSERT INTO "tax_validator_consensus"`).WithArgs("cons", "op").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec(`DELETE FROM "tax_slash_losses"`).WithArgs(apiMainnet, 1000, "valcons:cons").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec(`DELETE FROM "tax_slash_scans"`).WithArgs(apiMainnet, 1000, "valcons:cons").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec(`DELETE FROM "tax_slash_losses"`).WithArgs(apiMainnet, 1000, "op").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec(`INSERT INTO "tax_slash_scans"`).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	err := s.storeSlash(SlashScan{Chain: apiMainnet, Height: 1000, Validator: "op", Status: slashIncomplete, Revision: slashScanRevision}, nil, "valcons:cons")
	require.NoError(t, err)
	require.NoError(t, m.ExpectationsWereMet())
}
