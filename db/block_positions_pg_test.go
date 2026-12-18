package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/config"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/stretchr/testify/require"
)

func positionedBlock(height int64, hashes ...string) (models.Block, []TxDBWrapper) {
	block := models.Block{Height: height, ChainID: 1, TimeStamp: time.Date(2025, 1, 1, 0, 0, int(height), 0, time.UTC), ProposerConsAddress: models.Address{Address: "proposer"}}
	var txs []TxDBWrapper
	for i, hash := range hashes {
		index := i
		txs = append(txs, TxDBWrapper{Tx: models.Tx{Hash: hash}, BlockIndex: &index})
	}
	return block, txs
}

func TestIndexBlockDataKeepsBlockPositionsPostgres(t *testing.T) {
	database := publicationDatabase(t)
	conf := config.IndexConfig{}
	conf.Flags.IndexEmptyTransactions = true
	prefix := fmt.Sprintf("pos-%d-", time.Now().UnixNano())
	first, second := prefix+"first", prefix+"second"

	block, txs := positionedBlock(200, second, first)
	txs[0].BlockIndex, txs[1].BlockIndex = intPointer(1), intPointer(0)
	_, _, err := IndexNewBlock(database, block, txs, conf)
	require.NoError(t, err)
	_, _, err = IndexNewBlock(database, block, txs, conf)
	require.NoError(t, err)

	again, txs := positionedBlock(201, prefix+"later", first)
	_, _, err = IndexNewBlock(database, again, txs, conf)
	require.NoError(t, err)

	var got []struct {
		Hash       string
		Height     int64
		BlockIndex int
	}
	require.NoError(t, database.Raw(`SELECT t.hash, b.height, p.block_index FROM pg_temp.tx_block_positions p
JOIN pg_temp.txes t ON t.id = p.tx_id JOIN pg_temp.blocks b ON b.id = t.block_id ORDER BY b.height, p.block_index`).Scan(&got).Error)
	require.Equal(t, []struct {
		Hash       string
		Height     int64
		BlockIndex int
	}{{first, 200, 0}, {second, 200, 1}, {prefix + "later", 201, 0}}, got, "a hash included again keeps the block it is stored in, and its position there")
}

func intPointer(n int) *int { return &n }
