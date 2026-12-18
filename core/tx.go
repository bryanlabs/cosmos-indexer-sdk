package core

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"time"
	"unsafe"

	"github.com/DefiantLabs/cosmos-indexer/config"
	txtypes "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	dbTypes "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/filter"
	"github.com/DefiantLabs/cosmos-indexer/parsers"
	"github.com/DefiantLabs/cosmos-indexer/rpc"
	"github.com/DefiantLabs/cosmos-indexer/util"
	"github.com/DefiantLabs/probe/client"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/multisig"
	cryptoTypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/cosmos/cosmos-sdk/types"
	cosmosTx "github.com/cosmos/cosmos-sdk/types/tx"
	"gorm.io/gorm"

	indexerEvents "github.com/DefiantLabs/cosmos-indexer/cosmos/events"
)

func getUnexportedField(field reflect.Value) interface{} {
	return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Interface()
}

func ProcessRPCBlockByHeightTXs(cfg *config.IndexConfig, db *gorm.DB, cl *client.ChainClient, messageTypeFilters []filter.MessageTypeFilter, messageFilters []filter.MessageFilter, blockResults *coretypes.ResultBlock, resultBlockRes *rpc.CustomBlockResults, customParsers map[string][]parsers.MessageParser) ([]dbTypes.TxDBWrapper, *time.Time, error) {
	if err := ValidateBlockTxResults(blockResults, resultBlockRes); err != nil {
		return nil, nil, err
	}

	blockTime := &blockResults.Block.Time
	blockTimeStr := blockTime.Format(time.RFC3339)
	var currTxDbWrappers []dbTypes.TxDBWrapper

	for txIdx, tendermintTx := range blockResults.Block.Txs {
		txResult := resultBlockRes.TxsResults[txIdx]

		// Indexer types only used by the indexer app (similar to the cosmos types)
		var indexerMergedTx txtypes.MergedTx
		var indexerTx txtypes.IndexerTx
		var txBody txtypes.Body
		var currMessages []types.Msg
		var currLogMsgs []txtypes.LogMessage

		// Capture wire payloads before SDK interface unpacking rewrites Any.Value.
		var wireTx cosmosTx.TxRaw
		if err := wireTx.Unmarshal(tendermintTx); err != nil {
			return nil, blockTime, err
		}
		var wireBody cosmosTx.TxBody
		if err := wireBody.Unmarshal(wireTx.BodyBytes); err != nil {
			return nil, blockTime, err
		}
		txDecoder := cl.Codec.TxConfig.TxDecoder()

		txBasic, err := txDecoder(tendermintTx)
		var txFull *cosmosTx.Tx
		if err != nil {
			txBasic, err = InAppTxDecoder(cl.Codec)(tendermintTx)
			if err != nil {
				return nil, blockTime, fmt.Errorf("ProcessRPCBlockByHeightTXs: TX cannot be parsed from block %v. This is usually a proto definition error. Err: %v", blockResults.Block.Height, err)
			}
			txFull = txBasic.(*cosmosTx.Tx)
		} else {
			// This is a hack, but as far as I can tell necessary. "wrapper" struct is private in Cosmos SDK.
			field := reflect.ValueOf(txBasic).Elem().FieldByName("tx")
			iTx := getUnexportedField(field)
			txFull = iTx.(*cosmosTx.Tx)
		}

		if txFull.Body == nil || len(wireBody.Messages) != len(txFull.Body.Messages) {
			return nil, blockTime, fmt.Errorf("wire/decoded message count mismatch")
		}
		for i, original := range wireBody.Messages {
			if original == nil || txFull.Body.Messages[i] == nil || original.TypeUrl != txFull.Body.Messages[i].TypeUrl {
				return nil, blockTime, fmt.Errorf("wire/decoded message type mismatch at index %d", i)
			}
		}
		// A signer key this build cannot read leaves the signer unproven, so
		// every message is kept as opaque evidence: stored, unclassified, and
		// holding back the signers' reports until the key type is registered
		// and the block is reindexed. The rest of the block indexes as usual.
		unreadableKeys, err := UnreadableSignerKeys(cl.Codec.InterfaceRegistry, txFull.AuthInfo)
		if err != nil {
			return nil, blockTime, err
		}
		var decodedMessages []types.Msg
		if len(unreadableKeys) > 0 {
			config.Log.Warnf("[Block: %v] [TX: %v] Signer key type(s) %v cannot be read by this build; preserving every message as opaque evidence.",
				blockResults.Block.Height, tendermintHashToHex(tendermintTx.Hash()), unreadableKeys)
			for i, message := range txFull.Body.Messages {
				decoded, _ := message.GetCachedValue().(types.Msg)
				if decoded == nil {
					decoded = decodeKnownEnvelope(wireBody.Messages[i])
				}
				decodedMessages = append(decodedMessages, decoded)
			}
		}
		logs := types.ABCIMessageLogs{}

		// Failed TXs do not have proper JSON in the .Log field, causing ParseABCILogs to fail to unmarshal the logs
		// We can entirely ignore failed TXs in downstream parsers, because according to the Cosmos specification, a single failed message in a TX fails the whole TX
		if txResult.Code == 0 {
			logs, err = types.ParseABCILogs(txResult.Log)
			if err != nil || (len(logs) == 0 && len(txResult.Events) != 0) {
				logs, err = indexerEvents.ParseTxEventsToMessageIndexEvents(len(txFull.Body.Messages), txResult.Events)
			}
		} else {
			err = nil
		}

		if err != nil {
			config.Log.Errorf("Error parsing events to message index events to normalize: %v", err)
			return nil, blockTime, fmt.Errorf("logs could not be parsed")
		}

		txHash := tendermintTx.Hash()

		var messagesRaw [][]byte
		var messageTypeURLs []string

		// Get the Messages and Message Logs
		for msgIdx := range txFull.Body.Messages {

			shouldIndex, err := messageTypeShouldIndex(txFull.Body.Messages[msgIdx].TypeUrl, messageTypeFilters, customParsers)
			if err != nil {
				return nil, blockTime, err
			}

			messageTypeURLs = append(messageTypeURLs, txFull.Body.Messages[msgIdx].TypeUrl)

			if !shouldIndex {
				config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Skipping msg of type '%v' due to message type filter.", blockResults.Block.Height, tendermintHashToHex(txHash), txFull.Body.Messages[msgIdx].TypeUrl))
				currMessages = append(currMessages, nil)
				currLogMsgs = append(currLogMsgs, txtypes.LogMessage{
					MessageIndex: msgIdx,
				})
				messagesRaw = append(messagesRaw, nil)
				continue
			}

			currMsg := txFull.Body.Messages[msgIdx].GetCachedValue()
			if currMsg == nil {
				currMsg = decodeKnownEnvelope(wireBody.Messages[msgIdx])
			}

			if currMsg != nil && len(unreadableKeys) == 0 {
				msg := currMsg.(types.Msg)
				msgEvents := types.StringEvents{}
				if txResult.Code == 0 {
					msgEvents = messageEvents(logs, msgIdx)
				}

				currTxLog := txtypes.LogMessage{
					MessageIndex: msgIdx,
					Events:       indexerEvents.StringEventstoNormalizedEvents(msgEvents),
				}

				// Next filter on the message itself if there are any filters
				if len(messageFilters) != 0 {
					for _, filter := range messageFilters {
						shouldIndex = filter.ShouldIndex(msg, currTxLog)
						if shouldIndex {
							break
						}
					}
				}

				if !shouldIndex {
					config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Skipping msg of type '%v' due to custom message filter.", blockResults.Block.Height, tendermintHashToHex(txHash), txFull.Body.Messages[msgIdx].TypeUrl))
					currMessages = append(currMessages, nil)
					currLogMsgs = append(currLogMsgs, txtypes.LogMessage{
						MessageIndex: msgIdx,
					})
					messagesRaw = append(messagesRaw, nil)
					continue
				}

				messagesRaw = append(messagesRaw, wireBody.Messages[msgIdx].Value)
				currMessages = append(currMessages, msg)
				currLogMsgs = append(currLogMsgs, currTxLog)
			} else {
				// The message type is absent from this build's codec, which
				// happens when the chain adds a module newer than the indexer's
				// SDK version. Keep opaque evidence rather than failing the
				// block and losing every other transaction in it.
				config.Log.Warnf("[Block: %v] [TX: %v] Preserving opaque undecodable msg of type '%v' at index %d; classification is deferred.",
					blockResults.Block.Height, tendermintHashToHex(txHash), txFull.Body.Messages[msgIdx].TypeUrl, msgIdx)
				currMessages = append(currMessages, &OpaqueMessage{TypeURL: txFull.Body.Messages[msgIdx].TypeUrl, Raw: wireBody.Messages[msgIdx].Value})
				currLogMsgs = append(currLogMsgs, txtypes.LogMessage{
					MessageIndex: msgIdx,
					Events:       indexerEvents.StringEventstoNormalizedEvents(messageEvents(logs, msgIdx)),
				})
				messagesRaw = append(messagesRaw, wireBody.Messages[msgIdx].Value)
			}
		}

		hexTxHash := tendermintHashToHex(txHash)

		txBody.Messages = currMessages
		indexerTx.Body = txBody
		indexerTxResp := txtypes.Response{
			TxHash:    hexTxHash,
			Height:    fmt.Sprintf("%d", blockResults.Block.Height),
			TimeStamp: blockTimeStr,
			RawLog:    txResult.Log,
			Log:       currLogMsgs,
			Code:      txResult.Code,
		}

		indexerTx.AuthInfo = *txFull.AuthInfo
		indexerMergedTx.TxResponse = indexerTxResp
		indexerMergedTx.Tx = indexerTx
		indexerMergedTx.Tx.AuthInfo = *txFull.AuthInfo

		processedTx, _, err := ProcessTx(cfg, db, indexerMergedTx, messagesRaw, messageTypeURLs, customParsers)
		if err != nil {
			return currTxDbWrappers, blockTime, err
		}

		if len(processedTx.Messages) == 0 && !cfg.Flags.IndexEmptyTransactions {
			config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Skipping empty transaction.", blockResults.Block.Height, hexTxHash))
			continue
		}

		config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Processing transaction with %d messages.", blockResults.Block.Height, hexTxHash, len(processedTx.Messages)))

		filteredSigners := []types.AccAddress{}
		for _, filteredMessage := range txBody.Messages {
			if filteredMessage != nil {
				filteredSigners = append(filteredSigners, filteredMessage.GetSigners()...)
			}
		}

		var signers []models.Address
		feeSigners := []models.Address(nil)
		if len(unreadableKeys) > 0 {
			var firstSigner string
			signers, firstSigner = signersWithUnreadableKeys(cl, txFull.AuthInfo, decodedMessages)
			if firstSigner != "" {
				feeSigners = signers
			}
		} else {
			signers, err = ProcessSigners(cl, txFull.AuthInfo, filteredSigners)
			if err != nil {
				return currTxDbWrappers, blockTime, err
			}
			feeSigners, err = FeeSigners(cl, txFull.AuthInfo, signers)
			if err != nil {
				return currTxDbWrappers, blockTime, err
			}
		}

		processedTx.Tx.SignerAddresses = signers

		fees, err := ProcessFees(db, indexerTx.AuthInfo, feeSigners)
		if err != nil {
			return currTxDbWrappers, blockTime, err
		}

		processedTx.Tx.Fees = fees
		processedTx.Tx.Memo = sanitizeMemo(txFull.Body.Memo)
		position := txIdx
		processedTx.BlockIndex = &position

		currTxDbWrappers = append(currTxDbWrappers, processedTx)
	}

	return currTxDbWrappers, blockTime, nil
}

func tendermintHashToHex(hash []byte) string {
	return strings.ToUpper(hex.EncodeToString(hash))
}

// sanitizeMemo strips null bytes and invalid UTF-8 sequences that PostgreSQL
// text columns reject. Cosmos SDK memos are arbitrary bytes, so they can
// contain 0x00 which is valid in Go strings but invalid in a UTF8 text column.
func sanitizeMemo(memo string) string {
	memo = strings.ToValidUTF8(memo, "")
	return strings.Map(func(r rune) rune {
		if r == 0 {
			return -1
		}
		return r
	}, memo)
}

// ProcessRPCTXs - Given an RPC response, build out the more specific data used by the parser.
// ProcessRPCTXs receives SDK-decoded messages. Their Value bytes may be normalized,
// not original wire evidence. Use ProcessRPCBlockByHeightTXs for wire preservation.
func ProcessRPCTXs(cfg *config.IndexConfig, db *gorm.DB, cl *client.ChainClient, messageTypeFilters []filter.MessageTypeFilter, messageFilters []filter.MessageFilter, txEventResp *cosmosTx.GetTxsEventResponse, customParsers map[string][]parsers.MessageParser) ([]dbTypes.TxDBWrapper, *time.Time, error) {
	var currTxDbWrappers []dbTypes.TxDBWrapper
	var blockTime *time.Time

	for txIdx := range txEventResp.Txs {
		// Indexer types only used by the indexer app (similar to the cosmos types)
		var indexerMergedTx txtypes.MergedTx
		var indexerTx txtypes.IndexerTx
		var txBody txtypes.Body
		var currMessages []types.Msg
		var currLogMsgs []txtypes.LogMessage
		var messagesRaw [][]byte
		var messageTypeURLs []string

		currTx := txEventResp.Txs[txIdx]
		currTxResp := txEventResp.TxResponses[txIdx]

		if len(currTxResp.Logs) == 0 && len(currTxResp.Events) != 0 {
			// We have a version of Cosmos SDK that removed the Logs field from the TxResponse, we need to parse the events into message index logs
			parsedLogs, err := indexerEvents.ParseTxEventsToMessageIndexEvents(len(currTx.Body.Messages), currTxResp.Events)
			if err != nil {
				config.Log.Errorf("Error parsing events to message index events to normalize: %v", err)
				return nil, blockTime, err
			}

			currTxResp.Logs = parsedLogs
		}

		// As in ProcessRPCBlockByHeightTXs: a signer key this build cannot read
		// leaves the signer unproven, so every message is kept as opaque
		// evidence and the signers' reports are held back. The tx_search client
		// unpacks interfaces best effort and stops at the first failure, so the
		// messages are decoded here one by one for signer resolution only.
		unreadableKeys, err := UnreadableSignerKeys(cl.Codec.InterfaceRegistry, currTx.AuthInfo)
		if err != nil {
			return currTxDbWrappers, blockTime, err
		}
		var decodedMessages []types.Msg
		if len(unreadableKeys) > 0 {
			config.Log.Warnf("[Block: %v] [TX: %v] Signer key type(s) %v cannot be read by this build; preserving every message as opaque evidence.",
				currTxResp.Height, currTxResp.TxHash, unreadableKeys)
			for _, message := range currTx.Body.Messages {
				decoded, _ := message.GetCachedValue().(types.Msg)
				if decoded == nil {
					decoded = decodeKnownEnvelope(message)
				}
				if decoded == nil {
					var unpacked types.Msg
					if cl.Codec.InterfaceRegistry.UnpackAny(message, &unpacked) == nil {
						decoded = unpacked
					}
				}
				decodedMessages = append(decodedMessages, decoded)
			}
		}

		// Get the Messages and Message Logs
		for msgIdx := range currTx.Body.Messages {

			shouldIndex, err := messageTypeShouldIndex(currTx.Body.Messages[msgIdx].TypeUrl, messageTypeFilters, customParsers)
			if err != nil {
				return nil, blockTime, err
			}

			messageTypeURLs = append(messageTypeURLs, currTx.Body.Messages[msgIdx].TypeUrl)

			if !shouldIndex {
				config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Skipping msg of type '%v' due to message type filter.", currTxResp.Height, currTxResp.TxHash, currTx.Body.Messages[msgIdx].TypeUrl))
				currMessages = append(currMessages, nil)
				currLogMsgs = append(currLogMsgs, txtypes.LogMessage{
					MessageIndex: msgIdx,
				})
				messagesRaw = append(messagesRaw, nil)
				continue
			}

			if len(unreadableKeys) > 0 {
				currMessages = append(currMessages, &OpaqueMessage{TypeURL: currTx.Body.Messages[msgIdx].TypeUrl, Raw: currTx.Body.Messages[msgIdx].Value})
				currLogMsgs = append(currLogMsgs, txtypes.LogMessage{
					MessageIndex: msgIdx,
					Events:       indexerEvents.StringEventstoNormalizedEvents(messageEvents(currTxResp.Logs, msgIdx)),
				})
				messagesRaw = append(messagesRaw, currTx.Body.Messages[msgIdx].Value)
				continue
			}

			currMsg := currTx.Body.Messages[msgIdx].GetCachedValue()
			if currMsg == nil {
				currMsg = decodeKnownEnvelope(currTx.Body.Messages[msgIdx])
			}
			messagesRaw = append(messagesRaw, currTx.Body.Messages[msgIdx].Value)

			// If we reached here, unpacking the entire TX raw was not successful
			// Attempt to unpack the message individually.
			if currMsg == nil {
				var currMsgUnpack types.Msg
				err := cl.Codec.InterfaceRegistry.UnpackAny(currTx.Body.Messages[msgIdx], &currMsgUnpack)
				if err != nil || currMsgUnpack == nil {
					// The message type is absent from this build's codec, which
					// happens when the chain adds a module newer than the
					// indexer's SDK version. Skip the single message rather than
					// failing the block, which would drop every other
					// transaction in it.
					config.Log.Warnf("[Block: %v] [TX: %v] Skipping undecodable msg of type '%v' at index %d (code %d); the rest of the block is still indexed.",
						currTxResp.Height,
						currTxResp.TxHash,
						currTx.Body.Messages[msgIdx].TypeUrl,
						msgIdx,
						currTxResp.Code,
					)
					currMessages = append(currMessages, &OpaqueMessage{TypeURL: currTx.Body.Messages[msgIdx].TypeUrl, Raw: currTx.Body.Messages[msgIdx].Value})
					currLogMsgs = append(currLogMsgs, txtypes.LogMessage{
						MessageIndex: msgIdx,
						Events:       indexerEvents.StringEventstoNormalizedEvents(messageEvents(currTxResp.Logs, msgIdx)),
					})
					continue
				}
				currMsg = currMsgUnpack
			}

			if currMsg != nil {
				msg := currMsg.(types.Msg)
				msgEvents := messageEvents(currTxResp.Logs, msgIdx)
				currTxLog := txtypes.LogMessage{
					MessageIndex: msgIdx,
					Events:       indexerEvents.StringEventstoNormalizedEvents(msgEvents),
				}

				if len(messageFilters) != 0 {
					for _, filter := range messageFilters {
						shouldIndex = filter.ShouldIndex(msg, currTxLog)
						if shouldIndex {
							break
						}
					}
				}

				if !shouldIndex {
					config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Skipping msg of type '%v' due to custom message filter.", currTxResp.Height, currTxResp.TxHash, currTx.Body.Messages[msgIdx].TypeUrl))
					currMessages = append(currMessages, nil)
					currLogMsgs = append(currLogMsgs, txtypes.LogMessage{
						MessageIndex: msgIdx,
					})
					messagesRaw[len(messagesRaw)-1] = nil
					continue
				}

				currMessages = append(currMessages, msg)
				currLogMsgs = append(currLogMsgs, currTxLog)
			}
		}

		txBody.Messages = currMessages
		indexerTx.Body = txBody

		indexerTxResp := txtypes.Response{
			TxHash:    currTxResp.TxHash,
			Height:    fmt.Sprintf("%d", currTxResp.Height),
			TimeStamp: currTxResp.Timestamp,
			RawLog:    currTxResp.RawLog,
			Log:       currLogMsgs,
			Code:      currTxResp.Code,
		}

		indexerTx.AuthInfo = *currTx.AuthInfo
		indexerMergedTx.TxResponse = indexerTxResp
		indexerMergedTx.Tx = indexerTx
		indexerMergedTx.Tx.AuthInfo = *currTx.AuthInfo

		processedTx, txTime, err := ProcessTx(cfg, db, indexerMergedTx, messagesRaw, messageTypeURLs, customParsers)
		if err != nil {
			return currTxDbWrappers, blockTime, err
		}

		if len(processedTx.Messages) == 0 && !cfg.Flags.IndexEmptyTransactions {
			config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Skipping empty transaction.", currTxResp.Height, currTxResp.TxHash))
			continue
		}

		config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Processing transaction with %d messages.", currTxResp.Height, currTxResp.TxHash, len(processedTx.Messages)))

		if blockTime == nil {
			blockTime = &txTime
		}

		filteredSigners := []types.AccAddress{}
		for _, filteredMessage := range txBody.Messages {
			if filteredMessage != nil {
				filteredSigners = append(filteredSigners, filteredMessage.GetSigners()...)
			}
		}

		var signers []models.Address
		feeSigners := []models.Address(nil)
		if len(unreadableKeys) > 0 {
			var firstSigner string
			signers, firstSigner = signersWithUnreadableKeys(cl, currTx.AuthInfo, decodedMessages)
			if firstSigner != "" {
				feeSigners = signers
			}
		} else {
			err = currTx.AuthInfo.UnpackInterfaces(cl.Codec.InterfaceRegistry)
			if err != nil {
				return currTxDbWrappers, blockTime, err
			}

			signers, err = ProcessSigners(cl, currTx.AuthInfo, filteredSigners)
			if err != nil {
				return currTxDbWrappers, blockTime, err
			}
			feeSigners, err = FeeSigners(cl, currTx.AuthInfo, signers)
			if err != nil {
				return currTxDbWrappers, blockTime, err
			}
		}
		processedTx.Tx.SignerAddresses = signers

		fees, err := ProcessFees(db, indexerTx.AuthInfo, feeSigners)
		if err != nil {
			return currTxDbWrappers, blockTime, err
		}

		processedTx.Tx.Fees = fees
		processedTx.Tx.Memo = sanitizeMemo(currTx.Body.Memo)

		currTxDbWrappers = append(currTxDbWrappers, processedTx)
	}

	return currTxDbWrappers, blockTime, nil
}

func messageTypeShouldIndex(messageType string, filters []filter.MessageTypeFilter, customParsers map[string][]parsers.MessageParser) (bool, error) {
	// Always index if a custom parser for the message type is present
	if len(customParsers) != 0 {
		if customParsers[messageType] != nil {
			return true, nil
		}
	}

	if len(filters) != 0 {
		filterData := filter.MessageTypeData{
			MessageType: messageType,
		}

		matches := false
		for _, messageTypeFilter := range filters {
			typeMatch, err := messageTypeFilter.MessageTypeMatches(filterData)
			if err != nil {
				return false, err
			}

			// If any match is marked to ignore, always ignore
			if typeMatch && messageTypeFilter.Ignore() {
				return false, nil
			} else if typeMatch {
				matches = true
			}
		}

		return matches, nil
	}

	return true, nil
}

func ProcessTx(cfg *config.IndexConfig, db *gorm.DB, tx txtypes.MergedTx, messagesRaw [][]byte, messageTypeURLs []string, customParsers map[string][]parsers.MessageParser) (txDBWapper dbTypes.TxDBWrapper, txTime time.Time, err error) {
	txTime, err = time.Parse(time.RFC3339, tx.TxResponse.TimeStamp)
	if err != nil {
		config.Log.Error("Error parsing tx timestamp.", err)
		return txDBWapper, txTime, err
	}

	code := tx.TxResponse.Code

	var messages []dbTypes.MessageDBWrapper

	uniqueMessageTypes := make(map[string]models.MessageType)
	uniqueEventTypes := make(map[string]models.MessageEventType)
	uniqueEventAttributeKeys := make(map[string]models.MessageEventAttributeKey)
	// Failed transactions retain fees and opaque evidence, but no known-message classifications.
	for messageIndex, message := range tx.Tx.Body.Messages {
		_, opaque := message.(*OpaqueMessage)
		if message != nil && (code == 0 || opaque) {
			messageLog := txtypes.GetMessageLogForIndex(tx.TxResponse.Log, messageIndex)
			messageType, currMessageDBWrapper := ProcessMessage(messageIndex, message, messageTypeURLs[messageIndex], messageLog, uniqueEventTypes, uniqueEventAttributeKeys)
			currMessageDBWrapper.Message.MessageBytes = messagesRaw[messageIndex]
			currMessageDBWrapper.PreserveOpaqueEvidence = opaque
			currMessageDBWrapper.Message.Opaque = opaque
			uniqueMessageTypes[messageType] = currMessageDBWrapper.Message.MessageType
			config.Log.Debug(fmt.Sprintf("[Block: %v] [TX: %v] Found msg of type '%v'.", tx.TxResponse.Height, tx.TxResponse.TxHash, messageType))

			if code == 0 && !opaque && customParsers != nil {
				if customMessageParsers, ok := customParsers[messageType]; ok {
					for index, customParser := range customMessageParsers {
						// We deliberately ignore the error here, as we want to continue processing the message even if a custom parser fails
						parsedData, err := customParser.ParseMessage(message, messageLog, *cfg)

						currMessageDBWrapper.MessageParsedDatasets = append(currMessageDBWrapper.MessageParsedDatasets, parsers.MessageParsedData{
							Data:   parsedData,
							Error:  err,
							Parser: &customMessageParsers[index],
						})
					}
				}
			}

			messages = append(messages, currMessageDBWrapper)
		}
	}

	txDBWapper.Tx = models.Tx{Hash: tx.TxResponse.TxHash, Code: code}
	txDBWapper.Messages = messages
	txDBWapper.UniqueMessageTypes = uniqueMessageTypes
	txDBWapper.UniqueMessageAttributeKeys = uniqueEventAttributeKeys
	txDBWapper.UniqueMessageEventTypes = uniqueEventTypes

	return txDBWapper, txTime, nil
}

// Processes signers in a deterministic order.
// 1. Processes signers from the auth info
// 2. Processes signers from the signers array
// 3. Processes the fee payer
func ProcessSigners(cl *client.ChainClient, authInfo *cosmosTx.AuthInfo, messageSigners []types.AccAddress) ([]models.Address, error) {
	// For unique checks
	signerAddressMap := make(map[string]models.Address)
	// For deterministic output of signer values
	var signerAddressArray []models.Address

	// If there is a signer info, get the addresses from the keys add it to the list of signers
	for _, signerInfo := range authInfo.SignerInfos {
		if signerInfo.PublicKey != nil {
			pubKey, err := cl.Codec.InterfaceRegistry.Resolve(signerInfo.PublicKey.TypeUrl)
			if err != nil {
				return nil, err
			}
			err = cl.Codec.InterfaceRegistry.UnpackAny(signerInfo.PublicKey, &pubKey)
			if err != nil {
				return nil, err
			}

			multisigKey, ok := pubKey.(*multisig.LegacyAminoPubKey)

			if ok {
				for _, key := range multisigKey.GetPubKeys() {
					address := types.AccAddress(key.Address().Bytes()).String()
					if _, ok := signerAddressMap[address]; !ok {
						signerAddressArray = append(signerAddressArray, models.Address{Address: address})
					}
					signerAddressMap[address] = models.Address{Address: address}
				}
			} else {
				castPubKey, ok := pubKey.(cryptoTypes.PubKey)
				if !ok {
					return nil, err
				}

				address := types.AccAddress(castPubKey.Address().Bytes()).String()
				if _, ok := signerAddressMap[address]; !ok {
					signerAddressArray = append(signerAddressArray, models.Address{Address: address})
				}
				signerAddressMap[address] = models.Address{Address: address}
			}

		}
	}

	for _, signer := range messageSigners {
		addressStr := signer.String()
		if _, ok := signerAddressMap[addressStr]; !ok {
			signerAddressArray = append(signerAddressArray, models.Address{Address: addressStr})
		}
		signerAddressMap[addressStr] = models.Address{Address: addressStr}
	}

	// If there is a fee payer, add it to the list of signers
	if authInfo.Fee.GetPayer() != "" {
		if _, ok := signerAddressMap[authInfo.Fee.GetPayer()]; !ok {
			signerAddressArray = append(signerAddressArray, models.Address{Address: authInfo.Fee.GetPayer()})
		}
		signerAddressMap[authInfo.Fee.GetPayer()] = models.Address{Address: authInfo.Fee.GetPayer()}
	}

	return signerAddressArray, nil
}

// FeeSigners returns the signers in the order ProcessFees reads them. The SDK
// charges the account of the first signer info when the fee names no payer or
// granter. For a multisig that account is the multisig key's own address,
// which ProcessSigners lists after the member keys, so it is moved first here.
// The stored signer list is left as ProcessSigners built it.
func FeeSigners(cl *client.ChainClient, authInfo *cosmosTx.AuthInfo, signers []models.Address) ([]models.Address, error) {
	if len(authInfo.SignerInfos) == 0 || authInfo.SignerInfos[0].PublicKey == nil {
		return signers, nil
	}
	first := authInfo.SignerInfos[0].PublicKey
	pubKey, err := cl.Codec.InterfaceRegistry.Resolve(first.TypeUrl)
	if err != nil {
		return nil, err
	}
	if err := cl.Codec.InterfaceRegistry.UnpackAny(first, &pubKey); err != nil {
		return nil, err
	}
	multisigKey, ok := pubKey.(*multisig.LegacyAminoPubKey)
	if !ok {
		return signers, nil
	}
	account := types.AccAddress(multisigKey.Address().Bytes()).String()
	ordered := []models.Address{{Address: account}}
	for _, signer := range signers {
		if signer.Address != account {
			ordered = append(ordered, signer)
		}
	}
	return ordered, nil
}

// Processes fees into model form, applying denoms and addresses to them
func ProcessFees(db *gorm.DB, authInfo cosmosTx.AuthInfo, signers []models.Address) ([]models.Fee, error) {
	fees := []models.Fee{}
	if authInfo.Fee == nil {
		return fees, nil
	}
	feeCoins := authInfo.Fee.Amount
	// Fee grants deduct the bank balance of the granter, not the signer.
	payer := authInfo.Fee.GetGranter()
	if payer == "" {
		payer = authInfo.Fee.GetPayer()
	}

	for _, coin := range feeCoins {
		zeroFee := big.NewInt(0)

		if zeroFee.Cmp(coin.Amount.BigInt()) != 0 {
			amount := util.ToNumeric(coin.Amount.BigInt())
			denom := models.Denom{Base: coin.Denom}

			payerAddr := models.Address{}
			if payer != "" {
				payerAddr.Address = payer
			} else if len(signers) > 0 {
				payerAddr = signers[0]
			}
			if payerAddr.Address == "" {
				return nil, fmt.Errorf("fee payer unresolved: nonzero %s fee has neither explicit payer nor decoded signer", coin.Denom)
			}

			fees = append(fees, models.Fee{Amount: amount, Denomination: denom, PayerAddress: payerAddr})
		}
	}

	return fees, nil
}

func ProcessMessage(messageIndex int, message types.Msg, messageTypeURL string, messageLog *txtypes.LogMessage, uniqueEventTypes map[string]models.MessageEventType, uniqueEventAttributeKeys map[string]models.MessageEventAttributeKey) (string, dbTypes.MessageDBWrapper) {
	var currMessage models.Message
	var currMessageType models.MessageType
	currMessage.MessageIndex = messageIndex

	// Get the message log that corresponds to the current message
	var currMessageDBWrapper dbTypes.MessageDBWrapper

	currMessageType.MessageType = messageTypeURL
	currMessage.MessageType = currMessageType
	currMessageDBWrapper.Message = currMessage

	for eventIndex, event := range messageLog.Events {
		uniqueEventTypes[event.Type] = models.MessageEventType{Type: event.Type}

		var currMessageEvent dbTypes.MessageEventDBWrapper
		currMessageEvent.MessageEvent = models.MessageEvent{
			MessageEventType: uniqueEventTypes[event.Type],
			Index:            uint64(eventIndex),
		}
		var currMessageEventAttributes []models.MessageEventAttribute
		for attributeIndex, attribute := range event.Attributes {
			uniqueEventAttributeKeys[attribute.Key] = models.MessageEventAttributeKey{Key: attribute.Key}

			currMessageEventAttributes = append(currMessageEventAttributes, models.MessageEventAttribute{
				Value:                    attribute.Value,
				MessageEventAttributeKey: uniqueEventAttributeKeys[attribute.Key],
				Index:                    uint64(attributeIndex),
			})
		}

		currMessageEvent.Attributes = currMessageEventAttributes
		currMessageDBWrapper.MessageEvents = append(currMessageDBWrapper.MessageEvents, currMessageEvent)
	}
	return currMessageType.MessageType, currMessageDBWrapper
}
