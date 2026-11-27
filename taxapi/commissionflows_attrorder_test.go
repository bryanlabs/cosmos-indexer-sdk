package taxapi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// attrOrderTransfer is one transfer event with its attributes in the given
// key order. Contract-executed messages store every event's attributes in
// alphabetical order; ordinary messages store recipient, sender, amount.
func attrOrderTransfer(msg, event uint, order []string, rcpt, from, amount string) []flowTransferAttr {
	at := time.Date(2025, 6, 11, 0, 0, 0, 0, time.UTC)
	vals := map[string]string{"recipient": rcpt, "sender": from, "amount": amount, "msg_index": "0"}
	var out []flowTransferAttr
	for i, k := range order {
		out = append(out, flowTransferAttr{EventID: event, MessageID: msg, Height: 26108851, TimeStamp: at, Index: uint64(i), Key: k, Value: vals[k]})
	}
	return out
}

var (
	transferAlphabetical = []string{"amount", "recipient", "sender", "msg_index"}
	transferNormal       = []string{"recipient", "sender", "amount", "msg_index"}
)

// attrOrderContractRedeem is shareTestRedeem as a contract-executed message
// stores it: every event's attributes in alphabetical order.
func attrOrderContractRedeem(msg uint, payee string) ([]flowTransferAttr, []flowShareEventAttr) {
	const coins = "26ibc/AAA,509635583uatom"
	transfers := attrOrderTransfer(msg, 12, transferAlphabetical, shareTestOwner, shareTestRecord, coins)
	var events []flowShareEventAttr
	events = append(events, shareTestEvent(msg, 5, "withdraw_rewards", "amount", coins, "delegator", shareTestRecord, "validator", flowTestValidator, "msg_index", "0")...)
	events = append(events, shareTestEvent(msg, 14, "withdraw_tokenize_share_reward", "amount", coins, "withdraw_address", payee, "msg_index", "0")...)
	events = append(events, shareTestEvent(msg, 29, "withdraw_rewards", "amount", "3764uatom", "delegator", shareTestRedeemer, "validator", flowTestValidator, "msg_index", "0")...)
	return transfers, events
}

// A redeem executed by a contract stores its transfer and share-reward
// attributes alphabetically (amount first). Pairing by position from the
// recipient split each transfer in two, so the record's payout was never
// proven and the owner's whole redeem reward row was cut to zero.
func TestFlowShareRecordPayoutAlphabeticalAttributes(t *testing.T) {
	const msg = 18666133
	dist := moduleAddress("distribution")
	transfers, events := attrOrderContractRedeem(msg, shareTestOwner)
	require.Equal(t, []uint{msg}, shareRewardCandidates(transfers, shareTestOwner, dist, "uatom"))
	require.Empty(t, rewardPayoutsFrom(transfers, shareTestOwner, dist, "uatom"))

	paid := shareRecordPayoutsFrom(transfers, events, shareTestOwner, "uatom")
	require.Len(t, paid, 1)
	require.Equal(t, "509635583", paid[msg].Amount.String())
	require.Equal(t, uint(msg), paid[msg].Key.Message)

	k := paid[msg].Key
	k.Sub = 0
	row := flowEvent{Key: k, Category: apiReward, Dir: "in", Amount: amt(509635583), To: shareTestOwner, Validator: flowTestValidator, Trigger: "redeem"}
	require.Equal(t, []flowEvent{row}, reconcileRewardPayouts(shareTestOwner, []flowEvent{row}, paid))
	// A row booked above what the record paid is cut to the proven amount.
	over := row
	over.Amount = amt(600000000)
	got := reconcileRewardPayouts(shareTestOwner, []flowEvent{over}, paid)
	require.Len(t, got, 1)
	require.Equal(t, "509635583", got[0].Amount.String())

	// The redeemer is not the record's withdraw address.
	require.Empty(t, shareRecordPayoutsFrom(transfers, events, shareTestRedeemer, "uatom"))

	// A distribution payout executed by a contract is read the same way.
	claim := attrOrderTransfer(31, 1, transferAlphabetical, shareTestOwner, dist, "120uatom")
	require.Equal(t, "120", rewardPayoutsFrom(claim, shareTestOwner, dist, "uatom")[31].Amount.String())
	require.Empty(t, shareRewardCandidates(claim, shareTestOwner, dist, "uatom"))
}

// A settlement naming another wallet's withdraw address pays this wallet
// nothing in either attribute order.
func TestFlowShareRecordOtherPayeeAlphabetical(t *testing.T) {
	const msg = 18666134
	transfers, events := attrOrderContractRedeem(msg, shareTestRedeemer)
	require.Empty(t, shareRecordPayoutsFrom(transfers, events, shareTestOwner, "uatom"))
	// An amount alone, or an address alone, settles nothing.
	noAddr := append(events[:4:4], shareTestEvent(msg, 14, "withdraw_tokenize_share_reward", "amount", "509635583uatom", "msg_index", "0")...)
	require.Empty(t, shareRecordPayoutsFrom(transfers, noAddr, shareTestOwner, "uatom"))
	noAmount := append(events[:4:4], shareTestEvent(msg, 14, "withdraw_tokenize_share_reward", "withdraw_address", shareTestOwner, "msg_index", "0")...)
	require.Empty(t, shareRecordPayoutsFrom(transfers, noAmount, shareTestOwner, "uatom"))
	// The address of one share-reward event never pairs with the amount of the next.
	split := append(events[:4:4], shareTestEvent(msg, 14, "withdraw_tokenize_share_reward", "withdraw_address", shareTestOwner)...)
	split = append(split, shareTestEvent(msg, 15, "withdraw_tokenize_share_reward", "amount", "509635583uatom")...)
	require.Empty(t, shareRecordPayoutsFrom(transfers, split, shareTestOwner, "uatom"))
}

// Ordinary messages store recipient, sender, amount and read as before.
func TestFlowTransferPairingNormalOrder(t *testing.T) {
	const msg = 18666135
	dist := moduleAddress("distribution")
	transfers := attrOrderTransfer(msg, 12, transferNormal, shareTestOwner, shareTestRecord, "26ibc/AAA,509635583uatom")
	_, events := shareTestRedeem(msg)
	require.Equal(t, []uint{msg}, shareRewardCandidates(transfers, shareTestOwner, dist, "uatom"))
	require.Equal(t, "509635583", shareRecordPayoutsFrom(transfers, events, shareTestOwner, "uatom")[msg].Amount.String())

	var triples [][3]string
	eachTransfer(transfers, func(_ flowTransferAttr, rcpt, from, amount string) {
		triples = append(triples, [3]string{rcpt, from, amount})
	})
	require.Equal(t, [][3]string{{shareTestOwner, shareTestRecord, "26ibc/AAA,509635583uatom"}}, triples)
}

// Older SDK logs merge transfers into one event of repeated recipient,
// sender, amount triples; each triple still reads on its own.
func TestFlowTransferPairingMergedEvent(t *testing.T) {
	const wallet = "cosmos1wallet"
	pool := "cosmos1notbonded"
	at := time.Date(2021, 10, 1, 0, 0, 0, 0, time.UTC)
	ev := func(id uint, idx uint64, key, value string) flowTransferAttr {
		return flowTransferAttr{EventID: id, MessageID: 7, Height: 8000002, TimeStamp: at, Index: idx, Key: key, Value: value}
	}
	merged := []flowTransferAttr{
		ev(1, 0, "recipient", wallet), ev(1, 1, "sender", "dist"), ev(1, 2, "amount", "2uatom"),
		ev(1, 3, "recipient", wallet), ev(1, 4, "sender", pool), ev(1, 5, "amount", "6198375uatom"),
		ev(1, 6, "recipient", pool), ev(1, 7, "sender", wallet), ev(1, 8, "amount", "1uatom"),
		ev(2, 0, "recipient", wallet), ev(2, 1, "sender", "dist"), ev(2, 2, "amount", "5uatom"),
	}
	var triples [][3]string
	eachTransfer(merged, func(_ flowTransferAttr, rcpt, from, amount string) {
		triples = append(triples, [3]string{rcpt, from, amount})
	})
	require.Equal(t, [][3]string{
		{wallet, "dist", "2uatom"},
		{wallet, pool, "6198375uatom"},
		{pool, wallet, "1uatom"},
		{wallet, "dist", "5uatom"},
	}, triples)
	require.Equal(t, "7", rewardPayoutsFrom(merged, wallet, "dist", "uatom")[7].Amount.String())

	// A merged share-reward event of two payees pairs each address with its amount.
	two := shareTestEvent(8, 4, "withdraw_tokenize_share_reward", "withdraw_address", shareTestRedeemer, "amount", "30uatom", "withdraw_address", shareTestOwner, "amount", "40uatom")
	two = append(two, shareTestEvent(8, 3, "withdraw_rewards", "amount", "70uatom", "delegator", shareTestRecord)...)
	transfers := append(shareTestTransfer(8, 1, shareTestRedeemer, shareTestRecord, "30uatom"), shareTestTransfer(8, 2, shareTestOwner, shareTestRecord, "40uatom")...)
	require.Equal(t, "30", shareRecordPayoutsFrom(transfers, two, shareTestRedeemer, "uatom")[8].Amount.String())
	require.Equal(t, "40", shareRecordPayoutsFrom(transfers, two, shareTestOwner, "uatom")[8].Amount.String())
}
