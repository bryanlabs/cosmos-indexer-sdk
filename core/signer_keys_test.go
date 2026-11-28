package core

import (
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/config"
	dbTypes "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/rpc"
	"github.com/DefiantLabs/probe/client"
	abci "github.com/cometbft/cometbft/abci/types"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	tmtypes "github.com/cometbft/cometbft/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptoTypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	tx "github.com/cosmos/cosmos-sdk/types/tx"
	bank "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"
)

// Key types added after this build's SDK (v0.47): bls12_381 in 0.54, mldsa65
// and secp256k1eth in 0.55 (OPS-760 review).
var futureSignerKeyTypes = []string{
	"/cosmos.crypto.mldsa65.PubKey",
	"/cosmos.crypto.secp256k1eth.PubKey",
	"/cosmos.crypto.bls12_381.PubKey",
}

func signerKeyTestClient() *client.ChainClient {
	c := client.MakeCodecConfig()
	bank.RegisterInterfaces(c.InterfaceRegistry)
	cryptocodec.RegisterInterfaces(c.InterfaceRegistry)
	return &client.ChainClient{Codec: c}
}

func futureKey(typeURL string) *codectypes.Any {
	return &codectypes.Any{TypeUrl: typeURL, Value: []byte{10, 3, 'k', 'e', 'y'}}
}

func knownKey(t *testing.T, pub cryptoTypes.PubKey) *codectypes.Any {
	a, err := codectypes.NewAnyWithValue(pub)
	require.NoError(t, err)
	return a
}

func rawSignerKeyTx(t *testing.T, messages []*codectypes.Any, keys []*codectypes.Any, payer string) []byte {
	t.Helper()
	auth := &tx.AuthInfo{Fee: &tx.Fee{Amount: sdk.NewCoins(sdk.NewInt64Coin("uatom", 17)), Payer: payer}}
	for _, k := range keys {
		auth.SignerInfos = append(auth.SignerInfos, &tx.SignerInfo{PublicKey: k, Sequence: 3})
	}
	bb, err := (&tx.TxBody{Messages: messages}).Marshal()
	require.NoError(t, err)
	aa, err := auth.Marshal()
	require.NoError(t, err)
	raw, err := (&tx.TxRaw{BodyBytes: bb, AuthInfoBytes: aa, Signatures: [][]byte{{1}}}).Marshal()
	require.NoError(t, err)
	return raw
}

func msgSendAny(t *testing.T, from, to sdk.AccAddress) *codectypes.Any {
	a, err := codectypes.NewAnyWithValue(&bank.MsgSend{FromAddress: from.String(), ToAddress: to.String(), Amount: sdk.NewCoins(sdk.NewInt64Coin("uatom", 5))})
	require.NoError(t, err)
	return a
}

func runSignerKeyBlock(cl *client.ChainClient, txs ...[]byte) ([]dbTypes.TxDBWrapper, error) {
	block := &coretypes.ResultBlock{Block: &tmtypes.Block{Header: tmtypes.Header{Height: 1, Time: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)}}}
	results := &rpc.CustomBlockResults{Height: 1}
	logs := sdk.ABCIMessageLogs{{MsgIndex: 0, Events: sdk.StringEvents{{Type: "ops760_probe", Attributes: []sdk.Attribute{{Key: "kept", Value: "1"}}}}}}
	for _, raw := range txs {
		block.Block.Txs = append(block.Block.Txs, raw)
		results.TxsResults = append(results.TxsResults, &abci.ResponseDeliverTx{Log: logs.String()})
	}
	wrappers, _, err := ProcessRPCBlockByHeightTXs(&config.IndexConfig{}, nil, cl, nil, nil, block, results, nil)
	return wrappers, err
}

// The OPS-760 review found that one transaction signed with an SDK 0.55 key
// failed its whole block: "TX cannot be parsed from block 1 ... failed to
// unmarshal auth info". The block must now index, with that transaction
// stored as opaque evidence and its neighbour decoded as usual.
func TestUnreadableSignerKeyDoesNotFailBlock(t *testing.T) {
	sender := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	recipient := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	neighbourKey := secp256k1.GenPrivKey().PubKey()
	neighbour := sdk.AccAddress(neighbourKey.Address())

	for _, keyType := range futureSignerKeyTypes {
		t.Run(keyType, func(t *testing.T) {
			cl := signerKeyTestClient()
			send := msgSendAny(t, sender, recipient)
			unreadable := rawSignerKeyTx(t, []*codectypes.Any{send}, []*codectypes.Any{futureKey(keyType)}, "")
			readable := rawSignerKeyTx(t, []*codectypes.Any{msgSendAny(t, neighbour, recipient)}, []*codectypes.Any{knownKey(t, neighbourKey)}, "")

			result, err := runSignerKeyBlock(cl, unreadable, readable)
			require.NoError(t, err)
			require.Len(t, result, 2)

			kept := result[0]
			require.Len(t, kept.Messages, 1)
			m := kept.Messages[0]
			require.True(t, m.Message.Opaque, "message must be marked unreadable")
			require.True(t, m.PreserveOpaqueEvidence)
			require.Equal(t, "/cosmos.bank.v1beta1.MsgSend", m.Message.MessageType.MessageType)
			require.Equal(t, send.Value, m.Message.MessageBytes, "wire bytes kept for a later reindex")
			require.Len(t, m.MessageEvents, 1)
			require.Len(t, kept.Tx.SignerAddresses, 1)
			require.Equal(t, sender.String(), kept.Tx.SignerAddresses[0].Address)
			require.Len(t, kept.Tx.Fees, 1)
			require.Equal(t, sender.String(), kept.Tx.Fees[0].PayerAddress.Address)

			other := result[1]
			require.Len(t, other.Messages, 1)
			require.False(t, other.Messages[0].Message.Opaque)
			require.Equal(t, neighbour.String(), other.Tx.SignerAddresses[0].Address)
		})
	}
}

func TestUnreadableMultisigMemberIsOpaque(t *testing.T) {
	cl := signerKeyTestClient()
	sender := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	inner, err := codectypes.NewAnyWithValue(secp256k1.GenPrivKey().PubKey())
	require.NoError(t, err)
	// LegacyAminoPubKey{threshold: 1, public_keys: [secp256k1, mldsa65]}.
	ms := []byte{8, 1}
	for _, k := range []*codectypes.Any{inner, futureKey(futureSignerKeyTypes[0])} {
		b, err := k.Marshal()
		require.NoError(t, err)
		require.Less(t, len(b), 128, "one-byte length prefix")
		ms = append(append(append(ms, 18), byte(len(b))), b...) // #nosec G115 -- checked above
	}
	key := &codectypes.Any{TypeUrl: "/cosmos.crypto.multisig.LegacyAminoPubKey", Value: ms}
	result, err := runSignerKeyBlock(cl, rawSignerKeyTx(t, []*codectypes.Any{msgSendAny(t, sender, sender)}, []*codectypes.Any{key}, ""))
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.True(t, result[0].Messages[0].Message.Opaque)
	require.Equal(t, sender.String(), result[0].Tx.Fees[0].PayerAddress.Address)
}

// The fee payer is the first signer. With an unreadable first key and a
// message whose signer cannot be decoded, nothing names it, so the block is
// deferred rather than charging the fee to a guessed address.
func TestUnreadableSignerKeyNeverGuessesFeePayer(t *testing.T) {
	cl := signerKeyTestClient()
	secondKey := secp256k1.GenPrivKey().PubKey()
	second := sdk.AccAddress(secondKey.Address())
	unknown := &codectypes.Any{TypeUrl: testUnknownMessageType, Value: []byte{8, 1}}
	raw := rawSignerKeyTx(t, []*codectypes.Any{unknown, msgSendAny(t, second, second)}, []*codectypes.Any{futureKey(futureSignerKeyTypes[0]), knownKey(t, secondKey)}, "")
	_, err := runSignerKeyBlock(cl, raw)
	require.ErrorContains(t, err, "fee payer unresolved")

	// An explicit payer settles it, and the transaction is kept.
	raw = rawSignerKeyTx(t, []*codectypes.Any{unknown, msgSendAny(t, second, second)}, []*codectypes.Any{futureKey(futureSignerKeyTypes[0]), knownKey(t, secondKey)}, second.String())
	result, err := runSignerKeyBlock(cl, raw)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Len(t, result[0].Messages, 2)
	for _, m := range result[0].Messages {
		require.True(t, m.Message.Opaque)
	}
	require.Equal(t, second.String(), result[0].Tx.Fees[0].PayerAddress.Address)
}

// A first signer with a readable single key names the fee payer even when a
// later key is unreadable and a message did not decode.
func TestReadableFirstSignerKeyNamesFeePayer(t *testing.T) {
	cl := signerKeyTestClient()
	firstKey := secp256k1.GenPrivKey().PubKey()
	first := sdk.AccAddress(firstKey.Address())
	unknown := &codectypes.Any{TypeUrl: testUnknownMessageType, Value: []byte{8, 1}}
	raw := rawSignerKeyTx(t, []*codectypes.Any{unknown}, []*codectypes.Any{knownKey(t, firstKey), futureKey(futureSignerKeyTypes[1])}, "")
	result, err := runSignerKeyBlock(cl, raw)
	require.NoError(t, err)
	require.Equal(t, first.String(), result[0].Tx.Fees[0].PayerAddress.Address)
	require.True(t, result[0].Messages[0].Message.Opaque)
}

// Corrupt auth info still fails: only an unreadable key type is tolerated.
func TestCorruptAuthInfoStillFails(t *testing.T) {
	cl := signerKeyTestClient()
	bb, err := (&tx.TxBody{}).Marshal()
	require.NoError(t, err)
	raw, err := (&tx.TxRaw{BodyBytes: bb, AuthInfoBytes: []byte{0xff, 0xff, 0xff}}).Marshal()
	require.NoError(t, err)
	_, err = InAppTxDecoder(cl.Codec)(raw)
	require.ErrorContains(t, err, "failed to unmarshal auth info")
}

// runRPCSignerKeyBlock feeds raw transactions to the tx_search path the way
// the probe client delivers them: a plain wire decode, then a best-effort
// interface unpack whose error is ignored.
func runRPCSignerKeyBlock(t *testing.T, cl *client.ChainClient, txs ...[]byte) ([]dbTypes.TxDBWrapper, error) {
	t.Helper()
	resp := &tx.GetTxsEventResponse{}
	logs := sdk.ABCIMessageLogs{{MsgIndex: 0, Events: sdk.StringEvents{{Type: "ops760_probe", Attributes: []sdk.Attribute{{Key: "kept", Value: "1"}}}}}}
	for i, raw := range txs {
		var wire tx.TxRaw
		require.NoError(t, wire.Unmarshal(raw))
		decoded := &tx.Tx{Body: &tx.TxBody{}, AuthInfo: &tx.AuthInfo{}, Signatures: wire.Signatures}
		require.NoError(t, decoded.Body.Unmarshal(wire.BodyBytes))
		require.NoError(t, decoded.AuthInfo.Unmarshal(wire.AuthInfoBytes))
		_ = decoded.UnpackInterfaces(cl.Codec.InterfaceRegistry)
		resp.Txs = append(resp.Txs, decoded)
		resp.TxResponses = append(resp.TxResponses, &sdk.TxResponse{Height: 1, TxHash: string(rune('A' + i)), Timestamp: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC).Format(time.RFC3339), Logs: logs})
	}
	wrappers, _, err := ProcessRPCTXs(&config.IndexConfig{}, nil, cl, nil, nil, resp, nil)
	return wrappers, err
}

func TestRPCUnreadableSignerKeyDoesNotFailBlock(t *testing.T) {
	sender := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	recipient := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	neighbourKey := secp256k1.GenPrivKey().PubKey()
	neighbour := sdk.AccAddress(neighbourKey.Address())

	for _, keyType := range futureSignerKeyTypes {
		t.Run(keyType, func(t *testing.T) {
			cl := signerKeyTestClient()
			send := msgSendAny(t, sender, recipient)
			unreadable := rawSignerKeyTx(t, []*codectypes.Any{send}, []*codectypes.Any{futureKey(keyType)}, "")
			readable := rawSignerKeyTx(t, []*codectypes.Any{msgSendAny(t, neighbour, recipient)}, []*codectypes.Any{knownKey(t, neighbourKey)}, "")

			result, err := runRPCSignerKeyBlock(t, cl, unreadable, readable)
			require.NoError(t, err)
			require.Len(t, result, 2)

			kept := result[0]
			require.Len(t, kept.Messages, 1)
			m := kept.Messages[0]
			require.True(t, m.Message.Opaque, "message must be marked unreadable")
			require.True(t, m.PreserveOpaqueEvidence)
			require.Equal(t, "/cosmos.bank.v1beta1.MsgSend", m.Message.MessageType.MessageType)
			require.Equal(t, send.Value, m.Message.MessageBytes, "message bytes kept for a later reindex")
			require.Len(t, m.MessageEvents, 1)
			require.Len(t, kept.Tx.SignerAddresses, 1)
			require.Equal(t, sender.String(), kept.Tx.SignerAddresses[0].Address)
			require.Len(t, kept.Tx.Fees, 1)
			require.Equal(t, sender.String(), kept.Tx.Fees[0].PayerAddress.Address)

			other := result[1]
			require.Len(t, other.Messages, 1)
			require.False(t, other.Messages[0].Message.Opaque)
			require.Equal(t, neighbour.String(), other.Tx.SignerAddresses[0].Address)
		})
	}
}

func multisigWithMembers(t *testing.T, members ...*codectypes.Any) *codectypes.Any {
	t.Helper()
	// LegacyAminoPubKey{threshold: 1, public_keys: members}, built by hand
	// because the SDK cannot construct one with an unregistered member.
	ms := []byte{8, 1}
	for _, k := range members {
		b, err := k.Marshal()
		require.NoError(t, err)
		require.Less(t, len(b), 128, "one-byte length prefix")
		ms = append(append(append(ms, 18), byte(len(b))), b...) // #nosec G115 -- checked above
	}
	return &codectypes.Any{TypeUrl: "/cosmos.crypto.multisig.LegacyAminoPubKey", Value: ms}
}

func TestRPCUnreadableMultisigMemberIsOpaque(t *testing.T) {
	cl := signerKeyTestClient()
	sender := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	key := multisigWithMembers(t, knownKey(t, secp256k1.GenPrivKey().PubKey()), futureKey(futureSignerKeyTypes[0]))
	result, err := runRPCSignerKeyBlock(t, cl, rawSignerKeyTx(t, []*codectypes.Any{msgSendAny(t, sender, sender)}, []*codectypes.Any{key}, ""))
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.True(t, result[0].Messages[0].Message.Opaque)
	require.Equal(t, sender.String(), result[0].Tx.Fees[0].PayerAddress.Address)
}

func TestRPCUnreadableSignerKeyNeverGuessesFeePayer(t *testing.T) {
	cl := signerKeyTestClient()
	secondKey := secp256k1.GenPrivKey().PubKey()
	second := sdk.AccAddress(secondKey.Address())
	unknown := &codectypes.Any{TypeUrl: testUnknownMessageType, Value: []byte{8, 1}}
	raw := rawSignerKeyTx(t, []*codectypes.Any{unknown, msgSendAny(t, second, second)}, []*codectypes.Any{futureKey(futureSignerKeyTypes[0]), knownKey(t, secondKey)}, "")
	_, err := runRPCSignerKeyBlock(t, cl, raw)
	require.ErrorContains(t, err, "fee payer unresolved")

	// The client's unpack stops at the unknown first message, so the later
	// MsgSend reaches the path uncached; its own signer must still be found.
	later := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	raw = rawSignerKeyTx(t, []*codectypes.Any{unknown, msgSendAny(t, later, second)}, []*codectypes.Any{futureKey(futureSignerKeyTypes[0]), knownKey(t, secondKey)}, second.String())
	result, err := runRPCSignerKeyBlock(t, cl, raw)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Len(t, result[0].Messages, 2)
	for _, m := range result[0].Messages {
		require.True(t, m.Message.Opaque)
	}
	require.Equal(t, second.String(), result[0].Tx.Fees[0].PayerAddress.Address)
	require.Contains(t, addressStrings(result[0].Tx.SignerAddresses), later.String(), "a message decoded after the unpack stopped still names its signer")
}

// The first message alone names the fee payer; a later message that does not
// decode must not defer the block (cross-review of the tx_search change).
func TestFirstMessageSignerNamesFeePayerDespiteLaterUnknown(t *testing.T) {
	sender := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	unknown := &codectypes.Any{TypeUrl: testUnknownMessageType, Value: []byte{8, 1}}
	run := map[string]func(*testing.T, *client.ChainClient, []byte) ([]dbTypes.TxDBWrapper, error){
		"block": func(_ *testing.T, cl *client.ChainClient, raw []byte) ([]dbTypes.TxDBWrapper, error) {
			return runSignerKeyBlock(cl, raw)
		},
		testRPCPath: func(t *testing.T, cl *client.ChainClient, raw []byte) ([]dbTypes.TxDBWrapper, error) {
			return runRPCSignerKeyBlock(t, cl, raw)
		},
	}
	for path, fn := range run {
		t.Run(path, func(t *testing.T) {
			cl := signerKeyTestClient()
			raw := rawSignerKeyTx(t, []*codectypes.Any{msgSendAny(t, sender, sender), unknown}, []*codectypes.Any{futureKey(futureSignerKeyTypes[2])}, "")
			result, err := fn(t, cl, raw)
			require.NoError(t, err)
			require.Len(t, result, 1)
			require.Equal(t, sender.String(), result[0].Tx.Fees[0].PayerAddress.Address)
			for _, m := range result[0].Messages {
				require.True(t, m.Message.Opaque)
			}
		})
	}
}

// noSignerMsg decodes but names no signer.
type noSignerMsg struct{ bank.MsgSend }

func (noSignerMsg) GetSigners() []sdk.AccAddress { return nil }

// A decoded first message that names no signer must not let a later
// message's signer become the fee payer.
func TestFirstMessageWithoutSignerNeverShiftsFeePayer(t *testing.T) {
	cl := signerKeyTestClient()
	later := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	auth := &tx.AuthInfo{SignerInfos: []*tx.SignerInfo{{PublicKey: futureKey(futureSignerKeyTypes[0])}}}
	signers, first := signersWithUnreadableKeys(cl, auth, []sdk.Msg{&noSignerMsg{}, &bank.MsgSend{FromAddress: later.String(), ToAddress: later.String()}})
	require.Empty(t, first)
	require.Equal(t, []string{later.String()}, addressStrings(signers))
}

func TestRPCReadableFirstSignerKeyNamesFeePayer(t *testing.T) {
	cl := signerKeyTestClient()
	firstKey := secp256k1.GenPrivKey().PubKey()
	first := sdk.AccAddress(firstKey.Address())
	unknown := &codectypes.Any{TypeUrl: testUnknownMessageType, Value: []byte{8, 1}}
	raw := rawSignerKeyTx(t, []*codectypes.Any{unknown}, []*codectypes.Any{knownKey(t, firstKey), futureKey(futureSignerKeyTypes[1])}, "")
	result, err := runRPCSignerKeyBlock(t, cl, raw)
	require.NoError(t, err)
	require.Equal(t, first.String(), result[0].Tx.Fees[0].PayerAddress.Address)
	require.True(t, result[0].Messages[0].Message.Opaque)
}

// A registered key type whose bytes do not decode is corrupt, not
// unreadable. Both paths still fail it, alone or beside an unreadable key.
func TestCorruptRegisteredSignerKeyStillFails(t *testing.T) {
	sender := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	corrupt := &codectypes.Any{TypeUrl: "/cosmos.crypto.secp256k1.PubKey", Value: []byte{0xff, 0xff, 0xff}}
	corruptMember := multisigWithMembers(t, knownKey(t, secp256k1.GenPrivKey().PubKey()), corrupt)
	cases := map[string][]*codectypes.Any{
		"corrupt":                                   {corrupt},
		"corrupt beside unreadable":                 {futureKey(futureSignerKeyTypes[0]), corrupt},
		"corrupt multisig member":                   {corruptMember},
		"corrupt member after unregistered member":  {multisigWithMembers(t, futureKey(futureSignerKeyTypes[0]), corrupt)},
		"corrupt member before unregistered member": {multisigWithMembers(t, corrupt, futureKey(futureSignerKeyTypes[0]))},
	}
	for name, keys := range cases {
		t.Run(name, func(t *testing.T) {
			cl := signerKeyTestClient()
			raw := rawSignerKeyTx(t, []*codectypes.Any{msgSendAny(t, sender, sender)}, keys, "")
			_, err := runRPCSignerKeyBlock(t, cl, raw)
			require.Error(t, err, "tx_search path")
			_, err = InAppTxDecoder(cl.Codec)(raw)
			require.ErrorContains(t, err, "failed to unmarshal auth info", "block path decoder")
		})
	}
}

func addressStrings(addresses []models.Address) []string {
	var out []string
	for _, a := range addresses {
		out = append(out, a.Address)
	}
	return out
}
