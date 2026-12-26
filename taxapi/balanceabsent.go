package taxapi

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// AbsentAt is a validator and a height at which it did not exist.
type AbsentAt struct {
	Operator string
	Height   int64
}

// LoadAbsentProofs reads a file of operator|height lines, each a height at
// which archive reads proved the validator absent (NotFound for the validator
// while the validator set was served), and checks it against its exact digest.
func LoadAbsentProofs(path, expected string) (map[AbsentAt]bool, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("absent proof file must be a regular non-symlink file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil {
		return nil, err
	}
	if len(b) > 1<<20 || !correctionHash(expected) || privateSHA(b) != expected {
		return nil, fmt.Errorf("absent proof file digest mismatch")
	}
	out := map[AbsentAt]bool{}
	for _, line := range strings.Fields(string(b)) {
		op, hs, ok := strings.Cut(line, "|")
		h, err := strconv.ParseInt(hs, 10, 64)
		if !ok || op == "" || err != nil || h <= 0 {
			return nil, fmt.Errorf("absent proof file: bad line %q", hashLabel(line))
		}
		out[AbsentAt{op, h}] = true
	}
	return out, nil
}

// UseAbsentProofs lets the ledger walk count a delegation on a validator as
// zero at a proved height where the validator did not exist, by the same
// rule as an archive read answering that it was absent (walkBack still
// refuses a span that cannot be zero or an unnamed staking record).
func (s *Server) UseAbsentProofs(absent map[AbsentAt]bool) { s.ledgerAbsent = absent }

// balanceReader is the read-only server rebuild workers walk with. It keeps
// the proved validator absences and a planned fee correction, which a fresh
// server would drop.
func (s *Server) balanceReader() *Server {
	reader := NewServer(s.db, s.oracle, s.native)
	reader.readOnlyLedger = true
	reader.ledgerAbsent = s.ledgerAbsent
	reader.failedFeePreview = s.failedFeePreview
	return reader
}
