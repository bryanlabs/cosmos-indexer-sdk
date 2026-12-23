package taxapi

import (
	"errors"
	"fmt"
	"time"
)

// The closing check reads every traced wallet's holdings at the end of the
// as-of day. Per wallet, historicalBalances looks up the chain rows, the
// balance build and the day's last block (a binary search over blocks, the
// same answer for every wallet) before it reads the wallet's stored row. For
// the wallets the stored table serves, storedFlowClosings makes those reads
// once and fetches the rows of many wallets in one query, then builds each
// answer with the same steps. Every wallet the stored table would not serve
// is left to the per-wallet read, so the answers are the same either way.

// flowClosingBatch is how many wallets one stored closing read covers.
const flowClosingBatch = storedBalanceDaysBatch

// Why storedFlowClosings left a wallet to the per-wallet read.
const (
	closingNoRow          = "no_row_in_force"
	closingReindexPending = "reindex_pending"
	closingStatusRow      = "status_row"
	closingFilteredModule = "filtered_module"
	closingConsensus      = "consensus_account"
	closingDecode         = "decode"
)

var errStoredClosingsOff = errors.New("stored closings not used for this read")

// storedFlowClosings is readFlowHoldingsAt for each of addrs at the end of
// day, for the wallets whose answer comes from a stored balance row. reads[i]
// is nil, and why[i] says why, for a wallet the per-wallet read must answer:
// no row in force, a pending reindex, a row with a status, a filtered module
// account, a validator's consensus-key account, or a row that does not decode. An error means no wallet was
// answered and every one is read per wallet.
func (s *Server) storedFlowClosings(chain string, addrs []string, day time.Time, strict bool) (reads []*flowHoldingRead, why []string, err error) {
	// historicalBalances with labels and prices, or on a day an earlier Hub
	// chain may answer, takes other steps.
	if !flowHoldingsAmountsOnly || s.legacyEras(chain).active() {
		return nil, nil, errStoredClosingsOff
	}
	// The reads historicalBalances makes before any stored row, in its order;
	// a failure there fails every wallet's per-wallet read the same way.
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return nil, nil, err
	}
	if _, err := newLedgerNode(); err != nil {
		return nil, nil, err
	}
	build, err := s.balanceBuild(chain)
	if err != nil {
		return nil, nil, err
	}
	if build == nil {
		return nil, nil, errStoredClosingsOff
	}
	rows, err := s.storedBalanceDays(build, addrs, day)
	if err != nil {
		return nil, nil, err
	}
	var consensus map[string]bool
	if chainParam(chain) == apiMainnet {
		if consensus, err = s.consensusAccountSet(); err != nil {
			return nil, nil, fmt.Errorf("recorded validator consensus addresses: %w", err)
		}
	}
	reads, why = make([]*flowHoldingRead, len(addrs)), make([]string, len(addrs))
	var ht heightTime
	haveEnd := false
	for i, addr := range addrs {
		row, ok := rows[addr]
		if why[i] = storedClosingSkip(chain, addr, row, ok, consensus[addr]); why[i] != "" {
			continue
		}
		// A day whose last block cannot be named gives every wallet a
		// status or an error; the per-wallet reads give them.
		if !haveEnd {
			if ht, err = s.dayEndBlock(ids, day); err != nil {
				return nil, nil, err
			}
			haveEnd = true
		}
		if reads[i] = s.storedFlowClosing(chain, addr, row, ht, day, strict); reads[i] == nil {
			why[i] = closingDecode
		}
	}
	return reads, why, nil
}

// storedClosingSkip is why historicalBalances would not serve addr's day
// from row, its stored row in force (ok false for none), or "" when it
// would.
func storedClosingSkip(chain, addr string, row BalanceDay, ok, consensus bool) string {
	switch {
	case !ok:
		return closingNoRow
	case row.Status == balanceReindexPending:
		return closingReindexPending
	case row.Status != "":
		return closingStatusRow
	case consensus:
		return closingConsensus
	case !storedDayServed(chain, addr, row, false):
		return closingFilteredModule
	}
	return ""
}

// storedFlowClosing is the closing read historicalBalances and
// flowHistoricalHoldings give for a served stored row at ht, the last block
// of day, or nil when either would fail, so the per-wallet read reports it.
func (s *Server) storedFlowClosing(chain, addr string, row BalanceDay, ht heightTime, day time.Time, strict bool) *flowHoldingRead {
	hb := HistoricalBalance{Address: addr, Date: day.UTC().Format(apiDateLayout), Lines: []BalanceLine{}}
	if err := s.fillStoredBalance(chain, nil, &hb, row, ht, day, true); err != nil {
		return nil
	}
	h, source, err := flowHistoricalHoldings(hb, s.native.Denom, strict)
	if err != nil {
		return nil
	}
	return &flowHoldingRead{h: h, source: source}
}

// storedClosings answers the stored part of a batch of the closing reads:
// entry i is wallet i's read, or nil for a wallet read per wallet.
func (l *dbFlowLoader) storedClosings(ws []*flowWallet, day time.Time) []*flowHoldingRead {
	out := make([]*flowHoldingRead, len(ws))
	addrs := make([]string, len(ws))
	for i, w := range ws {
		addrs[i] = w.Addr
	}
	read := l.closingStoredRead
	if read == nil {
		read = func(addrs []string, day time.Time, strict bool) ([]*flowHoldingRead, error) {
			reads, _, err := l.s.storedFlowClosings(l.chain, addrs, day, strict)
			return reads, err
		}
	}
	reads, err := flowRead(func() ([]*flowHoldingRead, error) { return read(addrs, day, l.private) })
	if err == nil && len(reads) == len(out) {
		copy(out, reads)
	}
	served := 0
	for _, r := range out {
		if r != nil {
			served++
		}
	}
	l.waits.add(flowCountClosingStored, served)
	l.waits.add(flowCountClosingPerWallet, len(out)-served)
	return out
}
