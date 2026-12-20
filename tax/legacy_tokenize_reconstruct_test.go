package tax

import (
	"reflect"
	"testing"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

func legacyTokenizeLog(message txlog.LogMessageEvent, delegators ...string) *txlog.LogMessage {
	tokenize := ev(eventTokenizeShares, [2]string{attributeValidator, val}, milliAtom, [2]string{"share_record_id", "7"}, [2]string{"tokenized_shares", "1000" + val + "/7"})
	for _, d := range delegators {
		tokenize.Attributes = append(tokenize.Attributes, txlog.Attribute{Key: attributeDelegator, Value: d})
	}
	return &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		message,
		distTransfer(withdrawTo, fixtureHalfMilliAtom),
		withdrawRewards(del, val, fixtureHalfMilliAtom),
		tokenize,
	}}
}

func parseRows(t *testing.T, msg sdk.Msg, log *txlog.LogMessage) []TaxableEvent {
	t.Helper()
	out, err := (&Parser{ID: "test"}).ParseMessage(msg, log, cfgForTests())
	if err != nil {
		t.Fatal(err)
	}
	return (*out).([]TaxableEvent)
}

// A legacy tokenize stored without its bytes rebuilds from its events and
// parses to exactly the rows its real body gives, the withdraw-address move
// and its anchor included: the parser reads only the delegator from it, in
// the per-message logs and in the older logs that merge every message event
// into one, where a bank sender comes before the staking module's.
func TestLegacyTokenizeReconstructParsesLikeItsBody(t *testing.T) {
	body := &LegacyMsgTokenizeShares{MsgTokenizeShares{DelegatorAddress: del, ValidatorAddress: val, AmountRaw: []byte("1000uatom"), TokenizedShareOwner: del}}
	for name, message := range map[string]txlog.LogMessageEvent{
		"per message": ev("message", [2]string{attributeAction, LegacyTypeURLTokenizeShares}, [2]string{attributeSender, del}, [2]string{attributeModule, "staking"}),
		"merged":      ev("message", [2]string{attributeAction, LegacyTypeURLTokenizeShares}, [2]string{attributeSender, distributionModuleAddress}, [2]string{attributeModule, "staking"}, [2]string{attributeSender, del}),
	} {
		t.Run(name, func(t *testing.T) {
			log := legacyTokenizeLog(message, del)
			msg, err := ReconstructMsg(LegacyTypeURLTokenizeShares, log)
			if err != nil {
				t.Fatal(err)
			}
			got, want := parseRows(t, msg, log), parseRows(t, body, log)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("rebuilt %+v\nbody %+v", got, want)
			}
			if sub, ok := MoveRewardSub(got[len(got)-1]); !ok || got[sub].Category != string(CategoryReward) {
				t.Fatalf("rows %+v", got)
			}
		})
	}
}

// The rebuild is refused unless the tokenize event names the message
// sender, since a merged message event's last sender could be a module.
func TestLegacyTokenizeReconstructRefusals(t *testing.T) {
	message := ev("message", [2]string{attributeAction, LegacyTypeURLTokenizeShares}, [2]string{attributeSender, del})
	for name, log := range map[string]*txlog.LogMessage{
		"other delegator":    legacyTokenizeLog(message, otherDelegator),
		"second delegator":   legacyTokenizeLog(message, del, otherDelegator),
		"no delegator":       legacyTokenizeLog(message),
		"no tokenize event":  {Events: []txlog.LogMessageEvent{message, withdrawRewards(del, val, fixtureHalfMilliAtom)}},
		"no message event":   {Events: legacyTokenizeLog(message, del).Events[1:]},
		"module as sender":   legacyTokenizeLog(ev("message", [2]string{attributeAction, LegacyTypeURLTokenizeShares}, [2]string{attributeSender, distributionModuleAddress}), del),
		"other action named": legacyTokenizeLog(ev("message", [2]string{attributeAction, TypeURLTokenizeShares}, [2]string{attributeSender, del}), del),
	} {
		if msg, err := ReconstructMsg(LegacyTypeURLTokenizeShares, log); err == nil {
			t.Errorf("%s: rebuilt %+v", name, msg)
		}
	}
}
