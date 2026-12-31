package tax

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	indexerTxTypes "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	disttypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	govv1beta1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1beta1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	transfertypes "github.com/cosmos/ibc-go/v7/modules/apps/transfer/types"
	chantypes "github.com/cosmos/ibc-go/v7/modules/core/04-channel/types"
)

// ReconstructMsg builds the minimal message classify needs for a stored
// message whose body bytes were not kept. Production stores every event but no
// message bytes, and every classification rule reads events, so the only
// message fields that matter are the identities the events do not repeat:
// the signer, and for an IBC receive the packet data (which the recv_packet
// event carries hex-encoded).
//
// Nothing reconstructed here is signed, submitted or broadcast. It exists so
// taxrepair can replay the production parser over the stored event log.
func ReconstructMsg(typeURL string, log *indexerTxTypes.LogMessage) (sdk.Msg, error) {
	sender := ""
	for _, e := range log.Events {
		a := attrMap(e)
		if e.Type == "message" && a[attributeAction] == typeURL && a[attributeSender] != "" {
			if sender != "" && sender != a[attributeSender] {
				return nil, fmt.Errorf("ambiguous message sender")
			}
			sender = a[attributeSender]
		}
	}
	needSender := func() error {
		if sender == "" {
			return fmt.Errorf("stored message has no action/sender event")
		}
		return nil
	}
	switch typeURL {
	case typeURLDelegate:
		return &stakingtypes.MsgDelegate{DelegatorAddress: sender}, needSender()
	case typeURLUndelegate:
		return &stakingtypes.MsgUndelegate{DelegatorAddress: sender}, needSender()
	case typeURLBeginRedelegate:
		return &stakingtypes.MsgBeginRedelegate{DelegatorAddress: sender}, needSender()
	case typeURLCancelUnbondingDelegation:
		return &stakingtypes.MsgCancelUnbondingDelegation{DelegatorAddress: sender}, needSender()
	case typeURLWithdrawDelegatorReward:
		return &disttypes.MsgWithdrawDelegatorReward{DelegatorAddress: sender}, needSender()
	case typeURLGovDeposit:
		return &govv1.MsgDeposit{Depositor: sender}, needSender()
	case typeURLGovSubmitProposal:
		return &govv1.MsgSubmitProposal{Proposer: sender}, needSender()
	case typeURLLegacyGovDeposit:
		return &govv1beta1.MsgDeposit{Depositor: sender}, needSender()
	case typeURLLegacyGovSubmitProposal:
		return &govv1beta1.MsgSubmitProposal{Proposer: sender}, needSender()
	case TypeURLGovCancelProposal:
		return &MsgCancelProposal{Proposer: sender}, needSender()
	case TypeURLTokenizeShares:
		return &MsgTokenizeShares{DelegatorAddress: sender}, needSender()
	case LegacyTypeURLTokenizeShares:
		if err := needSender(); err != nil {
			return nil, err
		}
		if err := tokenizeDelegatorIs(log, sender); err != nil {
			return nil, err
		}
		return &LegacyMsgTokenizeShares{MsgTokenizeShares{DelegatorAddress: sender}}, nil
	case TypeURLRedeemTokensForShares:
		return &MsgRedeemTokensForShares{DelegatorAddress: sender, AmountRaw: redeemedShares(log)}, needSender()
	case TypeURLTransferTokenizeShareRecord:
		return &MsgTransferTokenizeShareRecord{Sender: sender}, needSender()
	case TypeURLWithdrawTokenizeShareReward:
		return &MsgWithdrawTokenizeShareRecordReward{OwnerAddress: sender}, needSender()
	case TypeURLWithdrawAllTokenizeShareReward:
		return &MsgWithdrawAllTokenizeShareRecordReward{OwnerAddress: sender}, needSender()
	case typeURLExecuteContract:
		// Every wasm rule reads events; the contract and funds are on them.
		return &wasmtypes.MsgExecuteContract{Sender: sender}, nil
	case typeURLInstantiateContract:
		return &wasmtypes.MsgInstantiateContract{Sender: sender}, nil
	case typeURLInstantiateContract2:
		return &wasmtypes.MsgInstantiateContract2{Sender: sender}, nil
	case typeURLMigrateContract:
		return &wasmtypes.MsgMigrateContract{Sender: sender}, nil
	case typeURLIBCTransfer:
		for _, e := range log.Events {
			if e.Type != "ibc_transfer" {
				continue
			}
			a := attrMap(e)
			amt, ok := sdk.NewIntFromString(a[attributeAmount])
			if !ok || a[attributeDenom] == "" {
				return nil, fmt.Errorf("ibc_transfer event has no usable amount")
			}
			return &transfertypes.MsgTransfer{
				Sender: a[attributeSender], Receiver: a[attributeReceiver], Memo: a["memo"],
				Token: sdk.Coin{Denom: a[attributeDenom], Amount: amt},
			}, nil
		}
		return nil, fmt.Errorf("stored MsgTransfer has no ibc_transfer event")
	case typeURLIBCRecvPacket:
		for _, e := range log.Events {
			if e.Type != "recv_packet" {
				continue
			}
			a := attrMap(e)
			data, err := hex.DecodeString(a["packet_data_hex"])
			if err != nil {
				return nil, fmt.Errorf("recv_packet packet_data_hex: %w", err)
			}
			// The in-SDK IBC module (Cosmos Hub before Gaia v6) wrote only
			// the packet_data string, never packet_data_hex.
			if len(data) == 0 {
				data = []byte(a["packet_data"])
			}
			// The sequence ties the packet to its own written ack.
			var sequence uint64
			if v := a[attributeIBCPacketSequence]; v != "" {
				if sequence, err = strconv.ParseUint(v, 10, 64); err != nil {
					return nil, fmt.Errorf("recv_packet packet_sequence: %w", err)
				}
			}
			return &chantypes.MsgRecvPacket{Packet: chantypes.Packet{
				Sequence:           sequence,
				Data:               data,
				SourcePort:         a["packet_src_port"],
				SourceChannel:      a["packet_src_channel"],
				DestinationPort:    a["packet_dst_port"],
				DestinationChannel: a["packet_dst_channel"],
			}}, nil
		}
		return nil, fmt.Errorf("stored MsgRecvPacket has no recv_packet event")
	case TypeURLV2RecvPacket:
		return &MsgRecvPacketV2{}, nil
	case typeURLFundCommunityPool:
		to, coins, err := soleTransfer(log, sender)
		if err != nil {
			return nil, err
		}
		if to != distributionModuleAddress {
			return nil, fmt.Errorf("community pool funding does not pay the distribution module")
		}
		return &disttypes.MsgFundCommunityPool{Depositor: sender, Amount: coins}, nil
	case typeURLCreateVestingAccount:
		to, coins, err := soleTransfer(log, sender)
		if err != nil {
			return nil, err
		}
		return &vestingtypes.MsgCreateVestingAccount{FromAddress: sender, ToAddress: to, Amount: coins}, nil
	case typeURLCreatePermanentLockedAccount:
		to, coins, err := soleTransfer(log, sender)
		if err != nil {
			return nil, err
		}
		return &vestingtypes.MsgCreatePermanentLockedAccount{FromAddress: sender, ToAddress: to, Amount: coins}, nil
	}
	if strings.HasPrefix(typeURL, "/cosmos.authz.") {
		return nil, fmt.Errorf("authz needs the original transaction body")
	}
	return nil, fmt.Errorf("unsupported stored type %s", typeURL)
}

// tokenizeDelegatorIs checks that the stored tokenize_shares events name the
// message sender as the delegator. The pre-v24 SDK fork's message event is
// merged with the bank's in older logs, so its sender alone is not taken as
// the delegator: the tokenize event, which the fork writes from the message's
// own delegator field, has to say the same, or the message is not rebuilt.
func tokenizeDelegatorIs(log *indexerTxTypes.LogMessage, sender string) error {
	seen := false
	for _, e := range log.Events {
		if e.Type != eventTokenizeShares {
			continue
		}
		for _, a := range e.Attributes {
			if a.Key != attributeDelegator {
				continue
			}
			if a.Value != sender {
				return fmt.Errorf("tokenize_shares names another delegator than the message sender")
			}
			seen = true
		}
	}
	if !seen {
		return fmt.Errorf("stored message has no tokenize_shares delegator")
	}
	return nil
}

// redeemedShares encodes the share coin the redeem_shares event names as the
// message carries it, so a rebuilt redeem knows its record as an original one
// does. More than one redeem, or a coin that does not parse, names none.
func redeemedShares(log *indexerTxTypes.LogMessage) []byte {
	var out []byte
	for _, e := range log.Events {
		if e.Type != eventRedeemShares {
			continue
		}
		c, err := sdk.ParseCoinNormalized(attrMap(e)[attributeAmount])
		if err != nil || out != nil {
			return nil
		}
		if out, err = c.Marshal(); err != nil {
			return nil
		}
	}
	return out
}

// ReplayableTypeURLs lists the message types ReconstructMsg can rebuild from
// events alone, so a repair can replay them without an archive node.
// The legacy tokenize rebuilds too but is not listed: every one is stored with
// its bytes, and taxrepair adds it to the set it walks from there.
var ReplayableTypeURLs = []string{
	typeURLDelegate,
	typeURLUndelegate,
	typeURLBeginRedelegate,
	typeURLCancelUnbondingDelegation,
	typeURLWithdrawDelegatorReward,
	typeURLGovDeposit,
	typeURLGovSubmitProposal,
	typeURLLegacyGovDeposit,
	typeURLLegacyGovSubmitProposal,
	TypeURLGovCancelProposal,
	TypeURLTokenizeShares,
	TypeURLRedeemTokensForShares,
	TypeURLTransferTokenizeShareRecord,
	TypeURLWithdrawTokenizeShareReward,
	TypeURLWithdrawAllTokenizeShareReward,
	typeURLExecuteContract,
	typeURLInstantiateContract,
	typeURLInstantiateContract2,
	typeURLMigrateContract,
	typeURLIBCTransfer,
	typeURLIBCRecvPacket,
	TypeURLV2RecvPacket,
	typeURLFundCommunityPool,
	typeURLCreateVestingAccount,
	typeURLCreatePermanentLockedAccount,
}

// soleTransfer reads the one bank transfer a community pool funding or a
// vesting account creation makes: the signer pays the whole amount to the
// pool or the new account, and the message body is not stored. Anything other
// than exactly one non-empty transfer from the signer is refused rather than
// guessed.
func soleTransfer(log *indexerTxTypes.LogMessage, sender string) (string, sdk.Coins, error) {
	if sender == "" {
		return "", nil, fmt.Errorf("stored message has no action/sender event")
	}
	runs := transferRuns(log, sender)
	if len(runs) != 1 || runs[0].recipient == "" || runs[0].coins.Empty() || !runs[0].coins.IsValid() {
		return "", nil, fmt.Errorf("stored message does not hold exactly one transfer from its signer")
	}
	return runs[0].recipient, runs[0].coins, nil
}

// StakingPrincipalFromLog exposes the staking principal rule for replay tools
// that classify authz inner messages event by event.
func StakingPrincipalFromLog(log *indexerTxTypes.LogMessage, delegator string) []TaxableEvent {
	return stakingPrincipalEvents(log, delegator, "")
}
