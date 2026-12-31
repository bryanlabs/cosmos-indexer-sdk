package tax

import (
	"reflect"
	"testing"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// signedBy is the event every executed message starts with.
func signedBy(sender, action string) txlog.LogMessageEvent {
	return ev("message", [2]string{"action", action}, [2]string{attributeSender, sender})
}

func tokenizeFor(action, owner string) *txlog.LogMessage {
	return &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		signedBy(del, action),
		ev(eventTokenizeShares, [2]string{attributeDelegator, del}, [2]string{attributeValidator, val}, [2]string{attributeShareOwner, owner},
			milliAtom, [2]string{attributeShareRecordID, "7"}, [2]string{"tokenized_shares", "1000" + val + "/7"}),
	}}
}

// The chain mints the share tokens to the delegator whoever owns the record.
func TestTokenizeSharesStayWithTheDelegator(t *testing.T) {
	for _, typ := range []string{TypeURLTokenizeShares, LegacyTypeURLTokenizeShares} {
		for owner, records := range map[string]int{del: 0, "": 0, other: 1} {
			log := tokenizeFor(typ, owner)
			msg, err := ReconstructMsg(typ, log)
			if err != nil {
				t.Fatal(err)
			}
			rows := parseRows(t, msg, log)
			if len(rows) != 1+records {
				t.Fatalf("%s owner %q: %+v", typ, owner, rows)
			}
			if r := rows[0]; r.Category != string(CategoryTokenizeShares) || r.FromAddr != del || r.ToAddr != del || r.Amount != "1000" {
				t.Fatalf("%s owner %q: shares %+v", typ, owner, r)
			}
			if records == 0 {
				continue
			}
			if r := rows[1]; r.Category != string(CategoryShareRecord) || r.FromAddr != del || r.ToAddr != owner || r.Amount != "" || r.Detail != `{"share_record_id":"7"}` {
				t.Fatalf("%s: record %+v", typ, r)
			}
		}
	}
}

// realVal decodes: a redeem reads its record id from the share denom only
// under a validator address that does.
const realVal = "cosmosvaloper1gf3dm2mvqhymts6ksrstlyuu2m8pw6dhfp9md2"

type redeemLog struct{ own, record string }

// redeemWithRecordReward pays the redeemer's own reward (500uatom) to own and
// the record's (300uatom, through the record account) to record.
func redeemWithRecordReward(to redeemLog, extra ...txlog.LogMessageEvent) *txlog.LogMessage {
	account := lsmRecordAccount("7")
	return &txlog.LogMessage{Events: append([]txlog.LogMessageEvent{
		signedBy(del, TypeURLRedeemTokensForShares),
		distTransfer(to.own, "500uatom"),
		withdrawRewards(del, realVal, "500uatom"),
		distTransfer(account, "300uatom"),
		withdrawRewards(account, realVal, "300uatom"),
		ev(eventTransfer, [2]string{"recipient", to.record}, [2]string{attributeSender, account}, [2]string{attributeAmount, "300uatom"}),
		ev(eventWithdrawTokenizeShareReward, [2]string{attributeWithdrawAddress, to.record}, [2]string{attributeAmount, "300uatom"}),
		ev(eventRedeemShares, [2]string{attributeDelegator, del}, [2]string{attributeValidator, realVal}, [2]string{attributeAmount, "1000" + realVal + "/7"}),
	}, extra...)}
}

func redeemMoves(t *testing.T, log *txlog.LogMessage) (moves [][3]string, rows []TaxableEvent) {
	t.Helper()
	msg, err := ReconstructMsg(TypeURLRedeemTokensForShares, log)
	if err != nil {
		t.Fatal(err)
	}
	rows = parseRows(t, msg, log)
	for _, r := range rows {
		if r.RewardTrigger == TriggerWithdrawAddress {
			moves = append(moves, [3]string{r.FromAddr, r.ToAddr, r.Amount + r.Denom})
		}
	}
	return moves, rows
}

func TestRedeemMovesRewardsToTheWithdrawAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		log  *txlog.LogMessage
		want [][3]string
	}{
		"nothing redirected": {redeemWithRecordReward(redeemLog{del, del}), nil},
		"own reward only":    {redeemWithRecordReward(redeemLog{withdrawTo, del}), [][3]string{{del, withdrawTo, "500uatom"}}},
		// The module paid the redeemer and somebody else: the pairing refuses.
		"module paid both": {redeemWithRecordReward(redeemLog{withdrawTo, del}, distTransfer(del, "1uatom")), nil},
	} {
		t.Run(name, func(t *testing.T) {
			moves, rows := redeemMoves(t, tc.log)
			if !reflect.DeepEqual(moves, tc.want) {
				t.Fatalf("moves %v, want %v\n%s", moves, tc.want, summary(rows))
			}
		})
	}
}

// The record's reward is booked once: to the redeemer with a move when the
// events pay it elsewhere on the redeemer's behalf, or to its payee directly.
// Either way the redeemer never ends up holding coins the chain sent away.
func TestRedeemRecordRewardEndsWithItsPayee(t *testing.T) {
	_, rows := redeemMoves(t, redeemWithRecordReward(redeemLog{withdrawTo, withdrawTo}))
	held := map[string]sdk.Int{del: sdk.ZeroInt(), withdrawTo: sdk.ZeroInt()}
	for _, r := range rows {
		if r.Denom != "uatom" || r.Category == string(CategoryRedeemShares) {
			continue
		}
		amount, ok := sdk.NewIntFromString(r.Amount)
		if !ok {
			t.Fatalf("amount %+v", r)
		}
		if v, ok := held[r.FromAddr]; ok {
			held[r.FromAddr] = v.Sub(amount)
		}
		if v, ok := held[r.ToAddr]; ok {
			held[r.ToAddr] = v.Add(amount)
		}
	}
	if !held[del].IsZero() || held[withdrawTo].String() != "800" {
		t.Fatalf("redeemer holds %s, withdraw address %s\n%s", held[del], held[withdrawTo], summary(rows))
	}
}
