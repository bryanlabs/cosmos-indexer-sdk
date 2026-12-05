package taxapi

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gorm.io/gorm"
)

// labelsPath holds the label set of each digest a kept trace carries,
// named by the digest, so a later run can tell what changed.
func (st *flowStateStore) labelsPath(digest string) string {
	return filepath.Join(st.dir, "labels", digest+".json")
}

// keepLabels writes this run's label set once, before the first trace that
// carries its digest is kept. Runs writing the same digest at once write the
// same bytes, each through its own temporary file.
func (st *flowStateStore) keepLabels() error {
	if st.labelSet == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.labelsKept {
		return nil
	}
	path := st.labelsPath(st.marks.Labels)
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm() == 0o600 {
		if b, err := os.ReadFile(path); err == nil && privateSHA(b) == st.marks.Labels {
			st.labelsKept = true
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".labels-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(st.labelSet); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	st.labelsKept = true
	return nil
}

// flowAsOfHeight is the first height on the chain at or after asOf, read in
// the caller's transaction. It is 0 when the index has no block that late
// yet. Block times only move forward, so the block after the last one before
// asOf is the first one at or after it, and both reads walk the height index
// from the near end.
func flowAsOfHeight(tx *gorm.DB, ids []int64, asOf time.Time) (int64, error) {
	var h int64
	if err := tx.Raw(`SELECT coalesce((SELECT height FROM blocks WHERE chain_id IN @ids AND time_stamp >= @asof
    AND height > coalesce((SELECT height FROM blocks WHERE chain_id IN @ids AND time_stamp < @asof ORDER BY height DESC LIMIT 1), -1)
    ORDER BY height LIMIT 1), 0)`,
		map[string]any{"ids": ids, "asof": asOf.UTC()}).Scan(&h).Error; err != nil {
		return 0, fmt.Errorf("commission as-of height: %w", err)
	}
	return h, nil
}
