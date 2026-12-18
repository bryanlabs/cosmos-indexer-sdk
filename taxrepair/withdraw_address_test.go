package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

const waTestHash = "HASH"

const (
	waDistribution = "cosmos1jv65s3grqf6v6jl3dp4t6c9t9rk99cd88lyufl"
	waDelegator    = "cosmos1delegator"
	waWithdraw     = "cosmos1withdraw"
	waValidator    = "cosmosvaloper1validator"
	waClaimURL     = "/cosmos.distribution.v1beta1.MsgWithdrawDelegatorReward"
	waClaim        = "claim"
	waDenom        = "uatom"
)

func waEvent(typ string, kv ...string) txlog.LogMessageEvent {
	e := txlog.LogMessageEvent{Type: typ}
	for i := 0; i+1 < len(kv); i += 2 {
		e.Attributes = append(e.Attributes, txlog.Attribute{Key: kv[i], Value: kv[i+1]})
	}
	return e
}

// waClaimLog is a stored claim log whose reward the chain paid to recipient.
func waClaimLog(recipient string) *txlog.LogMessage {
	return &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		waEvent("message", "action", waClaimURL, "sender", waDelegator, "module", "distribution"),
		waEvent("transfer", "recipient", recipient, "sender", waDistribution, "amount", "627uatom"),
		waEvent("withdraw_rewards", "amount", "627uatom", "validator", waValidator, "delegator", waDelegator),
	}}
}

// waSplitLog is a claim log whose reward the module paid in two parts.
func waSplitLog(first, second string) *txlog.LogMessage {
	return &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		waEvent("message", "action", waClaimURL, "sender", waDelegator, "module", "distribution"),
		waEvent("transfer", "recipient", first, "sender", waDistribution, "amount", "300uatom"),
		waEvent("transfer", "recipient", second, "sender", waDistribution, "amount", "327uatom"),
		waEvent("withdraw_rewards", "amount", "627uatom", "validator", waValidator, "delegator", waDelegator),
	}}
}

func waStored(id uint) []tax.TaxableEvent {
	return []tax.TaxableEvent{{ID: 900, MessageID: id, SubIndex: 0, Category: categoryReward, Amount: "627", Denom: waDenom, ToAddr: waDelegator, ValidatorAddress: waValidator, RewardTrigger: waClaim}}
}

func TestWithdrawAddressPlanAppendsParserMoves(t *testing.T) {
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	m := waMessage{ID: 50, Type: waClaimURL, Height: 24000000, Stamp: stamp, Hash: waTestHash}
	class, rows, _ := planWithdrawAddressMessage(codec, m, waClaimLog(waWithdraw), waStored(50))
	if class != waExact || len(rows) != 1 {
		t.Fatalf("class %s rows %d", class, len(rows))
	}
	r := rows[0]
	if r.MessageID != 50 || r.SubIndex != 1 || r.Category != string(tax.CategoryTransfer) || r.FromAddr != waDelegator || r.ToAddr != waWithdraw ||
		r.Amount != "627" || r.Denom != waDenom || r.RewardTrigger != tax.TriggerWithdrawAddress || r.Detail != `{"protocol":"distribution","reward_sub":"0","reward_trigger":"claim"}` ||
		r.BlockHeight != 24000000 || !r.Timestamp.Equal(stamp) || r.TxHash != waTestHash || r.ValidatorAddress != "" {
		t.Fatalf("planned row %+v", r)
	}
	// The plan is exactly what a fresh parse indexes after the stored rows.
	fresh, err := parse(mustMsg(t, m, waClaimLog(waWithdraw)), waClaimLog(waWithdraw))
	if err != nil || len(fresh) != 2 || !sameContent(fresh[1:], []tax.TaxableEvent{r}) {
		t.Fatalf("fresh parse %+v %v", fresh, err)
	}
	if waTrigger(r) != waClaim {
		t.Fatal("trigger from detail")
	}
}

func mustMsg(t *testing.T, m waMessage, log *txlog.LogMessage) sdk.Msg {
	t.Helper()
	msg, err := tax.ReconstructMsg(m.Type, log)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestWithdrawAddressPlanClasses(t *testing.T) {
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	m := waMessage{ID: 51, Type: waClaimURL}
	_, planned, _ := planWithdrawAddressMessage(codec, m, waClaimLog(waWithdraw), waStored(51))
	if len(planned) != 1 {
		t.Fatal("plan")
	}
	moved := append(waStored(51), planned...)
	movedDrift := append(waStored(51), planned...)
	movedDrift[0].Detail = `{"old":"1"}`
	wrongMove := append(waStored(51), tax.TaxableEvent{MessageID: 51, SubIndex: 1, Category: string(tax.CategoryTransfer), RewardTrigger: tax.TriggerWithdrawAddress})
	otherDetail := waStored(51)
	otherDetail[0].Detail = `{"old":"1"}`
	otherAmount := waStored(51)
	otherAmount[0].Amount = "600"
	gap := waStored(51)
	gap[0].SubIndex = 1
	unanchoredMove := append(waStored(51), tax.WithMoveRewardSub(planned[0], 0, false))
	unanchoredDrift := append(waStored(51), tax.WithMoveRewardSub(planned[0], 0, false))
	unanchoredDrift[0].Detail = `{"old":"1"}`
	extraReward := waStored(51)[0]
	extraReward.SubIndex, extraReward.ToAddr, extraReward.Amount = 1, "cosmos1other", "1"
	moveAfterExtra := tax.WithMoveRewardSub(planned[0], 0, false)
	moveAfterExtra.SubIndex = 2
	unanchoredOtherRewards := append(waStored(51), extraReward, moveAfterExtra)
	for _, c := range []struct {
		name   string
		m      waMessage
		log    *txlog.LogMessage
		stored []tax.TaxableEvent
		class  string
		rows   int
	}{
		{"unredirected", m, waClaimLog(waDelegator), waStored(51), waNoMoves, 0},
		{"rerun", m, waClaimLog(waWithdraw), moved, waAlreadyExact, 0},
		{"rerun, other rows predate the parser", m, waClaimLog(waWithdraw), movedDrift, waAlreadyMoves, 0},
		{"rerun, stored move differs", m, waClaimLog(waWithdraw), wrongMove, waAlreadyMismatch, 0},
		{"rerun, stored move names no reward row", m, waClaimLog(waWithdraw), unanchoredMove, waAlreadyAnchor, 1},
		{"rerun, no anchor, other rows predate the parser", m, waClaimLog(waWithdraw), unanchoredDrift, waAlreadyAnchor, 1},
		{"rerun, no anchor, stored reward rows differ", m, waClaimLog(waWithdraw), unanchoredOtherRewards, waAlreadyUnanchored, 0},
		{"rerun, authz without bytes", waMessage{ID: 51, Type: typeURLAuthzExec}, waClaimLog(waWithdraw), moved, waAlready, 0},
		{"other stored row differs", m, waClaimLog(waWithdraw), otherDetail, waRewardsEqual, 1},
		{"stored reward differs", m, waClaimLog(waWithdraw), otherAmount, waRewardsDrift, 0},
		{"sub_index gap", m, waClaimLog(waWithdraw), gap, waGap, 0},
		{"private profile", waMessage{ID: privateProfileMessageID, Type: waClaimURL}, waClaimLog(waWithdraw), waStored(privateProfileMessageID), waPrivate, 0},
		{"failed tx", waMessage{ID: 51, Type: waClaimURL, Code: 5}, waClaimLog(waWithdraw), waStored(51), waFailedTx, 0},
		{"authz without bytes", waMessage{ID: 51, Type: typeURLAuthzExec}, waClaimLog(waWithdraw), waStored(51), waNoBody, 0},
		{"no stored log", m, nil, waStored(51), waParseError, 0},
		{"paid two other accounts", m, waSplitLog(waWithdraw, "cosmos1second"), waStored(51), waRefusedMany, 0},
		{"paid the delegator and another", m, waSplitLog(waDelegator, waWithdraw), waStored(51), waRefusedSelf, 0},
	} {
		class, rows, _ := planWithdrawAddressMessage(codec, c.m, c.log, c.stored)
		if class != c.class || len(rows) != c.rows {
			t.Errorf("%s: class %s rows %d, want %s %d", c.name, class, len(rows), c.class, c.rows)
		}
	}
}

func TestWithdrawAddressPlanLineEscapes(t *testing.T) {
	r := waPlanRow{TaxableEvent: tax.TaxableEvent{MessageID: 1, SubIndex: 2, Category: "transfer", Detail: "a\tb\\c\nd", Timestamp: time.Unix(0, 0)}, Class: waExact, StoredRows: 2, StoredFinger: "f", MessageTypeID: 7}
	got := waPlanLine(r)
	want := "1\t2\ttransfer\t\t\t\t\t\t0\t1970-01-01T00:00:00Z\t\t\t\ta\\tb\\\\c\\nd\texact\t\t2\tf\t7\n"
	if got != want {
		t.Fatalf("line %q", got)
	}
}

// The loader reads back exactly what the planner wrote, keeps each message
// whole in one part, and hashes the bytes it loads.
func TestWithdrawAddressPlanPartsRoundTrip(t *testing.T) {
	stamp := time.Date(2025, 3, 1, 12, 0, 0, 123000000, time.UTC)
	var b strings.Builder
	for _, id := range []uint{9, 3, 3, 5} {
		b.WriteString(waPlanLine(waPlanRow{TaxableEvent: tax.TaxableEvent{
			MessageID: id, SubIndex: 1, Category: string(tax.CategoryTransfer), Amount: "627", Denom: waDenom, FromAddr: waDelegator, ToAddr: waWithdraw,
			BlockHeight: 24000000, Timestamp: stamp, TxHash: waTestHash, RewardTrigger: tax.TriggerWithdrawAddress,
			Detail: "{\"protocol\":\"distribution\",\"reward_trigger\":\"claim\"}\ttab\\slash",
		}, Class: waExact, Trigger: waClaim, StoredRows: 1, StoredFinger: "f", MessageTypeID: 2}))
	}
	path := filepath.Join(t.TempDir(), "plan.tsv")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, parts, err := readWithdrawAddressPlan(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	whole := sha256.Sum256([]byte(b.String()))
	if sum != hex.EncodeToString(whole[:]) || len(parts) != 2 || parts[0].First != 3 || parts[0].Last != 5 || len(parts[0].Rows) != 3 || parts[1].First != 9 {
		t.Fatalf("sum %s parts %+v", sum, parts)
	}
	r := parts[0].Rows[0]
	if r.Detail != "{\"protocol\":\"distribution\",\"reward_trigger\":\"claim\"}\ttab\\slash" || !r.Timestamp.Equal(stamp) || r.StoredRows != 1 || r.Class != waExact {
		t.Fatalf("row %+v", r)
	}
	if got := waMessageIDs(parts[0].Rows); len(got) != 2 || got[0] != 3 || got[1] != 5 {
		t.Fatalf("ids %v", got)
	}
	if kept := waWithoutMoved(parts[0].Rows, "3"); len(kept) != 1 || kept[0].MessageID != 5 {
		t.Fatalf("kept %+v", kept)
	}
}
