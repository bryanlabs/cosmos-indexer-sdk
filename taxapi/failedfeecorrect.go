package taxapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"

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
	var undo []string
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
		undo = append(undo, fmt.Sprintf("UPDATE tax_failed_tx_fees SET charged = '' WHERE tx_id = %d AND charged = %s;", r.TxID, quoteLiteral(now)))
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
	journal, stale := failedFeeJournalSQL(fixIDs, wallets), failedFeeStaleSQL(wallets)
	if len(fixes) > 0 {
		// The rollback puts the outcomes back the way the correction stored
		// them: journaled, with the same wallets' ready reports marked stale.
		script := append(append([]string{"BEGIN;", "SET LOCAL lock_timeout = '10s';"}, undo...), journal, stale, "COMMIT;")
		if _, err := io.WriteString(rollback, strings.Join(script, "\n")+"\n"); err != nil {
			return out, err
		}
	}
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
		if failedFeeBeforeWrite != nil {
			failedFeeBeforeWrite(tx)
		}
		// Each transaction row must still be the failed inclusion whose
		// block was read; the share lock holds it there until commit.
		for i := 0; i < len(fixes); i += 5000 {
			part := fixes[i:min(len(fixes), i+5000)]
			var held []failedFeeCheck
			if err := tx.Raw(`
SELECT x.id AS tx_id, x.hash, b.height
FROM txes x
JOIN blocks b ON b.id = x.block_id
WHERE x.id IN @tx AND b.chain_id IN @ids AND x.code <> 0
FOR SHARE OF x`, map[string]any{"tx": fixIDs[i:min(len(fixIDs), i+5000)], "ids": ids}).Scan(&held).Error; err != nil {
				return err
			}
			now := make(map[uint]failedFeeCheck, len(held))
			for _, h := range held {
				now[h.TxID] = h
			}
			for _, f := range part {
				if h, ok := now[f.TxID]; !ok || h.Hash != f.Hash || h.Height != f.Height {
					return fmt.Errorf("tx %d is no longer the failed inclusion read at block %d", f.TxID, f.Height)
				}
			}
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
		// The fee outcome table is not journaled: name the corrected
		// transactions' blocks and wallets so a report checked against an
		// earlier snapshot runs its full check.
		if err := tx.Exec(journal).Error; err != nil {
			return err
		}
		res := tx.Exec(stale)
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

// failedFeeWallets returns, sorted, the fee payers (stored and moved) and fee
// granters of the given transactions, and with signers set their signers too.
func (s *Server) failedFeeWallets(txIDs []uint, signers bool) ([]string, error) {
	moves, mp := s.feeMovesRel()
	q := `
SELECT a.address FROM fees f JOIN addresses a ON a.id = f.payer_address_id WHERE f.tx_id IN @tx
UNION SELECT a.address FROM ` + moves + ` mv JOIN addresses a ON a.id = mv.payer_id WHERE mv.tx_id IN @tx
UNION SELECT g.granter FROM tax_fee_grants g WHERE g.tx_id IN @tx AND g.granter <> ''`
	if signers {
		q += `
UNION SELECT a.address FROM tx_signer_addresses t JOIN addresses a ON a.id = t.address_id WHERE t.tx_id IN @tx`
	}
	set := map[string]bool{}
	for i := 0; i < len(txIDs); i += 5000 {
		var part []string
		if err := s.db.Raw(q,
			withParams(mp, map[string]any{"tx": txIDs[i:min(len(txIDs), i+5000)]})).Scan(&part).Error; err != nil {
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

// failedFeeJournalSQL records, when the evidence journal is installed, the
// blocks of txIDs and the wallets in the current transaction.
func failedFeeJournalSQL(txIDs []uint, wallets []string) string {
	ids := make([]string, len(txIDs))
	for i, id := range txIDs {
		ids[i] = strconv.FormatUint(uint64(id), 10)
	}
	addrs := make([]string, len(wallets))
	for i, a := range wallets {
		addrs[i] = quoteLiteral(a)
	}
	link := ""
	if len(addrs) > 0 {
		link = "INSERT INTO report_evidence_link (xid, address) SELECT DISTINCT pg_current_xact_id(), a FROM unnest(ARRAY[" + strings.Join(addrs, ",") + "]::text[]) a ON CONFLICT DO NOTHING; "
	}
	return "DO $journal$ BEGIN IF to_regclass('report_evidence_log') IS NOT NULL THEN " +
		"INSERT INTO report_evidence_log (xid, block_id) SELECT DISTINCT pg_current_xact_id(), x.block_id FROM txes x WHERE x.id = ANY('{" + strings.Join(ids, ",") + "}'::bigint[]) ON CONFLICT DO NOTHING; " +
		link + "END IF; END $journal$;"
}

// failedFeeStaleSQL marks stale every ready report naming one of wallets.
func failedFeeStaleSQL(wallets []string) string {
	addrs := make([]string, len(wallets))
	for i, a := range wallets {
		addrs[i] = quoteLiteral(a)
	}
	return "UPDATE report_jobs SET computed_through = '1970-01-01T00:00:00Z' WHERE status = 'ready' AND computed_through > '1970-01-01T00:00:00Z' AND string_to_array(addresses, ',') && ARRAY[" + strings.Join(addrs, ",") + "]::text[];"
}

// failedFeeBeforeWrite runs, in tests, between the read and the write.
var failedFeeBeforeWrite func(*gorm.DB)

// failedFeePlan is a planned correction's outcomes and which of them a walk
// has met, so a run can show that its plan took part.
type failedFeePlan struct {
	charged map[uint]string
	mu      sync.Mutex
	used    map[uint]bool
}

func (p *failedFeePlan) take(tx uint) (string, bool) {
	if p == nil {
		return "", false
	}
	charged, ok := p.charged[tx]
	if ok {
		p.mu.Lock()
		p.used[tx] = true
		p.mu.Unlock()
	}
	return charged, ok
}

// FailedFeePreviewUsed counts the planned outcomes a walk has met.
func (s *Server) FailedFeePreviewUsed() int {
	if s.failedFeePreview == nil {
		return 0
	}
	s.failedFeePreview.mu.Lock()
	defer s.failedFeePreview.mu.Unlock()
	return len(s.failedFeePreview.used)
}

// UseFailedFeePreview reads a planned correction's after.jsonl and has s take
// those outcomes in place of the recorded ones, in memory only. A rebuild
// that would store its days refuses to run with it.
func (s *Server) UseFailedFeePreview(after []byte) (int, error) {
	out := map[uint]string{}
	for n, line := range strings.Split(strings.TrimSpace(string(after)), "\n") {
		var l failedFeeLine
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			return 0, fmt.Errorf("line %d: %w", n+1, err)
		}
		if l.TxID == 0 || l.Charged == "" {
			return 0, fmt.Errorf("line %d names no transaction or no charge", n+1)
		}
		if _, ok := out[l.TxID]; ok {
			return 0, fmt.Errorf("line %d repeats a transaction", n+1)
		}
		if _, err := ledgerCoins(l.Charged, s.native.Denom); err != nil {
			return 0, fmt.Errorf("line %d: %w", n+1, err)
		}
		out[l.TxID] = l.Charged
	}
	s.failedFeePreview = &failedFeePlan{charged: out, used: map[uint]bool{}}
	return len(out), nil
}
