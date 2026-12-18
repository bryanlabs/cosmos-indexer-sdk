package db

import (
	"sort"
	"strconv"
	"strings"

	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"gorm.io/gorm"
)

// pendingIDCache never exposes uncommitted lookup IDs to another block. Only
// the owner of a successfully committed top-level transaction may publish it.
type pendingIDCache struct {
	committed *idCache
	ids       map[string]uint
}

func newPendingIDCache(committed *idCache) *pendingIDCache {
	return &pendingIDCache{committed: committed, ids: make(map[string]uint)}
}

func (c *pendingIDCache) get(key string) (uint, bool) {
	if id, ok := c.ids[key]; ok {
		return id, true
	}
	return c.committed.get(key)
}

func (c *pendingIDCache) put(key string, id uint) {
	if id != 0 {
		c.ids[key] = id
	}
}

func (c *pendingIDCache) publish() {
	for key, id := range c.ids {
		c.committed.put(key, id)
	}
}

// Raw persistence attaches database IDs throughout these slices. Keep the
// caller's retry input independent of those mutations until commit succeeds.
func cloneBlockTransactions(txs []TxDBWrapper) []TxDBWrapper {
	cloned := append([]TxDBWrapper(nil), txs...)
	for i, tx := range txs {
		cloned[i].Tx.SignerAddresses = append([]models.Address(nil), tx.Tx.SignerAddresses...)
		cloned[i].Tx.Fees = append([]models.Fee(nil), tx.Tx.Fees...)
		cloned[i].Messages = append([]MessageDBWrapper(nil), tx.Messages...)
		for j, message := range tx.Messages {
			cloned[i].Messages[j].MessageEvents = append([]MessageEventDBWrapper(nil), message.MessageEvents...)
			for k, event := range message.MessageEvents {
				cloned[i].Messages[j].MessageEvents[k].Attributes = append([]models.MessageEventAttribute(nil), event.Attributes...)
			}
		}
	}
	return cloned
}

// indexBlockPositions keeps each written transaction's index in its block, so
// the tax replay orders a block's transactions as the chain ran them. A
// position is kept only for a transaction whose stored row is in this block:
// a hash the chain included again in a later block keeps the row, and the
// position, of the block it is stored in. Writing a block again rewrites the
// same positions.
func indexBlockPositions(db *gorm.DB, blockID uint, txs []TxDBWrapper) error {
	type position struct {
		hash  string
		index int
	}
	var positions []position
	seen := map[string]bool{}
	for _, tx := range txs {
		if tx.BlockIndex == nil || tx.Tx.Hash == "" || seen[tx.Tx.Hash] {
			continue
		}
		seen[tx.Tx.Hash] = true
		positions = append(positions, position{tx.Tx.Hash, *tx.BlockIndex})
	}
	if len(positions) == 0 {
		return nil
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i].hash < positions[j].hash })
	hashes := make([]string, len(positions))
	indexes := make([]string, len(positions))
	for i, p := range positions {
		hashes[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p.hash) + `"`
		indexes[i] = strconv.Itoa(p.index)
	}
	return db.Exec(`INSERT INTO tx_block_positions (tx_id, block_index)
SELECT t.id, v.block_index
FROM unnest(?::text[], ?::int[]) AS v(hash, block_index)
JOIN txes t ON t.hash = v.hash AND t.block_id = ?
ON CONFLICT (tx_id) DO UPDATE SET block_index = EXCLUDED.block_index`,
		"{"+strings.Join(hashes, ",")+"}", "{"+strings.Join(indexes, ",")+"}", blockID).Error
}
