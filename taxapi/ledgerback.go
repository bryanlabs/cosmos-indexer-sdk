package taxapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
)

// NewArchiveLedgerNode reads blocks from a block cache directory and state at
// a height from an archive node's REST API, for heights the serving node no
// longer holds.
func NewArchiveLedgerNode(cacheDir, archiveREST string) (*ledgerNode, error) {
	if cacheDir == "" || archiveREST == "" {
		return nil, errors.New("a block cache directory and an archive REST origin are both required")
	}
	rest, err := servicehttp.New(&http.Client{Timeout: 60 * time.Second}, archiveREST)
	if err != nil {
		return nil, err
	}
	return &ledgerNode{rest: rest, cache: cacheDir}, nil
}

// UseArchiveRPC gives the node an archive RPC origin for the staking store
// reads that stand in when the archive's delegation query cannot answer for
// a height. Block reads still come from the cache.
func (n *ledgerNode) UseArchiveRPC(origin string) error {
	rpc, err := servicehttp.New(&http.Client{Timeout: 60 * time.Second}, origin)
	if err != nil {
		return err
	}
	n.rpc = rpc
	return nil
}

// ErrLedgerScanUnindexed is where a backward scan stops at a block that is
// not fully indexed yet. It is the normal end of a run while lower years are
// still being indexed.
var ErrLedgerScanUnindexed = errors.New("reached a block that is not fully indexed")

// backTx is one indexed transaction of a block the backward scan compares.
// Its fields are flat because gorm does not scan into an embedded unexported
// struct, which left every row at height 0.
type backTx struct {
	Height   int64
	Indexed  bool
	TxID     uint
	Hash     string
	Code     uint32
	Messages bool
}

// backBlock is what the scan of one block records.
type backBlock struct {
	height   int64
	chainTxs int
	accounts []string
	// known is false when a missing transaction's payer is not named, so
	// the hole cannot say which wallets it affects.
	known  bool
	fees   []FailedTxFee
	grants []FeeGrantUse
}

// scanBackBlock compares one block's transactions on chain with the index and
// collects the hole, the failed transactions' fee outcomes and the fee grant
// payers to record for it.
func scanBackBlock(height int64, chain []nodeTx, index []backTx) backBlock {
	b := backBlock{height: height}
	plain := make([]indexedTx, len(index))
	byHash := map[string]uint{}
	for i, x := range index {
		plain[i] = indexedTx{Height: x.Height, Indexed: x.Indexed, Hash: x.Hash, Code: x.Code, Messages: x.Messages}
		if x.Hash != "" {
			byHash[strings.ToUpper(x.Hash)] = x.TxID
		}
	}
	b.chainTxs, b.accounts, b.known = scanHole(chain, plain)
	seen := map[uint]bool{}
	for _, t := range chain {
		id, ok := byHash[t.Hash]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		if t.Code != 0 && t.ChargeKnown {
			b.fees = append(b.fees, FailedTxFee{TxID: id, Charged: t.Charged})
		}
		if t.Granter != "" {
			b.grants = append(b.grants, FeeGrantUse{TxID: id, Granter: t.Granter})
		}
	}
	return b
}

// LedgerBackOptions defaults to a read-only dry run that plans every chunk
// without writing to the database. Apply requires a new backup file on
// durable storage. Backup records contain wallet addresses and must never be
// logged or committed.
type LedgerBackOptions struct {
	Apply      bool
	BackupPath string
}

// LedgerBackSummary totals what a backward scan recorded, or would record in
// a dry run.
type LedgerBackSummary struct {
	Apply          bool          `json:"apply"`
	StartFrom      int64         `json:"start_from"`
	From           int64         `json:"from"`
	Chunks         int           `json:"chunks"`
	Blocks         int64         `json:"blocks"`
	Holes          int           `json:"holes"`
	HoleAddresses  int           `json:"hole_addresses"`
	Fees           int           `json:"failed_fees"`
	FeesCharged    int           `json:"failed_fees_charged"`
	Grants         int           `json:"fee_grants"`
	ExistingSame   int           `json:"existing_same"`
	ExistingDiffer int           `json:"existing_differ"`
	PreEvents      preEventStats `json:"pre_events"`
}

// ledgerBackHole is one hole a chunk records.
type ledgerBackHole struct {
	Height    int64    `json:"height"`
	ChainTxs  int      `json:"chain_txs"`
	Addresses []string `json:"addresses"`
	// UnknownAddresses is a hole whose missing transactions do not name
	// every account they changed (a fee payer the bytes leave out).
	UnknownAddresses bool `json:"unknown_addresses,omitempty"`
}

// ledgerBackChunk is the durable plan of one chunk. A record is synced before
// its database transaction commits, so it is a plan, not proof the
// transaction committed: compare the database with it to reconcile.
type ledgerBackChunk struct {
	Version        int              `json:"version"`
	PlannedAt      time.Time        `json:"planned_at"`
	Apply          bool             `json:"apply"`
	Chain          string           `json:"chain"`
	FromBefore     int64            `json:"span_from_before"`
	FromAfter      int64            `json:"span_from_after"`
	Holes          []ledgerBackHole `json:"holes"`
	Fees           []FailedTxFee    `json:"failed_fees"`
	Grants         []FeeGrantUse    `json:"fee_grants"`
	ExistingSame   int              `json:"existing_same"`
	ExistingDiffer []string         `json:"existing_differ,omitempty"`
	PreEvents      preEventStats    `json:"pre_events"`
	Stop           string           `json:"stop,omitempty"`
}

func openLedgerBackBackup(opts LedgerBackOptions) (*os.File, error) {
	if opts.BackupPath == "" {
		if opts.Apply {
			return nil, errors.New("applying a ledger scan back requires --backup on durable storage")
		}
		return nil, nil
	}
	return openIndexHoleBackup(RecheckIndexHolesOptions(opts))
}

// ExtendLedgerScanBack lowers the start of the scanned span one chunk at a
// time, down to floor, reading each block from node: it records the blocks
// missing a transaction or holding a successful one without its messages,
// the fee each failed transaction was charged, and the granter of each fee a
// grant paid, then moves the span's start below the chunk in the same
// database transaction. It stops at the first block that is not fully
// indexed or cannot be read, so a later run resumes where this one stopped.
// Rows already recorded are never changed; a chunk whose plan disagrees with
// a recorded row stops an apply before it writes. A dry run (the default)
// plans the same chunks without writing. It returns the new start of the
// span.
func (s *Server) ExtendLedgerScanBack(chain string, node *ledgerNode, floor, chunk int64, workers int, opts LedgerBackOptions, logf func(string, ...any)) (int64, LedgerBackSummary, error) {
	sum := LedgerBackSummary{Apply: opts.Apply}
	if chainParam(chain) == apiMainnet && floor < hubGenesisHeight {
		return 0, sum, fmt.Errorf("floor %d is below block %d, the first block of cosmoshub-4", floor, hubGenesisHeight)
	}
	backup, err := openLedgerBackBackup(opts)
	if err != nil {
		return 0, sum, err
	}
	if backup != nil {
		defer backup.Close()
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return 0, sum, err
	}
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return 0, sum, err
	}
	if scan.FeeGrantsFrom == 0 {
		return 0, sum, errors.New("the ledger scan has not started")
	}
	mode := "dry run"
	if opts.Apply {
		mode = "applied"
	}
	preEvents := func(h int64) bool { return chainParam(chain) == apiMainnet && h < hubFailedTxEventsFrom }
	from := scan.FeeGrantsFrom
	sum.StartFrom, sum.From = from, from
	for from > floor {
		hi := from - 1
		lo := max(floor, hi-chunk+1)
		var rows []backTx
		if err := s.db.Raw(`
SELECT b.height, b.tx_indexed AND b.block_events_indexed AS indexed, COALESCE(x.id, 0) AS tx_id, COALESCE(x.hash, '') AS hash, COALESCE(x.code, 0) AS code,
       EXISTS (SELECT 1 FROM messages m WHERE m.tx_id = x.id) AS messages
FROM blocks b LEFT JOIN txes x ON x.block_id = b.id
WHERE b.chain_id IN @ids AND b.height BETWEEN @lo AND @hi
ORDER BY b.height`, map[string]any{"ids": ids, "lo": lo, "hi": hi}).Scan(&rows).Error; err != nil {
			return from, sum, fmt.Errorf("index rows %d to %d: %w", lo, hi, err)
		}
		byHeight := map[int64][]backTx{}
		for _, r := range rows {
			byHeight[r.Height] = append(byHeight[r.Height], r)
		}
		// Read the chunk's blocks in parallel, then walk down from its top so
		// the span stays contiguous.
		read := make([]scannedBlock, hi-lo+1)
		readErr := make([]error, hi-lo+1)
		heights := make(chan int64)
		var wg sync.WaitGroup
		for w := 0; w < max(workers, 1); w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for h := range heights {
					read[h-lo], readErr[h-lo] = node.blockScan(h, preEvents(h))
				}
			}()
		}
		for h := hi; h >= lo; h-- {
			if idx, ok := byHeight[h]; ok && idx[0].Indexed {
				heights <- h
			}
		}
		close(heights)
		wg.Wait()

		plan := ledgerBackChunk{Version: 1, PlannedAt: time.Now().UTC(), Apply: opts.Apply, Chain: chain, FromBefore: from}
		var scanned []backBlock
		next := from
		var stop error
		for h := hi; h >= lo; h-- {
			idx, ok := byHeight[h]
			if !ok || !idx[0].Indexed {
				stop = fmt.Errorf("%w: %d", ErrLedgerScanUnindexed, h)
				break
			}
			if readErr[h-lo] != nil {
				stop = fmt.Errorf("block %d: %w", h, readErr[h-lo])
				break
			}
			b := read[h-lo]
			if preEvents(h) {
				plan.PreEvents.add(settlePreEventBlock(h, b))
			}
			scanned = append(scanned, scanBackBlock(h, b.txs, idx))
			next = h
		}
		if stop != nil {
			plan.Stop = stop.Error()
		}
		if next < from {
			plan.FromAfter = next
			for _, b := range scanned {
				plan.Fees = append(plan.Fees, b.fees...)
				plan.Grants = append(plan.Grants, b.grants...)
				if b.chainTxs > 0 {
					plan.Holes = append(plan.Holes, ledgerBackHole{Height: b.height, ChainTxs: b.chainTxs, Addresses: b.accounts, UnknownAddresses: !b.known})
				}
			}
			same, differ, err := s.existingBackRows(chain, plan, next, from-1)
			if err != nil {
				return from, sum, fmt.Errorf("recorded rows %d to %d: %w", next, from-1, err)
			}
			plan.ExistingSame, plan.ExistingDiffer = same, differ
			if backup != nil {
				if err := json.NewEncoder(backup).Encode(plan); err != nil {
					return from, sum, fmt.Errorf("write backup: %w", err)
				}
				if err := backup.Sync(); err != nil {
					return from, sum, fmt.Errorf("persist backup: %w", err)
				}
			}
			if opts.Apply && len(differ) > 0 {
				return from, sum, fmt.Errorf("chunk %d to %d disagrees with %d recorded rows (first: %s); nothing written", next, from-1, len(differ), differ[0])
			}
			if opts.Apply {
				if _, err := s.recordBackScan(chain, scanned, from, next); err != nil {
					return from, sum, fmt.Errorf("record scan of %d to %d: %w", next, from-1, err)
				}
			}
			sum.Chunks++
			sum.Blocks += from - next
			sum.Holes += len(plan.Holes)
			for _, h := range plan.Holes {
				sum.HoleAddresses += len(h.Addresses)
			}
			sum.Fees += len(plan.Fees)
			for _, f := range plan.Fees {
				if f.Charged != "" {
					sum.FeesCharged++
				}
			}
			sum.Grants += len(plan.Grants)
			sum.ExistingSame += same
			sum.ExistingDiffer += len(differ)
			// The summary keeps counts; heights stay in the backup's chunks.
			counts := plan.PreEvents
			counts.UnresolvedHeights = nil
			sum.PreEvents.add(counts)
			logf("ledger scan back (%s): span starts at %d (%d blocks, %d with missing transactions, %d failed fees, %d grants, %d recorded rows agree, %d disagree, pre-v7 unresolved blocks %d)",
				mode, next, from-next, len(plan.Holes), len(plan.Fees), len(plan.Grants), same, len(differ), plan.PreEvents.UnresolvedBlocks)
			from = next
			sum.From = from
		}
		if stop != nil {
			return from, sum, stop
		}
	}
	return from, sum, nil
}

// FailedFeeCounts is what RecordFailedTxFees settled: failed transactions
// found charged their fee, found charged nothing, and left unsettled.
type FailedFeeCounts struct {
	Charged, Uncharged, Unsettled int
}

// RecordFailedTxFees settles, for every failed transaction in [lo, hi) that
// has a fee row and no recorded outcome, the fee its block results show it
// was charged, reading the blocks from node a chunk of heights at a time,
// and records it when write is set. A transaction its results do not settle
// stays unrecorded, so the report keeps its declared fee. It stops at the
// first block it cannot read. Rows already recorded are never changed, so a
// rerun resumes.
func (s *Server) RecordFailedTxFees(chain string, node *ledgerNode, lo, hi, chunk int64, workers int, write bool, logf func(string, ...any)) (FailedFeeCounts, error) {
	var n FailedFeeCounts
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return n, err
	}
	for from := lo; from < hi; from += chunk {
		to := min(hi, from+chunk)
		var rows []ledgerFeeRow
		if err := s.db.Raw(`
SELECT DISTINCT x.id AS tx_id, x.hash, b.height
FROM blocks b
JOIN txes x ON x.block_id = b.id
JOIN fees f ON f.tx_id = x.id
LEFT JOIN tax_failed_tx_fees o ON o.tx_id = x.id
WHERE b.chain_id IN @ids AND b.height >= @lo AND b.height < @hi AND x.code <> 0 AND o.tx_id IS NULL
ORDER BY b.height`, map[string]any{"ids": ids, "lo": from, "hi": to}).Scan(&rows).Error; err != nil {
			return n, fmt.Errorf("failed txs %d to %d: %w", from, to-1, err)
		}
		byHeight := map[int64][]ledgerFeeRow{}
		var heights []int64
		for _, r := range rows {
			if _, ok := byHeight[r.Height]; !ok {
				heights = append(heights, r.Height)
			}
			byHeight[r.Height] = append(byHeight[r.Height], r)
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
		var fees []FailedTxFee
		for i, h := range heights {
			if readErr[i] != nil {
				return n, fmt.Errorf("block %d: %w", h, readErr[i])
			}
			for _, r := range byHeight[h] {
				charged, ok := charges[i][strings.ToUpper(r.Hash)]
				switch {
				case !ok:
					n.Unsettled++
					continue
				case charged == "":
					n.Uncharged++
				default:
					n.Charged++
				}
				fees = append(fees, FailedTxFee{TxID: r.TxID, Charged: charged})
			}
		}
		if write && len(fees) > 0 {
			if err := s.db.Transaction(func(tx *gorm.DB) error { return recordFailedTxFees(tx, fees, 1000) }); err != nil {
				return n, fmt.Errorf("record failed-tx fees %d to %d: %w", from, to-1, err)
			}
		}
		logf("failed-tx fees: %d to %d: settled %d of %d (so far %d charged, %d charged nothing, %d unsettled; write=%v)", from, to-1, len(fees), len(rows), n.Charged, n.Uncharged, n.Unsettled, write)
	}
	return n, nil
}

// existingBackRows compares a chunk's plan with rows already recorded for the
// same transactions and heights. It returns how many agree and a short
// description of each that does not.
func (s *Server) existingBackRows(chain string, plan ledgerBackChunk, lo, hi int64) (int, []string, error) {
	same := 0
	var differ []string
	fees := map[uint]string{}
	var feeIDs []uint
	for _, f := range plan.Fees {
		fees[f.TxID] = f.Charged
		feeIDs = append(feeIDs, f.TxID)
	}
	grants := map[uint]string{}
	var grantIDs []uint
	for _, g := range plan.Grants {
		grants[g.TxID] = g.Granter
		grantIDs = append(grantIDs, g.TxID)
	}
	for start := 0; start < len(feeIDs); start += 10000 {
		var have []FailedTxFee
		if err := s.db.Where("tx_id IN ?", feeIDs[start:min(start+10000, len(feeIDs))]).Find(&have).Error; err != nil {
			return 0, nil, err
		}
		for _, h := range have {
			if fees[h.TxID] == h.Charged {
				same++
			} else {
				differ = append(differ, fmt.Sprintf("failed fee of tx %d", h.TxID))
			}
		}
	}
	for start := 0; start < len(grantIDs); start += 10000 {
		var have []FeeGrantUse
		if err := s.db.Where("tx_id IN ?", grantIDs[start:min(start+10000, len(grantIDs))]).Find(&have).Error; err != nil {
			return 0, nil, err
		}
		for _, h := range have {
			if grants[h.TxID] == h.Granter {
				same++
			} else {
				differ = append(differ, fmt.Sprintf("fee grant of tx %d", h.TxID))
			}
		}
	}
	planned := map[int64]ledgerBackHole{}
	for _, h := range plan.Holes {
		planned[h.Height] = h
	}
	var holes []IndexHole
	if err := s.db.Where("chain = ? AND height BETWEEN ? AND ?", chain, lo, hi).Find(&holes).Error; err != nil {
		return 0, nil, err
	}
	for _, h := range holes {
		if p, ok := planned[h.Height]; ok && p.ChainTxs == h.ChainTxs && p.UnknownAddresses == !h.AddressesKnown {
			same++
		} else {
			differ = append(differ, fmt.Sprintf("index hole at %d", h.Height))
		}
	}
	return same, differ, nil
}

// recordBackScan stores one chunk's records and moves the span's start from
// prev to from, all or nothing. It refuses when the span no longer starts at
// prev, so two runs cannot interleave.
func (s *Server) recordBackScan(chain string, blocks []backBlock, prev, from int64) (int, error) {
	holes := 0
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var fees []FailedTxFee
		var grants []FeeGrantUse
		for _, b := range blocks {
			fees = append(fees, b.fees...)
			grants = append(grants, b.grants...)
			if b.chainTxs == 0 {
				continue
			}
			holes++
			if err := tx.Clauses(holeUpsert()).Create(&IndexHole{Chain: chain, Height: b.height, ChainTxs: b.chainTxs, AddressesKnown: b.known}).Error; err != nil {
				return err
			}
			rows := make([]IndexHoleAddress, 0, len(b.accounts))
			for _, a := range b.accounts {
				rows = append(rows, IndexHoleAddress{Chain: chain, Height: b.height, Address: a})
			}
			if len(rows) > 0 {
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 500).Error; err != nil {
					return err
				}
			}
		}
		// Grants first, so the fee outcomes below mark their granters'
		// reports stale too.
		if len(grants) > 0 {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(grants, 500).Error; err != nil {
				return err
			}
			// A grant moves its fee from the stored payer to the granter.
			for part := range slices.Chunk(grants, 500) {
				ids := make([]uint, len(part))
				for i, g := range part {
					ids[i] = g.TxID
				}
				if err := markFeeReportsStale(tx, ids); err != nil {
					return err
				}
			}
		}
		if err := recordFailedTxFees(tx, fees, 500); err != nil {
			return err
		}
		res := tx.Model(&LedgerScan{}).Where("chain = ? AND fee_grants_from = ?", chain, prev).Update("fee_grants_from", from)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return fmt.Errorf("the span no longer starts at %d", prev)
		}
		return nil
	})
	return holes, err
}

// BackfillValidatorRates records every validator's tokens and shares, and the
// validator set's consensus addresses, at the end of each UTC day from the
// start of the scanned span up to the first day already recorded, and at the
// blocks around each slash on those days, reading state from node. Heights
// already recorded are skipped, so a run resumes where the last one stopped.
// It fails on the first height the node cannot serve: a missing day would
// leave every date before it without the rates it needs.
func (s *Server) BackfillValidatorRates(chain string, node *ledgerNode, logf func(string, ...any)) error {
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return err
	}
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return err
	}
	var first struct{ Height int64 }
	if err := s.db.Raw(`SELECT COALESCE(min(height), 0) AS height FROM tax_validator_rates WHERE chain = ?`, chain).Scan(&first).Error; err != nil {
		return err
	}
	if first.Height == 0 {
		return errors.New("no validator rates are recorded yet; the sweeper records the first ones")
	}
	var b heightTime
	if err := s.db.Table("blocks").Select("height, time_stamp").Where("chain_id IN ? AND height >= ?", ids, scan.FeeGrantsFrom).Order("height").Limit(1).Scan(&b).Error; err != nil {
		return err
	}
	if b.Height == 0 {
		return fmt.Errorf("no indexed block at or above %d", scan.FeeGrantsFrom)
	}
	var have []int64
	if err := s.db.Raw(`SELECT DISTINCT height FROM tax_validator_rates WHERE chain = ? AND height < ?`, chain, first.Height).Scan(&have).Error; err != nil {
		return err
	}
	recorded := map[int64]bool{}
	for _, h := range have {
		recorded[h] = true
	}
	for day := b.TimeStamp.UTC().Truncate(24 * time.Hour); ; day = day.AddDate(0, 0, 1) {
		end, err := s.dayEndBlock(ids, day)
		if err != nil {
			return fmt.Errorf("end of %s: %w", day.Format(apiDateLayout), err)
		}
		if end.Height >= first.Height {
			return nil
		}
		heights, err := s.slashBlocksOn(ids, day, end.Height)
		if err != nil {
			return fmt.Errorf("slashes on %s: %w", day.Format(apiDateLayout), err)
		}
		heights = append(heights, end.Height)
		n := 0
		for _, h := range heights {
			if recorded[h] {
				continue
			}
			if err := s.recordValidatorRates(chain, node, h); err != nil {
				return fmt.Errorf("validator rates at %d: %w", h, err)
			}
			recorded[h] = true
			n++
		}
		if n > 0 {
			if err := s.recordValidators(node, end.Height); err != nil {
				return fmt.Errorf("validator set at %d: %w", end.Height, err)
			}
			logf("validator rates: %s recorded at %d heights", day.Format(apiDateLayout), n)
		}
	}
}
