package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Stored moves written before the parser named their reward row get the
// anchor from the planner's anchors-out rows: a dry run writes nothing, the
// apply changes only the moves' detail, a rerun writes nothing, and a
// message whose rows changed since the plan is refused.
func TestWithdrawAnchorLoadIntegration(t *testing.T) {
	db := waLoadScratch(t)
	stamp := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []uint{20, 21} {
		seedWaMessage(t, db, id, waLoadWithdraw)
		hash := "HASH" + string(rune('A'+id%26))
		if err := db.Exec(`INSERT INTO taxable_events(message_id,sub_index,category,amount,denom,asset,from_addr,to_addr,block_height,timestamp,tx_hash,validator_address,reward_trigger,detail)
 VALUES(?,1,'transfer','627','uatom','',?,?,?,?,?,'','withdraw_address','{"protocol":"distribution","reward_trigger":"claim"}')`,
			id, waLoadDelegator, waLoadWithdraw, 24000000+id, stamp, hash).Error; err != nil {
			t.Fatal(err)
		}
	}
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	plans, counts, err := planWithdrawAddressBatch(db, codec, []uint{20, 21}, nil)
	if err != nil || counts[waAlreadyAnchor] != 2 || len(plans) != 2 {
		t.Fatalf("plan classes %v rows %d %v", counts, len(plans), err)
	}
	var b strings.Builder
	for _, p := range plans {
		if p.Class != waAlreadyAnchor || p.SubIndex != 1 || p.Detail != `{"protocol":"distribution","reward_sub":"0","reward_trigger":"claim"}` {
			t.Fatalf("planned %+v", p)
		}
		b.WriteString(waPlanLine(p))
	}
	path := filepath.Join(t.TempDir(), "anchors.tsv")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	_, parts, err := readWithdrawAddressPlan(path, 1)
	if err != nil || len(parts) != 2 {
		t.Fatalf("parts %d %v", len(parts), err)
	}
	anchored := `reward_trigger = 'withdraw_address' AND detail = '{"protocol":"distribution","reward_sub":"0","reward_trigger":"claim"}'`
	for _, p := range parts {
		if v, n, err := loadWaAnchorPart(db, p, false); err != nil || n != 1 || v.failures() != 0 {
			t.Fatalf("dry run part %d: %+v %d %v", p.N, v, n, err)
		}
	}
	if n := waRowCount(t, db, anchored); n != 0 {
		t.Fatalf("dry run left %d anchored rows", n)
	}

	// A row of message 21 changes after the plan: that part is refused and
	// nothing of it is written.
	if err := db.Exec("UPDATE taxable_events SET detail = '{\"x\":\"1\"}' WHERE message_id = 21 AND sub_index = 0").Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadWaAnchorPart(db, parts[1], true); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("changed message loaded: %v", err)
	}
	if _, n, err := loadWaAnchorPart(db, parts[0], true); err != nil || n != 1 {
		t.Fatalf("apply: %d %v", n, err)
	}
	if n := waRowCount(t, db, anchored); n != 1 {
		t.Fatalf("%d anchored rows", n)
	}
	if n := waRowCount(t, db, "message_id = 20 AND sub_index = 0 AND category = 'reward' AND detail = ''"); n != 1 {
		t.Fatal("the reward row changed")
	}
	if v, n, err := loadWaAnchorPart(db, parts[0], true); err != nil || n != 0 || v.Moved != 1 {
		t.Fatalf("rerun: %+v %d %v", v, n, err)
	}
}
