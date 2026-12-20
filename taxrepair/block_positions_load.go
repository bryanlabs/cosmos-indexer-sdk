package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	dbpkg "github.com/DefiantLabs/cosmos-indexer/db"
	cmttypes "github.com/cometbft/cometbft/types"
	"gorm.io/gorm"
)

// block-positions-load fills tx_block_positions for blocks indexed before the
// indexer kept each transaction's index in its block. It reads each listed
// height's block from the archive block cache (the same files the backfill
// reads: <cache>/<height/10000>/<height>-block.raw.gz, the RPC /block
// response whole), takes every transaction's index in the block's list and
// its hash (the sha256 of its bytes), and writes the index for the stored
// transaction of that hash in that block. The list is taken only in the
// block's own order: the merkle root of the whole list, in the order given
// and before any repeat is dropped, must equal the header's data_hash, so a
// cached file whose transactions are reordered, missing or added is refused.
// The root is CometBFT's (types.Txs.Hash: an RFC 6962 tree whose leaves are
// the sha256 of each transaction). Two block versions are known: version 11
// (cosmoshub-4, Tendermint v0.34 at genesis and CometBFT since) gives an
// empty block the root of the empty tree, and version 10 (cosmoshub-1 to 3)
// builds the same root but leaves an empty block's data_hash empty, as cached
// blocks of cosmoshub-1, 2 and 4 show. So a missing data_hash is taken only
// for a version 10 block that lists no transactions; any other block without
// one, and a block of any other version, is refused, never placed. It never
// changes a position already stored: one that differs refuses the part, as
// two readings of the same block cannot disagree. A stored transaction the
// block does not list stays without a position, and the replay marks its
// order unconfirmed. A height missing from the cache is read from --rpc when
// one is given (at most --rpc-rate calls a second), otherwise listed and
// skipped for a rerun.
// Each part is one transaction; a dry run rolls every part back.

type blockPositions struct {
	height int64
	hashes []string
	index  []int
}

func readCachedBlockPositions(cache string, height int64) (blockPositions, error) {
	f, err := os.Open(filepath.Join(cache, strconv.FormatInt(height/10000, 10), fmt.Sprintf("%d-block.raw.gz", height)))
	if err != nil {
		return blockPositions{height: height}, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return blockPositions{height: height}, fmt.Errorf("block %d: %w", height, err)
	}
	return decodeBlockPositions(gz, height)
}

// fetchBlockPositions reads a height the cache lacks from an RPC node's
// /block, the same response the cache stores. The hashes still bind each
// index to a stored transaction, so a node can only add positions for
// transactions the index holds in that block.
func fetchBlockPositions(client *http.Client, rpc string, height int64) (blockPositions, error) {
	var last error
	for try := range 5 {
		if try > 0 {
			time.Sleep(time.Duration(try*try) * time.Second)
		}
		resp, err := client.Get(strings.TrimRight(rpc, "/") + "/block?height=" + strconv.FormatInt(height, 10))
		if err != nil {
			last = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			last = fmt.Errorf("block %d: rpc status %d", height, resp.StatusCode)
			continue
		}
		out, err := decodeBlockPositions(resp.Body, height)
		resp.Body.Close()
		if err == nil {
			return out, nil
		}
		last = err
	}
	return blockPositions{height: height}, last
}

func decodeBlockPositions(r io.Reader, height int64) (blockPositions, error) {
	out := blockPositions{height: height}
	var blk struct {
		Result struct {
			Block struct {
				Header struct {
					Version struct {
						Block string `json:"block"`
					} `json:"version"`
					Height   string `json:"height"`
					DataHash string `json:"data_hash"`
				} `json:"header"`
				Data struct {
					Txs []string `json:"txs"`
				} `json:"data"`
			} `json:"block"`
		} `json:"result"`
	}
	if err := json.NewDecoder(r).Decode(&blk); err != nil {
		return out, fmt.Errorf("block %d: %w", height, err)
	}
	if h := blk.Result.Block.Header.Height; h != strconv.FormatInt(height, 10) {
		return out, fmt.Errorf("block %d: response is for height %q", height, h)
	}
	version := blk.Result.Block.Header.Version.Block
	if version != "10" && version != "11" {
		return out, fmt.Errorf("block %d: block version %q is not one whose transaction root this loader knows; refused", height, version)
	}
	txs := make(cmttypes.Txs, len(blk.Result.Block.Data.Txs))
	for i, raw := range blk.Result.Block.Data.Txs {
		b, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return out, fmt.Errorf("block %d tx %d: %w", height, i, err)
		}
		txs[i] = b
	}
	header := strings.TrimSpace(blk.Result.Block.Header.DataHash)
	switch {
	case header == "" && version == "10" && len(txs) == 0:
		return out, nil
	case header == "":
		return out, fmt.Errorf("block %d: header has no data_hash, so the order of its %d transactions cannot be checked; refused", height, len(txs))
	}
	want, err := hex.DecodeString(header)
	if err != nil {
		return out, fmt.Errorf("block %d: data_hash %q: %w", height, header, err)
	}
	if got := txs.Hash(); !bytes.Equal(got, want) {
		return out, fmt.Errorf("block %d: the merkle root of its %d listed transactions is %X but the header's data_hash is %X: the list is out of order, incomplete or not this block's; refused", height, len(txs), got, want)
	}
	seen := map[string]bool{}
	for i, b := range txs {
		sum := sha256.Sum256(b)
		hash := strings.ToUpper(hex.EncodeToString(sum[:]))
		if seen[hash] {
			continue
		}
		seen[hash] = true
		out.hashes = append(out.hashes, hash)
		out.index = append(out.index, i)
	}
	return out, nil
}

func readHeights(path string) ([]int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []int64
	seen := map[int64]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		for _, field := range strings.Split(line, ",") {
			h, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
			if err != nil || h < 1 {
				return nil, fmt.Errorf("heights file: %q is not a height", field)
			}
			if !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

const bpInsertSQL = `WITH v AS MATERIALIZED (
  SELECT * FROM unnest(CAST(@heights AS bigint[]), CAST(@hashes AS text[]), CAST(@idx AS int[])) AS v(height, hash, block_index)),
t AS MATERIALIZED (
  SELECT t.id, v.block_index FROM v
    JOIN blocks b ON b.height = v.height AND b.chain_id = @chain
    JOIN txes t ON t.hash = v.hash AND t.block_id = b.id)
INSERT INTO tx_block_positions (tx_id, block_index)
SELECT id, block_index FROM t
ON CONFLICT (tx_id) DO NOTHING`

const bpCheckSQL = `WITH v AS MATERIALIZED (
  SELECT * FROM unnest(CAST(@heights AS bigint[]), CAST(@hashes AS text[]), CAST(@idx AS int[])) AS v(height, hash, block_index)),
blk AS MATERIALIZED (
  SELECT b.id, b.height FROM blocks b WHERE b.chain_id = @chain AND b.height IN (SELECT DISTINCT height FROM v)),
stored AS MATERIALIZED (
  SELECT t.id, t.hash, blk.height FROM blk CROSS JOIN LATERAL (SELECT t.id, t.hash FROM txes t WHERE t.block_id = blk.id OFFSET 0) t)
SELECT
  (SELECT count(*) FROM blk) AS blocks,
  (SELECT count(*) FROM stored) AS stored,
  (SELECT count(*) FROM stored s JOIN tx_block_positions p ON p.tx_id = s.id) AS placed,
  (SELECT count(*) FROM stored s JOIN v ON v.height = s.height AND v.hash = s.hash
     JOIN tx_block_positions p ON p.tx_id = s.id WHERE p.block_index <> v.block_index) AS differ,
  (SELECT count(*) FROM stored s WHERE NOT EXISTS (SELECT 1 FROM v WHERE v.height = s.height AND v.hash = s.hash)) AS unlisted`

type bpVerdict struct {
	Blocks   int
	Stored   int
	Placed   int
	Differ   int
	Unlisted int
}

func bpParams(chain uint, part []blockPositions) map[string]any {
	var heights, hashes, idx []string
	for _, b := range part {
		for i, h := range b.hashes {
			heights = append(heights, strconv.FormatInt(b.height, 10))
			hashes = append(hashes, h)
			idx = append(idx, strconv.Itoa(b.index[i]))
		}
	}
	arr := func(s []string) string { return "{" + strings.Join(s, ",") + "}" }
	return map[string]any{"chain": chain, "heights": arr(heights), "hashes": arr(hashes), "idx": arr(idx)}
}

func checkBlockPositions(tx *gorm.DB, chain uint, part []blockPositions) (v bpVerdict, err error) {
	err = tx.Raw(bpCheckSQL, bpParams(chain, part)).Scan(&v).Error
	return v, err
}

func loadBlockPositions(db *gorm.DB, chain uint, part []blockPositions, apply bool) (before, after bpVerdict, written int, err error) {
	errRollback := errors.New("dry run")
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout = '300s'; SET LOCAL lock_timeout = '10s'; SET LOCAL jit = off").Error; err != nil {
			return err
		}
		if before, err = checkBlockPositions(tx, chain, part); err != nil {
			return err
		}
		if before.Differ != 0 {
			return fmt.Errorf("%d stored positions differ from the block", before.Differ)
		}
		res := tx.Exec(bpInsertSQL, bpParams(chain, part))
		if res.Error != nil {
			return res.Error
		}
		written = int(res.RowsAffected)
		if after, err = checkBlockPositions(tx, chain, part); err != nil {
			return err
		}
		if after.Differ != 0 || after.Placed != before.Placed+written || after.Placed+after.Unlisted != after.Stored {
			return fmt.Errorf("post check: %+v after %d written onto %+v", after, written, before)
		}
		if !apply {
			return errRollback
		}
		return nil
	})
	if errors.Is(err, errRollback) {
		err = nil
	}
	return before, after, written, err
}

func runBlockPositionsLoad(args []string) int {
	fs := flag.NewFlagSet("block-positions-load", flag.ExitOnError)
	heightsPath := fs.String("heights", "", "file of heights, one per line or comma separated")
	cache := fs.String("cache", "", "archive block cache directory")
	chainID := fs.String("chain", "cosmoshub-4", "chain id of the blocks")
	perPart := fs.Int("part-blocks", 500, "blocks per part, each loaded in its own transaction")
	readers := fs.Int("readers", 8, "cache files read at once")
	missingOut := fs.String("missing-out", "", "file listing the heights neither the cache nor --rpc gave")
	rpc := fs.String("rpc", "", "RPC node for heights the cache lacks")
	rpcRate := fs.Float64("rpc-rate", 10, "RPC calls a second at most")
	apply := fs.Bool("apply", false, "commit each part (with --plan, also needs --sha)")
	planOut := fs.String("plan-out", "", "new plan file: read the blocks and the database read only, write nothing to it, and print the plan's sha256")
	planPath := fs.String("plan", "", "plan file written by --plan-out to load (a dry run unless --apply)")
	want := fs.String("sha", "", "sha256 of the plan file that --plan-out printed; --apply refuses any other file")
	check := fs.Bool("check", false, "with --plan, a read-only check of every part on a read-only connection")
	_ = fs.Parse(args)
	switch mode := blockPositionsMode(fs); mode {
	case "plan":
		if *heightsPath == "" || *cache == "" || *perPart < 1 || *perPart > 5000 || *readers < 1 || *readers > 64 || *rpcRate <= 0 {
			fatal("block-positions-load --plan-out needs --heights, --cache, 1 to 5000 --part-blocks, 1 to 64 --readers and a positive --rpc-rate")
		}
		return runBlockPositionsPlan(*heightsPath, *cache, *chainID, *planOut, *missingOut, *rpc, *perPart, *readers, *rpcRate)
	case "load":
		if *perPart < 1 || *perPart > 5000 {
			fatal("block-positions-load --plan needs 1 to 5000 --part-blocks")
		}
		return runBlockPositionsFromPlan(*planPath, *chainID, *want, *perPart, *check, *apply)
	case "legacy":
	default:
		fatal("block-positions-load: " + mode)
	}
	if *heightsPath == "" || *cache == "" || *perPart < 1 || *perPart > 5000 || *readers < 1 || *readers > 64 || *rpcRate <= 0 {
		fatal("block-positions-load needs --heights, --cache, 1 to 5000 --part-blocks, 1 to 64 --readers and a positive --rpc-rate")
	}
	client := &http.Client{Timeout: 60 * time.Second}
	pace := time.NewTicker(time.Duration(float64(time.Second) / *rpcRate))
	defer pace.Stop()
	fetched := 0
	heights, err := readHeights(*heightsPath)
	if err != nil {
		fatal(err.Error())
	}
	db, err := dbpkg.PostgresDbConnect(env("DB_HOST"), envDefault("DB_PORT", "5432"), env("DB_NAME"), env("DB_USER"), os.Getenv("DB_PASS"), "silent", "application_name=block-positions-load")
	if err != nil {
		fatal(err.Error())
	}
	sqlDB, err := db.DB()
	if err != nil {
		fatal(err.Error())
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	var chain uint
	if err := db.Raw("SELECT id FROM chains WHERE chain_id = ?", *chainID).Scan(&chain).Error; err != nil || chain == 0 {
		fatal(fmt.Sprintf("chain %s not found (%v)", *chainID, err))
	}
	fmt.Printf("%d heights, chain %s, %d per part, apply %v\n", len(heights), *chainID, *perPart, *apply)
	var missing []int64
	total, unlisted, placed := 0, 0, 0
	start := time.Now()
	for n, first := 0, 0; first < len(heights); n, first = n+1, first+*perPart {
		last := min(first+*perPart, len(heights))
		part := make([]blockPositions, last-first)
		errs := make([]error, last-first)
		var wg sync.WaitGroup
		next := make(chan int)
		for range *readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range next {
					part[i], errs[i] = readCachedBlockPositions(*cache, heights[first+i])
				}
			}()
		}
		for i := range part {
			next <- i
		}
		close(next)
		wg.Wait()
		kept := make([]blockPositions, 0, len(part))
		for i, b := range part {
			switch {
			case errs[i] == nil:
				kept = append(kept, b)
			case errors.Is(errs[i], os.ErrNotExist) && *rpc != "":
				<-pace.C
				got, err := fetchBlockPositions(client, *rpc, heights[first+i])
				if err != nil {
					fmt.Printf("height %d: not cached and rpc failed: %v\n", heights[first+i], err)
					missing = append(missing, heights[first+i])
					continue
				}
				fetched++
				kept = append(kept, got)
			case errors.Is(errs[i], os.ErrNotExist):
				missing = append(missing, heights[first+i])
			default:
				fatal(errs[i].Error())
			}
		}
		before, after, written, err := loadBlockPositions(db, chain, kept, *apply)
		if err != nil {
			fatal(fmt.Sprintf("part %d heights %d..%d: %v", n, heights[first], heights[last-1], err))
		}
		total += written
		unlisted += after.Unlisted
		placed += after.Placed
		fmt.Printf("part %d heights %d..%d: %d blocks read, %d indexed, %d stored txs, %d placed before, %d written, %d not in the block, %.1fs elapsed\n",
			n, heights[first], heights[last-1], len(kept), after.Blocks, after.Stored, before.Placed, written, after.Unlisted, time.Since(start).Seconds())
	}
	if *missingOut != "" {
		lines := make([]string, len(missing))
		for i, h := range missing {
			lines[i] = strconv.FormatInt(h, 10)
		}
		if err := os.WriteFile(*missingOut, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			fatal(err.Error())
		}
	}
	verb := "dry run, rolled back"
	if *apply {
		verb = "committed"
	}
	fmt.Printf("%s: %d positions written, %d stored txs placed, %d not in their block, %d heights read from rpc, %d heights missing\n", verb, total, placed, unlisted, fetched, len(missing))
	if len(missing) != 0 {
		return 2
	}
	return 0
}
