package taxapi

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// FeePayerMove records a fee the index stored against the wrong account.
// Before 3426ff0 the indexer charged a multisig-signed transaction's fee to
// the multisig's first member key, the first key in its signer list, while
// the chain deducted it from the multisig account, the transaction's first
// signer (OPS-810 defect 5). The index keeps only message bytes, not the
// auth info that names the payer, so these rows were decoded from each
// transaction on the chain. The balance ledger and the fee reports charge the
// fee to PayerID instead, and only while the stored payer is still
// IndexedPayerID, so a fee row corrected in place is read as stored. The fee
// rows themselves are not changed.
//
// Commission flows keep reading the stored payer: they correct these fees
// from their own retained source corrections, and their saved results stay
// as they were.
type FeePayerMove struct {
	TxID           uint `gorm:"primaryKey;autoIncrement:false" json:"tx_id"`
	IndexedPayerID uint `gorm:"not null" json:"indexed_payer_id"`
	PayerID        uint `gorm:"not null;index" json:"payer_id"`
}

func (FeePayerMove) TableName() string { return "tax_fee_payer_moves" }

// feeMovesRel is the relation of fee payer moves the readers join, with
// columns tx_id, indexed_payer_id and payer_id, and its parameters. With
// moves off, or before the table exists (a database not yet migrated by this
// release, or a fixture without it), it is empty, so fees read as stored.
func (s *Server) feeMovesRel() (string, map[string]any) {
	const empty = feeMovesEmpty
	if s.feeMovesOff {
		return empty, map[string]any{}
	}
	if s.feeMovePreview == nil {
		if !s.feeMovesTableExists() {
			return empty, map[string]any{}
		}
		return "tax_fee_payer_moves", map[string]any{}
	}
	if len(s.feeMovePreview) == 0 {
		return empty, map[string]any{}
	}
	raw, _ := json.Marshal(s.feeMovePreview)
	return "(SELECT * FROM jsonb_to_recordset(CAST(@fm_rows AS jsonb)) AS fm(tx_id bigint, indexed_payer_id bigint, payer_id bigint))",
		map[string]any{"fm_rows": string(raw)}
}

// feeMovesEmpty is the relation of no moves.
const feeMovesEmpty = "(SELECT NULL::bigint AS tx_id, NULL::bigint AS indexed_payer_id, NULL::bigint AS payer_id WHERE false)"

// feeMovesTablePresent reports whether tax_fee_payer_moves resolves on db.
func feeMovesTablePresent(db *gorm.DB) (bool, error) {
	var exists bool
	err := db.Raw("SELECT to_regclass('tax_fee_payer_moves') IS NOT NULL").Scan(&exists).Error
	return exists, err
}

// feeMovesTableExists reports whether tax_fee_payer_moves resolves on s's
// connection. Once it has, it is not asked again. A failed check reports the
// table present, so the fee read itself fails rather than reading no moves.
func (s *Server) feeMovesTableExists() bool {
	if s.feeMovesSeen != nil && s.feeMovesSeen.Load() {
		return true
	}
	if s.db == nil {
		return false
	}
	exists, err := feeMovesTablePresent(s.db)
	if err != nil {
		return true
	}
	if exists && s.feeMovesSeen != nil {
		s.feeMovesSeen.Store(true)
	}
	return exists
}

// UseFeePayerMovePreview makes s read the given moves in place of the
// tax_fee_payer_moves table, for a read-only check against a database that
// does not have them yet.
func (s *Server) UseFeePayerMovePreview(moves []FeePayerMove) {
	if moves == nil {
		moves = []FeePayerMove{}
	}
	s.feeMovePreview = moves
}

// ReadFeePayerMoves reads a moves file: one move per line as tx_id,
// indexed payer id and payer id, separated by tabs or spaces. Blank lines and
// lines starting with # are skipped. A transaction listed twice, a zero id or
// a move to the same account is refused.
func ReadFeePayerMoves(path string) ([]FeePayerMove, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []FeePayerMove
	seen := map[uint]bool{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, fmt.Errorf("fee payer moves line %d: want tx_id, indexed payer id and payer id", n)
		}
		var ids [3]uint
		for i, v := range fields {
			id, err := strconv.ParseUint(v, 10, 64)
			if err != nil || id == 0 {
				return nil, fmt.Errorf("fee payer moves line %d: %q is not an id", n, v)
			}
			ids[i] = uint(id)
		}
		if ids[1] == ids[2] {
			return nil, fmt.Errorf("fee payer moves line %d: indexed payer and payer are the same", n)
		}
		if seen[ids[0]] {
			return nil, fmt.Errorf("fee payer moves line %d: transaction %d listed twice", n, ids[0])
		}
		seen[ids[0]] = true
		out = append(out, FeePayerMove{TxID: ids[0], IndexedPayerID: ids[1], PayerID: ids[2]})
	}
	return out, sc.Err()
}
