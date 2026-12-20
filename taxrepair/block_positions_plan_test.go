package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func bpExec(t *testing.T, db *gorm.DB, qs ...string) {
	t.Helper()
	for _, q := range qs {
		if err := db.Exec(q).Error; err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func bpPlanFor(t *testing.T, db *gorm.DB, cache string, heights ...int64) ([]bpPlanRow, map[int64]string, bpPlanStats) {
	t.Helper()
	blocks := map[int64]blockPositions{}
	for _, h := range heights {
		b, err := readCachedBlockPositions(cache, h)
		if err != nil {
			t.Fatal(err)
		}
		blocks[h] = b
	}
	var stored []bpStoredRow
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		stored, err = readStoredBlocks(tx, 1, heights)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return planBlockPositions(stored, blocks, heights)
}

// The plan reads each block and what is stored for it and lists one row
// for each stored transaction without a position. A height is refused when
// it has no stored block, when a stored transaction is not in the block's
// list, or when a stored position differs from the block; a refused height
// adds no rows. Transactions the block lists but the index does not hold
// are counted, not refused. The file is written once and never overwritten,
// and reads back as the same rows with the same sha256. Loading it is a dry
// run until --apply, writes each planned row once, and a rerun writes
// nothing. A part is refused when a block gained an unplanned transaction
// without a position, when a stored position now differs from the plan, and
// when a planned transaction is no longer the planned one.
func TestBlockPositionsPlanAndLoad(t *testing.T) {
	db := scratch(t)
	bpExec(t, db,
		"ALTER TABLE blocks ADD COLUMN chain_id bigint",
		"CREATE TABLE tx_block_positions (tx_id bigint PRIMARY KEY, block_index int NOT NULL)")
	cache := t.TempDir()
	a := writeCachedBlock(t, cache, 120001, "first", "second", "third")
	b := writeCachedBlock(t, cache, 120002, "fourth", "fifth")
	writeCachedBlock(t, cache, 120003)
	c := writeCachedBlock(t, cache, 120004, "sixth")
	d := writeCachedBlock(t, cache, 120005, "seventh", "eighth")
	writeCachedBlock(t, cache, 120006, "ninth")
	bpExec(t, db,
		"INSERT INTO blocks VALUES (1, 120001, now(), 1), (2, 120002, now(), 1), (3, 120003, now(), 1), (4, 120004, now(), 1), (5, 120005, now(), 1), (6, 120006, now(), 2)",
		"INSERT INTO txes VALUES (10, 1, '"+a[2]+"', 0), (11, 1, '"+a[0]+"', 5), (13, 2, '"+b[1]+"', 0), (14, 2, '"+b[0]+"', 0)",
		"INSERT INTO txes VALUES (20, 4, '"+c[0]+"', 0), (21, 4, 'NOTINBLOCK', 0), (30, 5, '"+d[0]+"', 0), (31, 5, '"+d[1]+"', 0)",
		"INSERT INTO tx_block_positions VALUES (14, 0), (31, 0)")

	rows, refused, st := bpPlanFor(t, db, cache, 120001, 120002, 120003, 120004, 120005, 120006)
	if len(refused) != 3 || !strings.Contains(refused[120004], "not in the block") || !strings.Contains(refused[120005], "has position 0") || !strings.Contains(refused[120006], "0 stored blocks") {
		t.Fatalf("refused %v", refused)
	}
	want := []bpPlanRow{{120001, 11, a[0], 0}, {120001, 10, a[2], 2}, {120002, 13, b[1], 1}}
	if len(rows) != len(want) || st.Blocks != 3 || st.Stored != 4 || st.Placed != 1 || st.ToWrite != 3 || st.NotStored != 1 {
		t.Fatalf("rows %+v stats %+v", rows, st)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Fatalf("rows %+v, want %+v", rows, want)
		}
	}

	path := filepath.Join(t.TempDir(), "plan.tsv")
	sum, err := writeBlockPositionsPlan(path, "cosmoshub-4", rows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeBlockPositionsPlan(path, "cosmoshub-4", nil); err == nil {
		t.Fatal("an existing plan file was overwritten")
	}
	raw, _ := os.ReadFile(path)
	if h := sha256.Sum256(raw); hex.EncodeToString(h[:]) != sum {
		t.Fatal("printed sha256 is not the file's")
	}
	got, chainID, parts, n, err := readBlockPositionsPlan(path, 1)
	if err != nil || got != sum || chainID != "cosmoshub-4" || n != 3 || len(parts) != 2 || len(parts[0].Rows) != 2 || parts[1].First != 120002 {
		t.Fatalf("read back %s %s %+v %d %v", got, chainID, parts, n, err)
	}
	_, _, whole, _, _ := readBlockPositionsPlan(path, 500)
	if len(whole) != 1 {
		t.Fatalf("parts %+v", whole)
	}

	if _, n, err := loadBlockPositionsPlanPart(db, 1, whole[0], false); err != nil || n != 3 {
		t.Fatalf("dry run: %d %v", n, err)
	}
	if got := positionsOf(t, db); len(got) != 2 {
		t.Fatalf("dry run wrote %v", got)
	}

	bpExec(t, db, "INSERT INTO txes VALUES (12, 1, '"+a[1]+"', 0)")
	if v, _, err := loadBlockPositionsPlanPart(db, 1, whole[0], true); err == nil || v.Unplanned != 1 {
		t.Fatalf("a block with an unplanned tx was not refused: %+v %v", v, err)
	}
	bpExec(t, db, "DELETE FROM txes WHERE id = 12")

	bpExec(t, db, "INSERT INTO tx_block_positions VALUES (13, 7)")
	if v, _, err := loadBlockPositionsPlanPart(db, 1, whole[0], true); err == nil || v.Differ != 1 {
		t.Fatalf("a disagreeing position was not refused: %+v %v", v, err)
	}
	bpExec(t, db, "DELETE FROM tx_block_positions WHERE tx_id = 13")

	bpExec(t, db, "UPDATE txes SET block_id = 2 WHERE id = 11")
	if v, _, err := loadBlockPositionsPlanPart(db, 1, whole[0], true); err == nil || v.Moved != 1 {
		t.Fatalf("a moved tx was not refused: %+v %v", v, err)
	}
	bpExec(t, db, "UPDATE txes SET block_id = 1 WHERE id = 11")

	bpExec(t, db, "UPDATE tx_block_positions SET block_index = 1 WHERE tx_id = 14")
	if v, _, err := loadBlockPositionsPlanPart(db, 1, whole[0], true); err == nil || v.Occupied != 1 {
		t.Fatalf("a planned index another tx holds was not refused: %+v %v", v, err)
	}
	bpExec(t, db, "UPDATE tx_block_positions SET block_index = 0 WHERE tx_id = 14")

	bpExec(t, db, "INSERT INTO txes VALUES (15, 2, 'EXTRA', 0)", "INSERT INTO tx_block_positions VALUES (15, 0)")
	if v, _, err := loadBlockPositionsPlanPart(db, 1, whole[0], true); err == nil || v.Shared != 1 {
		t.Fatalf("two txs at one index were not refused: %+v %v", v, err)
	}
	bpExec(t, db, "DELETE FROM tx_block_positions WHERE tx_id = 15", "DELETE FROM txes WHERE id = 15")

	bpExec(t, db,
		`CREATE FUNCTION bp_steal() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE tx_block_positions SET block_index = 1 WHERE tx_id = 14; RETURN NULL; END $$`,
		"CREATE TRIGGER bp_steal AFTER INSERT ON tx_block_positions FOR EACH STATEMENT EXECUTE FUNCTION bp_steal()")
	if _, _, err := loadBlockPositionsPlanPart(db, 1, whole[0], true); err == nil || !strings.Contains(err.Error(), "post check") || !strings.Contains(err.Error(), "Occupied:1") {
		t.Fatalf("an index taken during the insert was not refused: %v", err)
	}
	bpExec(t, db, "DROP TRIGGER bp_steal ON tx_block_positions")
	if got := positionsOf(t, db); len(got) != 2 || got[14] != 0 {
		t.Fatalf("refused parts wrote %v", got)
	}

	bpExec(t, db,
		"CREATE TABLE bp_statements (n int)",
		`CREATE FUNCTION bp_count() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO bp_statements VALUES (1); RETURN NULL; END $$`,
		"CREATE TRIGGER bp_count AFTER INSERT ON tx_block_positions FOR EACH STATEMENT EXECUTE FUNCTION bp_count()")
	statements := func() (n int) {
		t.Helper()
		if err := db.Raw("SELECT count(*) FROM bp_statements").Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}

	bpExec(t, db, "INSERT INTO tx_block_positions VALUES (10, 2)")
	if v, n, err := loadBlockPositionsPlanPart(db, 1, whole[0], true); err != nil || n != 2 || v.Placed != 1 {
		t.Fatalf("apply: %+v %d %v", v, n, err)
	}
	wantPos := map[uint]int{10: 2, 11: 0, 13: 1, 14: 0, 31: 0}
	pos := positionsOf(t, db)
	if len(pos) != len(wantPos) {
		t.Fatalf("positions %v, want %v", pos, wantPos)
	}
	for k, v := range wantPos {
		if pos[k] != v {
			t.Fatalf("positions %v, want %v", pos, wantPos)
		}
	}
	if n := statements(); n != 2 {
		t.Fatalf("%d insert statements after the apply, want 2 (the test's own and the apply)", n)
	}
	if v, n, err := loadBlockPositionsPlanPart(db, 1, whole[0], true); err != nil || n != 0 || v.Placed != 3 {
		t.Fatalf("rerun: %+v %d %v", v, n, err)
	}
	if n := statements(); n != 2 {
		t.Fatalf("the rerun ran an insert statement (%d), firing statement triggers", n)
	}
	var v bpPlanVerdict
	if err := db.Transaction(func(tx *gorm.DB) error {
		v, err = checkBlockPositionsPlanPart(tx, 1, whole[0])
		return err
	}); err != nil || v.failures() != 0 || v.Placed != 3 {
		t.Fatalf("check after apply: %+v %v", v, err)
	}
	if rows, refused, _ := bpPlanFor(t, db, cache, 120001, 120002, 120003); len(rows) != 0 || len(refused) != 0 {
		t.Fatalf("a replan after the apply: %+v %v", rows, refused)
	}
}

// A plan file is read only when it is well formed: the header, four fields
// per row, an uppercase 64 character hash, heights in order, and no
// transaction or block index twice.
func TestBlockPositionsPlanFileRefusals(t *testing.T) {
	h := strings.Repeat("AB", 32)
	g := strings.Repeat("CD", 32)
	for name, body := range map[string]string{
		"no header":      "5\t1\t" + h + "\t0\n",
		"short row":      bpPlanHeader + "cosmoshub-4\n5\t1\t" + h + "\n",
		"lowercase hash": bpPlanHeader + "cosmoshub-4\n5\t1\t" + strings.ToLower(h) + "\t0\n",
		"negative index": bpPlanHeader + "cosmoshub-4\n5\t1\t" + h + "\t-1\n",
		"out of order":   bpPlanHeader + "cosmoshub-4\n6\t1\t" + h + "\t0\n5\t2\t" + g + "\t0\n",
		"repeated tx":    bpPlanHeader + "cosmoshub-4\n5\t1\t" + h + "\t0\n5\t1\t" + g + "\t1\n",
		"repeated index": bpPlanHeader + "cosmoshub-4\n5\t1\t" + h + "\t0\n5\t2\t" + g + "\t0\n",
		"tx id zero":     bpPlanHeader + "cosmoshub-4\n5\t0\t" + h + "\t0\n",
		"empty file":     "",
	} {
		path := filepath.Join(t.TempDir(), "plan")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, err := readBlockPositionsPlan(path, 10); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	path := filepath.Join(t.TempDir(), "plan")
	if err := os.WriteFile(path, []byte(bpPlanHeader+"cosmoshub-4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, parts, n, err := readBlockPositionsPlan(path, 10); err != nil || n != 0 || len(parts) != 0 {
		t.Fatalf("an empty plan: %+v %d %v", parts, n, err)
	}
}

// The flags pick one mode: --plan-out alone plans, --plan loads (a dry run,
// --check, or --apply with --sha), and neither is the original direct load.
// Mixing them is refused.
func TestBlockPositionsModes(t *testing.T) {
	for args, want := range map[string]string{
		"--heights h --cache c":                      "legacy",
		"--heights h --cache c --apply":              "legacy",
		"--heights h --cache c --plan-out p":         "plan",
		"--heights h --cache c --rpc r --plan-out p": "plan",
		"--plan p":                                   "load",
		"--plan p --check":                           "load",
		"--plan p --apply --sha s":                   "load",
		"--plan p --apply":                           "--apply needs --sha, and --sha needs --apply",
		"--plan p --sha s":                           "--apply needs --sha, and --sha needs --apply",
		"--plan p --check --apply --sha s":           "--check and --apply do not go together",
		"--plan p --heights h":                       "--plan loads only the plan file; --heights, --cache and --rpc go with --plan-out",
		"--plan-out p --plan q":                      "--plan-out and --plan do not go together",
		"--heights h --cache c --plan-out p --apply": "--plan-out writes nothing to the database; --apply, --sha and --check go with --plan",
		"--heights h --cache c --check":              "--sha and --check go with --plan",
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		for _, s := range []string{"heights", "cache", "rpc", "plan-out", "plan", "sha"} {
			fs.String(s, "", "")
		}
		fs.Bool("apply", false, "")
		fs.Bool("check", false, "")
		if err := fs.Parse(strings.Fields(args)); err != nil {
			t.Fatal(err)
		}
		if got := blockPositionsMode(fs); got != want {
			t.Fatalf("%s: %q, want %q", args, got, want)
		}
	}
}

// A stored hash in lowercase is the same transaction: the plan places it
// with the uppercase hash and the load does not call it moved.
func TestBlockPositionsLowercaseHash(t *testing.T) {
	db := scratch(t)
	bpExec(t, db,
		"ALTER TABLE blocks ADD COLUMN chain_id bigint",
		"CREATE TABLE tx_block_positions (tx_id bigint PRIMARY KEY, block_index int NOT NULL)")
	cache := t.TempDir()
	a := writeCachedBlock(t, cache, 130001, "first", "second")
	bpExec(t, db,
		"INSERT INTO blocks VALUES (1, 130001, now(), 1)",
		"INSERT INTO txes VALUES (10, 1, '"+strings.ToLower(a[1])+"', 0), (11, 1, '"+a[0]+"', 0)")
	rows, refused, _ := bpPlanFor(t, db, cache, 130001)
	if len(refused) != 0 || len(rows) != 2 || rows[1] != (bpPlanRow{130001, 10, a[1], 1}) {
		t.Fatalf("rows %+v refused %v", rows, refused)
	}
	part := bpPlanPart{N: 1, First: 130001, Last: 130001, Rows: rows}
	if v, n, err := loadBlockPositionsPlanPart(db, 1, part, true); err != nil || n != 2 || v.Moved != 0 {
		t.Fatalf("apply: %+v %d %v", v, n, err)
	}
	if pos := positionsOf(t, db); pos[10] != 1 || pos[11] != 0 {
		t.Fatalf("positions %v", pos)
	}
}

// While a part's transaction is open, its blocks cannot be deleted, its
// transactions cannot be moved or deleted and their stored positions cannot
// change, but a writer adding a new block, transaction and position (the
// live indexer) is not held.
func TestBlockPositionsPartLocks(t *testing.T) {
	db := scratch(t)
	bpExec(t, db,
		"ALTER TABLE blocks ADD COLUMN chain_id bigint",
		"CREATE UNIQUE INDEX chainheight ON blocks (height, chain_id)",
		"CREATE TABLE tx_block_positions (tx_id bigint PRIMARY KEY, block_index int NOT NULL)",
		"INSERT INTO blocks VALUES (1, 140001, now(), 1), (2, 140002, now(), 1)",
		"INSERT INTO txes VALUES (10, 1, 'A', 0), (11, 1, 'B', 0), (20, 2, 'C', 0)",
		"INSERT INTO tx_block_positions VALUES (11, 1)")
	part := bpPlanPart{N: 1, First: 140001, Last: 140001, Rows: []bpPlanRow{{140001, 10, "A", 0}}}
	holder := db.Begin()
	defer holder.Rollback()
	if err := lockBlockPositionsPlanPart(holder, 1, part); err != nil {
		t.Fatal(err)
	}
	try := func(q string) error {
		return db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL lock_timeout = '300ms'").Error; err != nil {
				return err
			}
			return tx.Exec(q).Error
		})
	}
	for _, q := range []string{
		"UPDATE txes SET block_id = 2 WHERE id = 10",
		"UPDATE txes SET block_id = 2 WHERE id = 11",
		"DELETE FROM txes WHERE id = 11",
		"UPDATE tx_block_positions SET block_index = 0 WHERE tx_id = 11",
		"UPDATE blocks SET height = 140009 WHERE id = 1",
		"DELETE FROM blocks WHERE id = 1",
	} {
		if err := try(q); err == nil || !strings.Contains(err.Error(), "lock timeout") {
			t.Fatalf("%s while the part is locked: %v", q, err)
		}
	}
	for _, q := range []string{
		"INSERT INTO blocks VALUES (3, 140003, now(), 1)",
		"INSERT INTO txes VALUES (30, 3, 'D', 0)",
		"INSERT INTO tx_block_positions VALUES (30, 0)",
		"UPDATE txes SET code = 1 WHERE id = 20",
		"UPDATE blocks SET time_stamp = now() WHERE id = 1",
	} {
		if err := try(q); err != nil {
			t.Fatalf("%s while the part is locked: %v", q, err)
		}
	}
}
