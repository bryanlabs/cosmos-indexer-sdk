package taxapi

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The lots a slash took are apart from Form 8949, and the two together are
// every lot line: nothing is dropped and nothing is on both.
func TestSlashLossesApartFromForm8949(t *testing.T) {
	lines := build8949With(slashLotHistory(), true, lotSelection{})
	all := append([]Form8949Row(nil), lines...)
	form, slashes := splitSlashLosses(lines)
	require.Len(t, slashes, 1)
	require.Len(t, form, 2)
	require.Equal(t, all, append(append([]Form8949Row(nil), slashes...), form...))
	for _, l := range form {
		require.NotContains(t, l.Description, "slashed")
	}
	// The Schedule D totals of the form are the sale's alone.
	require.Equal(t, "40", BuildScheduleD(form).NetGainLoss.String())

	var b strings.Builder
	require.NoError(t, writeSlashLossCSV(&b, slashes))
	require.Contains(t, b.String(), "01/01/2025,01/21/2025,0.00,short-term,false")
}

func TestSlashLossSummary(t *testing.T) {
	require.Nil(t, slashLossSummary(nil, false), "a wallet with no slash keeps its Schedule D answer")
	rows := []Row{
		ownReward(ownWalletA, lsDay(0), 3, 7, 1),
		ownReward(ownWalletA, lsDay(400), 3, 11, 2),
		slashRow(ownWalletA, lsDay(410), "4.123457", 6, slashComponentBonded),
	}
	_, slashes := splitSlashLosses(build8949With(rows, true, lotSelection{}))
	s := slashLossSummary(slashes, false)
	require.Equal(t, 2, s.Lines)
	require.Equal(t, "21", s.LongTermCostBasis.String())
	require.Equal(t, "12.36", s.ShortTermCostBasis.String())
	require.Zero(t, s.UnknownBasisLines)

	// Units with no lot at all are listed with an unknown basis.
	_, slashes = splitSlashLosses(build8949With(rows[2:], true, lotSelection{}))
	require.Equal(t, 1, slashLossSummary(slashes, false).UnknownBasisLines)
}

func TestSlashLossesParameter(t *testing.T) {
	for v, want := range map[string]bool{"": false, slashLossesSeparate: false, slashLossesForm8949: true} {
		on, err := slashOnForm8949(url.Values{apiSlashLosses: {v}})
		require.NoError(t, err)
		require.Equal(t, want, on)
	}
	for _, q := range []url.Values{{apiSlashLosses: {"yes"}}, {apiSlashLosses: {slashLossesForm8949, slashLossesSeparate}}} {
		_, err := slashOnForm8949(q)
		require.Error(t, err)
	}
}
