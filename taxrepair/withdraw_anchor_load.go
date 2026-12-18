package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	dbpkg "github.com/DefiantLabs/cosmos-indexer/db"
	"gorm.io/gorm"
)

// withdraw-anchor-load writes, on withdraw-address moves already stored, the
// reward row each one follows (tax.MoveRewardSub), from the anchors-out plan
// of withdraw-address-plan. It changes only the detail of those move rows.
// Each part is one transaction that takes the same locks as
// withdraw-address-load, and is checked inside Postgres first: the message
// still holds exactly the rows it was planned against (count and
// fingerprint, which covers every row's detail), each planned row is a
// stored move with the same accounts, amount and denom whose detail is the
// planned one without the anchor, and the anchor names an earlier stored
// reward row of the move's delegator. A message whose planned rows already
// carry the planned detail is skipped, so a rerun writes nothing.

var waAnchorCheckSQL = `WITH p AS MATERIALIZED (SELECT * FROM ` + waPlanRecords + `),
w AS MATERIALIZED (
  SELECT message_id, count(*) AS n, min(stored_rows) AS stored_rows, max(stored_rows) AS stored_rows2,
         min(stored_finger) AS finger, max(stored_finger) AS finger2
    FROM p GROUP BY message_id),
cur AS MATERIALIZED (
  SELECT p.message_id, p.sub_index, p.detail AS planned, te.detail, te.category, te.reward_trigger, te.from_addr, te.to_addr, te.amount, te.denom,
         p.from_addr AS p_from, p.to_addr AS p_to, p.amount AS p_amount, p.denom AS p_denom
    FROM p LEFT JOIN LATERAL (
      SELECT * FROM taxable_events t WHERE t.message_id = p.message_id AND t.sub_index = p.sub_index OFFSET 0) te ON true),
done AS MATERIALIZED (
  SELECT message_id FROM cur GROUP BY message_id HAVING bool_and(detail IS NOT DISTINCT FROM planned)),
now AS MATERIALIZED (
  SELECT w.message_id, s.*
    FROM w CROSS JOIN LATERAL (
      SELECT count(*) AS n_now, coalesce(` + waFingerSQL + `, '') AS finger_now
        FROM (SELECT * FROM taxable_events t WHERE t.message_id = w.message_id OFFSET 0) te) s
   WHERE w.message_id NOT IN (SELECT message_id FROM done))
SELECT (SELECT count(*) FROM w) AS messages, (SELECT count(*) FROM p) AS rows,
  (SELECT count(*) FROM p
    WHERE class IS DISTINCT FROM 'already_anchor' OR category IS DISTINCT FROM 'transfer' OR reward_trigger IS DISTINCT FROM 'withdraw_address'
       OR detail !~ '^\{"protocol":"distribution","reward_sub":"(0|[1-9][0-9]{0,8})","reward_trigger":"[a-z_]+"\}$'
       OR substring(detail FROM '"reward_sub":"([0-9]+)"')::bigint >= sub_index OR message_id = @private) AS shape,
  (SELECT count(*) FROM w WHERE stored_rows <> stored_rows2 OR finger <> finger2) AS numbering,
  (SELECT count(*) FROM done) AS moved,
  (SELECT count(*) FROM now n JOIN w USING (message_id) WHERE n.n_now <> w.stored_rows OR n.finger_now <> w.finger) AS state,
  (SELECT count(*) FROM cur WHERE message_id NOT IN (SELECT message_id FROM done)
     AND (category IS DISTINCT FROM 'transfer' OR reward_trigger IS DISTINCT FROM 'withdraw_address'
       OR (from_addr, to_addr, amount, denom) IS DISTINCT FROM (p_from, p_to, p_amount, p_denom)
       OR detail IS DISTINCT FROM regexp_replace(planned, '"reward_sub":"[0-9]+",', ''))) AS booked,
  (SELECT count(*) FROM cur c CROSS JOIN LATERAL (
      SELECT count(*) AS ok FROM taxable_events te
       WHERE te.message_id = c.message_id AND te.sub_index = substring(c.planned FROM '"reward_sub":"([0-9]{1,9})"')::bigint
         AND te.category = 'reward' AND te.to_addr = c.p_from OFFSET 0) a
    WHERE a.ok = 0) AS anchor,
  (SELECT coalesce(string_agg(message_id::text, ',' ORDER BY message_id), '') FROM done) AS moved_ids`

const waAnchorUpdateSQL = `UPDATE taxable_events t SET detail = p.detail
  FROM ` + waPlanRecords + `
 WHERE t.message_id = p.message_id AND t.sub_index = p.sub_index AND t.reward_trigger = 'withdraw_address'
   AND t.detail = regexp_replace(p.detail, '"reward_sub":"[0-9]+",', '')`

const waAnchorPostSQL = `SELECT count(*) FROM ` + waPlanRecords + ` CROSS JOIN LATERAL (
  SELECT t.detail FROM taxable_events t WHERE t.message_id = p.message_id AND t.sub_index = p.sub_index OFFSET 0) te
 WHERE te.detail = p.detail`

func checkWaAnchorPart(tx *gorm.DB, p waLoadPart) (waVerdict, error) {
	planJSON, err := json.Marshal(p.Rows)
	if err != nil {
		return waVerdict{}, err
	}
	var v waVerdict
	err = tx.Raw(waAnchorCheckSQL, map[string]any{waPlanParam: string(planJSON), "private": privateProfileMessageID}).Scan(&v).Error
	return v, err
}

func loadWaAnchorPart(db *gorm.DB, p waLoadPart, apply bool) (v waVerdict, updated int, err error) {
	errRollback := errors.New("dry run")
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout = '900s'; SET LOCAL lock_timeout = '10s'; SET LOCAL TimeZone = 'UTC'; SET LOCAL jit = off").Error; err != nil {
			return err
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", waLoadLockKey).Error; err != nil {
			return err
		}
		msgIDs := waMessageIDs(p.Rows)
		var locked []uint
		if err := tx.Raw("SELECT id FROM messages WHERE id IN ? ORDER BY id FOR UPDATE", msgIDs).Scan(&locked).Error; err != nil {
			return err
		}
		if len(locked) != len(msgIDs) {
			return fmt.Errorf("part %d: %d of %d planned messages exist", p.N, len(locked), len(msgIDs))
		}
		var n int
		if err := tx.Raw(`SELECT count(*) FROM unnest(?::bigint[]) u(id)
 CROSS JOIN LATERAL (SELECT t.id FROM taxable_events t WHERE t.message_id = u.id OFFSET 0 FOR UPDATE) l`, idArray(msgIDs)).Scan(&n).Error; err != nil {
			return err
		}
		if v, err = checkWaAnchorPart(tx, p); err != nil {
			return err
		}
		if v.failures() != 0 {
			return fmt.Errorf("part %d refused: %+v", p.N, v)
		}
		todo := waWithoutMoved(p.Rows, v.MovedIDs)
		if len(todo) != 0 {
			planJSON, err := json.Marshal(todo)
			if err != nil {
				return err
			}
			res := tx.Exec(waAnchorUpdateSQL, map[string]any{waPlanParam: string(planJSON)})
			if res.Error != nil {
				return res.Error
			}
			updated = int(res.RowsAffected)
			var equal int
			if err := tx.Raw(waAnchorPostSQL, map[string]any{waPlanParam: string(planJSON)}).Scan(&equal).Error; err != nil {
				return err
			}
			if updated != len(todo) || equal != len(todo) {
				return fmt.Errorf("part %d post check: updated %d of %d, %d read back equal", p.N, updated, len(todo), equal)
			}
		}
		if !apply {
			return errRollback
		}
		return nil
	})
	if errors.Is(err, errRollback) {
		err = nil
	}
	return v, updated, err
}

func runWithdrawAnchorLoad(args []string) int {
	fs := flag.NewFlagSet("withdraw-anchor-load", flag.ExitOnError)
	planPath := fs.String("plan", "", "anchors-out plan file written by withdraw-address-plan")
	perPart := fs.Int("part-messages", 2000, "messages per part, each loaded in its own transaction")
	check := fs.Bool("check", false, "read-only check of every part on a read-only connection; nothing is locked or written")
	apply := fs.Bool("apply", false, "commit each part (requires --sha)")
	want := fs.String("sha", "", "sha256 of the plan file the dry run reported; apply refuses any other file")
	_ = fs.Parse(args)
	if *planPath == "" || *perPart < 1 || *perPart > 20000 || (*apply && (*check || *want == "")) {
		fatal("withdraw-anchor-load needs --plan, 1 to 20000 --part-messages, and --apply only with --sha and without --check")
	}
	sum, parts, err := readWithdrawAddressPlan(*planPath, *perPart)
	if err != nil {
		fatal(err.Error())
	}
	fmt.Printf("plan sha256 %s, %d parts\n", sum, len(parts))
	if *apply && sum != *want {
		fatal("the plan file's sha256 is not the one --sha names")
	}
	params := []string{"application_name=withdraw-anchor-load"}
	if *check {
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
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	total, failed := 0, 0
	for _, p := range parts {
		start := time.Now()
		var v waVerdict
		var n int
		if *check {
			err = db.Transaction(func(tx *gorm.DB) error {
				var ro string
				if err := tx.Raw("SHOW transaction_read_only").Scan(&ro).Error; err != nil || ro != "on" {
					return fmt.Errorf("check transaction is not read only (%q, %v)", ro, err)
				}
				if err := tx.Exec("SET LOCAL statement_timeout = '900s'; SET LOCAL TimeZone = 'UTC'; SET LOCAL jit = off").Error; err != nil {
					return err
				}
				v, err = checkWaAnchorPart(tx, p)
				return err
			})
			if err == nil && v.failures() != 0 {
				failed++
			}
		} else {
			v, n, err = loadWaAnchorPart(db, p, *apply)
		}
		if err != nil {
			fatal(err.Error())
		}
		total += n
		fmt.Printf("part %d messages %d..%d sha256 %s: %d messages, %d rows, %d already anchored, %d updated, refused shape %d numbering %d state %d move %d anchor %d, %.1fs\n",
			p.N, p.First, p.Last, p.Sum, v.Messages, v.Rows, v.Moved, n, v.Shape, v.Numbering, v.State, v.Booked, v.Anchor, time.Since(start).Seconds())
	}
	switch {
	case *check && failed != 0:
		fmt.Printf("%d parts would be refused\n", failed)
		return 1
	case *check:
	case *apply:
		fmt.Printf("committed %d rows\n", total)
	default:
		fmt.Printf("dry run: %d rows would be updated, every part rolled back\n", total)
	}
	return 0
}
