package main

import (
	"errors"
	"fmt"
	"time"
)

func validateBalanceRebuildFlags(list, from, invalidate string, other bool, before, after string) error {
	if list != "" && other {
		return errors.New("-days-rebuild cannot be combined with another ledger operation")
	}
	if (from != "" || invalidate != "") && list == "" {
		return errors.New("a correction day requires -days-rebuild and its reviewed touched-wallet list")
	}
	if from != "" && invalidate != "" {
		return errors.New("invalidate before reindexing, then rebuild afterwards, as separate operations")
	}
	if invalidate != "" && (before != "" || after != "") {
		return errors.New("rebuild expectations do not apply to invalidation")
	}
	for _, day := range []string{from, invalidate} {
		if day != "" {
			if _, err := time.Parse(time.DateOnly, day); err != nil {
				return fmt.Errorf("correction day: %w", err)
			}
		}
	}
	return nil
}
