package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	cmttypes "github.com/cometbft/cometbft/types"
	"gorm.io/gorm"
)

func writeCachedBlock(t *testing.T, cache string, height int64, txs ...string) []string {
	t.Helper()
	dir := filepath.Join(cache, strconv.FormatInt(height/10000, 10))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var enc, hashes []string
	var list cmttypes.Txs
	for _, tx := range txs {
		list = append(list, cmttypes.Tx(tx))
		enc = append(enc, base64.StdEncoding.EncodeToString([]byte(tx)))
		sum := sha256.Sum256([]byte(tx))
		hashes = append(hashes, strings.ToUpper(hex.EncodeToString(sum[:])))
	}
	var body struct {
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
	body.Result.Block.Header.Version.Block = "11"
	body.Result.Block.Header.Height = strconv.FormatInt(height, 10)
	body.Result.Block.Header.DataHash = fmt.Sprintf("%X", list.Hash())
	body.Result.Block.Data.Txs = enc
	f, err := os.Create(filepath.Join(dir, strconv.FormatInt(height, 10)+"-block.raw.gz"))
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	if err := json.NewEncoder(gz).Encode(body); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return hashes
}

func positionsOf(t *testing.T, db *gorm.DB) map[uint]int {
	t.Helper()
	var rows []struct {
		TxID       uint
		BlockIndex int
	}
	if err := db.Raw("SELECT tx_id, block_index FROM tx_block_positions ORDER BY tx_id").Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[uint]int{}
	for _, r := range rows {
		out[r.TxID] = r.BlockIndex
	}
	return out
}

// The fill reads each block's transaction list from the cache and stores the
// index of every stored transaction of that block: a dry run writes nothing,
// an apply writes each once, a rerun writes nothing, a position the indexer
// already wrote is kept, one that disagrees refuses the part, a stored
// transaction the block does not list stays without a position, and the
// same hash stored in another block is not touched.
func TestBlockPositionsLoadIntegration(t *testing.T) {
	db := scratch(t)
	for _, q := range []string{
		"ALTER TABLE blocks ADD COLUMN chain_id bigint",
		"CREATE TABLE tx_block_positions (tx_id bigint PRIMARY KEY, block_index int NOT NULL)",
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	cache := t.TempDir()
	a := writeCachedBlock(t, cache, 120001, "first", "second", "third")
	b := writeCachedBlock(t, cache, 120002, "fourth", "fifth")
	for _, q := range []string{
		"INSERT INTO blocks VALUES (1, 120001, now(), 1), (2, 120002, now(), 1), (3, 120001, now(), 2)",
		"INSERT INTO txes VALUES (10, 1, '" + a[2] + "', 0), (11, 1, '" + a[0] + "', 5), (12, 1, 'NOTINBLOCK', 0), (13, 2, '" + b[1] + "', 0), (14, 2, '" + b[0] + "', 0), (15, 3, '" + a[1] + "', 0)",
		"INSERT INTO tx_block_positions VALUES (14, 0)",
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	var part []blockPositions
	for _, h := range []int64{120001, 120002} {
		p, err := readCachedBlockPositions(cache, h)
		if err != nil {
			t.Fatal(err)
		}
		part = append(part, p)
	}
	if _, err := readCachedBlockPositions(cache, 120003); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing height read as %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, _ := strconv.ParseInt(r.URL.Query().Get("height"), 10, 64)
		f, err := os.Open(filepath.Join(cache, strconv.FormatInt(h/10000, 10), strconv.FormatInt(h, 10)+"-block.raw.gz"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		gz, _ := gzip.NewReader(f)
		_, _ = io.Copy(w, gz)
	}))
	defer srv.Close()
	if got, err := fetchBlockPositions(srv.Client(), srv.URL, 120001); err != nil || len(got.hashes) != 3 || got.hashes[2] != a[2] || got.index[2] != 2 {
		t.Fatalf("rpc read %+v %v", got, err)
	}
	_, after, n, err := loadBlockPositions(db, 1, part, false)
	if err != nil || n != 3 || after.Unlisted != 1 || after.Stored != 5 {
		t.Fatalf("dry run: %+v %d %v", after, n, err)
	}
	if got := positionsOf(t, db); len(got) != 1 {
		t.Fatalf("dry run wrote %v", got)
	}
	if _, _, n, err = loadBlockPositions(db, 1, part, true); err != nil || n != 3 {
		t.Fatalf("apply: %d %v", n, err)
	}
	want := map[uint]int{10: 2, 11: 0, 13: 1, 14: 0}
	got := positionsOf(t, db)
	if len(got) != len(want) {
		t.Fatalf("positions %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("positions %v, want %v", got, want)
		}
	}
	if _, _, n, err = loadBlockPositions(db, 1, part, true); err != nil || n != 0 {
		t.Fatalf("rerun: %d %v", n, err)
	}
	if err := db.Exec("UPDATE tx_block_positions SET block_index = 7 WHERE tx_id = 13").Error; err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = loadBlockPositions(db, 1, part, true); err == nil || !strings.Contains(err.Error(), "differ") {
		t.Fatalf("a disagreeing position was not refused: %v", err)
	}
	path := filepath.Join(t.TempDir(), "heights")
	if err := os.WriteFile(path, []byte("120002\n120001,120002\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hs, err := readHeights(path); err != nil || len(hs) != 2 || hs[0] != 120001 {
		t.Fatalf("heights %v %v", hs, err)
	}
}

// blockJSON is an RPC /block response for height with the given block
// version, data_hash and transaction list.
func blockJSON(height int64, version, dataHash string, txs ...string) string {
	enc := make([]string, len(txs))
	for i, tx := range txs {
		enc[i] = `"` + base64.StdEncoding.EncodeToString([]byte(tx)) + `"`
	}
	return fmt.Sprintf(`{"result":{"block":{"header":{"version":{"block":"%s"},"height":"%d","data_hash":"%s"},"data":{"txs":[%s]}}}}`, version, height, dataHash, strings.Join(enc, ","))
}

// The fifth review of OPS-827: a cached block whose transactions are listed
// in another order than the block's has the right hashes and the wrong
// positions. The header's data_hash is the merkle root of the list in the
// block's order, so the reordered list is refused, as are a list missing or
// repeating a transaction and a header without a data_hash. The block's own
// list, repeats included, is taken. Version 10 blocks build the same root
// and leave an empty block's data_hash empty, which is taken for an empty
// list only; a block of a version the loader does not know is refused.
func TestBlockPositionsRefuseOrderTheHeaderDoesNotHave(t *testing.T) {
	root := fmt.Sprintf("%X", cmttypes.Txs{cmttypes.Tx("A"), cmttypes.Tx("B")}.Hash())
	empty := fmt.Sprintf("%X", cmttypes.Txs{}.Hash())
	for name, body := range map[string]string{
		"reordered":              blockJSON(10, "11", root, "B", "A"),
		"missing":                blockJSON(10, "11", root, "A"),
		"added":                  blockJSON(10, "11", root, "A", "B", "C"),
		"no data hash":           blockJSON(10, "11", "", "A", "B"),
		"bad hex":                blockJSON(10, "11", "XYZ", "A", "B"),
		"empty, no data hash":    blockJSON(10, "11", ""),
		"v10, no data hash":      blockJSON(10, "10", "", "A"),
		"v10 reordered":          blockJSON(10, "10", root, "B", "A"),
		"unknown version":        blockJSON(10, "9", root, "A", "B"),
		"no version":             blockJSON(10, "", root, "A", "B"),
		"unknown version, empty": blockJSON(10, "12", ""),
	} {
		if p, err := decodeBlockPositions(strings.NewReader(body), 10); err == nil {
			t.Fatalf("%s: accepted %+v", name, p)
		}
	}
	b := sha256.Sum256([]byte("B"))
	for _, version := range []string{"10", "11"} {
		p, err := decodeBlockPositions(strings.NewReader(blockJSON(10, version, strings.ToLower(root), "A", "B")), 10)
		if err != nil || len(p.hashes) != 2 || p.hashes[1] != strings.ToUpper(hex.EncodeToString(b[:])) || p.index[1] != 1 {
			t.Fatalf("version %s, the block's own order: %+v %v", version, p, err)
		}
	}
	repeat := fmt.Sprintf("%X", cmttypes.Txs{cmttypes.Tx("A"), cmttypes.Tx("A"), cmttypes.Tx("B")}.Hash())
	if p, err := decodeBlockPositions(strings.NewReader(blockJSON(10, "11", repeat, "A", "A", "B")), 10); err != nil || len(p.hashes) != 2 || p.index[1] != 2 {
		t.Fatalf("a repeated transaction counts in the root and keeps its first place: %+v %v", p, err)
	}
	if _, err := decodeBlockPositions(strings.NewReader(blockJSON(10, "11", repeat, "A", "B")), 10); err == nil {
		t.Fatal("a list with its repeat dropped was accepted")
	}
	for _, body := range []string{blockJSON(10, "11", empty), blockJSON(10, "10", "")} {
		if p, err := decodeBlockPositions(strings.NewReader(body), 10); err != nil || len(p.hashes) != 0 {
			t.Fatalf("an empty block: %+v %v", p, err)
		}
	}
}
