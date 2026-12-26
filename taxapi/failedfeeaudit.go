package taxapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
)

// FailedFeeAudit counts how the stored fee outcomes of failed transactions
// compare with the blocks their rows are dated at.
type FailedFeeAudit struct {
	Rows int
	Same int
	// Missed are stored as charged nothing though the block shows a charge.
	Missed int
	// Other are stored as charged and read differently from the block.
	Other int
	// Unsettled are rows the block does not settle, or does not hold.
	Unsettled int
	// NotCached counts blocks the cache does not hold, and NotCachedRows
	// the rows dated at them.
	NotCached     int
	NotCachedRows int
	Blocks        int
	// MissedPayers is the distinct fee payer rows of the missed outcomes.
	MissedPayers int
	ByCode       map[int64]int
}

type failedFeeAuditRow struct {
	TxID    uint
	Hash    string
	Code    int64
	Height  int64
	Charged string
	Payer   uint
}

type failedFeeAuditLine struct {
	Kind   string `json:"kind"`
	TxID   uint   `json:"tx_id"`
	Height int64  `json:"height"`
	Code   int64  `json:"code"`
	Payer  uint   `json:"payer_id"`
	Stored string `json:"stored"`
	Chain  string `json:"chain"`
}

// AuditFailedTxFees rereads, for every failed transaction in [lo, hi) with a
// recorded fee outcome, the block its row is dated at now and compares the
// two. It stores nothing: each difference, and each row dated at a block the
// cache does not hold, is written to differ as a JSON line, and the missed
// ones are what CorrectFailedTxFees corrects. The outcome writers only insert,
// so an outcome read from a copy the chain turned away stays when the row is
// later dated at the copy that ran.
func (s *Server) AuditFailedTxFees(chain string, node *ledgerNode, lo, hi, chunk int64, workers int, differ io.Writer, logf func(string, ...any)) (FailedFeeAudit, error) {
	out := FailedFeeAudit{ByCode: map[int64]int{}}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return out, err
	}
	payers := map[uint]bool{}
	enc := json.NewEncoder(differ)
	for from := lo; from < hi; from += chunk {
		to := min(hi, from+chunk)
		var rows []failedFeeAuditRow
		if err := s.db.Raw(`
SELECT x.id AS tx_id, x.hash, x.code, b.height, o.charged,
       COALESCE((SELECT min(f.payer_address_id) FROM fees f WHERE f.tx_id = x.id), 0) AS payer
FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN tax_failed_tx_fees o ON o.tx_id = x.id
WHERE b.chain_id IN @ids AND b.height >= @lo AND b.height < @hi AND x.code <> 0
ORDER BY b.height, x.id`, map[string]any{qpIDs: ids, "lo": from, "hi": to}).Scan(&rows).Error; err != nil {
			return out, fmt.Errorf("fee outcomes %d to %d: %w", from, to-1, err)
		}
		var heights []int64
		for i, r := range rows {
			if i == 0 || rows[i-1].Height != r.Height {
				heights = append(heights, r.Height)
			}
		}
		charges := make([]map[string]string, len(heights))
		readErr := make([]error, len(heights))
		next := make(chan int)
		var wg sync.WaitGroup
		for w := 0; w < max(workers, 1); w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range next {
					charges[i], readErr[i] = node.failedTxCharges(heights[i], chainParam(chain) == apiMainnet && heights[i] < hubFailedTxEventsFrom)
				}
			}()
		}
		for i := range heights {
			next <- i
		}
		close(next)
		wg.Wait()
		byHeight := make(map[int64]map[string]string, len(heights))
		held := make(map[int64]bool, len(heights))
		for i, h := range heights {
			switch {
			case readErr[i] == nil:
				byHeight[h], held[h] = charges[i], true
			case errors.Is(readErr[i], fs.ErrNotExist):
				out.NotCached++
			default:
				return out, fmt.Errorf("block %d: %w", h, readErr[i])
			}
		}
		out.Blocks += len(heights)
		for _, r := range rows {
			out.Rows++
			line := failedFeeAuditLine{TxID: r.TxID, Height: r.Height, Code: r.Code, Payer: r.Payer, Stored: r.Charged}
			now, ok := byHeight[r.Height][strings.ToUpper(r.Hash)]
			switch {
			case !held[r.Height]:
				out.NotCachedRows++
				line.Kind = "not_cached"
			case !ok:
				out.Unsettled++
				line.Kind = "unsettled"
			case now == r.Charged:
				out.Same++
				continue
			case r.Charged == "":
				out.Missed++
				out.ByCode[r.Code]++
				payers[r.Payer] = true
				line.Kind, line.Chain = "missed", now
			default:
				out.Other++
				line.Kind, line.Chain = "other", now
			}
			if err := enc.Encode(line); err != nil {
				return out, err
			}
		}
		out.MissedPayers = len(payers)
		logf("failed-fee audit: %d to %d: %d rows in %d blocks, %d same, %d missed charges of %d payers, %d other differences, %d unsettled, %d rows in %d blocks not cached",
			lo, to-1, out.Rows, out.Blocks, out.Same, out.Missed, out.MissedPayers, out.Other, out.Unsettled, out.NotCachedRows, out.NotCached)
	}
	return out, nil
}
