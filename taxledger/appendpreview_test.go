package main

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestValidateAppendPreviewFlags(t *testing.T) {
	require.NoError(t, validateAppendPreviewFlags(false, "", "", 0))
	require.NoError(t, validateAppendPreviewFlags(true, "new-output", "2020-01-02", 600))
	for _, tt := range []struct {
		dir, day string
		tip      int64
	}{
		{"", "2020-01-02", 600}, {"out", "", 600}, {"out", "2020-01-02", 0},
		{"out", "bad-date", 600}, {"out", "2999-01-01", 600},
	} {
		require.Error(t, validateAppendPreviewFlags(true, tt.dir, tt.day, tt.tip))
	}
}
