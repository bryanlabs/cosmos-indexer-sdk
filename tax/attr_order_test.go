package tax

import (
	"testing"

	indexerTxTypes "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
)

const (
	attrOrderOwner  = "cosmos1attrorderowner"
	attrOrderRecord = "cosmos1attrorderrecord"
	attrOrderOther  = "cosmos1attrorderother"
	attrOrderValop  = "cosmosvaloper1attrorder"
)

// Contract-executed messages store every event's attributes alphabetically
// (amount first). Reading transfers from the recipient on paired nothing.
func TestTransferRunsAlphabeticalAttributes(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		ev(string(CategoryTransfer), [2]string{attributeAmount, "40uatom"}, [2]string{attributeRecipient, attrOrderRecord}, [2]string{attributeSender, distributionModuleAddress}, [2]string{"msg_index", "0"}),
		ev(string(CategoryTransfer), [2]string{attributeAmount, "40uatom"}, [2]string{attributeRecipient, attrOrderOwner}, [2]string{attributeSender, attrOrderRecord}, [2]string{"msg_index", "0"}),
	}}
	require.Equal(t, []transferRun{{recipient: attrOrderRecord, coins: sdk.NewCoins(sdk.NewInt64Coin("uatom", 40))}}, transferRuns(log, distributionModuleAddress))
	require.Equal(t, "40uatom", transfersFromSender(log, attrOrderRecord)[attrOrderOwner].String())

	// The record's reward is placed under its validator in either order.
	log.Events = append(log.Events, ev("withdraw_rewards", [2]string{attributeAmount, "40uatom"}, [2]string{attributeDelegator, attrOrderRecord}, [2]string{attributeValidator, attrOrderValop}, [2]string{"msg_index", "0"}))
	got := recordRewardsByValidator(log, attrOrderOwner, map[string]bool{attrOrderOwner: true})
	require.Equal(t, "40uatom", got[attrOrderValop].String())
}

// Normal order and merged legacy events read as before.
func TestTransferRunsNormalAndMerged(t *testing.T) {
	normal := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		ev(string(CategoryTransfer), [2]string{attributeRecipient, attrOrderOwner}, [2]string{attributeSender, distributionModuleAddress}, [2]string{attributeAmount, "7uatom"}, [2]string{"msg_index", "0"}),
	}}
	require.Equal(t, "7uatom", transfersFromSender(normal, distributionModuleAddress)[attrOrderOwner].String())

	merged := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		ev(string(CategoryTransfer),
			[2]string{attributeRecipient, attrOrderOwner}, [2]string{attributeSender, distributionModuleAddress}, [2]string{attributeAmount, "2uatom"},
			[2]string{attributeRecipient, attrOrderOwner}, [2]string{attributeSender, attrOrderOther}, [2]string{attributeAmount, "6198375uatom"},
			[2]string{attributeRecipient, attrOrderOther}, [2]string{attributeSender, distributionModuleAddress}, [2]string{attributeAmount, "3uatom"}),
	}}
	runs := transferRuns(merged, distributionModuleAddress)
	require.Equal(t, []transferRun{
		{recipient: attrOrderOwner, coins: sdk.NewCoins(sdk.NewInt64Coin("uatom", 2))},
		{recipient: attrOrderOther, coins: sdk.NewCoins(sdk.NewInt64Coin("uatom", 3))},
	}, runs)
}

// coin_spent and coin_received pair each address with its own amount in
// either order.
func TestCoinSpentReceivedAttributeOrder(t *testing.T) {
	log := &indexerTxTypes.LogMessage{Events: []indexerTxTypes.LogMessageEvent{
		ev("coin_spent", [2]string{attributeAmount, "5uatom"}, [2]string{"spender", attrOrderOwner}, [2]string{"msg_index", "0"}),
		ev("coin_spent", [2]string{"spender", attrOrderOwner}, [2]string{attributeAmount, "6uatom"}),
		ev("coin_spent", [2]string{"spender", attrOrderOther}, [2]string{attributeAmount, "9uatom"}, [2]string{"spender", attrOrderOwner}, [2]string{attributeAmount, "1uatom"}),
		ev(eventCoinReceived, [2]string{attributeAmount, "4uatom"}, [2]string{attributeReceiver, attrOrderOwner}, [2]string{"msg_index", "0"}),
		ev(eventCoinReceived, [2]string{attributeReceiver, attrOrderOther}, [2]string{attributeAmount, "8uatom"}),
	}}
	require.Equal(t, "12uatom", coinsSpentBy(log, attrOrderOwner).String())
	got := receivedCoinsByReceiver(log)
	require.Equal(t, "4uatom", got[attrOrderOwner].String())
	require.Equal(t, "8uatom", got[attrOrderOther].String())
}
