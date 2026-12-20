package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBalanceRebuildFlags(t *testing.T) {
	for _, tc := range []struct {
		name, list, from, invalidate, before string
		other, bad                           bool
	}{
		{name: "unchanged"},
		{name: "suffix", list: "reviewed", from: "2025-03-01"},
		{name: "fence", list: "reviewed", invalidate: "2025-03-01"},
		{name: "no list", invalidate: "2025-03-01", bad: true},
		{name: "no rebuild list", from: "2025-03-01", bad: true},
		{name: "two operations", list: "reviewed", other: true, bad: true},
		{name: "two days", list: "reviewed", from: "2025-03-01", invalidate: "2025-03-01", bad: true},
		{name: "bad day", list: "reviewed", from: "2025-02-30", bad: true},
		{name: "bad fence", list: "reviewed", invalidate: "not-a-day", bad: true},
		{name: "ignored digest", list: "reviewed", invalidate: "2025-03-01", before: "digest", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBalanceRebuildFlags(tc.list, tc.from, tc.invalidate, tc.other, tc.before, "")
			if tc.bad {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
