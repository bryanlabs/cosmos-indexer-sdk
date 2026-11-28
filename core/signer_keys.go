package core

import (
	"fmt"

	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/probe/client"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/multisig"
	cryptoTypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/cosmos/cosmos-sdk/types"
	cosmosTx "github.com/cosmos/cosmos-sdk/types/tx"
)

// Cosmos SDK 0.54 adds bls12_381 keys and 0.55 adds mldsa65 and secp256k1eth
// keys. This build's SDK (v0.47) has none of them, so a transaction signed
// with one cannot have its signer address derived from its public key. Such a
// transaction is kept with every message stored as opaque evidence, which
// holds back its signers' reports, instead of failing the whole block.

const legacyAminoMultisigTypeURL = "/cosmos.crypto.multisig.LegacyAminoPubKey"

// signerKey unpacks one signer_info public key with the codec's registry.
// Unpacking into the PubKey interface works whether or not the decoder already
// cached the value; a plain wire decode leaves it uncached.
func signerKey(registry codectypes.InterfaceRegistry, key *codectypes.Any) (cryptoTypes.PubKey, error) {
	var pubKey cryptoTypes.PubKey
	if err := registry.UnpackAny(key, &pubKey); err != nil {
		return nil, err
	}
	if pubKey == nil {
		return nil, fmt.Errorf("signer key %s did not decode", key.TypeUrl)
	}
	return pubKey, nil
}

// UnreadableSignerKeys lists the type URLs of signer public keys the codec
// cannot read because their type (or a multisig member's type) is not
// registered in this build, in signer_info order. A multisig key with an
// unreadable member is listed under the multisig type URL. A key whose type is
// registered but whose bytes do not decode is corrupt, not unreadable: that
// returns an error so the caller fails the transaction as before.
func UnreadableSignerKeys(registry codectypes.InterfaceRegistry, authInfo *cosmosTx.AuthInfo) ([]string, error) {
	if authInfo == nil {
		return nil, nil
	}
	var out []string
	for i, info := range authInfo.SignerInfos {
		if info == nil || info.PublicKey == nil {
			continue
		}
		_, readErr := signerKey(registry, info.PublicKey)
		if readErr == nil {
			continue
		}
		unregistered, err := hasUnregisteredKeyType(registry, info.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("signer key %s at index %d does not decode: %w", info.PublicKey.TypeUrl, i, err)
		}
		if !unregistered {
			return nil, fmt.Errorf("signer key %s at index %d is a registered type but does not decode: %w", info.PublicKey.TypeUrl, i, readErr)
		}
		out = append(out, info.PublicKey.TypeUrl)
	}
	return out, nil
}

// hasUnregisteredKeyType reports whether a key, or any member of a legacy
// amino multisig key, has a type URL the registry does not know. Multisig
// members are read from the wire form, which needs no registry. Every
// registered leaf must still decode: corruption anywhere in the key is an
// error, even beside an unregistered member.
func hasUnregisteredKeyType(registry codectypes.InterfaceRegistry, key *codectypes.Any) (bool, error) {
	if _, err := registry.Resolve(key.TypeUrl); err != nil {
		return true, nil
	}
	if key.TypeUrl != legacyAminoMultisigTypeURL {
		_, err := signerKey(registry, key)
		return false, err
	}
	var ms multisig.LegacyAminoPubKey
	if err := ms.Unmarshal(key.Value); err != nil {
		return false, err
	}
	unregistered := false
	for _, member := range ms.PubKeys {
		if member == nil {
			continue
		}
		memberUnregistered, err := hasUnregisteredKeyType(registry, member)
		if err != nil {
			return false, err
		}
		unregistered = unregistered || memberUnregistered
	}
	return unregistered, nil
}

func keyAddresses(pubKey cryptoTypes.PubKey) []string {
	if ms, ok := pubKey.(*multisig.LegacyAminoPubKey); ok {
		var out []string
		for _, member := range ms.GetPubKeys() {
			out = append(out, types.AccAddress(member.Address().Bytes()).String())
		}
		return out
	}
	return []string{types.AccAddress(pubKey.Address().Bytes()).String()}
}

// signersWithUnreadableKeys returns the signer addresses of a transaction
// whose signer_infos hold a key the codec cannot read, and the default fee
// payer, which by SDK rule is the first signer.
//
// The SDK orders signer_infos as the messages' GetSigners, so the first signer
// is the first signer of the first message. When the first message decoded
// and names a signer, that is the fee payer, whatever later messages did.
// Otherwise the first signer_info names it only if its key is readable and not
// a multisig (whose member addresses are not the account). When neither
// holds, firstSigner is empty and the caller must not guess a payer.
func signersWithUnreadableKeys(cl *client.ChainClient, authInfo *cosmosTx.AuthInfo, messages []types.Msg) (signers []models.Address, firstSigner string) {
	seen := map[string]bool{}
	add := func(address string) {
		if address == "" || seen[address] {
			return
		}
		seen[address] = true
		signers = append(signers, models.Address{Address: address})
	}

	var messageSigners []string
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		for _, signer := range msg.GetSigners() {
			messageSigners = append(messageSigners, signer.String())
		}
	}

	var keyed [][]string
	firstReadableSingle := ""
	for i, info := range authInfo.SignerInfos {
		if info == nil || info.PublicKey == nil {
			continue
		}
		pubKey, err := signerKey(cl.Codec.InterfaceRegistry, info.PublicKey)
		if err != nil {
			continue
		}
		addresses := keyAddresses(pubKey)
		keyed = append(keyed, addresses)
		if _, isMultisig := pubKey.(*multisig.LegacyAminoPubKey); i == 0 && !isMultisig {
			firstReadableSingle = addresses[0]
		}
	}

	firstMessageSigner := ""
	if len(messages) > 0 && messages[0] != nil {
		if first := messages[0].GetSigners(); len(first) > 0 {
			firstMessageSigner = first[0].String()
		}
	}
	switch {
	case firstMessageSigner != "":
		firstSigner = firstMessageSigner
	case firstReadableSingle != "":
		firstSigner = firstReadableSingle
	}

	add(firstSigner)
	for _, address := range messageSigners {
		add(address)
	}
	for _, addresses := range keyed {
		for _, address := range addresses {
			add(address)
		}
	}
	if authInfo.Fee != nil {
		add(authInfo.Fee.GetPayer())
	}
	return signers, firstSigner
}
