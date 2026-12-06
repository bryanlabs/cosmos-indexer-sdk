package taxapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"gorm.io/gorm"
)

// FailedFeeCorrection is what CorrectFailedTxFees found and changed.
type FailedFeeCorrection struct {
	Listed    int
	Unchanged int
	Corrected int
	// Unsettled are listed rows whose block results do not settle them now.
	Unsettled int
	// Refused are listed rows whose stored outcome is not "charged nothing"
	// or whose block now reads as charged nothing; they are never changed.
	Refused int
	// Wallets counts the distinct fee payers and fee granters of the
	// corrected transactions, whose balance days need walking again.
	Wallets int
	// Reported counts those and the signers: every wallet whose ready
	// reports are marked stale.
	Reported int
	// Walk lists the Wallets addresses, sorted, for the balance days walk.
	Walk        []string `json:"-"`
	BeforeSHA   string
	AfterSHA    string
	StaleMarked int64
	Written     bool
}

type failedFeeLine struct {
	TxID    uint   `json:"tx_id"`
	Height  int64  `json:"height"`
	Charged string `json:"charged"`
}

type failedFeeCheck struct {
	TxID    uint
	Hash    string
	Height  int64
	Charged string
}

// CorrectFailedTxFees rereads, for each listed failed transaction, the block
// its index row is dated at now, through the same block reader the fee
// writers use, and corrects a stored outcome of "charged nothing" that the
// block shows was charged. Two mistakes left such rows: a failed transaction
// of Gaia v7 to v17 that paid carries only the ante's tx fee event, which the
// rule before this read as nothing charged; and a transaction whose bytes the
// chain included more than once had its outcome read from a copy turned away
// in the ante (no events, nothing charged) while its row was dated there,
// before the indexer re-dated the row at the copy that ran. The writers only
// insert, so the stale outcome stayed. Nothing else is changed: a row stored
// as charged, or one the block now reads as charged nothing, is refused.
//
// before and after receive the listed rows that change, as JSON lines, and
// rollback a SQL script that puts the before values back; all three are
// written before anything is stored. With write set the rows are updated in
// one transaction, which also marks stale every ready report naming a fee
// payer, fee granter or signer of a corrected transaction. When expect names
// digests and the lines differ, nothing is stored.
func (s *Server) CorrectFailedTxFees(chain string, node *ledgerNode, txIDs []uint, write bool, before, after, rollback io.Writer, expect RebuildExpect, logf func(string, ...any)) (FailedFeeCorrection, error) {
	var out FailedFeeCorrection
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return out, err
	}
	seen := map[uint]bool{}
	var list []uint
	for _, id := range txIDs {
		if !seen[id] {
			seen[id] = true
			list = append(list, id)
		}
	}
	out.Listed = len(list)
	var rows []failedFeeCheck
	for i := 0; i < len(list); i += 5000 {
		var part []failedFeeCheck
		if err := s.db.Raw(`
SELECT x.id AS tx_id, x.hash, b.height, o.charged
FROM txes x
JOIN blocks b ON b.id = x.block_id
JOIN tax_failed_tx_fees o ON o.tx_id = x.id
WHERE x.id IN @tx AND b.chain_id IN @ids AND x.code <> 0`, map[string]any{"tx": list[i:min(len(list), i+5000)], "ids": ids}).Scan(&part).Error; err != nil {
			return out, fmt.Errorf("listed rows: %w", err)
		}
		rows = append(rows, part...)
	}
	if len(rows) != len(list) {
		return out, fmt.Errorf("%d listed transactions, %d are failed transactions of %s with a recorded outcome", len(list), len(rows), chain)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].TxID < rows[j].TxID })
	byHeight := map[int64]map[string]string{}
	for _, r := range rows {
		if _, ok := byHeight[r.Height]; ok {
			continue
		}
		charges, err := node.failedTxCharges(r.Height, chainParam(chain) == apiMainnet && r.Height < hubFailedTxEventsFrom)
		if err != nil {
			return out, fmt.Errorf("block %d: %w", r.Height, err)
		}
		byHeight[r.Height] = charges
	}
	var fixes []failedFeeCheck
	bh, ah := sha256.New(), sha256.New()
	bw, aw := io.MultiWriter(before, bh), io.MultiWriter(after, ah)
	for _, r := range rows {
		now, ok := byHeight[r.Height][strings.ToUpper(r.Hash)]
		switch {
		case !ok:
			out.Unsettled++
			continue
		case now == r.Charged:
			out.Unchanged++
			continue
		case r.Charged != "" || now == "":
			out.Refused++
			continue
		}
		if _, err := ledgerCoins(now, s.native.Denom); err != nil {
			return out, fmt.Errorf("charged fee of tx %d: %w", r.TxID, err)
		}
		for _, l := range []struct {
			w io.Writer
			v string
		}{{bw, r.Charged}, {aw, now}} {
			b, err := json.Marshal(failedFeeLine{TxID: r.TxID, Height: r.Height, Charged: l.v})
			if err != nil {
				return out, err
			}
			if _, err := l.w.Write(append(b, '\n')); err != nil {
				return out, err
			}
		}
		if _, err := fmt.Fprintf(rollback, "UPDATE tax_failed_tx_fees SET charged = '' WHERE tx_id = %d AND charged = %s;\n", r.TxID, quoteLiteral(now)); err != nil {
			return out, err
		}
		fixes = append(fixes, failedFeeCheck{TxID: r.TxID, Hash: r.Hash, Height: r.Height, Charged: now})
	}
	out.Corrected = len(fixes)
	out.BeforeSHA, out.AfterSHA = hex.EncodeToString(bh.Sum(nil)), hex.EncodeToString(ah.Sum(nil))
	fixIDs := make([]uint, len(fixes))
	for i, f := range fixes {
		fixIDs[i] = f.TxID
	}
	payers, err := s.failedFeeWallets(fixIDs, false)
	if err != nil {
		return out, err
	}
	wallets, err := s.failedFeeWallets(fixIDs, true)
	if err != nil {
		return out, err
	}
	out.Wallets, out.Reported, out.Walk = len(payers), len(wallets), payers
	logf("failed-fee correction: %d listed, %d corrected, %d unchanged, %d unsettled, %d refused, %d wallets to walk again, %d wallets with reports, before %s, after %s",
		out.Listed, out.Corrected, out.Unchanged, out.Unsettled, out.Refused, out.Wallets, out.Reported, out.BeforeSHA, out.AfterSHA)
	if (expect.Before != "" && expect.Before != out.BeforeSHA) || (expect.After != "" && expect.After != out.AfterSHA) {
		return out, fmt.Errorf("the corrected rows differ from the pinned ones (before %s, after %s), nothing stored", out.BeforeSHA, out.AfterSHA)
	}
	if !write || len(fixes) == 0 {
		return out, nil
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '10s'").Error; err != nil {
			return err
		}
		for _, f := range fixes {
			res := tx.Exec("UPDATE tax_failed_tx_fees SET charged = ? WHERE tx_id = ? AND charged = ''", f.Charged, f.TxID)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return fmt.Errorf("tx %d changed since it was read", f.TxID)
			}
		}
		res := tx.Exec(`UPDATE report_jobs SET computed_through = '1970-01-01T00:00:00Z'
WHERE status = 'ready' AND computed_through > '1970-01-01T00:00:00Z' AND string_to_array(addresses, ',') && ?::text[]`, "{"+strings.Join(wallets, ",")+"}")
		if res.Error != nil {
			return res.Error
		}
		out.StaleMarked = res.RowsAffected
		return nil
	})
	if err != nil {
		return out, err
	}
	out.Written = true
	return out, nil
}

// failedFeeWallets returns, sorted, the fee payers and fee granters of the
// given transactions, and with signers set their signers too.
func (s *Server) failedFeeWallets(txIDs []uint, signers bool) ([]string, error) {
	q := `
SELECT a.address FROM fees f JOIN addresses a ON a.id = f.payer_address_id WHERE f.tx_id IN @tx
UNION SELECT g.granter FROM tax_fee_grants g WHERE g.tx_id IN @tx AND g.granter <> ''`
	if signers {
		q += `
UNION SELECT a.address FROM tx_signer_addresses t JOIN addresses a ON a.id = t.address_id WHERE t.tx_id IN @tx`
	}
	set := map[string]bool{}
	for i := 0; i < len(txIDs); i += 5000 {
		var part []string
		if err := s.db.Raw(q,
			map[string]any{"tx": txIDs[i:min(len(txIDs), i+5000)]}).Scan(&part).Error; err != nil {
			return nil, fmt.Errorf("fee wallets: %w", err)
		}
		for _, a := range part {
			set[a] = true
		}
	}
	out := make([]string, 0, len(set))
	for a := range set {
		out = append(out, a)
	}
	sort.Strings(out)
	return out, nil
}
