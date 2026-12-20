package main

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"testing"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	icatypes "github.com/cosmos/ibc-go/v7/modules/apps/27-interchain-accounts/types"
)

const (
	waDelegateURL     = "/cosmos.staking.v1beta1.MsgDelegate"
	waUndelegateURL   = "/cosmos.staking.v1beta1.MsgUndelegate"
	waCancelURL       = "/cosmos.staking.v1beta1.MsgCancelUnbondingDelegation"
	waRecvPacketURL   = "/ibc.core.channel.v1.MsgRecvPacket"
	waSourceValidator = "cosmosvaloper1source"
	waDestValidator   = "cosmosvaloper1dest"
	waBondedPool      = "cosmos1bondedpool"
	waRelayer         = "cosmos1relayer"
	waICAHost         = "cosmos1icahost"
)

type waReward struct{ validator, amount string }

// waRewardEvents is one reward per validator paid on to the withdraw
// address, in the per-message form: a transfer and its withdraw_rewards.
func waRewardEvents(delegator string, rewards ...waReward) []txlog.LogMessageEvent {
	var out []txlog.LogMessageEvent
	for _, r := range rewards {
		out = append(out,
			waEvent("transfer", "recipient", waWithdraw, "sender", waDistribution, "amount", r.amount),
			waEvent("withdraw_rewards", "amount", r.amount, "validator", r.validator, "delegator", delegator))
	}
	return out
}

// waPerMessageLog is the SDK 0.47 and later shape: one event per emission.
func waPerMessageLog(typ, module string, principal []txlog.LogMessageEvent, rewards ...waReward) *txlog.LogMessage {
	events := []txlog.LogMessageEvent{waEvent("message", "action", typ, "sender", waDelegator, "module", module)}
	events = append(events, waRewardEvents(waDelegator, rewards...)...)
	return &txlog.LogMessage{Events: append(events, principal...)}
}

// waMergedLog is the SDK 0.45 shape: every event of a type merged into one,
// and no withdraw_rewards event, so the rewards are read from the
// distribution module's transfers. bonded is what the delegator paid in.
func waMergedLog(typ string, principal txlog.LogMessageEvent, bonded string, rewards ...string) *txlog.LogMessage {
	transfer := waEvent("transfer")
	message := waEvent("message", "action", typ)
	for _, r := range rewards {
		transfer.Attributes = append(transfer.Attributes, waEvent("", "recipient", waWithdraw, "sender", waDistribution, "amount", r).Attributes...)
		message.Attributes = append(message.Attributes, txlog.Attribute{Key: "sender", Value: waDistribution})
	}
	if bonded != "" {
		transfer.Attributes = append(transfer.Attributes, waEvent("", "recipient", waBondedPool, "sender", waDelegator, "amount", bonded).Attributes...)
	}
	message.Attributes = append(message.Attributes, waEvent("", "module", "staking", "sender", waDelegator).Attributes...)
	return &txlog.LogMessage{Events: []txlog.LogMessageEvent{message, transfer, principal}}
}

func waAny(t *testing.T, msg proto.Message) *codectypes.Any {
	t.Helper()
	a, err := codectypes.NewAnyWithValue(msg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// waICALog is a relayer's MsgRecvPacket that ran msgs as the interchain
// account, its packet carried hex-encoded in the stored recv_packet event.
func waICALog(t *testing.T, msgs []*codectypes.Any, events ...txlog.LogMessageEvent) *txlog.LogMessage {
	t.Helper()
	tx, err := proto.Marshal(&icatypes.CosmosTx{Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`{"type":"TYPE_EXECUTE_TX","data":%q,"memo":""}`, base64.StdEncoding.EncodeToString(tx))
	out := []txlog.LogMessageEvent{
		waEvent("message", "action", waRecvPacketURL, "sender", waRelayer, "module", "ibc_channel"),
		waEvent("recv_packet", "packet_data_hex", hex.EncodeToString([]byte(data)), "packet_sequence", "7",
			"packet_src_port", "icacontroller-cosmos1controller", "packet_src_channel", "channel-1", "packet_dst_port", "icahost", "packet_dst_channel", "channel-2"),
	}
	out = append(out, events...)
	return &txlog.LogMessage{Events: append(out, waEvent("ics27_packet", "module", "interchainaccounts", "host_channel_id", "channel-2", "success", "true"))}
}

func waICADelegate(t *testing.T, validator string) *codectypes.Any {
	return waAny(t, &stakingtypes.MsgDelegate{DelegatorAddress: waICAHost, ValidatorAddress: validator, Amount: sdk.NewInt64Coin(waDenom, 5000)})
}

func waICADelegated(validator string) txlog.LogMessageEvent {
	return waEvent("delegate", "validator", validator, "delegator", waICAHost, "amount", "5000uatom", "new_shares", "5000.000000000000000000")
}

// waAnchorCases are the stored shapes of every message type whose moves the
// parser anchors, each with the log forms the parser reads: SDK 0.47 and
// later per-message events, SDK 0.45 merged events with the rewards read
// from the distribution transfers, and the bare principal amounts of early
// logs, which a rebuilt message cannot give a denom, so the principal row is
// left out on both sides.
func waAnchorCases(t *testing.T) []struct {
	name, typ string
	log       *txlog.LogMessage
} {
	r1 := waReward{waSourceValidator, "100uatom"}
	tokenize := func(typ string) *txlog.LogMessage {
		return waPerMessageLog(typ, "staking", []txlog.LogMessageEvent{waEvent("tokenize_shares", "delegator", waDelegator, "validator", waSourceValidator, "amount", "5000uatom", "share_record_id", "7", "tokenized_shares", "5000"+waSourceValidator+"/7")}, r1)
	}
	redelegated := func(amount string) txlog.LogMessageEvent {
		return waEvent("redelegate", "source_validator", waSourceValidator, "destination_validator", waDestValidator, "amount", amount)
	}
	return []struct {
		name, typ string
		log       *txlog.LogMessage
	}{
		{"claim", waClaimURL, waClaimLog(waWithdraw)},
		{"claim, merged", waClaimURL, &txlog.LogMessage{Events: []txlog.LogMessageEvent{
			waEvent("message", "action", waClaimURL, "sender", waDistribution, "module", "distribution", "sender", waDelegator),
			waEvent("transfer", "recipient", waWithdraw, "sender", waDistribution, "amount", "627uatom"),
			waEvent("withdraw_rewards", "amount", "627uatom", "validator", waValidator),
		}}},
		{"delegate", waDelegateURL, waPerMessageLog(waDelegateURL, "staking", []txlog.LogMessageEvent{waEvent("delegate", "validator", waSourceValidator, "amount", "5000uatom")}, r1)},
		{"delegate, merged", waDelegateURL, waMergedLog(waDelegateURL, waEvent("delegate", "validator", waSourceValidator, "amount", "5000uatom"), "5000uatom", "100uatom")},
		{"delegate, bare amount", waDelegateURL, waMergedLog(waDelegateURL, waEvent("delegate", "validator", waSourceValidator, "amount", "5000"), "5000uatom", "100uatom")},
		{"undelegate", waUndelegateURL, waPerMessageLog(waUndelegateURL, "staking", []txlog.LogMessageEvent{waEvent("unbond", "validator", waSourceValidator, "amount", "5000uatom", "completion_time", "2026-01-01T00:00:00Z")}, r1)},
		{"undelegate, merged", waUndelegateURL, waMergedLog(waUndelegateURL, waEvent("unbond", "validator", waSourceValidator, "amount", "5000uatom"), "", "100uatom")},
		{"undelegate, bare amount", waUndelegateURL, waMergedLog(waUndelegateURL, waEvent("unbond", "validator", waSourceValidator, "amount", "5000"), "", "100uatom")},
		{"redelegate", waRedelegateURL, waRedelegateLog()},
		{"redelegate, merged", waRedelegateURL, waMergedLog(waRedelegateURL, redelegated("5000uatom"), "", "100uatom", "200uatom")},
		{"redelegate, bare amount", waRedelegateURL, waMergedLog(waRedelegateURL, redelegated("5000"), "", "100uatom", "200uatom")},
		{"cancel unbonding", waCancelURL, waPerMessageLog(waCancelURL, "staking", []txlog.LogMessageEvent{waEvent("cancel_unbonding_delegation", "validator", waSourceValidator, "delegator", waDelegator, "amount", "5000uatom", "creation_height", "100")}, r1)},
		{"tokenize", tax.TypeURLTokenizeShares, tokenize(tax.TypeURLTokenizeShares)},
		{"legacy tokenize", tax.LegacyTypeURLTokenizeShares, tokenize(tax.LegacyTypeURLTokenizeShares)},
		{"ica delegate", waRecvPacketURL, waICALog(t, []*codectypes.Any{waICADelegate(t, waSourceValidator)}, append(waRewardEvents(waICAHost, r1), waICADelegated(waSourceValidator))...)},
		{"ica batch of delegates", waRecvPacketURL, waICABatchLog(t, "5000uatom")},
	}
}

// waICABatchLog is an interchain account's two delegations in one packet;
// second is the amount the stored event gives the second one.
func waICABatchLog(t *testing.T, second string) *txlog.LogMessage {
	r1, r2 := waReward{waSourceValidator, "100uatom"}, waReward{waDestValidator, "200uatom"}
	last := waICADelegated(waDestValidator)
	last.Attributes[2].Value = second
	events := append(append(waRewardEvents(waICAHost, r1), waICADelegated(waSourceValidator)), waRewardEvents(waICAHost, r2)...)
	return waICALog(t, []*codectypes.Any{waICADelegate(t, waSourceValidator), waICADelegate(t, waDestValidator)}, append(events, last)...)
}

// For every type, a message stored with today's rows but moves written
// before anchors existed gets exactly today's moves back, at their stored
// sub_index, each anchored on the last stored reward row of the delegator
// it pays from. The same rows numbered from 1 are anchored nowhere.
func TestWithdrawAddressAnchorsEveryType(t *testing.T) {
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range waAnchorCases(t) {
		t.Run(c.name, func(t *testing.T) {
			m := waMessage{ID: 60, Type: c.typ, Height: 24000000, Hash: waTestHash}
			fresh, err := parse(mustMsg(t, m, c.log), c.log)
			if err != nil {
				t.Fatal(err)
			}
			_, freshMoves, ok := splitMoves(fresh)
			if !ok || len(freshMoves) == 0 {
				t.Fatalf("the parse moves nothing: %+v", fresh)
			}
			stored := waStoreParse(t, m, c.log)
			storedBase, storedMoves, _ := splitMoves(stored)
			if !unanchored(storedMoves) {
				t.Fatal("stored moves carry anchors")
			}
			class, reason, rows, _ := planWaMessage(codec, m, c.log, stored)
			if class != waAlreadyAnchor || reason != reasonAnchored || len(rows) != len(freshMoves) || !sameContent(freshMoves, rows) {
				t.Fatalf("class %s %s rows %+v, want %+v", class, reason, rows, freshMoves)
			}
			for i, r := range rows {
				sub, ok := tax.MoveRewardSub(r)
				want, _ := tax.MoveRewardSub(freshMoves[i])
				if r.SubIndex != storedMoves[i].SubIndex || !ok || sub != want || sub >= r.SubIndex {
					t.Fatalf("move %d at %d names %d, want %d", i, r.SubIndex, sub, want)
				}
				if a := stored[sub]; a.SubIndex != sub || a.Category != categoryReward || a.ToAddr != r.FromAddr {
					t.Fatalf("anchored row %+v", a)
				}
				for _, later := range storedBase[sub+1:] {
					if later.Category == categoryReward && later.ToAddr == r.FromAddr {
						t.Fatalf("a later reward to the same delegator at %d", later.SubIndex)
					}
				}
			}
			shifted := append([]tax.TaxableEvent(nil), stored...)
			for i := range shifted {
				shifted[i].SubIndex++
			}
			if class, rows, _ := planWithdrawAddressMessage(codec, m, c.log, shifted); class != waAlreadyGap || len(rows) != 0 {
				t.Fatalf("numbered from 1: %s %d rows", class, len(rows))
			}
		})
	}
}

// A packet batch the parser refuses to split cannot be rechecked, so its
// stored moves are left as they are, with the reason the reasons file gives.
func TestWithdrawAddressAnchorRefusedICABatch(t *testing.T) {
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	m := waMessage{ID: 61, Type: waRecvPacketURL}
	stored := waStoreParse(t, m, waICABatchLog(t, "5000uatom"))
	refused := waICABatchLog(t, "1uatom")
	if _, err := parse(mustMsg(t, m, refused), refused); err == nil {
		t.Fatal("the parser split a batch whose second delegation it cannot place")
	}
	class, reason, rows, _ := planWaMessage(codec, m, refused, stored)
	if class != waAlready || reason != reasonIncompleteICA || len(rows) != 0 {
		t.Fatalf("class %s %s rows %d", class, reason, len(rows))
	}
}

// Nothing is anchored where a stored reward row differs from today's parse,
// or where a row other than a move follows the moves.
func TestWithdrawAddressAnchorRefusesDifferingRows(t *testing.T) {
	codec, err := repairCodec()
	if err != nil {
		t.Fatal(err)
	}
	m := waMessage{ID: 62, Type: waRedelegateURL}
	for name, change := range map[string]func([]tax.TaxableEvent){
		"validator": func(s []tax.TaxableEvent) { s[1].ValidatorAddress = "cosmosvaloper1other" },
		"amount":    func(s []tax.TaxableEvent) { s[0].Amount = "99" },
		"receiver":  func(s []tax.TaxableEvent) { s[1].ToAddr = "cosmos1other" },
	} {
		stored := waStoreParse(t, m, waRedelegateLog())
		change(stored)
		if class, reason, rows, _ := planWaMessage(codec, m, waRedelegateLog(), stored); class != waAlreadyUnanchored || reason != reasonRewardsDiffer || len(rows) != 0 {
			t.Errorf("%s: class %s %s rows %d", name, class, reason, len(rows))
		}
	}
	stored := waStoreParse(t, m, waRedelegateLog())
	after := stored[0]
	after.ID, after.SubIndex = 999, len(stored)
	stored = append(stored, after)
	if class, reason, rows, _ := planWaMessage(codec, m, waRedelegateLog(), stored); class != waAlreadyMismatch || reason != reasonStoredMovesNotLast || len(rows) != 0 {
		t.Fatalf("row after the move: class %s %s rows %d", class, reason, len(rows))
	}
}
