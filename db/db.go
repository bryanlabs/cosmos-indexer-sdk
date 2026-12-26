package db

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/config"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/parsers"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// PostgresDbConnect connects to the database according to the passed in parameters
// and sends each runtime setting ("jit=off") as a session parameter.
func PostgresDbConnect(host string, port string, database string, user string, password string, level string, runtime ...string) (*gorm.DB, error) {
	dsn := fmt.Sprintf("host=%s port=%s dbname=%s user=%s password=%s sslmode=disable", host, port, database, user, password)
	for _, r := range runtime {
		dsn += " " + r
	}
	// A bulk writer (a replay or correction Job) sets REPORT_EVIDENCE_BULK=on
	// so the report evidence journal marks its writes global in one row per
	// transaction instead of tracing them row by row. The live indexer
	// leaves it unset.
	if bulkEvidence() {
		dsn += " report_evidence.bulk=on"
	}
	gormLogLevel := logger.Silent

	if level == "info" {
		gormLogLevel = logger.Info
	}
	return gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(gormLogLevel)})
}

func bulkEvidence() bool { return os.Getenv("REPORT_EVIDENCE_BULK") == "on" }

// nameBulkBlock records in the report evidence journal which block this
// transaction of a bulk writer changes. The journal's own row for the
// transaction is one global mark that names none, which is enough to redo a
// report but not to find the accounts whose stored balance days changed.
func nameBulkBlock(tx *gorm.DB, block uint) error {
	if !bulkEvidence() {
		return nil
	}
	var installed bool
	if err := tx.Raw("SELECT to_regclass('report_evidence_log') IS NOT NULL").Scan(&installed).Error; err != nil || !installed {
		return err
	}
	return tx.Exec("INSERT INTO report_evidence_log (xid, block_id) VALUES (pg_current_xact_id(), ?) ON CONFLICT DO NOTHING", block).Error
}

// MigrateModels runs the gorm automigrations with all the db models. This will migrate as needed and do nothing if nothing has changed.
func MigrateModels(db *gorm.DB) error {
	if err := migrateChainModels(db); err != nil {
		return err
	}

	if err := migrateBlockModels(db); err != nil {
		return err
	}

	if err := migrateDenomModels(db); err != nil {
		return err
	}

	if err := migrateTXModels(db); err != nil {
		return err
	}

	if err := migrateParserModels(db); err != nil {
		return err
	}

	return nil
}

func migrateChainModels(db *gorm.DB) error {
	return db.AutoMigrate(
		&models.Chain{},
	)
}

func migrateBlockModels(db *gorm.DB) error {
	return db.AutoMigrate(
		&models.Block{},
		&models.BlockEvent{},
		&models.BlockEventType{},
		&models.BlockEventAttribute{},
		&models.BlockEventAttributeKey{},
		&models.FailedBlock{},
		&models.FailedEventBlock{},
	)
}

func migrateDenomModels(db *gorm.DB) error {
	return db.AutoMigrate(
		&models.Denom{},
	)
}

func migrateTXModels(db *gorm.DB) error {
	return db.AutoMigrate(
		&models.Tx{},
		&models.TxBlockPosition{},
		&models.Fee{},
		&models.Address{},
		&models.MessageType{},
		&models.Message{},
		&models.FailedTx{},
		&models.FailedMessage{},
		&models.MessageEvent{},
		&models.MessageEventType{},
		&models.MessageEventAttribute{},
		&models.MessageEventAttributeKey{},
	)
}

func migrateParserModels(db *gorm.DB) error {
	return db.AutoMigrate(
		&models.BlockEventParser{},
		&models.BlockEventParserError{},
		&models.MessageParser{},
		&models.MessageParserError{},
	)
}

func MigrateInterfaces(db *gorm.DB, interfaces []any) error {
	return db.AutoMigrate(interfaces...)
}

func GetDBChainID(db *gorm.DB, chain models.Chain) (uint, error) {
	if err := db.Where("chain_id = ?", chain.ChainID).FirstOrCreate(&chain).Error; err != nil {
		config.Log.Error("Error getting/creating chain DB object.", err)
		return chain.ID, err
	}
	return chain.ID, nil
}

func GetHighestIndexedBlock(db *gorm.DB, chainID uint) models.Block {
	var block models.Block
	// this can potentially be optimized by getting max first and selecting it (this gets translated into a select * limit 1)
	db.Table("blocks").Where("chain_id = ?::int AND tx_indexed = true AND time_stamp != '0001-01-01T00:00:00.000Z'", chainID).Order("height desc").First(&block)
	return block
}

func GetBlocksFromStart(db *gorm.DB, chainID uint, startHeight int64, endHeight int64) ([]models.Block, error) {
	var blocks []models.Block

	initialWhere := db.Where("chain_id = ?::int AND time_stamp != '0001-01-01T00:00:00.000Z' AND height >= ?", chainID, startHeight)

	if endHeight != -1 {
		initialWhere = initialWhere.Where("height <= ?", endHeight)
	}

	if err := initialWhere.Find(&blocks).Error; err != nil {
		return nil, err
	}

	return blocks, nil
}

func GetHighestEventIndexedBlock(db *gorm.DB, chainID uint) (models.Block, error) {
	var block models.Block
	// this can potentially be optimized by getting max first and selecting it (this gets translated into a select * limit 1)
	err := db.Table("blocks").Where("chain_id = ?::int AND block_events_indexed = true AND time_stamp != '0001-01-01T00:00:00.000Z'", chainID).Order("height desc").First(&block).Error

	if errors.Is(err, gorm.ErrRecordNotFound) {
		return block, nil
	}

	return block, err
}

// UpsertFailedBlock records a block-processing failure for later reattempt.
// Each call increments Attempts and stores the cause and time so the retry
// loop can back off and report permanently stuck heights.
func UpsertFailedBlock(db *gorm.DB, blockHeight int64, chainID string, chainName string, failureErr error) error {
	return db.Transaction(func(dbTransaction *gorm.DB) error {
		failedBlock := models.FailedBlock{Height: blockHeight, Chain: models.Chain{ChainID: chainID, Name: chainName}}

		if err := dbTransaction.Where(&failedBlock.Chain).FirstOrCreate(&failedBlock.Chain).Error; err != nil {
			config.Log.Error("Error creating chain DB object.", err)
			return err
		}

		failedBlock.BlockchainID = failedBlock.Chain.ID
		if err := dbTransaction.
			Where(models.FailedBlock{Height: failedBlock.Height, BlockchainID: failedBlock.BlockchainID}).
			FirstOrCreate(&failedBlock).Error; err != nil {
			config.Log.Error("Error creating failed block DB object.", err)
			return err
		}

		updates := map[string]any{
			"attempts":          gorm.Expr("COALESCE(attempts, 0) + 1"),
			"last_attempted_at": time.Now().UTC(),
		}
		if failureErr != nil {
			// Truncate: RPC/gRPC error strings can embed full response payloads.
			const maxErrorLength = 2048
			message := redactURLPaths(failureErr.Error())
			if len(message) > maxErrorLength {
				updates["last_error"] = message[:maxErrorLength]
			} else {
				updates["last_error"] = message
			}
		}

		if err := dbTransaction.Model(&models.FailedBlock{}).Where("id = ?", failedBlock.ID).Updates(updates).Error; err != nil {
			config.Log.Error("Error updating failed block retry bookkeeping.", err)
			return err
		}
		return nil
	})
}

var urlPath = regexp.MustCompile(`(https?://[^/\s"']+)[^\s"']*`)

// redactURLPaths keeps only the scheme and host of URLs in an error message.
// Some archive RPC endpoints carry their access key in the URL path, and
// failed_blocks is readable by anyone with database access.
func redactURLPaths(message string) string {
	return urlPath.ReplaceAllString(message, "$1")
}

// FailedBlockRetryHeights returns up to limit heights currently recorded in
// failed_blocks for the chain that are due for a reattempt: never retried, or
// last attempted before retryInterval ago, and under maxAttempts total tries.
// Heights below minHeight are excluded: the RPC node cannot serve them, so
// retrying would burn the attempt budget on guaranteed failures. Heights are
// returned oldest-first so recovery proceeds in chain order.
func FailedBlockRetryHeights(db *gorm.DB, chainID uint, retryInterval time.Duration, maxAttempts int, minHeight int64, limit int) ([]int64, error) {
	var heights []int64
	query := db.Model(&models.FailedBlock{}).
		Where("blockchain_id = ?::int", chainID).
		Where("height >= ?", minHeight).
		Where("last_attempted_at IS NULL OR last_attempted_at <= ?", time.Now().UTC().Add(-retryInterval))
	if maxAttempts > 0 {
		query = query.Where("COALESCE(attempts, 0) < ?", maxAttempts)
	}
	err := query.Order("height asc").Limit(limit).Pluck("height", &heights).Error
	return heights, err
}

// BelowFloorFailedBlockCount reports failed blocks older than minHeight (the
// RPC node's earliest available height). They cannot be fetched by the indexer
// and stay in failed_blocks until an archive backfill indexes them, so the
// retry loop surfaces them to the operator instead of burning attempts.
func BelowFloorFailedBlockCount(db *gorm.DB, chainID uint, minHeight int64, sampleLimit int) (int64, []int64, error) {
	var total int64
	query := db.Model(&models.FailedBlock{}).
		Where("blockchain_id = ?::int", chainID).
		Where("height < ?", minHeight)
	if err := query.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	if total == 0 {
		return 0, nil, nil
	}
	var samples []int64
	err := query.Order("height asc").Limit(sampleLimit).Pluck("height", &samples).Error
	return total, samples, err
}

// StuckFailedBlockCount reports how many failed blocks have exhausted their
// retry budget, plus up to sampleLimit example heights, for operator alerts.
func StuckFailedBlockCount(db *gorm.DB, chainID uint, maxAttempts int, sampleLimit int) (int64, []int64, error) {
	var total int64
	query := db.Model(&models.FailedBlock{}).
		Where("blockchain_id = ?::int", chainID)
	if maxAttempts > 0 {
		query = query.Where("COALESCE(attempts, 0) >= ?", maxAttempts)
	}
	if err := query.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	if total == 0 {
		return 0, nil, nil
	}
	var samples []int64
	err := query.Order("height asc").Limit(sampleLimit).Pluck("height", &samples).Error
	return total, samples, err
}

func UpsertFailedEventBlock(db *gorm.DB, blockHeight int64, chainID string, chainName string) error {
	return db.Transaction(func(dbTransaction *gorm.DB) error {
		failedEventBlock := models.FailedEventBlock{Height: blockHeight, Chain: models.Chain{ChainID: chainID, Name: chainName}}

		if err := dbTransaction.Where(&failedEventBlock.Chain).FirstOrCreate(&failedEventBlock.Chain).Error; err != nil {
			config.Log.Error("Error creating chain DB object.", err)
			return err
		}

		if err := dbTransaction.Where(&failedEventBlock).FirstOrCreate(&failedEventBlock).Error; err != nil {
			config.Log.Error("Error creating failed event block DB object.", err)
			return err
		}
		return nil
	})
}

// IndexNewBlock persists raw evidence only. Indexers with custom parsers must use
// IndexBlockData so raw evidence and classification outcomes share one commit.
func IndexNewBlock(db *gorm.DB, block models.Block, txs []TxDBWrapper, indexerConfig config.IndexConfig) (models.Block, []TxDBWrapper, error) {
	return indexBlockData(db, block, txs, indexerConfig, nil, false)
}

// IndexBlockData atomically publishes raw evidence, parser outcomes, failed-block
// removal and tx_indexed completion. A parser's incomplete result is persisted
// by IndexCustomMessages; only persistence failures roll back the block.
func IndexBlockData(db *gorm.DB, block models.Block, txs []TxDBWrapper, indexerConfig config.IndexConfig, trackers map[string]models.MessageParser) (models.Block, []TxDBWrapper, error) {
	return indexBlockData(db, block, txs, indexerConfig, trackers, true)
}

func indexBlockData(db *gorm.DB, block models.Block, txs []TxDBWrapper, indexerConfig config.IndexConfig, trackers map[string]models.MessageParser, classify bool) (models.Block, []TxDBWrapper, error) {
	originalBlock, originalTxs := block, txs
	txs = cloneBlockTransactions(txs)
	messageTypes := newPendingIDCache(messageTypeIDs)
	eventTypes := newPendingIDCache(messageEventTypeIDs)
	attributeKeys := newPendingIDCache(attributeKeyIDs)
	addresses := newPendingIDCache(addressIDs)
	// Evidence for unknown messages is mandatory. Enable event persistence for
	// this block without changing the caller's configuration.
	for _, tx := range txs {
		for _, message := range tx.Messages {
			if message.PreserveOpaqueEvidence {
				indexerConfig.Flags.IndexMessageEvents = true
			}
		}
	}
	// consider optimizing the transaction, but how? Ordering matters due to foreign key constraints
	// Order required: Block -> (For each Tx: Signer Address -> Tx -> (For each Message: Message -> Taxable Events))
	// Also, foreign key relations are struct value based so create needs to be called first to get right foreign key ID
	err := db.Transaction(func(dbTransaction *gorm.DB) error {
		// remove from failed blocks if exists
		if err := dbTransaction.
			Exec("DELETE FROM failed_blocks WHERE height = ? AND blockchain_id = ?", block.Height, block.ChainID).
			Error; err != nil {
			config.Log.Error("Error updating failed block.", err)
			return err
		}

		consAddress, err := FindOrCreateAddressByAddress(dbTransaction, block.ProposerConsAddress.Address)
		// create cons address if it doesn't exist
		if err != nil {
			config.Log.Error("Error getting/creating cons address DB object.", err)
			return err
		}

		// create block if it doesn't exist
		block.ProposerConsAddressID = consAddress.ID
		block.ProposerConsAddress = consAddress
		block.TxIndexed = true
		if err := dbTransaction.
			Preload("Chain").
			Where(models.Block{Height: block.Height, ChainID: block.ChainID}).
			Assign(models.Block{TxIndexed: true, TimeStamp: block.TimeStamp}).
			FirstOrCreate(&block).Error; err != nil {
			config.Log.Error("Error getting/creating block DB object.", err)
			return err
		}
		if err := nameBulkBlock(dbTransaction, block.ID); err != nil {
			return err
		}

		// pull txes and insert them
		uniqueTxes := make(map[string]models.Tx)
		uniqueAddress := make(map[string]models.Address)

		denomMap := make(map[string]models.Denom)

		for _, tx := range txs {
			if !indexerConfig.Flags.IndexEmptyTransactions && len(tx.Messages) == 0 {
				continue
			}

			tx.Tx.BlockID = block.ID
			tx.Tx.Block = block
			uniqueTxes[tx.Tx.Hash] = tx.Tx
			if len(tx.Tx.SignerAddresses) != 0 {
				for _, signerAddress := range tx.Tx.SignerAddresses {
					uniqueAddress[signerAddress.Address] = signerAddress
				}
			}
			for feeIndex, fee := range tx.Tx.Fees {
				uniqueAddress[fee.PayerAddress.Address] = fee.PayerAddress

				denom := fee.Denomination

				if _, ok := denomMap[denom.Base]; !ok {
					denom, err = FindOrCreateDenomByBase(dbTransaction, denom.Base)
					if err != nil {
						config.Log.Error("Error getting/creating denom DB object.", err)
						return err
					}
					denomMap[denom.Base] = denom
				} else {
					denom = denomMap[denom.Base]
				}

				tx.Tx.Fees[feeIndex].DenominationID = denom.ID
				tx.Tx.Fees[feeIndex].Denomination = denom
			}
		}

		var addressesSlice []models.Address
		for _, address := range uniqueAddress {
			addressesSlice = append(addressesSlice, address)
		}
		// Lock rows in a stable order so concurrent indexers cannot deadlock.
		sort.Slice(addressesSlice, func(i, j int) bool { return addressesSlice[i].Address < addressesSlice[j].Address })

		if err := indexAddresses(dbTransaction, addressesSlice, addresses); err != nil {
			config.Log.Error("Error getting/creating addresses.", err)
			return err
		}

		for _, address := range addressesSlice {
			uniqueAddress[address.Address] = address
		}

		var txesSlice []models.Tx
		for _, tx := range uniqueTxes {

			var signerAddressID uint

			if len(tx.SignerAddresses) != 0 {
				for addressIndex := range tx.SignerAddresses {
					signerAddressID = uniqueAddress[tx.SignerAddresses[addressIndex].Address].ID
					tx.SignerAddresses[addressIndex] = uniqueAddress[tx.SignerAddresses[addressIndex].Address]
					tx.SignerAddresses[addressIndex].ID = signerAddressID
				}
			}

			for feeIndex := range tx.Fees {
				tx.Fees[feeIndex].PayerAddressID = uniqueAddress[tx.Fees[feeIndex].PayerAddress.Address].ID
				tx.Fees[feeIndex].PayerAddress = uniqueAddress[tx.Fees[feeIndex].PayerAddress.Address]
			}
			txesSlice = append(txesSlice, tx)
		}

		if len(txesSlice) != 0 {
			if err := dbTransaction.Clauses(txUpsertConflict()).Create(txesSlice).Error; err != nil {
				config.Log.Error("Error getting/creating txes.", err)
				return err
			}
		}

		for _, tx := range txesSlice {
			uniqueTxes[tx.Hash] = tx
		}

		if err := indexBlockPositions(dbTransaction, block.ID, txs); err != nil {
			config.Log.Error("Error writing transaction block positions.", err)
			return err
		}

		// Create unique message types and post-process them into the messages
		fullUniqueBlockMessageTypes, err := indexMessageTypes(dbTransaction, txs, messageTypes)
		if err != nil {
			return err
		}

		fullUniqueBlockMessageEventTypes := make(map[string]models.MessageEventType)
		if indexerConfig.Flags.IndexMessageEvents {
			fullUniqueBlockMessageEventTypes, err = indexMessageEventTypes(dbTransaction, txs, eventTypes)
			if err != nil {
				return err
			}
		}

		fullUniqueBlockMessageEventAttributeKeys := make(map[string]models.MessageEventAttributeKey)
		if indexerConfig.Flags.IndexMessageEvents {
			fullUniqueBlockMessageEventAttributeKeys, err = indexMessageEventAttributeKeys(dbTransaction, txs, attributeKeys)
			if err != nil {
				return err
			}
		}

		// This complex set of loops is to ensure that foreign key relations are created and attached to downstream models before batch insertion is executed.
		// We are trading off in-app performance for batch insertion here and should consider complexity increase vs performance increase.
		for txIndex, tx := range txs {
			tx.Tx = uniqueTxes[tx.Tx.Hash]
			txs[txIndex].Tx = tx.Tx
			var messagesSlice []*models.Message
			for messageIndex := range tx.Messages {
				tx.Messages[messageIndex].Message.TxID = tx.Tx.ID
				tx.Messages[messageIndex].Message.Tx = tx.Tx
				tx.Messages[messageIndex].Message.MessageTypeID = fullUniqueBlockMessageTypes[tx.Messages[messageIndex].Message.MessageType.MessageType].ID

				tx.Messages[messageIndex].Message.MessageType = fullUniqueBlockMessageTypes[tx.Messages[messageIndex].Message.MessageType.MessageType]

				if indexerConfig.Flags.IndexMessageEvents {
					for eventIndex := range tx.Messages[messageIndex].MessageEvents {
						tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent.MessageEventTypeID = fullUniqueBlockMessageEventTypes[tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent.MessageEventType.Type].ID
						tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent.MessageEventType = fullUniqueBlockMessageEventTypes[tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent.MessageEventType.Type]

						for attributeIndex := range tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes {
							tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes[attributeIndex].MessageEventAttributeKeyID = fullUniqueBlockMessageEventAttributeKeys[tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes[attributeIndex].MessageEventAttributeKey.Key].ID
							tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes[attributeIndex].MessageEventAttributeKey = fullUniqueBlockMessageEventAttributeKeys[tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes[attributeIndex].MessageEventAttributeKey.Key]
						}
					}
				}

				if !indexerConfig.Flags.IndexTxMessageRaw && !tx.Messages[messageIndex].PreserveOpaqueEvidence {
					tx.Messages[messageIndex].Message.MessageBytes = nil
				}

				messagesSlice = append(messagesSlice, &tx.Messages[messageIndex].Message)
			}

			if len(messagesSlice) != 0 {
				if err := dbTransaction.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "tx_id"}, {Name: "message_index"}},
					DoUpdates: messageEvidenceUpdates(),
				}).CreateInBatches(messagesSlice, rowInsertBatchSize).Error; err != nil {
					config.Log.Error("Error getting/creating messages.", err)
					return err
				}
			}

			if indexerConfig.Flags.IndexMessageEvents {
				var messagesEventsSlice []*models.MessageEvent
				for messageIndex := range tx.Messages {
					for eventIndex := range tx.Messages[messageIndex].MessageEvents {
						tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent.MessageID = tx.Messages[messageIndex].Message.ID
						tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent.Message = tx.Messages[messageIndex].Message

						messagesEventsSlice = append(messagesEventsSlice, &tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent)
					}
				}

				if len(messagesEventsSlice) != 0 {
					if err := dbTransaction.Clauses(clause.OnConflict{
						Columns:   []clause.Column{{Name: "message_id"}, {Name: columnIndex}},
						DoUpdates: clause.AssignmentColumns([]string{"message_event_type_id"}),
					}).CreateInBatches(messagesEventsSlice, rowInsertBatchSize).Error; err != nil {
						config.Log.Error("Error getting/creating message events.", err)
						return err
					}
				}

				var messagesEventsAttributesSlice []*models.MessageEventAttribute
				for messageIndex := range tx.Messages {
					for eventIndex := range tx.Messages[messageIndex].MessageEvents {
						for attributeIndex := range tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes {
							tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes[attributeIndex].MessageEventID = tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent.ID
							tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes[attributeIndex].MessageEvent = tx.Messages[messageIndex].MessageEvents[eventIndex].MessageEvent

							messagesEventsAttributesSlice = append(messagesEventsAttributesSlice, &tx.Messages[messageIndex].MessageEvents[eventIndex].Attributes[attributeIndex])
						}
					}
				}

				if len(messagesEventsAttributesSlice) != 0 {
					if err := dbTransaction.Clauses(clause.OnConflict{
						Columns:   []clause.Column{{Name: "message_event_id"}, {Name: columnIndex}},
						DoUpdates: clause.AssignmentColumns([]string{"value", "message_event_attribute_key_id"}),
					}).CreateInBatches(messagesEventsAttributesSlice, rowInsertBatchSize).Error; err != nil {
						config.Log.Error("Error getting/creating message event attributes.", err)
						return err
					}
				}
			}
		}

		if classify {
			return IndexCustomMessages(indexerConfig, dbTransaction, false, txs, trackers)
		}
		return nil
	})
	if err != nil {
		return originalBlock, originalTxs, err
	}
	// A savepoint release is not a commit. Callers supplying an outer transaction
	// cannot promote new IDs, because their later rollback would invalidate them.
	if _, nested := db.Statement.ConnPool.(gorm.TxCommitter); !nested {
		messageTypes.publish()
		eventTypes.publish()
		attributeKeys.publish()
		addresses.publish()
	}

	// Contract: ensure that block and txs have been loaded with the indexed data before returning
	return block, txs, nil
}

// The lookup tables (message types, event types, attribute keys) hold a small
// set of values that recur in nearly every block. Re-upserting them per block
// meant every indexer process took an exclusive row lock on the same handful of
// rows, so processes serialised on Lock/transactionid rather than running in
// parallel, and three indexers were no faster than one.
//
// A row's id never changes once assigned, so remember it per process and send
// only genuinely new values to the database. A miss falls through to the
// original upsert, which is what makes this safe when another process inserts a
// value first.
type idCache struct {
	mu sync.RWMutex
	m  map[string]uint
}

func newIDCache() *idCache { return &idCache{m: make(map[string]uint)} }

func (c *idCache) get(key string) (uint, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	id, ok := c.m[key]
	return id, ok
}

func (c *idCache) put(key string, id uint) {
	if id == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = id
}

var (
	messageTypeIDs      = newIDCache()
	messageEventTypeIDs = newIDCache()
	attributeKeyIDs     = newIDCache()
	addressIDs          = newIDCache()
)

// splitKnown fills in the IDs of rows already in the table with a plain read,
// which takes no row locks, and returns them apart from the rows still to be
// inserted. An upsert of an existing row locks it until the block commits, and
// with parallel indexers those locks deadlocked across the dimension tables.
func splitKnown[T any](db *gorm.DB, model interface{}, column string, rows []T, key func(T) string, withID func(T, uint) T) (known, missing []T, err error) {
	if len(rows) == 0 {
		return nil, nil, nil
	}
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = key(row)
	}
	var found []struct {
		ID        uint
		LookupKey string
	}
	if err := db.Model(model).Select("id, "+column+" AS lookup_key").Where(column+" IN ?", keys).Scan(&found).Error; err != nil {
		return nil, nil, err
	}
	ids := make(map[string]uint, len(found))
	for _, row := range found {
		ids[row.LookupKey] = row.ID
	}
	for _, row := range rows {
		if id, ok := ids[key(row)]; ok && id != 0 {
			known = append(known, withID(row, id))
		} else {
			missing = append(missing, row)
		}
	}
	return known, missing, nil
}

// indexAddresses sets the ID of each address, which must be sorted. The upsert
// locks every row it touches until the block commits, so parallel indexers
// sharing common addresses (fee payers, module accounts) waited on each other
// block after block. Known IDs come from the cache, then from a plain read, and
// only addresses not yet in the table are upserted.
func indexAddresses(db *gorm.DB, addresses []models.Address, ids *pendingIDCache) error {
	var missing []string
	for i := range addresses {
		if id, ok := ids.get(addresses[i].Address); ok {
			addresses[i].ID = id
		} else {
			missing = append(missing, addresses[i].Address)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var found []models.Address
	if err := db.Where("address IN ?", missing).Find(&found).Error; err != nil {
		return err
	}
	for _, address := range found {
		ids.put(address.Address, address.ID)
	}
	var create []models.Address
	for i := range addresses {
		if id, ok := ids.get(addresses[i].Address); ok {
			addresses[i].ID = id
		} else if addresses[i].ID == 0 {
			create = append(create, addresses[i])
		}
	}
	if len(create) == 0 {
		return nil
	}
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "address"}},
		DoUpdates: clause.AssignmentColumns([]string{"address"}),
	}).Create(&create).Error; err != nil {
		return err
	}
	for _, address := range create {
		ids.put(address.Address, address.ID)
	}
	for i := range addresses {
		if addresses[i].ID == 0 {
			addresses[i].ID, _ = ids.get(addresses[i].Address)
		}
	}
	return nil
}

func indexMessageTypes(db *gorm.DB, txs []TxDBWrapper, ids *pendingIDCache) (map[string]models.MessageType, error) {
	fullUniqueBlockMessageTypes := make(map[string]models.MessageType)
	for _, tx := range txs {
		for messageTypeKey, messageType := range tx.UniqueMessageTypes {
			fullUniqueBlockMessageTypes[messageTypeKey] = messageType
		}
	}

	var messageTypesSlice []models.MessageType
	for key, messageType := range fullUniqueBlockMessageTypes {
		if id, ok := ids.get(messageType.MessageType); ok {
			messageType.ID = id
			fullUniqueBlockMessageTypes[key] = messageType
			continue
		}
		messageTypesSlice = append(messageTypesSlice, messageType)
	}
	// Lock rows in a stable order so concurrent indexers cannot deadlock.
	sort.Slice(messageTypesSlice, func(i, j int) bool { return messageTypesSlice[i].MessageType < messageTypesSlice[j].MessageType })
	known, messageTypesSlice, err := splitKnown(db, &models.MessageType{}, "message_type", messageTypesSlice,
		func(m models.MessageType) string { return m.MessageType },
		func(m models.MessageType, id uint) models.MessageType { m.ID = id; return m })
	if err != nil {
		config.Log.Error("Error getting/creating message types.", err)
		return nil, err
	}

	if len(messageTypesSlice) != 0 {
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "message_type"}},
			DoUpdates: clause.AssignmentColumns([]string{"message_type"}),
		}).Create(messageTypesSlice).Error; err != nil {
			config.Log.Error("Error getting/creating message types.", err)
			return nil, err
		}
	}

	for _, messageType := range append(known, messageTypesSlice...) {
		fullUniqueBlockMessageTypes[messageType.MessageType] = messageType
		ids.put(messageType.MessageType, messageType.ID)
	}

	return fullUniqueBlockMessageTypes, nil
}

func indexMessageEventTypes(db *gorm.DB, txs []TxDBWrapper, ids *pendingIDCache) (map[string]models.MessageEventType, error) {
	fullUniqueBlockMessageEventTypes := make(map[string]models.MessageEventType)

	for _, tx := range txs {
		for messageEventTypeKey, messageEventType := range tx.UniqueMessageEventTypes {
			fullUniqueBlockMessageEventTypes[messageEventTypeKey] = messageEventType
		}
	}

	var messageTypesSlice []models.MessageEventType
	for key, messageType := range fullUniqueBlockMessageEventTypes {
		if id, ok := ids.get(messageType.Type); ok {
			messageType.ID = id
			fullUniqueBlockMessageEventTypes[key] = messageType
			continue
		}
		messageTypesSlice = append(messageTypesSlice, messageType)
	}
	// Lock rows in a stable order so concurrent indexers cannot deadlock.
	sort.Slice(messageTypesSlice, func(i, j int) bool { return messageTypesSlice[i].Type < messageTypesSlice[j].Type })
	known, messageTypesSlice, err := splitKnown(db, &models.MessageEventType{}, columnType, messageTypesSlice,
		func(m models.MessageEventType) string { return m.Type },
		func(m models.MessageEventType, id uint) models.MessageEventType { m.ID = id; return m })
	if err != nil {
		config.Log.Error("Error getting/creating message event types.", err)
		return nil, err
	}

	if len(messageTypesSlice) != 0 {
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: columnType}},
			DoUpdates: clause.AssignmentColumns([]string{columnType}),
		}).Create(messageTypesSlice).Error; err != nil {
			config.Log.Error("Error getting/creating message event types.", err)
			return nil, err
		}
	}

	for _, messageType := range append(known, messageTypesSlice...) {
		fullUniqueBlockMessageEventTypes[messageType.Type] = messageType
		ids.put(messageType.Type, messageType.ID)
	}

	return fullUniqueBlockMessageEventTypes, nil
}

func indexMessageEventAttributeKeys(db *gorm.DB, txs []TxDBWrapper, ids *pendingIDCache) (map[string]models.MessageEventAttributeKey, error) {
	fullUniqueMessageEventAttributeKeys := make(map[string]models.MessageEventAttributeKey)

	for _, tx := range txs {
		for messageEventAttributeKey, messageEventAttribute := range tx.UniqueMessageAttributeKeys {
			fullUniqueMessageEventAttributeKeys[messageEventAttributeKey] = messageEventAttribute
		}
	}

	var messageEventAttributeKeysSlice []models.MessageEventAttributeKey
	for key, messageEventAttributeKey := range fullUniqueMessageEventAttributeKeys {
		if id, ok := ids.get(messageEventAttributeKey.Key); ok {
			messageEventAttributeKey.ID = id
			fullUniqueMessageEventAttributeKeys[key] = messageEventAttributeKey
			continue
		}
		messageEventAttributeKeysSlice = append(messageEventAttributeKeysSlice, messageEventAttributeKey)
	}
	// Lock rows in a stable order so concurrent indexers cannot deadlock.
	sort.Slice(messageEventAttributeKeysSlice, func(i, j int) bool {
		return messageEventAttributeKeysSlice[i].Key < messageEventAttributeKeysSlice[j].Key
	})
	known, messageEventAttributeKeysSlice, err := splitKnown(db, &models.MessageEventAttributeKey{}, columnKey, messageEventAttributeKeysSlice,
		func(m models.MessageEventAttributeKey) string { return m.Key },
		func(m models.MessageEventAttributeKey, id uint) models.MessageEventAttributeKey { m.ID = id; return m })
	if err != nil {
		config.Log.Error("Error getting/creating message event attribute keys.", err)
		return nil, err
	}

	if len(messageEventAttributeKeysSlice) != 0 {
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: columnKey}},
			DoUpdates: clause.AssignmentColumns([]string{columnKey}),
		}).Create(messageEventAttributeKeysSlice).Error; err != nil {
			config.Log.Error("Error getting/creating message event attribute keys.", err)
			return nil, err
		}
	}

	for _, messageEventAttributeKey := range append(known, messageEventAttributeKeysSlice...) {
		fullUniqueMessageEventAttributeKeys[messageEventAttributeKey.Key] = messageEventAttributeKey
		ids.put(messageEventAttributeKey.Key, messageEventAttributeKey.ID)
	}

	return fullUniqueMessageEventAttributeKeys, nil
}

// Postgres caps one statement at 65535 bind parameters. A single 2025 Hub
// transaction can carry more message event attributes than that.
const rowInsertBatchSize = 4000

func IndexCustomMessages(conf config.IndexConfig, db *gorm.DB, dryRun bool, blockDBWrapper []TxDBWrapper, messageParserTrackers map[string]models.MessageParser) error {
	if dryRun {
		return nil
	}
	return db.Transaction(func(dbTransaction *gorm.DB) error {
		for _, tx := range blockDBWrapper {
			for _, message := range tx.Messages {
				if len(message.MessageParsedDatasets) != 0 {
					for _, parsedData := range message.MessageParsedDatasets {

						// Pre clear old errors
						if parsedData.Parser != nil {
							err := DeleteCustomMessageParserError(dbTransaction, message.Message, messageParserTrackers[(*parsedData.Parser).Identifier()])
							if err != nil {
								config.Log.Error("Error clearing block event error.", err)
								return err
							}
						}

						if parsedData.Error == nil && parsedData.Data != nil && parsedData.Parser != nil {

							// to avoid an import cyrcle, this intermediate type was required. It may be possible to remove it by changing the belongs-to relation to a one-to-many relation on the two models.
							combinedEventsWithAttribues := []parsers.MessageEventWithAttributes{}
							for _, event := range message.MessageEvents {
								attrs := event.Attributes
								combinedEventsWithAttribues = append(combinedEventsWithAttribues, parsers.MessageEventWithAttributes{Event: event.MessageEvent, Attributes: attrs})
							}
							err := (*parsedData.Parser).IndexMessage(parsedData.Data, dbTransaction, message.Message, combinedEventsWithAttribues, conf)
							if err != nil {
								config.Log.Error("Error indexing message.", err)
								return err
							}
						} else if parsedData.Error != nil && parsedData.Parser != nil {
							if invalidator, ok := (*parsedData.Parser).(parsers.MessageParseFailureInvalidator); ok {
								if err := invalidator.InvalidateMessage(dbTransaction, message.Message); err != nil {
									return err
								}
							}
							err := CreateMessageParserError(dbTransaction, message.Message, messageParserTrackers[(*parsedData.Parser).Identifier()], parsedData.Error)
							if err != nil {
								config.Log.Error("Error inserting message parser error.", err)
								return err
							}
						}
					}
				}
			}
		}

		return nil
	})
}
