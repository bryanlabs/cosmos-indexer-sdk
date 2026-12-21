package main

import (
	"fmt"
	"time"
)

func validateAppendPreviewFlags(preview bool, dir, day string, tip int64) error {
	if !preview {
		return nil
	}
	if dir == "" || day == "" || tip <= 0 {
		return fmt.Errorf("-days-append-dry-run-plan-only requires -days-append-dry-run, -days-append-dry-run-day and positive tip blocks")
	}
	d, err := time.Parse(time.DateOnly, day)
	if err != nil || !d.Before(time.Now().UTC().Truncate(24*time.Hour)) {
		return fmt.Errorf("plan preview requires a valid past day (YYYY-MM-DD)")
	}
	return nil
}
