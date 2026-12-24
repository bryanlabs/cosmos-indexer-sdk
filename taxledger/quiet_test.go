package main

import (
	"testing"
	"time"
)

func TestQuietMinutes(t *testing.T) {
	if f, to, err := quietMinutes("19-40"); err != nil || f != 19 || to != 40 {
		t.Fatalf("19-40: %d %d %v", f, to, err)
	}
	for _, bad := range []string{"", "19", "40-19", "19-19", "-1-40", "19-61", "a-40"} {
		if _, _, err := quietMinutes(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

func TestWaitQuiet(t *testing.T) {
	logf := func(string, ...any) {}
	for _, c := range []struct {
		at   string
		want time.Duration
	}{
		{"21:18:59", 0},
		{"21:19:00", 21 * time.Minute},
		{"21:25:30", 14*time.Minute + 30*time.Second},
		{"21:39:59", time.Second},
		{"21:40:00", 0},
		{"21:59:00", 0},
	} {
		now, _ := time.Parse("2006-01-02 15:04:05", "2026-12-24 "+c.at)
		var slept time.Duration
		waitQuiet(19, 40, func() time.Time { return now }, func(d time.Duration) { slept += d }, logf)
		if slept != c.want {
			t.Fatalf("%s slept %s, want %s", c.at, slept, c.want)
		}
	}
}
