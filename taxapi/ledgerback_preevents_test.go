package taxapi

import (
	"strings"
	"testing"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/stretchr/testify/require"
)

const (
	testMintAmount = "1000uatom"
	testFee20      = "20uatom"
)

func coins(t *testing.T, s string) sdk.Coins {
	t.Helper()
	c, err := sdk.ParseCoinsNormalized(s)
	require.NoError(t, err)
	return c
}

// protoTx builds transaction bytes whose body names the signer and whose
// auth info declares fee and granter.
func protoTx(t *testing.T, memo, fee, granter string) []byte {
	t.Helper()
	body := txtypes.TxBody{Memo: memo + " " + backTestSigner}
	bodyBytes, err := body.Marshal()
	require.NoError(t, err)
	auth := txtypes.AuthInfo{Fee: &txtypes.Fee{Amount: coins(t, fee), GasLimit: 200000, Granter: granter}}
	authBytes, err := auth.Marshal()
	require.NoError(t, err)
	raw := txtypes.TxRaw{BodyBytes: bodyBytes, AuthInfoBytes: authBytes, Signatures: [][]byte{[]byte("sig")}}
	out, err := raw.Marshal()
	require.NoError(t, err)
	return out
}

func TestDecodeTxFee(t *testing.T) {
	fee, granter, ok := decodeTxFee(protoTx(t, "a", "2500uatom", backTestGranter))
	require.True(t, ok)
	require.Equal(t, "2500uatom", fee.String())
	require.Equal(t, backTestGranter, granter)
	_, _, ok = decodeTxFee([]byte("not a transaction"))
	require.False(t, ok)
}

// Results of failed transactions as SDK 0.42 and 0.44 logged them.
const (
	logMsgFailed  = "failed to execute message; message index: 0: 5uatom is smaller than 40uatom: insufficient funds"
	logWrongSeq   = "account sequence mismatch, expected 7, got 6: incorrect account sequence"
	logOutOfGas   = "out of gas in location: WriteFlat; gasWanted: 300, gasUsed: 1200: out of gas"
	logAnteNoFund = "0uatom is smaller than 40uatom: insufficient funds: insufficient funds"
)

// failedResult is a failed transaction's result as blockScan keeps it.
func failedResult(code uint32, codespace, log string, gasWanted int64, fee string) *failedTxResult {
	return &failedTxResult{Code: code, Codespace: codespace, Log: log, GasWanted: gasWanted, TxBytes: 200, Signers: 1, Fee: fee, FeeRead: true}
}

// Before Gaia v7 a failed transaction's fee is settled from where its result
// says it failed: a message failure paid the declared fee, a rejection before
// the messages paid nothing, and an out-of-gas panic the gas limit cannot
// place is left unknown.
func TestSettlePreEventBlock(t *testing.T) {
	fresh := func() scannedBlock {
		return scannedBlock{
			txs: []nodeTx{
				{Hash: "AA"},
				{Hash: "BB", Code: 5, Rejected: true},
				{Hash: "CC", Code: 32, Rejected: true},
				{Hash: "DD", Code: 5, Rejected: true},
				{Hash: "EE", Code: 11, Rejected: true},
				{Hash: "FF", Code: 11, Rejected: true},
			},
			raw: []rawTxInfo{
				{},
				{Codespace: codespaceSDK, FeeGranter: backTestGranter, FeeDecoded: true, Failed: failedResult(5, codespaceSDK, logMsgFailed, 200000, "50uatom")},
				{Codespace: codespaceSDK, Failed: failedResult(32, codespaceSDK, logWrongSeq, 200000, "30uatom")},
				{Codespace: codespaceSDK, Failed: failedResult(5, codespaceSDK, logAnteNoFund, 200000, "40uatom")},
				{Codespace: codespaceSDK, Failed: failedResult(11, codespaceSDK, logOutOfGas, 300000, "20uatom")},
				{Codespace: codespaceSDK, Failed: failedResult(11, codespaceSDK, logOutOfGas, 300, "20uatom")},
			},
		}
	}
	fc := feeCollectorAddress()
	// Below Gaia v6 the result settles the fee the same way down to
	// cosmoshub-4's first block, and a granter in the bytes paid nothing.
	for _, h := range []int64{9000002, hubCoinEventsFrom - 2, hubGenesisHeight} {
		granter, accounts, payerUnknown := backTestGranter, addAccounts(nil, backTestGranter, fc), false
		if h < hubCoinEventsFrom {
			granter, accounts, payerUnknown = "", []string{fc}, true
		}
		b := fresh()
		st := settlePreEventBlock(h, b)
		require.Equal(t, 1, st.BlocksWithFailed)
		require.Equal(t, 1, st.UnresolvedBlocks, "the out-of-gas panic below the ante limit is unknown")
		require.Equal(t, []int64{h}, st.UnresolvedHeights)
		require.Equal(t, map[string]int{preEventLogUnsettled: 1}, st.UnresolvedReasons)
		require.Equal(t, 2, st.FailedCharged)
		require.Equal(t, 2, st.FailedUncharged)
		require.Equal(t, 1, st.FailedUnknown)
		require.Equal(t, nodeTx{Hash: "BB", Code: 5, Charged: incFeeX, ChargeKnown: true, Granter: granter, Accounts: accounts, PayerUnknown: payerUnknown}, b.txs[1], "a message failure paid its fee")
		require.Equal(t, nodeTx{Hash: "CC", Code: 32, Rejected: true, ChargeKnown: true}, b.txs[2], "a wrong sequence paid nothing")
		require.Equal(t, nodeTx{Hash: "DD", Code: 5, Rejected: true, ChargeKnown: true}, b.txs[3], "a fee above the balance paid nothing")
		require.Equal(t, nodeTx{Hash: "EE", Code: 11, Charged: testFee20, ChargeKnown: true, Accounts: []string{fc}, PayerUnknown: true}, b.txs[4], "out of gas past the ante handler paid")
		require.Equal(t, nodeTx{Hash: "FF", Code: 11, Accounts: []string{fc}, PayerUnknown: true}, b.txs[5], "out of gas below the ante limit is unknown")

		index := []backTx{
			{Height: h, Indexed: true, Hash: "aa", Messages: true, TxID: 1},
			{Height: h, Indexed: true, Hash: "bb", Code: 5, TxID: 2},
			{Height: h, Indexed: true, Hash: "ee", Code: 11, TxID: 3},
			{Height: h, Indexed: true, Hash: "ff", Code: 11, TxID: 4},
		}
		got := scanBackBlock(h, b.txs, index)
		require.Equal(t, []FailedTxFee{{TxID: 2, Charged: "50uatom"}, {TxID: 3, Charged: "20uatom"}}, got.fees, "an unknown outcome is not recorded")
		if granter == "" {
			require.Empty(t, got.grants, "no fee grant before Gaia v6")
		} else {
			require.Equal(t, []FeeGrantUse{{TxID: 2, Granter: granter}}, got.grants)
		}
		require.Zero(t, got.chainTxs, "the rejected transactions need not be indexed")
		got = scanBackBlock(h, b.txs, index[:3])
		require.Equal(t, 4, got.chainTxs, "a failed transaction the index lacks is a hole while its charge is unknown")
		require.False(t, got.known, "its payer is not in the bytes, so every wallet is affected")
		got = scanBackBlock(h, b.txs, []backTx{index[0], index[2], index[3]})
		require.Equal(t, 4, got.chainTxs)
		if granter == "" {
			require.False(t, got.known, "with no granter that paid, a result naming no payer leaves every wallet affected")
			continue
		}
		require.True(t, got.known)
		require.Equal(t, addAccounts(nil, backTestGranter, fc), got.accounts, "the fee's payer and the fee collector are affected")
	}

	// A block whose failed transactions all settle is resolved.
	b := fresh()
	b.txs, b.raw = b.txs[:5], b.raw[:5]
	st := settlePreEventBlock(9000001, b)
	require.Equal(t, 1, st.ResolvedBlocks)
	require.Zero(t, st.UnresolvedBlocks)

	// A block without failed transactions has nothing to settle.
	st = settlePreEventBlock(9000000, scannedBlock{txs: []nodeTx{{Hash: "AA"}}, raw: []rawTxInfo{{}}})
	require.Equal(t, preEventStats{Blocks: 1}, st)
}

// A failed message that names no wallet (a validator's commission withdrawal
// names only its operator) still paid its fee before Gaia v7. The hole must
// name the signer who paid it and the fee collector.
func TestSettlePreEventBlockNamesFeePayer(t *testing.T) {
	key := secp256k1.GenPrivKeyFromSecret([]byte("commission"))
	signer, err := sdk.Bech32ifyAddressBytes(sdk.GetConfig().GetBech32AccountAddrPrefix(), key.PubKey().Address())
	require.NoError(t, err)
	raw := signedWalletTx(t, key, "withdraw", testFee20)
	require.Equal(t, signer, txFeePayer(raw))
	require.Empty(t, txFeePayer(walletTx(t, "nokey", testFee20)), "a signer without a key in the bytes is not named")

	fc := feeCollectorAddress()
	for _, payer := range []string{signer, ""} {
		failed := failedResult(12, "distribution", logMsgFailed, 200000, testFee20)
		failed.Payer = payer
		b := scannedBlock{
			txs: []nodeTx{{Hash: "AA", Code: 12, Rejected: true}},
			raw: []rawTxInfo{{Codespace: "distribution", Failed: failed}},
		}
		settlePreEventBlock(9000001, b)
		require.Equal(t, testFee20, b.txs[0].Charged)
		n, accounts, known := scanHole(b.txs, nil)
		require.Equal(t, 1, n)
		if payer == "" {
			require.False(t, known, "an unnamed payer leaves every wallet affected")
			require.Equal(t, []string{fc}, accounts)
			continue
		}
		require.True(t, known)
		require.Equal(t, addAccounts(nil, signer, fc), accounts)
	}
}

// A payer is named as the wallet reads spell it, and a key the SDK cannot
// turn into an address leaves the payer unknown instead of stopping the scan.
func TestFeePayerSpelling(t *testing.T) {
	bad, err := codectypes.NewAnyWithValue(&secp256k1.PubKey{})
	require.NoError(t, err)
	body, err := (&txtypes.TxBody{Memo: "bad key"}).Marshal()
	require.NoError(t, err)
	auth, err := (&txtypes.AuthInfo{SignerInfos: []*txtypes.SignerInfo{{PublicKey: bad}}, Fee: &txtypes.Fee{Amount: coins(t, testFee20), GasLimit: 200000}}).Marshal()
	require.NoError(t, err)
	raw, err := (&txtypes.TxRaw{BodyBytes: body, AuthInfoBytes: auth, Signatures: [][]byte{[]byte("sig")}}).Marshal()
	require.NoError(t, err)
	require.Empty(t, txFeePayer(raw))

	failed := failedResult(5, codespaceSDK, logMsgFailed, 200000, testFee20)
	b := scannedBlock{
		txs: []nodeTx{{Hash: "AA", Code: 5, Rejected: true}},
		raw: []rawTxInfo{{Codespace: codespaceSDK, FeeGranter: strings.ToUpper(backTestGranter), FeeDecoded: true, Failed: failed}},
	}
	settlePreEventBlock(9000001, b)
	require.Equal(t, addAccounts(nil, backTestGranter, feeCollectorAddress()), b.txs[0].Accounts)
	require.False(t, b.txs[0].PayerUnknown)
	_, granter, ok := decodeTxFee(protoTx(t, "upper", testFee20, strings.ToUpper(backTestGranter)))
	require.True(t, ok)
	require.Equal(t, backTestGranter, granter, "a granter is stored as the wallet reads spell it")
}

func TestRecheckWidened(t *testing.T) {
	before := IndexHole{AddressesKnown: true}
	addr := func(a ...string) []IndexHoleAddress {
		var out []IndexHoleAddress
		for _, x := range a {
			out = append(out, IndexHoleAddress{Address: x})
		}
		return out
	}
	same := indexHoleChange{Before: before, BeforeAddresses: addr(backTestSigner), After: &IndexHole{AddressesKnown: true}, AfterAddresses: addr(backTestSigner, feeCollectorAddress())}
	require.False(t, widened(same), "naming the fee collector changes no wallet")
	more := same
	more.AfterAddresses = addr(backTestSigner, backTestGranter)
	require.True(t, widened(more))
	unknown := same
	unknown.After = &IndexHole{}
	require.True(t, widened(unknown))
	require.False(t, widened(indexHoleChange{Before: before}), "a dropped hole widens nothing")
}
