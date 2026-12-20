package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	dbpkg "github.com/DefiantLabs/cosmos-indexer/db"
	"gorm.io/gorm"
)

// The plan and load modes of block-positions-load (OPS-827, cause A) fill
// tx_block_positions for stored transactions that have none, in two steps
// like withdraw-anchor-load.
//
// --plan-out reads each listed height's block (the cache, else --rpc, each
// checked against the header's data_hash as above) and, on a read-only
// connection, the stored block and transactions of that height. A block is
// refused, and the whole plan with it, when the height has no stored block,
// when any stored transaction is not in the block's list, or when a stored
// position differs from the transaction's index in the list. Every stored
// transaction must therefore be in the block, at the index already stored
// when it has one; the block may list transactions the index does not hold,
// as the indexer skips a transaction with no messages it keeps. Each stored
// transaction without a position becomes one plan row: height, transaction
// id, hash and index. The plan file is written only when no height is
// refused or missing, is never overwritten, and its sha256 is printed.
//
// --plan with that file loads it: a dry run by default, --apply with the
// printed --sha to commit, or --check for a read-only check on a read-only
// connection. Each part (whole blocks, --part-blocks of them) is one
// transaction under an advisory lock and is refused when a planned
// transaction no longer has the planned hash, height and chain, when a
// stored position differs from the plan, or when a block of the part holds
// an unplaced transaction the plan does not name. Rows already holding the
// planned index are skipped, so a rerun writes nothing; after the insert
// every planned row must read back with its planned index.

const bpPlanLockKey = "block-positions-load"

const bpPlanHeader = "# block-positions plan v1 chain "

type bpPlanRow struct {
	Height int64
	TxID   uint
	Hash   string
	Index  int
}

type bpStoredRow struct {
	Height   int64
	BlockID  *uint
	TxID     *uint
	Hash     *string
	Position *int
}

type bpPlanStats struct {
	Blocks, Stored, Placed, ToWrite, NotStored int
}

const bpStoredSQL = `SELECT h.height, b.id AS block_id, t.id AS tx_id, t.hash, p.block_index AS position
  FROM unnest(CAST(@heights AS bigint[])) AS h(height)
  LEFT JOIN LATERAL (SELECT id FROM blocks b WHERE b.height = h.height AND b.chain_id = @chain OFFSET 0) b ON true
  LEFT JOIN LATERAL (SELECT id, hash FROM txes t WHERE t.block_id = b.id OFFSET 0) t ON true
  LEFT JOIN LATERAL (SELECT block_index FROM tx_block_positions p WHERE p.tx_id = t.id OFFSET 0) p ON true
 ORDER BY h.height, t.id`

func int64Array(v []int64) string {
	s := make([]string, len(v))
	for i, x := range v {
		s[i] = strconv.FormatInt(x, 10)
	}
	return "{" + strings.Join(s, ",") + "}"
}

// planBlockPositions compares each height's block with what is stored for
// it and returns the rows to write and, per refused height, why. A refused
// height adds no rows.
func planBlockPositions(stored []bpStoredRow, blocks map[int64]blockPositions, heights []int64) ([]bpPlanRow, map[int64]string, bpPlanStats) {
	byHeight := map[int64][]bpStoredRow{}
	for _, r := range stored {
		byHeight[r.Height] = append(byHeight[r.Height], r)
	}
	var rows []bpPlanRow
	refused := map[int64]string{}
	var st bpPlanStats
	for _, h := range heights {
		blk := blocks[h]
		at := make(map[string]int, len(blk.hashes))
		for i, hash := range blk.hashes {
			at[hash] = blk.index[i]
		}
		ids := map[uint]bool{}
		var txs []bpStoredRow
		for _, r := range byHeight[h] {
			if r.BlockID != nil {
				ids[*r.BlockID] = true
			}
			if r.TxID != nil {
				txs = append(txs, r)
			}
		}
		if len(ids) != 1 {
			refused[h] = fmt.Sprintf("%d stored blocks at this height", len(ids))
			continue
		}
		var why []string
		var mine []bpPlanRow
		placed := 0
		for _, r := range txs {
			hash := ""
			if r.Hash != nil {
				hash = strings.ToUpper(*r.Hash)
			}
			idx, ok := at[hash]
			switch {
			case !ok:
				why = append(why, fmt.Sprintf("stored tx %d (%s) is not in the block's list", *r.TxID, hash))
			case r.Position != nil && *r.Position != idx:
				why = append(why, fmt.Sprintf("stored tx %d has position %d, the block has it at %d", *r.TxID, *r.Position, idx))
			case r.Position != nil:
				placed++
			default:
				mine = append(mine, bpPlanRow{Height: h, TxID: *r.TxID, Hash: hash, Index: idx})
			}
		}
		if len(why) != 0 {
			refused[h] = strings.Join(why, "; ")
			continue
		}
		st.Blocks++
		st.Stored += len(txs)
		st.Placed += placed
		st.ToWrite += len(mine)
		st.NotStored += len(blk.hashes) - len(txs)
		rows = append(rows, mine...)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Height != rows[j].Height {
			return rows[i].Height < rows[j].Height
		}
		return rows[i].Index < rows[j].Index
	})
	return rows, refused, st
}

func readStoredBlocks(tx *gorm.DB, chain uint, heights []int64) ([]bpStoredRow, error) {
	var out []bpStoredRow
	err := tx.Raw(bpStoredSQL, map[string]any{"chain": chain, "heights": int64Array(heights)}).Scan(&out).Error
	return out, err
}

// writeBlockPositionsPlan writes the plan to a new file and returns its
// sha256; an existing file is never overwritten.
func writeBlockPositionsPlan(path, chainID string, rows []bpPlanRow) (string, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	w := bufio.NewWriter(io.MultiWriter(f, sum))
	fmt.Fprintf(w, "%s%s\n", bpPlanHeader, chainID)
	for _, r := range rows {
		fmt.Fprintf(w, "%d\t%d\t%s\t%d\n", r.Height, r.TxID, r.Hash, r.Index)
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

var bpHashRE = regexp.MustCompile(`^[0-9A-F]{64}$`)

type bpPlanPart struct {
	N           int
	First, Last int64
	Rows        []bpPlanRow
}

// readBlockPositionsPlan reads a plan file, refusing one that is not well
// formed, and splits it into parts of whole blocks.
func readBlockPositionsPlan(path string, perPart int) (sum, chainID string, parts []bpPlanPart, rows int, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", nil, 0, err
	}
	h := sha256.Sum256(raw)
	sum = hex.EncodeToString(h[:])
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], bpPlanHeader) {
		return "", "", nil, 0, errors.New("plan file has no block-positions plan v1 header")
	}
	chainID = strings.TrimPrefix(lines[0], bpPlanHeader)
	seenTx := map[uint]bool{}
	seenAt := map[[2]int64]bool{}
	var cur *bpPlanPart
	blocksInPart := 0
	var last int64
	for n, line := range lines[1:] {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			return "", "", nil, 0, fmt.Errorf("plan line %d: want 4 tab separated fields", n+2)
		}
		height, e1 := strconv.ParseInt(f[0], 10, 64)
		id, e2 := strconv.ParseUint(f[1], 10, 64)
		idx, e3 := strconv.Atoi(f[3])
		if e1 != nil || e2 != nil || e3 != nil || height < 1 || id < 1 || idx < 0 || !bpHashRE.MatchString(f[2]) {
			return "", "", nil, 0, fmt.Errorf("plan line %d: not height, tx id, uppercase hash and index", n+2)
		}
		if height < last {
			return "", "", nil, 0, fmt.Errorf("plan line %d: heights out of order", n+2)
		}
		if seenTx[uint(id)] || seenAt[[2]int64{height, int64(idx)}] {
			return "", "", nil, 0, fmt.Errorf("plan line %d: repeats a transaction or a block index", n+2)
		}
		seenTx[uint(id)] = true
		seenAt[[2]int64{height, int64(idx)}] = true
		if height != last {
			if cur == nil || blocksInPart == perPart {
				parts = append(parts, bpPlanPart{N: len(parts), First: height})
				cur = &parts[len(parts)-1]
				blocksInPart = 0
			}
			blocksInPart++
			last = height
		}
		cur.Last = height
		cur.Rows = append(cur.Rows, bpPlanRow{Height: height, TxID: uint(id), Hash: f[2], Index: idx})
		rows++
	}
	return sum, chainID, parts, rows, nil
}

const bpPlanCheckSQL = `WITH p AS MATERIALIZED (
  SELECT * FROM unnest(CAST(@heights AS bigint[]), CAST(@ids AS bigint[]), CAST(@hashes AS text[]), CAST(@idx AS int[])) AS p(height, tx_id, hash, block_index)),
cur AS MATERIALIZED (
  SELECT p.*, upper(t.hash) AS t_hash, t.block_id AS t_block, b.height AS b_height, b.chain_id, q.block_index AS stored_index
    FROM p
    LEFT JOIN LATERAL (SELECT id, hash, block_id FROM txes WHERE id = p.tx_id OFFSET 0) t ON true
    LEFT JOIN LATERAL (SELECT height, chain_id FROM blocks WHERE id = t.block_id OFFSET 0) b ON true
    LEFT JOIN LATERAL (SELECT block_index FROM tx_block_positions WHERE tx_id = p.tx_id OFFSET 0) q ON true),
blk AS MATERIALIZED (
  SELECT b.id FROM (SELECT DISTINCT height FROM p) h
    CROSS JOIN LATERAL (SELECT id FROM blocks WHERE height = h.height AND chain_id = @chain OFFSET 0) b)
SELECT
  (SELECT count(*) FROM cur) AS rows,
  (SELECT count(*) FROM cur WHERE t_hash IS DISTINCT FROM hash OR b_height IS DISTINCT FROM height OR chain_id IS DISTINCT FROM @chain) AS moved,
  (SELECT count(*) FROM cur WHERE stored_index = block_index) AS placed,
  (SELECT count(*) FROM cur WHERE stored_index <> block_index) AS differ,
  (SELECT count(*) FROM blk CROSS JOIN LATERAL (SELECT id FROM txes WHERE block_id = blk.id OFFSET 0) t
    WHERE NOT EXISTS (SELECT 1 FROM tx_block_positions q WHERE q.tx_id = t.id)
      AND NOT EXISTS (SELECT 1 FROM p WHERE p.tx_id = t.id)) AS unplanned,
  (SELECT count(*) FROM cur WHERE EXISTS (
    SELECT 1 FROM (SELECT id FROM txes WHERE block_id = cur.t_block AND id <> cur.tx_id OFFSET 0) o
      JOIN tx_block_positions q ON q.tx_id = o.id
     WHERE q.block_index = cur.block_index)) AS occupied,
  (SELECT count(*) FROM (
    SELECT 1 FROM blk CROSS JOIN LATERAL (SELECT id FROM txes WHERE block_id = blk.id OFFSET 0) t
      JOIN tx_block_positions q ON q.tx_id = t.id
     GROUP BY blk.id, q.block_index HAVING count(*) > 1) d) AS shared`

const bpPlanInsertSQL = `INSERT INTO tx_block_positions (tx_id, block_index)
SELECT tx_id, block_index FROM unnest(CAST(@ids AS bigint[]), CAST(@idx AS int[])) AS p(tx_id, block_index)
ON CONFLICT (tx_id) DO NOTHING`

// Occupied counts planned rows whose index another transaction of the same
// block already holds; Shared counts (block, index) pairs held by two
// transactions. tx_block_positions is keyed by tx_id alone and has no
// block column, so nothing in the schema refuses either.
type bpPlanVerdict struct {
	Rows, Moved, Placed, Differ, Unplanned, Occupied, Shared int
}

func (v bpPlanVerdict) failures() int {
	return v.Moved + v.Differ + v.Unplanned + v.Occupied + v.Shared
}

// The rows a part reads are locked until commit, in id order, before the
// check. Blocks take FOR KEY SHARE: a delete, or a change of id, height or
// chain_id (the chainheight unique index), waits. Transactions and their
// existing positions take FOR SHARE, so any update or delete of them waits,
// including a move to another block (block_id is not a key column, which
// FOR KEY SHARE would let through). The live indexer inserts new blocks,
// transactions and positions, and its foreign key checks take FOR KEY SHARE
// on new parents; none of that conflicts with these locks. Only a writer
// changing rows of the part's own blocks waits.
const (
	bpPlanLockBlocksSQL = `SELECT b.id FROM blocks b
 WHERE b.id IN (SELECT x.id FROM (SELECT DISTINCT unnest(CAST(@heights AS bigint[])) AS height) h
   CROSS JOIN LATERAL (SELECT id FROM blocks WHERE height = h.height AND chain_id = @chain OFFSET 0) x)
 ORDER BY b.id FOR KEY SHARE OF b`
	bpPlanPartTxesSQL = `SELECT unnest(CAST(@ids AS bigint[]))
 UNION SELECT o.id FROM (SELECT DISTINCT unnest(CAST(@heights AS bigint[])) AS height) h
   CROSS JOIN LATERAL (SELECT id FROM blocks WHERE height = h.height AND chain_id = @chain OFFSET 0) b
   CROSS JOIN LATERAL (SELECT id FROM txes WHERE block_id = b.id OFFSET 0) o`
	bpPlanLockTxesSQL     = `SELECT t.id FROM txes t WHERE t.id IN (` + bpPlanPartTxesSQL + `) ORDER BY t.id FOR SHARE OF t`
	bpPlanLockPositionSQL = `SELECT q.tx_id FROM tx_block_positions q WHERE q.tx_id IN (` + bpPlanPartTxesSQL + `) ORDER BY q.tx_id FOR SHARE OF q`
)

func lockBlockPositionsPlanPart(tx *gorm.DB, chain uint, p bpPlanPart) error {
	params := bpPlanParams(chain, p.Rows)
	for _, q := range []string{bpPlanLockBlocksSQL, bpPlanLockTxesSQL, bpPlanLockPositionSQL} {
		var ids []int64
		if err := tx.Raw(q, params).Scan(&ids).Error; err != nil {
			return fmt.Errorf("part %d lock: %w", p.N, err)
		}
	}
	return nil
}

func bpPlanParams(chain uint, rows []bpPlanRow) map[string]any {
	heights := make([]int64, len(rows))
	ids := make([]int64, len(rows))
	idx := make([]int64, len(rows))
	hashes := make([]string, len(rows))
	for i, r := range rows {
		heights[i], ids[i], idx[i], hashes[i] = r.Height, int64(r.TxID), int64(r.Index), r.Hash
	}
	return map[string]any{"chain": chain, "heights": int64Array(heights), "ids": int64Array(ids), "idx": int64Array(idx), "hashes": "{" + strings.Join(hashes, ",") + "}"}
}

func checkBlockPositionsPlanPart(tx *gorm.DB, chain uint, p bpPlanPart) (v bpPlanVerdict, err error) {
	err = tx.Raw(bpPlanCheckSQL, bpPlanParams(chain, p.Rows)).Scan(&v).Error
	return v, err
}

func loadBlockPositionsPlanPart(db *gorm.DB, chain uint, p bpPlanPart, apply bool) (v bpPlanVerdict, written int, err error) {
	errRollback := errors.New("dry run")
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout = '300s'; SET LOCAL lock_timeout = '10s'; SET LOCAL jit = off").Error; err != nil {
			return err
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", bpPlanLockKey).Error; err != nil {
			return err
		}
		if err := lockBlockPositionsPlanPart(tx, chain, p); err != nil {
			return err
		}
		if v, err = checkBlockPositionsPlanPart(tx, chain, p); err != nil {
			return err
		}
		if v.failures() != 0 {
			return fmt.Errorf("part %d heights %d..%d refused: %+v", p.N, p.First, p.Last, v)
		}
		// With every row placed there is nothing to insert, and skipping the
		// statement keeps a rerun from firing the evidence journal trigger.
		if v.Placed != v.Rows {
			res := tx.Exec(bpPlanInsertSQL, bpPlanParams(chain, p.Rows))
			if res.Error != nil {
				return res.Error
			}
			written = int(res.RowsAffected)
		}
		after, err := checkBlockPositionsPlanPart(tx, chain, p)
		if err != nil {
			return err
		}
		if after.failures() != 0 || after.Placed != after.Rows || written != v.Rows-v.Placed {
			return fmt.Errorf("part %d post check: %+v after %d written onto %+v", p.N, after, written, v)
		}
		if !apply {
			return errRollback
		}
		return nil
	})
	if errors.Is(err, errRollback) {
		err = nil
	}
	return v, written, err
}

func bpConnect(app string, readOnly bool) (*gorm.DB, func()) {
	params := []string{"application_name=" + app}
	if readOnly {
		params = append(params, "default_transaction_read_only=on")
	}
	db, err := dbpkg.PostgresDbConnect(env("DB_HOST"), envDefault("DB_PORT", "5432"), env("DB_NAME"), env("DB_USER"), os.Getenv("DB_PASS"), "silent", params...)
	if err != nil {
		fatal(err.Error())
	}
	sqlDB, err := db.DB()
	if err != nil {
		fatal(err.Error())
	}
	sqlDB.SetMaxOpenConns(1)
	return db, func() { sqlDB.Close() }
}

func bpChain(db *gorm.DB, chainID string) uint {
	var chain uint
	if err := db.Raw("SELECT id FROM chains WHERE chain_id = ?", chainID).Scan(&chain).Error; err != nil || chain == 0 {
		fatal(fmt.Sprintf("chain %s not found (%v)", chainID, err))
	}
	return chain
}

func bpReadOnlyTx(db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var ro string
		if err := tx.Raw("SHOW transaction_read_only").Scan(&ro).Error; err != nil || ro != "on" {
			return fmt.Errorf("transaction is not read only (%q, %v)", ro, err)
		}
		if err := tx.Exec("SET LOCAL statement_timeout = '300s'; SET LOCAL jit = off").Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

// readBlocks reads the blocks of heights from the cache, falling back to
// rpc for a height the cache lacks; a height neither gives is returned as
// missing. Any other read or check failure stops the run.
func readBlocks(heights []int64, cache string, readers int, rpc string, client *http.Client, pace *time.Ticker) (kept []blockPositions, missing []int64, fetched int) {
	part := make([]blockPositions, len(heights))
	errs := make([]error, len(heights))
	var wg sync.WaitGroup
	next := make(chan int)
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				part[i], errs[i] = readCachedBlockPositions(cache, heights[i])
			}
		}()
	}
	for i := range part {
		next <- i
	}
	close(next)
	wg.Wait()
	kept = make([]blockPositions, 0, len(part))
	for i, b := range part {
		switch {
		case errs[i] == nil:
			kept = append(kept, b)
		case errors.Is(errs[i], os.ErrNotExist) && rpc != "":
			<-pace.C
			got, err := fetchBlockPositions(client, rpc, heights[i])
			if err != nil {
				fmt.Printf("height %d: not cached and rpc failed: %v\n", heights[i], err)
				missing = append(missing, heights[i])
				continue
			}
			fetched++
			kept = append(kept, got)
		case errors.Is(errs[i], os.ErrNotExist):
			missing = append(missing, heights[i])
		default:
			fatal(errs[i].Error())
		}
	}
	return kept, missing, fetched
}

func writeHeights(path string, hs []int64) {
	lines := make([]string, len(hs))
	for i, h := range hs {
		lines[i] = strconv.FormatInt(h, 10)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		fatal(err.Error())
	}
}

func runBlockPositionsPlan(heightsPath, cache, chainID, planOut, missingOut, rpc string, perPart, readers int, rpcRate float64) int {
	heights, err := readHeights(heightsPath)
	if err != nil {
		fatal(err.Error())
	}
	db, done := bpConnect("block-positions-plan", true)
	defer done()
	chain := bpChain(db, chainID)
	client := &http.Client{Timeout: 60 * time.Second}
	pace := time.NewTicker(time.Duration(float64(time.Second) / rpcRate))
	defer pace.Stop()
	fmt.Printf("plan: %d heights, chain %s, %d per part\n", len(heights), chainID, perPart)
	var rows []bpPlanRow
	var missing []int64
	var total bpPlanStats
	refusedHeights, fetched := 0, 0
	start := time.Now()
	for n, first := 0, 0; first < len(heights); n, first = n+1, first+perPart {
		hs := heights[first:min(first+perPart, len(heights))]
		kept, miss, got := readBlocks(hs, cache, readers, rpc, client, pace)
		missing = append(missing, miss...)
		fetched += got
		blocks := make(map[int64]blockPositions, len(kept))
		read := make([]int64, 0, len(kept))
		for _, b := range kept {
			blocks[b.height] = b
			read = append(read, b.height)
		}
		var stored []bpStoredRow
		if err := bpReadOnlyTx(db, func(tx *gorm.DB) error {
			stored, err = readStoredBlocks(tx, chain, read)
			return err
		}); err != nil {
			fatal(err.Error())
		}
		part, refused, st := planBlockPositions(stored, blocks, read)
		refusedHeights += len(refused)
		for _, h := range read {
			if why, ok := refused[h]; ok {
				fmt.Printf("height %d refused: %s\n", h, why)
			}
		}
		rows = append(rows, part...)
		total.Blocks += st.Blocks
		total.Stored += st.Stored
		total.Placed += st.Placed
		total.ToWrite += st.ToWrite
		total.NotStored += st.NotStored
		fmt.Printf("part %d heights %d..%d: %d blocks read, %d stored txs, %d placed, %d to write, %d listed but not stored, %d refused, %d missing, %.1fs elapsed\n",
			n, hs[0], hs[len(hs)-1], len(kept), st.Stored, st.Placed, st.ToWrite, st.NotStored, len(refused), len(miss), time.Since(start).Seconds())
	}
	fmt.Printf("plan totals: %d blocks, %d stored txs, %d placed, %d to write, %d listed but not stored, %d heights refused, %d missing, %d read from rpc\n",
		total.Blocks, total.Stored, total.Placed, total.ToWrite, total.NotStored, refusedHeights, len(missing), fetched)
	if len(missing) != 0 && missingOut != "" {
		writeHeights(missingOut, missing)
	}
	switch {
	case refusedHeights != 0:
		fmt.Println("no plan written: refused heights above")
		return 1
	case len(missing) != 0:
		fmt.Println("no plan written: heights missing from the cache and rpc")
		return 2
	}
	sum, err := writeBlockPositionsPlan(planOut, chainID, rows)
	if err != nil {
		fatal(err.Error())
	}
	fmt.Printf("plan %s: %d rows, sha256 %s\n", planOut, len(rows), sum)
	return 0
}

func runBlockPositionsFromPlan(planPath, chainID, want string, perPart int, check, apply bool) int {
	sum, planChain, parts, rows, err := readBlockPositionsPlan(planPath, perPart)
	if err != nil {
		fatal(err.Error())
	}
	fmt.Printf("plan sha256 %s, chain %s, %d rows, %d parts\n", sum, planChain, rows, len(parts))
	if planChain != chainID {
		fatal(fmt.Sprintf("the plan is for chain %s, not %s", planChain, chainID))
	}
	if apply && sum != want {
		fatal("the plan file's sha256 is not the one --sha names")
	}
	db, done := bpConnect("block-positions-load", check)
	defer done()
	chain := bpChain(db, chainID)
	total, failed := 0, 0
	start := time.Now()
	for _, p := range parts {
		var v bpPlanVerdict
		var n int
		if check {
			err = bpReadOnlyTx(db, func(tx *gorm.DB) error {
				v, err = checkBlockPositionsPlanPart(tx, chain, p)
				return err
			})
			if err == nil && v.failures() != 0 {
				failed++
			}
		} else {
			v, n, err = loadBlockPositionsPlanPart(db, chain, p, apply)
		}
		if err != nil {
			fatal(err.Error())
		}
		total += n
		fmt.Printf("part %d heights %d..%d: %d rows, %d already placed, %d written, refused moved %d differ %d unplanned %d occupied %d shared %d, %.1fs elapsed\n",
			p.N, p.First, p.Last, v.Rows, v.Placed, n, v.Moved, v.Differ, v.Unplanned, v.Occupied, v.Shared, time.Since(start).Seconds())
	}
	switch {
	case check && failed != 0:
		fmt.Printf("%d parts would be refused\n", failed)
		return 1
	case check:
		fmt.Println("check: every part passes")
	case apply:
		fmt.Printf("committed %d positions\n", total)
	default:
		fmt.Printf("dry run: %d positions would be written, every part rolled back\n", total)
	}
	return 0
}

// blockPositionsMode picks the mode from the flags given, or explains what
// is wrong with them.
func blockPositionsMode(fs *flag.FlagSet) string {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch {
	case set["plan-out"] && set["plan"]:
		return "--plan-out and --plan do not go together"
	case set["plan-out"] && (set["apply"] || set["sha"] || set["check"]):
		return "--plan-out writes nothing to the database; --apply, --sha and --check go with --plan"
	case set["plan-out"]:
		return "plan"
	case set["plan"] && (set["heights"] || set["cache"] || set["rpc"]):
		return "--plan loads only the plan file; --heights, --cache and --rpc go with --plan-out"
	case set["plan"] && set["check"] && set["apply"]:
		return "--check and --apply do not go together"
	case set["plan"] && set["apply"] != set["sha"]:
		return "--apply needs --sha, and --sha needs --apply"
	case set["plan"]:
		return "load"
	case set["sha"] || set["check"]:
		return "--sha and --check go with --plan"
	}
	return "legacy"
}
