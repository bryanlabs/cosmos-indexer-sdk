package main

import (
	"encoding/json"
	"strconv"
	"time"

	"gorm.io/gorm"
)

const categorySlashLoss = "slash_loss"

// slashRowsVsChain proves every slash_loss row names a slash that happened: the
// row's validator must have been slashed in the block at the row's slash height,
// and the row's time must be that block's. The amount is proven elsewhere, by unit
// conservation and by the closing lots against the node's state, both of which
// count the row as coins leaving the wallet. A row the engine could not settle
// (no amount) is incomplete, never a pass.
func slashRowsVsChain(rows []eventRow, native string, blockTime func(height int64) (time.Time, error), slashedAt func(val string, height int64) (bool, error)) checkResult {
	c := checkResult{Name: "slash_rows_vs_chain", Status: statusPass}
	type mis struct{ Day, Validator, Height, Amount, Problem string }
	var bad []mis
	for _, r := range rows {
		if r.Category != categorySlashLoss {
			continue
		}
		c.count("rows", 1)
		var d struct {
			Height string `json:"slash_height"`
			Status string `json:"status"`
		}
		fail := func(code string) {
			c.Status = statusFail
			c.reason(code)
			bad = append(bad, mis{r.Time.Format("2006-01-02"), r.Validator, d.Height, r.Amount.String(), code})
		}
		if err := json.Unmarshal([]byte(r.Detail), &d); err != nil {
			fail("SLASH_ROW_DETAIL_UNREADABLE")
			continue
		}
		h, err := strconv.ParseInt(d.Height, 10, 64)
		if err != nil || h <= 0 {
			fail("SLASH_ROW_DETAIL_UNREADABLE")
			continue
		}
		if r.Direction != "out" || r.Denom != native || r.Amount.IsNegative() {
			fail("SLASH_ROW_NOT_A_LOSS")
			continue
		}
		at, err := blockTime(h)
		if err != nil {
			fail("SLASH_LOOKUP_FAILED")
			continue
		}
		if !at.UTC().Truncate(time.Second).Equal(r.Time.UTC().Truncate(time.Second)) {
			fail("SLASH_ROW_TIME_NOT_BLOCK_TIME")
			continue
		}
		found, err := slashedAt(r.Validator, h)
		if err != nil {
			fail("SLASH_LOOKUP_FAILED")
			continue
		}
		if !found {
			fail("SLASH_NOT_ON_CHAIN")
			continue
		}
		if d.Status != "exact" || r.Amount.IsZero() {
			c.Status = worst(c.Status, statusIncomplete)
			c.reason("SLASH_LOSS_UNSETTLED")
			c.count("unsettled", 1)
			continue
		}
		c.count("matched", 1)
	}
	c.Detail = bad
	return c
}

// blockTime is the indexed time of a block of the current chain.
func (r *runner) blockTime(height int64) (time.Time, error) {
	var t time.Time
	err := r.readTx(func(tx *gorm.DB) error {
		r.req.DB++
		var ts []time.Time
		if err := tx.Raw(`SELECT time_stamp FROM blocks WHERE height = ? AND chain_id = 1`, height).Scan(&ts).Error; err != nil {
			return err
		}
		if len(ts) != 1 {
			return gorm.ErrRecordNotFound
		}
		t = ts[0]
		return nil
	})
	return t, err
}
