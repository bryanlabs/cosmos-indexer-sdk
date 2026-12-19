package tax

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	sdkmath "cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/DefiantLabs/cosmos-indexer/config"
	indexerTxTypes "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/parsers"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/address"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	disttypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	govv1beta1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1beta1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	transfertypes "github.com/cosmos/ibc-go/v7/modules/apps/transfer/types"
	chantypes "github.com/cosmos/ibc-go/v7/modules/core/04-channel/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MessageTypeURLs is every message type this parser classifies. main() registers
// the same parser instance under each.
var MessageTypeURLs = []string{
	"/cosmos.staking.v1beta1.MsgCreateValidator",
	typeURLFundCommunityPool,
	typeURLCreateVestingAccount,
	typeURLCreatePermanentLockedAccount,
	"/cosmos.vesting.v1beta1.MsgCreatePeriodicVestingAccount",
	"/cosmwasm.wasm.v1.MsgInstantiateContract",
	"/cosmwasm.wasm.v1.MsgInstantiateContract2",
	"/cosmwasm.wasm.v1.MsgMigrateContract",
	"/cosmos.bank.v1beta1.MsgSend",
	"/cosmos.bank.v1beta1.MsgMultiSend",
	typeURLDelegate,
	typeURLUndelegate,
	typeURLBeginRedelegate,
	typeURLCancelUnbondingDelegation,
	typeURLGovDeposit,
	typeURLGovSubmitProposal,
	typeURLLegacyGovDeposit,
	typeURLLegacyGovSubmitProposal,
	typeURLWithdrawDelegatorReward,
	"/cosmos.distribution.v1beta1.MsgWithdrawValidatorCommission",
	typeURLAuthzExec,
	typeURLIBCTransfer,
	typeURLIBCRecvPacket,
	"/ibc.core.channel.v1.MsgTimeout",
	"/ibc.core.channel.v1.MsgTimeoutOnClose",
	"/ibc.core.channel.v1.MsgAcknowledgement",
	typeURLExecuteContract,
	TypeURLWithdrawTokenizeShareReward,
	TypeURLWithdrawAllTokenizeShareReward,
	LegacyTypeURLTokenizeShares,
	LegacyTypeURLRedeemTokensForShares,
	LegacyTypeURLTransferTokenizeShareRecord,
	LegacyTypeURLDisableTokenizeShares,
	LegacyTypeURLEnableTokenizeShares,
	LegacyTypeURLValidatorBond,
	LegacyTypeURLUnbondValidator,
	LegacyTypeURLWithdrawTokenizeShareReward,
	LegacyTypeURLWithdrawAllTokenizeShareReward,
	TypeURLTokenizeShares,
	TypeURLRedeemTokensForShares,
	TypeURLTransferTokenizeShareRecord,
	TypeURLV2RecvPacket,
	TypeURLV2Timeout,
	TypeURLV2Acknowledgement,
	TypeURLTFMint,
	TypeURLTFForceTransfer,
	TypeURLTFBurn,
	TypeURLTFCreateDenom,
	TypeURLCCVRegisterConsumerRewardDenom,
	TypeURLV2SendPacket,
	TypeURLLiquidityCreatePool,
	TypeURLLiquidityDepositWithinBatch,
	TypeURLLiquidityWithdrawWithinBatch,
	TypeURLLiquiditySwapWithinBatch,
}

// Parser implements parsers.MessageParser. One instance handles all the message
// types above.
type Parser struct{ ID string }

func (p *Parser) Identifier() string { return p.ID }

func (p *Parser) ParseMessage(cosmosMsg sdk.Msg, log *indexerTxTypes.LogMessage, cfg config.IndexConfig) (*any, error) {
	if log != nil {
		for _, event := range log.Events {
			if event.Type != "withdraw_rewards" {
				continue
			}
			groups, err := rewardAttributeGroups(event)
			if err != nil {
				return nil, err
			}
			for _, a := range groups {
				if _, err := sdk.ParseCoinsNormalized(a[attributeAmount]); err != nil {
					return nil, fmt.Errorf("tax: malformed withdraw_rewards amount: %w", err)
				}
			}
		}
	}
	state := &classificationState{}
	events := classifyWithState(cosmosMsg, log, state, 0, "")
	// Persist empty results too, so reclassification removes stale rows.
	v := any(events)
	if len(state.issues) != 0 {
		return &v, &ClassificationIncompleteError{Issues: state.issues}
	}
	return &v, nil
}

// classify turns a single message + its event log into taxable events. It's a
// standalone function so MsgExec can recurse into its inner messages.
func classify(cosmosMsg sdk.Msg, log *indexerTxTypes.LogMessage) []TaxableEvent {
	return classifyWithState(cosmosMsg, log, &classificationState{}, 0, "")
}

func classifyWithState(cosmosMsg sdk.Msg, log *indexerTxTypes.LogMessage, state *classificationState, depth int, path string) []TaxableEvent {
	if log == nil {
		log = &indexerTxTypes.LogMessage{}
	}
	var events []TaxableEvent

	switch m := cosmosMsg.(type) {
	// The legacy SDK fork emits the same economic events as x/liquid. Its
	// WithdrawAll emits one aggregate reward event rather than one per record;
	// tokenizeShareRewardEvents handles both without counting module transfers.
	case *LegacyMsgTokenizeShares:
		return classifyWithState(&m.MsgTokenizeShares, log, state, depth, path)
	case *LegacyMsgRedeemTokensForShares:
		return classifyWithState(&m.MsgRedeemTokensForShares, log, state, depth, path)
	case *LegacyMsgTransferTokenizeShareRecord:
		return classifyWithState(&m.MsgTransferTokenizeShareRecord, log, state, depth, path)
	case *LegacyMsgWithdrawTokenizeShareRecordReward:
		return classifyWithState(&m.MsgWithdrawTokenizeShareRecordReward, log, state, depth, path)
	case *LegacyMsgWithdrawAllTokenizeShareRecordReward:
		return classifyWithState(&m.MsgWithdrawAllTokenizeShareRecordReward, log, state, depth, path)
	case *banktypes.MsgSend:
		for _, c := range m.Amount {
			events = append(events, TaxableEvent{
				Category: string(CategoryTransfer),
				FromAddr: m.FromAddress, ToAddr: m.ToAddress,
				Amount: c.Amount.String(), Denom: c.Denom,
			})
		}

	case *banktypes.MsgMultiSend:
		from := ""
		if len(m.Inputs) == 1 {
			from = m.Inputs[0].Address
		}
		for _, out := range m.Outputs {
			for _, c := range out.Coins {
				events = append(events, TaxableEvent{
					Category: string(CategoryTransfer),
					FromAddr: from, ToAddr: out.Address,
					Amount: c.Amount.String(), Denom: c.Denom,
				})
			}
		}

	// Staking delegate/undelegate/redelegate are NOT taxable themselves, but the
	// SDK auto-withdraws pending rewards on each — that reward is income. This
	// auto-withdrawal uses the same withdraw-address routing as an explicit
	// MsgWithdrawDelegatorReward, so it needs the same redirect-safe attribution.
	// The principal itself is recorded too (record-only categories), so a
	// controller can reconcile liquid against bonded balances.
	case *stakingtypes.MsgDelegate:
		events = append(events, withdrawAddressPaid(state, log, m.DelegatorAddress, "delegate", stakingRewardEvents(log, m.DelegatorAddress, "delegate"))...)
		events = append(events, stakingPrincipalEvents(log, m.DelegatorAddress, m.Amount.Denom)...)
	case *stakingtypes.MsgUndelegate:
		events = append(events, withdrawAddressPaid(state, log, m.DelegatorAddress, "undelegate", stakingRewardEvents(log, m.DelegatorAddress, "undelegate"))...)
		events = append(events, stakingPrincipalEvents(log, m.DelegatorAddress, m.Amount.Denom)...)
	case *stakingtypes.MsgBeginRedelegate:
		events = append(events, withdrawAddressPaid(state, log, m.DelegatorAddress, "redelegate", stakingRewardEvents(log, m.DelegatorAddress, "redelegate"))...)
		events = append(events, stakingPrincipalEvents(log, m.DelegatorAddress, m.Amount.Denom)...)
	case *stakingtypes.MsgCancelUnbondingDelegation:
		events = append(events, withdrawAddressPaid(state, log, m.DelegatorAddress, "cancel_unbonding", delegatorRewardEvents(log, m.DelegatorAddress, "cancel_unbonding"))...)
		events = append(events, stakingPrincipalEvents(log, m.DelegatorAddress, m.Amount.Denom)...)

	// A new validator's self-bond is staking principal like any delegation. The
	// SDK emits create_validator rather than delegate, so the amount comes from
	// the message.
	case *stakingtypes.MsgCreateValidator:
		delegator := m.DelegatorAddress
		if delegator == "" {
			delegator = accountForValidator(m.ValidatorAddress)
		}
		if m.Value.IsPositive() && delegator != "" {
			events = append(events, TaxableEvent{
				Category: string(CategoryDelegate), FromAddr: delegator,
				Amount: m.Value.Amount.String(), Denom: m.Value.Denom, ValidatorAddress: m.ValidatorAddress,
			})
		}

	// Funding the community pool gives coins away with nothing in return.
	case *disttypes.MsgFundCommunityPool:
		for _, c := range m.Amount {
			events = append(events, TaxableEvent{
				Category: string(CategoryTransfer), FromAddr: m.Depositor, ToAddr: distributionModuleAddress,
				Amount: c.Amount.String(), Denom: c.Denom, Detail: detailJSON(map[string]string{detailProtocol: "community_pool"}),
			})
		}

	// Creating a vesting account moves the full grant to the new account up
	// front; vesting only restricts when it can be spent.
	case *vestingtypes.MsgCreateVestingAccount:
		events = append(events, coinTransfers(m.FromAddress, m.ToAddress, m.Amount)...)
	case *vestingtypes.MsgCreatePermanentLockedAccount:
		events = append(events, coinTransfers(m.FromAddress, m.ToAddress, m.Amount)...)
	case *vestingtypes.MsgCreatePeriodicVestingAccount:
		total := sdk.NewCoins()
		for _, period := range m.VestingPeriods {
			total = total.Add(period.Amount...)
		}
		events = append(events, coinTransfers(m.FromAddress, m.ToAddress, total)...)

	// Instantiating or migrating a contract runs contract code that can sell,
	// mint or distribute just like an execute.
	case *wasmtypes.MsgInstantiateContract:
		events = append(events, wasmEvents(log, m.Sender, state)...)
	case *wasmtypes.MsgInstantiateContract2:
		events = append(events, wasmEvents(log, m.Sender, state)...)
	case *wasmtypes.MsgMigrateContract:
		events = append(events, wasmEvents(log, m.Sender, state)...)

	// Governance deposits are refundable, so record-only.
	case *govv1.MsgDeposit:
		events = append(events, govDepositEvents(log, m.Depositor)...)
	case *govv1.MsgSubmitProposal:
		events = append(events, govDepositEvents(log, m.Proposer)...)
	case *govv1beta1.MsgDeposit:
		events = append(events, govDepositEvents(log, m.Depositor)...)
	case *govv1beta1.MsgSubmitProposal:
		events = append(events, govDepositEvents(log, m.Proposer)...)

	// Tokenizing or redeeming LSM shares auto-withdraws the delegator's pending
	// rewards exactly like a delegate does, and redeeming also settles the
	// record's accrued reward through withdraw_tokenize_share_reward. Both are
	// income; the conversion itself is record-only.
	case *MsgTokenizeShares:
		events = append(events, withdrawAddressPaid(state, log, m.DelegatorAddress, "tokenize", delegatorRewardEvents(log, m.DelegatorAddress, "tokenize"))...)
		events = append(events, lsmRecordEvents(log, m.DelegatorAddress)...)
	case *MsgRedeemTokensForShares:
		events = append(events, redeemOwnRewardEvents(log, m.DelegatorAddress, m.AmountRaw)...)
		payee := redeemRecordPayee(log, m.DelegatorAddress)
		for _, e := range tokenizeShareRewardEvents(log, m.DelegatorAddress, shareDenomValidator(m.AmountRaw)) {
			e.RewardTrigger = "redeem"
			e.ToAddr = payee
			events = append(events, e)
		}
		events = append(events, lsmRecordEvents(log, m.DelegatorAddress)...)
	case *MsgTransferTokenizeShareRecord:
		events = append(events, lsmRecordEvents(log, m.Sender)...)

	case *disttypes.MsgWithdrawDelegatorReward:
		events = append(events, withdrawAddressPaid(state, log, m.DelegatorAddress, actionClaim, delegatorRewardEvents(log, m.DelegatorAddress, actionClaim))...)

	case *disttypes.MsgWithdrawValidatorCommission:
		credits := receivedCoinsByReceiver(log)
		if len(credits) == 0 {
			credits = transfersFromSender(log, distributionModuleAddress)
		}
		for recv, coins := range credits {
			for _, c := range coins {
				events = append(events, TaxableEvent{
					Category: string(CategoryCommission),
					ToAddr:   recv,
					Amount:   c.Amount.String(), Denom: c.Denom,
					ValidatorAddress: m.ValidatorAddress, RewardTrigger: "commission",
				})
			}
		}

	// Liquid Staking Module reward withdrawals. The amount is not on the
	// message, and delegatorRewardEvents cannot be reused here: LSM pays the
	// record's module account first and then forwards to the owner, so summing
	// coin_received counts the same reward twice and picks up the tip payee. The
	// module emits withdraw_tokenize_share_reward with the settled amount per
	// record, which is the authoritative figure.
	case *MsgWithdrawTokenizeShareRecordReward:
		events = append(events, tokenizeShareRewardEvents(log, m.OwnerAddress, "")...)

	case *MsgWithdrawAllTokenizeShareRecordReward:
		events = append(events, tokenizeShareRewardEvents(log, m.OwnerAddress, "")...)

	case *authz.MsgExec:
		events = classifyAuthz(m, log, state, depth, path)

	case *transfertypes.MsgTransfer:
		trigger, detail := ibcMemoIntent(m.Memo)
		if detail == nil {
			detail = map[string]string{}
		}
		for key, value := range OutboundPacketDetail(log, m) {
			detail[key] = value
		}
		events = append(events, TaxableEvent{
			Category: string(CategoryIBCOut),
			FromAddr: m.Sender, ToAddr: m.Receiver,
			Amount: m.Token.Amount.String(), Denom: m.Token.Denom,
			RewardTrigger: trigger, Detail: detailJSON(detail),
		})

	// CosmWasm contract calls. The dominant taxable case on Cosmos Hub is NFT
	// marketplace sales (Stargaze Marketplace v2), which emit an authoritative
	// wasm-finalize-sale event carrying the asset, price, seller and buyer.
	// Beyond sales, the Hub's contracts run auctions, vaults, voting locks,
	// reward distributors, raffles and name services; see protocols.go.
	case *wasmtypes.MsgExecuteContract:
		events = append(events, wasmEvents(log, m.Sender, state)...)

	// A tokenfactory mint credits the recipient with newly created coins, which
	// is an acquisition for them. Cosmos Hub's observed traffic is STARS
	// distributed this way. Amount and recipient are both on the message.
	case *MsgTFMint:
		if m.Amount != "" && m.Denom != "" {
			events = append(events, TaxableEvent{
				Category: string(CategoryTransfer),
				FromAddr: m.Sender, ToAddr: m.Recipient(),
				Amount: m.Amount, Denom: m.Denom,
			})
		}

	// A burn first moves the coins from the holder to the tokenfactory module,
	// so the holder's disposal is that transfer. Read it from the events: the
	// message does not say whose coins went when burnFromAddress is empty.
	case *MsgTFBurn:
		from := m.BurnFromAddress
		if from == "" {
			from = m.Sender
		}
		for to, coins := range transfersFromSender(log, from) {
			events = append(events, coinTransfers(from, to, coins)...)
		}

	// Creating a denom charges a creation fee (10 ATOM on Cosmos Hub, paid to
	// the community pool) with nothing coming back.
	case *MsgTFCreateDenom:
		for to, coins := range transfersFromSender(log, m.Sender) {
			for _, c := range coins {
				events = append(events, TaxableEvent{
					Category: string(CategoryExpense), FromAddr: m.Sender, ToAddr: to,
					Amount: c.Amount.String(), Denom: c.Denom, RewardTrigger: "denom_creation_fee",
				})
			}
		}

	// Registering a consumer reward denom (ICS v1 to v3) charged the depositor
	// a fee (10 ATOM on Cosmos Hub) paid to the community pool, with nothing
	// coming back.
	case *MsgRegisterConsumerRewardDenom:
		for _, c := range transfersFromSender(log, m.Depositor)[distributionModuleAddress] {
			events = append(events, TaxableEvent{
				Category: string(CategoryExpense), FromAddr: m.Depositor, ToAddr: distributionModuleAddress,
				Amount: c.Amount.String(), Denom: c.Denom, RewardTrigger: TriggerConsumerRewardDenomFee,
				Detail: detailJSON(map[string]string{detailProtocol: detailCommunityPool, "consumer_reward_denom": m.Denom}),
			})
		}

	// An admin moving someone else's coins is still a movement for both sides.
	case *MsgTFForceTransfer:
		if m.Amount != "" && m.Denom != "" {
			events = append(events, TaxableEvent{
				Category: string(CategoryTransfer),
				FromAddr: m.TransferFromAddress, ToAddr: m.TransferToAddress,
				Amount: m.Amount, Denom: m.Denom,
			})
		}

	// IBC channel v2 receive: an inbound transfer, same as the v1 case below.
	// The amount comes from the fungible_token_packet event rather than the
	// packet payload, because v2 payloads on Cosmos Hub arrive solidity-ABI
	// encoded from the Ethereum bridge. See tax/ibcv2.go.
	case *MsgRecvPacketV2:
		received, issues := ibcV2ReceiveEvents(log, m.Packet)
		state.issues = append(state.issues, issues...)
		for _, e := range received {
			if isSkipRouterHop(log, e.ToAddr) {
				e.RewardTrigger = triggerSkipForward
				e.Detail = detailJSON(map[string]string{detailProtocol: contractNameSkipGo, detailRoutedFromHub: attributeTrue})
			}
			events = append(events, e)
		}
		events = append(events, skipForwardEvents(log)...)

	// IBC channel v2 send: an outbound transfer, same as v1 MsgTransfer. The
	// payload is solidity-ABI encoded for the Ethereum bridge, so the amount,
	// denom and receiver come from the transfer module's ibc_transfer event.
	case *MsgSendPacketV2:
		sent, issues := ibcV2SendEvents(log, m)
		events = append(events, sent...)
		state.issues = append(state.issues, issues...)

	// Gravity DEX. Batch messages only escrow the sender's coins; the batch
	// settles at the end of the block, so their rows come from block events.
	// Creating a pool settles at once. See tax/liquidity.go.
	case *MsgLiquidityCreatePool:
		created, issues := liquidityCreatePoolEvents(log, m)
		events = append(events, created...)
		state.issues = append(state.issues, issues...)
	case *MsgLiquidityDepositWithinBatch, *MsgLiquidityWithdrawWithinBatch, *MsgLiquiditySwapWithinBatch:

	case *chantypes.MsgTimeout:
		refunded, issues := ibcV1RefundEvents(log, m.Packet, true, nil)
		events = append(events, refunded...)
		state.issues = append(state.issues, issues...)
	case *chantypes.MsgTimeoutOnClose:
		refunded, issues := ibcV1RefundEvents(log, m.Packet, true, nil)
		events = append(events, refunded...)
		state.issues = append(state.issues, issues...)
	case *chantypes.MsgAcknowledgement:
		refunded, issues := ibcV1RefundEvents(log, m.Packet, false, m.Acknowledgement)
		events = append(events, refunded...)
		state.issues = append(state.issues, issues...)
	case *MsgTimeoutV2:
		refunded, issues := ibcV2RefundEvents(log, m.Packet, true)
		events = append(events, refunded...)
		state.issues = append(state.issues, issues...)
	case *MsgAcknowledgementV2:
		if !isV2ErrorAcknowledgement(m.AcknowledgementRaw) {
			break
		}
		refunded, issues := ibcV2RefundEvents(log, m.Packet, false)
		events = append(events, refunded...)
		state.issues = append(state.issues, issues...)

	case *chantypes.MsgRecvPacket:
		if m.Packet.GetDestPort() == icaHostPort {
			events = append(events, icaHostEvents(m.Packet, log, state, depth)...)
			break
		}
		// An NFT bridge packet lands on a wasm.<ics721> port and carries
		// NonFungibleTokenPacketData instead of coins.
		if strings.HasPrefix(m.Packet.GetDestPort(), "wasm.") {
			var nft nftPacketData
			if err := json.Unmarshal(m.Packet.GetData(), &nft); err == nil && len(nft.TokenIDs) > 0 {
				events = append(events, ics721ReceiveEvents(log, nft)...)
			}
			break
		}
		var data transfertypes.FungibleTokenPacketData
		if err := json.Unmarshal(m.Packet.GetData(), &data); err != nil {
			data = transfertypes.FungibleTokenPacketData{}
		}
		received, issues := ibcV1ReceiveEvents(log, m.Packet, data)
		state.issues = append(state.issues, issues...)
		if len(received) == 0 {
			break
		}
		e := received[0]
		if isSkipRouterHop(log, data.Receiver) {
			e.RewardTrigger = triggerSkipForward
			e.Detail = detailJSON(map[string]string{detailProtocol: contractNameSkipGo, detailRoutedFromHub: attributeTrue})
		} else if trigger, detail := ibcMemoIntent(data.Memo); trigger != "" {
			e.RewardTrigger = trigger
			e.Detail = detailJSON(detail)
		}
		events = append(events, e)
		events = append(events, skipForwardEvents(log)...)
	}

	// Supplement rows of contract messages go after every other row of the
	// top-level message, so adding them never moves an existing row.
	if depth == 0 && len(state.late) != 0 {
		events = append(events, state.late...)
		state.late = nil
	}
	// Withdraw-address movements go after those, so they never move an
	// existing row either.
	if depth == 0 && len(state.paid) != 0 {
		events = append(events, state.paid...)
		state.paid = nil
	}
	if depth == 0 && state.withdrawals != 0 {
		anchorWithdrawalMoves(events)
	}
	return events
}

// wasmEvents is a contract message's known-pattern rows. Its supplement rows
// wait in state until the top-level message is done. A contract message
// inside a MsgExec gets the supplement the stored log alone gives, with no
// signer, so the repair, which never sees the granter, writes the same rows.
func wasmEvents(log *indexerTxTypes.LogMessage, sender string, state *classificationState) []TaxableEvent {
	if state.authz > 0 {
		known := wasmExecuteEvents(log, sender, "")
		if !state.unsplitAuthz {
			state.late = append(state.late, WasmSupplementForLog(log, "")...)
		}
		return known
	}
	known := wasmExecuteEvents(log, sender, sender)
	state.late = append(state.late, wasmSupplementEvents(log, sender, known)...)
	return known
}

func (p *Parser) IndexMessage(dataset *any, db *gorm.DB, message models.Message, _ []parsers.MessageEventWithAttributes, cfg config.IndexConfig) error {
	events, ok := (*dataset).([]TaxableEvent)
	if !ok {
		return errors.New("tax: unexpected dataset type")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for i := range events {
			boundIndexedFields(&events[i])
			events[i].MessageID = message.ID
			events[i].SubIndex = i
			events[i].BlockHeight = message.Tx.Block.Height
			events[i].Timestamp = message.Tx.Block.TimeStamp
			events[i].TxHash = message.Tx.Hash
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "message_id"}, {Name: "sub_index"}},
				DoUpdates: clause.AssignmentColumns([]string{"category", attributeAmount, attributeDenom, "asset", "from_addr", "to_addr", "block_height", "timestamp", "tx_hash", "validator_address", "reward_trigger", "detail"}),
			}).Create(&events[i]).Error; err != nil {
				return err
			}
		}
		return tx.Where("message_id = ? AND sub_index >= ?", message.ID, len(events)).Delete(&TaxableEvent{}).Error
	})
}

// maxIndexedField bounds the taxable_events columns that carry a btree index.
// Postgres refuses an index entry over a few kilobytes, and the counterparty
// on an IBC transfer is whatever string the sender typed: spam transfers carry
// receivers of 600 kB, which failed the whole block. No real address comes
// near the bound, so a longer value, or one Postgres text cannot hold, is kept
// as a readable prefix plus the SHA-256 of the whole string. That stays unique,
// never matches a wallet, and leaves the coin movement of the real sender in
// place; the full string remains in the message's own event attributes.
const maxIndexedField = 512

func boundIndexed(s string) string {
	if len(s) <= maxIndexedField && utf8.ValidString(s) && !strings.ContainsRune(s, 0) {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	prefix := s
	if len(prefix) > 64 {
		prefix = prefix[:64]
	}
	prefix = strings.ReplaceAll(strings.ToValidUTF8(prefix, ""), "\x00", "")
	return prefix + "...sha256:" + hex.EncodeToString(sum[:])
}

// BoundIndexedFields applies the bound IndexMessage applies to the indexed
// columns, for a repair that writes rows the parser produced.
func BoundIndexedFields(e *TaxableEvent) { boundIndexedFields(e) }

func boundIndexedFields(e *TaxableEvent) {
	e.FromAddr = boundIndexed(e.FromAddr)
	e.ToAddr = boundIndexed(e.ToAddr)
	e.Asset = boundIndexed(e.Asset)
	e.ValidatorAddress = boundIndexed(e.ValidatorAddress)
}

// nftSaleEvents turns each wasm-finalize-sale event (CosmWasm NFT marketplace,
// e.g. Stargaze Marketplace v2) into a taxable NFT sale: the seller disposes the
// NFT for `price` of `denom`, the buyer (nft_recipient) acquires it. One event
// holds both parties; direction is derived per-address at export time.
func nftSaleEvents(log *indexerTxTypes.LogMessage) []TaxableEvent {
	var out []TaxableEvent
	for _, ev := range log.Events {
		if ev.Type != "wasm-finalize-sale" {
			continue
		}
		var collection, tokenID, denom, price, seller, buyer string
		for _, a := range ev.Attributes {
			switch a.Key {
			case "collection":
				collection = a.Value
			case "token_id":
				tokenID = a.Value
			case attributeDenom:
				denom = a.Value
			case "price":
				price = a.Value
			case "seller_recipient":
				seller = a.Value
			case "nft_recipient":
				buyer = a.Value
			}
		}
		if price == "" || collection == "" {
			continue
		}
		out = append(out, TaxableEvent{
			Category: string(CategoryNFTSale),
			FromAddr: seller, ToAddr: buyer,
			Amount: price, Denom: denom,
			Asset: collection + "/" + tokenID,
		})
	}
	return out
}

// swapHop is one CosmWasm DEX swap event: the address that offered the coin,
// the address the pool paid, and the two coins.
type swapHop struct {
	sender, receiver        string
	offerDenom, offerAmount string
	askDenom, returnAmount  string
}

// swapEvents turns each CosmWasm DEX swap (wasm event, action=swap) into two
// taxable legs: a disposal of the offered asset by its owner and an
// acquisition of the returned asset by the receiver (a crypto-to-crypto
// trade). A router's hops are one trade: when a hop pays the router exactly
// the coin the router offers to the next hop, the coin in between was never
// the wallet's, so the hops collapse into the coin the wallet sent and the
// coin it received. The signer is empty when only the stored log is known (an
// authz inner message), and the owner then comes from the log alone.
// Whenever the log does not show who paid for the offer, a hop keeps the
// receiver as its owner and is not collapsed, as before the sender was read.
func swapEvents(log *indexerTxTypes.LogMessage, signer string) []TaxableEvent {
	var hops []swapHop
	for _, ev := range log.Events {
		if ev.Type != eventWasm {
			continue
		}
		a := attrMap(ev)
		if a[attributeAction] != string(CategorySwap) {
			continue
		}
		if a[attributeReceiver] == "" || a["offer_asset"] == "" || a["ask_asset"] == "" {
			continue
		}
		hops = append(hops, swapHop{
			sender: a[attributeSender], receiver: a[attributeReceiver],
			offerDenom: a["offer_asset"], offerAmount: a["offer_amount"],
			askDenom: a["ask_asset"], returnAmount: a["return_amount"],
		})
	}
	var out []TaxableEvent
	paid := &offerPayments{log: log}
	for i := 0; i < len(hops); {
		first := hops[i]
		owner, n := swapTrade(paid, hops[i:], signer)
		last := hops[i+n-1]
		i += n
		// Disposal: the offered asset leaves its owner.
		out = append(out, TaxableEvent{
			Category: string(CategorySwap),
			FromAddr: owner,
			Amount:   first.offerAmount, Denom: first.offerDenom,
		})
		// Acquisition: the returned asset arrives.
		out = append(out, TaxableEvent{
			Category: string(CategorySwap),
			ToAddr:   last.receiver,
			Amount:   last.returnAmount, Denom: last.askDenom,
		})
	}
	return out
}

// swapTrade is the owner of the trade that starts at hops[0] and how many
// hops it spans. With a signer, the signer owns it when it was the first
// hop's sender or paid that sender at least the offer. Without one, the last
// receiver owns it when it was the first sender or paid that sender at least
// the offer. Otherwise it is the first hop alone, owned by its receiver. A
// trade owned by a payment uses that much of it up, a single hop back to
// the payer included, so one payment never owns more trades than it paid
// for. An uncovered first hop whose receiver already used up what it paid
// that hop's sender of that coin is the sender's to dispose; the receiver
// keeps the acquisition.
func swapTrade(paid *offerPayments, hops []swapHop, signer string) (string, int) {
	first := hops[0]
	if signer != "" {
		if first.sender == "" || (first.sender != signer && !paid.covers(signer, first)) {
			return paid.fallbackOwner(first), 1
		}
		if first.sender != signer {
			paid.spend(signer, first)
		}
		n := 1
		for n < len(hops) && hops[n-1].receiver != signer && routerHop(hops[n-1], hops[n]) {
			n++
		}
		return signer, n
	}
	n := 1
	for n < len(hops) && routerHop(hops[n-1], hops[n]) {
		n++
	}
	for ; n > 1; n-- {
		owner := hops[n-1].receiver
		if first.sender == "" || (first.sender != owner && !paid.covers(owner, first)) {
			continue
		}
		through := false
		for _, h := range hops[:n-1] {
			through = through || h.receiver == owner
		}
		if !through {
			if first.sender != owner {
				paid.spend(owner, first)
			}
			return owner, n
		}
	}
	if first.sender != "" && first.sender != first.receiver && paid.covers(first.receiver, first) {
		paid.spend(first.receiver, first)
		return first.receiver, 1
	}
	return paid.fallbackOwner(first), 1
}

// fallbackOwner owns a first hop no payment covers: its receiver, unless the
// receiver paid the sender this coin and an earlier trade used that payment
// up, when the sender disposes the offer.
func (p *offerPayments) fallbackOwner(h swapHop) string {
	if h.sender != "" && h.sender != h.receiver && p.consumed[[3]string{h.receiver, h.sender, h.offerDenom}] && !p.covers(h.receiver, h) {
		return h.sender
	}
	return h.receiver
}

// offerPayments is what each payer sent each hop sender of each coin in one
// message and has not yet been matched to a trade's offer.
type offerPayments struct {
	log      *indexerTxTypes.LogMessage
	left     map[[3]string]sdkmath.Int
	consumed map[[3]string]bool
}

func (p *offerPayments) remaining(payer string, h swapHop) sdkmath.Int {
	key := [3]string{payer, h.sender, h.offerDenom}
	if v, ok := p.left[key]; ok {
		return v
	}
	if p.left == nil {
		p.left = map[[3]string]sdkmath.Int{}
	}
	sum := sdkmath.ZeroInt()
	for _, c := range coinsBetween(p.log, payer, h.sender) {
		if c.Denom == h.offerDenom {
			sum = sum.Add(c.Amount)
		}
	}
	p.left[key] = sum
	return sum
}

// covers reports whether payer sent the hop's sender at least the offered
// amount of the offered coin in this message, beyond what earlier trades
// used up.
func (p *offerPayments) covers(payer string, h swapHop) bool {
	offer, ok := sdkmath.NewIntFromString(h.offerAmount)
	if !ok || !offer.IsPositive() {
		return false
	}
	return p.remaining(payer, h).GTE(offer)
}

// spend uses up the hop's offer from what payer sent its sender.
func (p *offerPayments) spend(payer string, h swapHop) {
	offer, ok := sdkmath.NewIntFromString(h.offerAmount)
	if !ok {
		return
	}
	key := [3]string{payer, h.sender, h.offerDenom}
	left := p.remaining(payer, h)
	if left.IsPositive() && offer.IsPositive() {
		if p.consumed == nil {
			p.consumed = map[[3]string]bool{}
		}
		p.consumed[key] = true
	}
	p.left[key] = left.Sub(offer)
}

// routerHop reports whether next continues the trade of h: h paid a router,
// and the router offered exactly that coin to next.
func routerHop(h, next swapHop) bool {
	if h.receiver == "" || h.receiver != next.sender || h.askDenom != next.offerDenom {
		return false
	}
	got, ok := sdkmath.NewIntFromString(h.returnAmount)
	return ok && got.IsPositive() && h.returnAmount == next.offerAmount
}

// stargazeMigrationSupervisor is the migration_supervisor of every
// cw721-migration collection (codes 416, 434 and 591) Stargaze used to move
// its NFTs onto Cosmos Hub from 2026-03-17. It minted each token a Stargaze
// holder already owned by executing mint on the collection itself. Its other
// mints go through the collection's vending minter and are paid like anyone
// else's. On the 1,605,731 mints indexed for 2026 this split matched the
// collections' own is_airdropped_token answer for every token.
const stargazeMigrationSupervisor = "cosmos1s8qx0zvz8yd6e4x0mqmqf7fr9vvfn6226hkvrq"

// nftMintEvents turns each CosmWasm NFT mint (wasm event, action=mint) into an
// acquisition for the owner, with the mint cost (coins the owner spent in this
// message) as the basis. A Stargaze migration mint is not an acquisition: the
// holder already owned the token on Stargaze, so it is an nft_transfer in
// that keeps the Stargaze purchase as its basis and acquired date.
func nftMintEvents(log *indexerTxTypes.LogMessage, sender string) []TaxableEvent {
	var out []TaxableEvent
	called := calledContract(log)
	for _, ev := range log.Events {
		if ev.Type != eventWasm {
			continue
		}
		a := attrMap(ev)
		if a[attributeAction] != "mint" || a["token_id"] == "" {
			continue
		}
		owner := a["owner"]
		if owner == "" {
			owner = a["minter"]
		}
		collection := a[attributeContractAddress]
		if sender == stargazeMigrationSupervisor && collection == called {
			out = append(out, TaxableEvent{
				Category:      string(CategoryNFTTransfer),
				ToAddr:        owner,
				Asset:         collection + "/" + a["token_id"],
				RewardTrigger: TriggerStargazeMigration,
				Detail:        contractDetail(collection, map[string]string{detailProtocol: contractNameStargaze, "migrated_from": "stargaze-1"}),
			})
			continue
		}
		// Mint cost = what the owner spent in this message (the mint price).
		cost := coinsSpentBy(log, owner)
		amount, denom := "", ""
		if len(cost) > 0 {
			amount, denom = cost[0].Amount.String(), cost[0].Denom
		}
		out = append(out, TaxableEvent{
			Category: string(CategoryNFTMint),
			ToAddr:   owner,
			Amount:   amount, Denom: denom,
			Asset: collection + "/" + a["token_id"],
		})
	}
	return out
}

// calledContract is the contract the message itself executed: the first
// execute event belongs to the top-level call, later ones to submessages.
func calledContract(log *indexerTxTypes.LogMessage) string {
	for _, ev := range log.Events {
		if ev.Type == "execute" {
			return attrMap(ev)[attributeContractAddress]
		}
	}
	return ""
}

// attrMap flattens an event's attributes into a map.
func attrMap(ev indexerTxTypes.LogMessageEvent) map[string]string {
	m := make(map[string]string, len(ev.Attributes))
	for _, a := range ev.Attributes {
		m[a.Key] = a.Value
	}
	return m
}

// coinsSpentBy sums the coins debited from target via coin_spent events.
func coinsSpentBy(log *indexerTxTypes.LogMessage, target string) sdk.Coins {
	total := sdk.NewCoins()
	for _, ev := range log.Events {
		if ev.Type != "coin_spent" {
			continue
		}
		for _, r := range attrRecords(ev, "spender", attributeAmount) {
			if _, ok := r[attributeAmount]; !ok || r["spender"] != target {
				continue
			}
			if coins, err := sdk.ParseCoinsNormalized(r[attributeAmount]); err == nil {
				total = total.Add(coins...)
			}
		}
	}
	return total
}

// attrRecords splits an event's keys attributes into records. A record ends
// when one of its keys appears again, so merged legacy events (repeated
// records) and contract-executed messages (attributes in alphabetical
// order, amount first) both pair each address with its own amount. Other
// keys are ignored.
func attrRecords(ev indexerTxTypes.LogMessageEvent, keys ...string) []map[string]string {
	var out []map[string]string
	cur := map[string]string{}
	for _, a := range ev.Attributes {
		if !slices.Contains(keys, a.Key) {
			continue
		}
		if _, dup := cur[a.Key]; dup {
			out = append(out, cur)
			cur = map[string]string{}
		}
		cur[a.Key] = a.Value
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// delegatorRewardEvents reads only distribution's authoritative withdraw_rewards
// events. coin_received also includes principal credited to staking pools and
// must never be used to infer rewards. Attribute income to the event's delegator
// even when its payment is redirected to a different withdrawal address.
// Redelegation may withdraw from BOTH validators; retain each event separately.
func delegatorRewardEvents(log *indexerTxTypes.LogMessage, delegator, trigger string) []TaxableEvent {
	return delegatorRewardEventsExcept(log, delegator, trigger, nil)
}

// delegatorRewardEventsExcept is delegatorRewardEvents with a filter over
// delegator-less groups: keep reports whether the group is the delegator's
// and the validator to book it under.
func delegatorRewardEventsExcept(log *indexerTxTypes.LogMessage, delegator, trigger string, keep func(group map[string]string, coins sdk.Coins) (bool, string)) []TaxableEvent {
	var out []TaxableEvent
	if log == nil {
		return out
	}
	for _, event := range log.Events {
		if event.Type != "withdraw_rewards" {
			continue
		}
		groups, err := rewardAttributeGroups(event)
		if err != nil {
			continue
		}
		for _, a := range groups {
			// Older SDKs omit the delegator, so use the message's delegator.
			if a[attributeDelegator] != "" && a[attributeDelegator] != delegator {
				continue
			}
			coins, err := sdk.ParseCoinsNormalized(a[attributeAmount])
			if err != nil {
				continue
			}
			validator := a[attributeValidator]
			if keep != nil && a[attributeDelegator] == "" {
				ok, v := keep(a, coins)
				if !ok {
					continue
				}
				validator = v
			}
			for _, coin := range coins {
				if !coin.IsPositive() {
					continue
				}
				out = append(out, TaxableEvent{
					Category: string(CategoryReward), ToAddr: delegator,
					Amount: coin.Amount.String(), Denom: coin.Denom,
					ValidatorAddress: validator, RewardTrigger: trigger,
				})
			}
		}
	}
	return out
}

// stakingRewardEvents reads the reward a delegate, undelegate or redelegate
// withdrew for the delegator. Before the Hub's SDK emitted withdraw_rewards
// for that automatic withdrawal (SDK 0.42, and 0.44 and 0.45 into 2023) its
// only trace is the distribution module's transfer, so a log with no
// withdraw_rewards event at all reads those transfers instead. A redelegation
// withdraws from the source validator and then from the destination when the
// delegator already had stake there; a single transfer could be either, so it
// carries no validator.
func stakingRewardEvents(log *indexerTxTypes.LogMessage, delegator, trigger string) []TaxableEvent {
	if log == nil {
		return nil
	}
	var validators []string
	for _, ev := range log.Events {
		a := attrMap(ev)
		switch ev.Type {
		case eventWithdrawRewards:
			return delegatorRewardEvents(log, delegator, trigger)
		case string(CategoryDelegate), eventUnbond:
			validators = []string{a[attributeValidator]}
		case string(CategoryRedelegate):
			validators = []string{a["source_validator"], a["destination_validator"]}
		}
	}
	runs := transferRuns(log, distributionModuleAddress)
	var out []TaxableEvent
	for i, p := range runs {
		validator := ""
		if len(runs) == len(validators) {
			validator = validators[i]
		}
		for _, coin := range p.coins {
			if !coin.IsPositive() {
				continue
			}
			out = append(out, TaxableEvent{
				Category: string(CategoryReward), ToAddr: delegator,
				Amount: coin.Amount.String(), Denom: coin.Denom,
				ValidatorAddress: validator, RewardTrigger: trigger,
			})
		}
	}
	return out
}

// redeemOwnRewardEvents reads the redeeming delegator's own reward. SDK 0.45
// names no delegator on withdraw_rewards, so the redeemed record's withdrawal
// from its validator looks like the delegator's. Those coins are paid to the
// record's module account, which either forwards them inside the
// tokenize-share total or keeps them until the owner withdraws the record's
// reward later; either way they are not the delegator's reward here. Each
// distribution payment to the record account drops one group of exactly that
// amount. When the same amount also went to another account and the groups of
// that amount name different validators, which group was the record's is
// unproven, so the kept ones carry no validator.
func redeemOwnRewardEvents(log *indexerTxTypes.LogMessage, delegator string, rawShares []byte) []TaxableEvent {
	_, recordID := shareDenomRecord(rawShares)
	if log == nil || recordID == "" {
		return delegatorRewardEvents(log, delegator, "redeem")
	}
	record := lsmRecordAccount(recordID)
	recordPaid, otherPaid := map[string]int{}, map[string]int{}
	for _, p := range transferRuns(log, distributionModuleAddress) {
		if p.recipient == record {
			recordPaid[p.coins.String()]++
		} else {
			otherPaid[p.coins.String()]++
		}
	}
	validators := map[string]map[string]bool{}
	for _, ev := range log.Events {
		if ev.Type != "withdraw_rewards" {
			continue
		}
		groups, err := rewardAttributeGroups(ev)
		if err != nil {
			continue
		}
		for _, g := range groups {
			if g[attributeDelegator] != "" {
				continue
			}
			if coins, err := sdk.ParseCoinsNormalized(g[attributeAmount]); err == nil {
				k := coins.String()
				if validators[k] == nil {
					validators[k] = map[string]bool{}
				}
				validators[k][g[attributeValidator]] = true
			}
		}
	}
	dropped := map[string]int{}
	return delegatorRewardEventsExcept(log, delegator, "redeem", func(g map[string]string, coins sdk.Coins) (bool, string) {
		k := coins.String()
		if dropped[k] < recordPaid[k] {
			dropped[k]++
			return false, ""
		}
		if recordPaid[k] > 0 && otherPaid[k] > 0 && len(validators[k]) > 1 {
			return true, ""
		}
		return true, g[attributeValidator]
	})
}

// redeemRecordPayee returns the account a redeem's record settlement belongs
// to. The record pays its owner's withdraw address, and the redeemer is often
// not the owner: share tokens change hands, records are transferred, and an
// interchain-account redeem by a liquid staking provider never owns the
// record. On mainnet such a payee is the record's tokenizer or an account
// the record was transferred to. The redeemer keeps the row when it is the
// payee or the payee also received the redeemer's own reward, which marks it
// as the redeemer's withdraw address; two payees prove neither.
func redeemRecordPayee(log *indexerTxTypes.LogMessage, redeemer string) string {
	payee := ""
	for _, ev := range log.Events {
		if ev.Type != eventWithdrawTokenizeShareReward {
			continue
		}
		for _, a := range ev.Attributes {
			if a.Key != attributeWithdrawAddress {
				continue
			}
			if payee != "" && payee != a.Value {
				return redeemer
			}
			payee = a.Value
		}
	}
	if payee == "" || payee == redeemer {
		return redeemer
	}
	for _, p := range transferRuns(log, distributionModuleAddress) {
		if p.recipient == payee {
			return redeemer
		}
	}
	return payee
}

// lsmRecordAccount is the module account that holds a tokenize-share record's
// delegation and collects its rewards: address.Module("lsm",
// "tokenizeshare_<record id>").
func lsmRecordAccount(recordID string) string {
	return sdk.AccAddress(address.Module("lsm", []byte("tokenizeshare_"+recordID))).String()
}

// Older SDK ABCI logs combine same-type events into one ordered attribute list.
// Split repeated reward fields instead of flattening away all but the last
// validator. Modern per-event logs are the single-group case. Delegator was
// absent in older SDKs; the message supplies that identity in that case.
func rewardAttributeGroups(event indexerTxTypes.LogMessageEvent) ([]map[string]string, error) {
	var groups []map[string]string
	current := map[string]string{}
	flush := func() error {
		if len(current) == 0 {
			return nil
		}
		if _, ok := current[attributeAmount]; !ok || current[attributeValidator] == "" {
			return errors.New("tax: incomplete withdraw_rewards event")
		}
		groups = append(groups, current)
		current = map[string]string{}
		return nil
	}
	for _, a := range event.Attributes {
		if a.Key != attributeAmount && a.Key != attributeValidator && a.Key != attributeDelegator {
			continue
		}
		if _, exists := current[a.Key]; exists {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		current[a.Key] = a.Value
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, errors.New("tax: empty withdraw_rewards event")
	}
	return groups, nil
}

// ibcCallbackErrorPrefix marks events re-emitted by IBC core from a discarded
// application receive cache, on both event types and attribute keys.
const ibcCallbackErrorPrefix = "ibccallbackerror-"

// tokenizeShareRewardEvents reads the withdraw_tokenize_share_reward events the
// x/liquid module emits, one per tokenize-share record settled, and attributes
// the income to the record owner. WithdrawAll settles several records in one
// message and so emits several events.
//
// Income is attributed to the owner even when the event's withdraw_address
// differs, matching how redirected staking rewards are attributed to the
// delegator rather than the withdraw address (INF-213).
//
// The reward event names no validator, so the per-denom total is split by
// record: each record's module account withdraws from its validator
// (withdraw_rewards with that account as delegator) and then pays the
// withdraw address. The legacy SDK fork emits one summed reward event for all
// records, so the split follows those module transfers rather than pairing
// events. recordValidator, when set, is the one record a redeem settles; it
// takes any part the transfers cannot place. What cannot be proven keeps an
// empty validator, and the total per denom never changes.
func tokenizeShareRewardEvents(log *indexerTxTypes.LogMessage, owner, recordValidator string) []TaxableEvent {
	total := sdk.NewCoins()
	payees := map[string]bool{}
	for _, ev := range log.Events {
		if ev.Type != eventWithdrawTokenizeShareReward {
			continue
		}
		for _, a := range ev.Attributes {
			switch a.Key {
			case attributeAmount:
				if coins, err := sdk.ParseCoinsNormalized(a.Value); err == nil {
					total = total.Add(coins...)
				}
			case attributeWithdrawAddress:
				payees[a.Value] = true
			}
		}
	}
	if len(payees) == 0 {
		payees[owner] = true
	}
	attributed := recordRewardsByValidator(log, owner, payees)
	var out []TaxableEvent
	emit := func(validator string, amount sdkmath.Int, denom string) {
		if amount.IsPositive() {
			out = append(out, TaxableEvent{
				Category: string(CategoryReward),
				ToAddr:   owner,
				Amount:   amount.String(), Denom: denom,
				ValidatorAddress: validator,
			})
		}
	}
	validators := make([]string, 0, len(attributed))
	for v := range attributed {
		validators = append(validators, v)
	}
	sort.Strings(validators)
	for _, c := range total {
		placed := sdkmath.ZeroInt()
		for _, v := range validators {
			placed = placed.Add(attributed[v].AmountOf(c.Denom))
		}
		if placed.GT(c.Amount) {
			emit(recordValidator, c.Amount, c.Denom)
			continue
		}
		for _, v := range validators {
			emit(v, attributed[v].AmountOf(c.Denom), c.Denom)
		}
		emit(recordValidator, c.Amount.Sub(placed), c.Denom)
	}
	return mergeRewardRows(out)
}

// recordRewardsByValidator sums the transfers each tokenize-share record
// account makes to a withdraw address, keyed by the validator that account
// withdrew from in the same log. An account seen withdrawing from two
// validators proves neither and is left out.
//
// SDK 0.45 withdraw_rewards carries no delegator. There the withdrawing
// account is the one recipient of a distribution module transfer of exactly
// the withdrawn coins; an amount paid to two accounts proves neither.
func recordRewardsByValidator(log *indexerTxTypes.LogMessage, owner string, payees map[string]bool) map[string]sdk.Coins {
	paidBy := map[string]map[string]bool{}
	for _, p := range transferRuns(log, distributionModuleAddress) {
		k := p.coins.String()
		if paidBy[k] == nil {
			paidBy[k] = map[string]bool{}
		}
		paidBy[k][p.recipient] = true
	}
	validatorOf := map[string]string{}
	ambiguous := map[string]bool{}
	for _, ev := range log.Events {
		if ev.Type != "withdraw_rewards" {
			continue
		}
		groups, err := rewardAttributeGroups(ev)
		if err != nil {
			continue
		}
		for _, g := range groups {
			acct, val := g[attributeDelegator], g[attributeValidator]
			if acct == "" {
				if coins, err := sdk.ParseCoinsNormalized(g[attributeAmount]); err == nil && !coins.IsZero() && len(paidBy[coins.String()]) == 1 {
					for r := range paidBy[coins.String()] {
						acct = r
					}
				}
			}
			if acct == "" || acct == owner || payees[acct] {
				continue
			}
			if prev, ok := validatorOf[acct]; ok && prev != val {
				ambiguous[acct] = true
			}
			validatorOf[acct] = val
		}
	}
	out := map[string]sdk.Coins{}
	for acct, val := range validatorOf {
		if ambiguous[acct] {
			continue
		}
		for recipient, coins := range transfersFromSender(log, acct) {
			if payees[recipient] {
				out[val] = out[val].Add(coins...)
			}
		}
	}
	return out
}

// mergeRewardRows folds rows that share a validator and denom, which happens
// when a redeem's record validator also appears through its module transfer.
func mergeRewardRows(rows []TaxableEvent) []TaxableEvent {
	var out []TaxableEvent
	index := map[[2]string]int{}
	for _, r := range rows {
		k := [2]string{r.ValidatorAddress, r.Denom}
		i, ok := index[k]
		if !ok {
			index[k] = len(out)
			out = append(out, r)
			continue
		}
		a, _ := sdkmath.NewIntFromString(out[i].Amount)
		b, _ := sdkmath.NewIntFromString(r.Amount)
		out[i].Amount = a.Add(b).String()
	}
	return out
}

// shareDenomValidator returns the validator of a tokenize-share denom
// ("cosmosvaloper1.../<record id>") carried in a raw Coin message field.
func shareDenomValidator(rawCoin []byte) string {
	valoper, _ := shareDenomRecord(rawCoin)
	return valoper
}

// shareDenomRecord splits a tokenize-share denom carried in a raw Coin message
// field into its validator and record id.
func shareDenomRecord(rawCoin []byte) (string, string) {
	denom := ""
	_ = scanFields(rawCoin, func(f wireField) error {
		if f.num == 1 {
			denom = string(f.bytes)
		}
		return nil
	})
	valoper, id, ok := strings.Cut(denom, "/")
	if !ok {
		return "", ""
	}
	if _, err := sdk.ValAddressFromBech32(valoper); err != nil {
		return "", ""
	}
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return valoper, ""
	}
	return valoper, id
}

// receivedCoinsByReceiver groups coin_received amounts by receiver (used for
// validator commission, where the recipient isn't on the message).
func receivedCoinsByReceiver(log *indexerTxTypes.LogMessage) map[string]sdk.Coins {
	out := map[string]sdk.Coins{}
	for _, ev := range log.Events {
		if ev.Type != eventCoinReceived {
			continue
		}
		for _, r := range attrRecords(ev, attributeReceiver, attributeAmount) {
			who := r[attributeReceiver]
			if _, ok := r[attributeAmount]; !ok || who == "" {
				continue
			}
			if coins, err := sdk.ParseCoinsNormalized(r[attributeAmount]); err == nil {
				out[who] = out[who].Add(coins...)
			}
		}
	}
	return out
}

// coinTransfers records a message-declared movement of coins between accounts.
func coinTransfers(from, to string, coins sdk.Coins) []TaxableEvent {
	var out []TaxableEvent
	for _, c := range coins {
		if c.IsPositive() {
			out = append(out, TaxableEvent{Category: string(CategoryTransfer), FromAddr: from, ToAddr: to, Amount: c.Amount.String(), Denom: c.Denom})
		}
	}
	return out
}

// accountForValidator returns the account that operates a validator: the
// same key under the account prefix.
func accountForValidator(valoper string) string {
	addr, err := sdk.ValAddressFromBech32(valoper)
	if err != nil {
		return ""
	}
	return sdk.AccAddress(addr).String()
}

// transfersFromSender groups transfer amounts paid by sender, by recipient.
// SDK 0.42 and earlier (Gaia v4 and v5) emit no coin_received, so commission
// is only visible as the distribution module's transfer to the withdraw
// address.
func transfersFromSender(log *indexerTxTypes.LogMessage, sender string) map[string]sdk.Coins {
	out := map[string]sdk.Coins{}
	for _, p := range transferRuns(log, sender) {
		out[p.recipient] = out[p.recipient].Add(p.coins...)
	}
	return out
}

type transferRun struct {
	recipient string
	coins     sdk.Coins
}

// transferRuns lists each transfer paid by sender. Older logs merge repeated
// transfers into one event and contract-executed messages store attributes
// alphabetically, so each recipient, sender, amount record is read by
// attrRecords whatever its key order.
func transferRuns(log *indexerTxTypes.LogMessage, sender string) []transferRun {
	var out []transferRun
	for _, ev := range log.Events {
		if ev.Type != string(CategoryTransfer) {
			continue
		}
		for _, r := range attrRecords(ev, attributeRecipient, attributeSender, attributeAmount) {
			if _, ok := r[attributeAmount]; !ok || r[attributeRecipient] == "" || r[attributeSender] != sender {
				continue
			}
			if coins, err := sdk.ParseCoinsNormalized(r[attributeAmount]); err == nil {
				out = append(out, transferRun{recipient: r[attributeRecipient], coins: coins})
			}
		}
	}
	return out
}

// eventsForAuthzIndex returns a sub-log containing only the events tagged with
// the given authz_msg_index, so an inner MsgExec message classifies against its
// own events.
func eventsForAuthzIndex(log *indexerTxTypes.LogMessage, idx int) *indexerTxTypes.LogMessage {
	return authzSubLog(log, idx)
}
