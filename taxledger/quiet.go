package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// quietMinutes parses "FROM-TO", UTC minutes of each hour, FROM inclusive and
// TO exclusive, with FROM below TO.
func quietMinutes(s string) (int, int, error) {
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, fmt.Errorf("%q is not FROM-TO", s)
	}
	from, err := strconv.Atoi(a)
	if err != nil {
		return 0, 0, fmt.Errorf("%q: %w", s, err)
	}
	to, err := strconv.Atoi(b)
	if err != nil {
		return 0, 0, fmt.Errorf("%q: %w", s, err)
	}
	if from < 0 || to > 60 || from >= to {
		return 0, 0, fmt.Errorf("%q needs 0 <= FROM < TO <= 60", s)
	}
	return from, to, nil
}

// waitQuiet returns at once outside the quiet minutes, and otherwise sleeps
// until the hour reaches minute to.
func waitQuiet(from, to int, now func() time.Time, sleep func(time.Duration), logf func(string, ...any)) {
	t := now().UTC()
	if m := t.Minute(); m < from || m >= to {
		return
	}
	end := t.Truncate(time.Hour).Add(time.Duration(to) * time.Minute)
	logf("supply rollup backfill: no statement from minute %d to %d, waiting until %s", from, to, end.Format("15:04:05"))
	sleep(end.Sub(t))
}
