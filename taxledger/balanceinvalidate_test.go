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
			err := validateBalanceRebuildFlags(tc.list, tc.from, tc.invalidate, "", tc.other, tc.before, "")
			if tc.bad {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

const lastFenced = "2024-12-31"

func TestBoundedFenceFlags(t *testing.T) {
	for _, tc := range []struct {
		name, list, from, invalidate, to, before string
		bad                                      bool
	}{
		{name: "bounded", list: "reviewed", invalidate: "2021-12-14", to: lastFenced, before: "digest"},
		{name: "one day", list: "reviewed", invalidate: lastFenced, to: lastFenced},
		{name: "no start", list: "reviewed", to: lastFenced, bad: true},
		{name: "no list", invalidate: "2021-12-14", to: lastFenced, bad: true},
		{name: "reversed", list: "reviewed", invalidate: lastFenced, to: "2024-12-30", bad: true},
		{name: "bad end", list: "reviewed", invalidate: lastFenced, to: "2024-13-01", bad: true},
		{name: "with rebuild day", list: "reviewed", from: "2025-01-01", invalidate: lastFenced, to: lastFenced, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBalanceRebuildFlags(tc.list, tc.from, tc.invalidate, tc.to, false, tc.before, "")
			if tc.bad {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
