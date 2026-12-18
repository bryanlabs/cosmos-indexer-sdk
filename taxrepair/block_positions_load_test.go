package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func writeCachedBlock(t *testing.T, cache string, height int64, txs ...string) []string {
	t.Helper()
	dir := filepath.Join(cache, strconv.FormatInt(height/10000, 10))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var enc, hashes []string
	for _, tx := range txs {
		enc = append(enc, base64.StdEncoding.EncodeToString([]byte(tx)))
		sum := sha256.Sum256([]byte(tx))
		hashes = append(hashes, strings.ToUpper(hex.EncodeToString(sum[:])))
	}
	var body struct {
		Result struct {
			Block struct {
				Header struct {
					Height string `json:"height"`
				} `json:"header"`
				Data struct {
					Txs []string `json:"txs"`
				} `json:"data"`
			} `json:"block"`
		} `json:"result"`
	}
	body.Result.Block.Header.Height = strconv.FormatInt(height, 10)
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
