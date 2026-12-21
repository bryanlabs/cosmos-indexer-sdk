package taxapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAppendPreviewCountsAllUnbondersWithZeroSample(t *testing.T) {
	for _, sample := range []int{0, 1, 10} {
		t.Run(fmt.Sprint(sample), func(t *testing.T) {
			dir := t.TempDir()
			calls := 0
			res, err := previewAppendPlan(AppendDryRun{Selected: 3, Skipped: 4}, []string{"fixture-a", "fixture-b", "fixture-c"}, sample, 2, dir,
				func(selected map[string]bool) ([]string, []string, int, error) {
					calls++
					require.Len(t, selected, 3)
					require.True(t, selected["fixture-a"])
					return []string{"fixture-a"}, []string{"fixture-b", "fixture-c"}, 0, nil
				}, t.Logf)
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			p := res.Preview
			require.Equal(t, 1, p.SlashedUnbonding)
			require.Equal(t, 2, p.SlashedDelegating)
			require.Equal(t, 1+min(sample, 2), p.WouldRunSlashed)
			require.Equal(t, min(sample, 4)+min(sample, 3)+2+1+min(sample, 2), p.WouldRunTotal)
			require.Nil(t, res.Groups, "wallet work was not executed")
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, files, 1, "no address files or wallet results are written")
			require.Equal(t, "preview.json", files[0].Name())
			b, err := os.ReadFile(filepath.Join(dir, "preview.json"))
			require.NoError(t, err)
			require.NotContains(t, string(b), "fixture-")
			var counts AppendDryRunPreview
			require.NoError(t, json.Unmarshal(b, &counts))
			require.Equal(t, *p, counts)
			info, err := os.Stat(filepath.Join(dir, "preview.json"))
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0600), info.Mode().Perm())
		})
	}
}

func TestAppendPreviewFailsMissingSlashSelection(t *testing.T) {
	dir := t.TempDir()
	res, err := previewAppendPlan(AppendDryRun{Selected: 1}, []string{"fixture-a"}, 0, 0, dir,
		func(map[string]bool) ([]string, []string, int, error) {
			return []string{"fixture-b"}, nil, 1, nil
		}, t.Logf)
	require.ErrorContains(t, err, "1 stakers of a slashed validator are not selected")
	require.Equal(t, 1, res.Preview.MissingSelected)
	require.NoFileExists(t, filepath.Join(dir, "preview.json"))
	require.NoFileExists(t, filepath.Join(dir, "results.jsonl"))
}

func TestAppendPreviewFailsCohortRead(t *testing.T) {
	dir := t.TempDir()
	_, err := previewAppendPlan(AppendDryRun{}, nil, 0, 0, dir,
		func(map[string]bool) ([]string, []string, int, error) {
			return nil, nil, 0, fmt.Errorf("fixture archive unavailable")
		}, t.Logf)
	require.ErrorContains(t, err, "fixture archive unavailable")
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestAppendPreviewRequiresPinnedPastBeforeIO(t *testing.T) {
	for _, past := range []*AppendDryRunPast{nil, {}, {Day: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}} {
		dir := filepath.Join(t.TempDir(), "out")
		_, err := (&Server{}).PreviewBalanceAppend("mainnet", "cosmos", nil, past, 0, nil, dir, t.Logf)
		require.ErrorContains(t, err, "requires a past day and positive tip blocks")
		require.NoDirExists(t, dir)
	}
}
