package core

import (
	"fmt"
	"strings"

	"github.com/DefiantLabs/cosmos-indexer/core/txroot"
	dbTypes "github.com/DefiantLabs/cosmos-indexer/db"
	cmttypes "github.com/cometbft/cometbft/types"
)

// SetCheckedBlockIndexes gives each transaction its index in the block's own
// list, once the list's merkle root matches the header's data_hash, for the
// transaction search path, which returns transactions without one
// (ProcessRPCTXs). Without it a block indexed that way stores no position
// for any of its transactions and the replay marks their order unconfirmed.
// A transaction the block does not list is an error, so the block fails
// rather than storing a position the chain does not have. A hash listed
// twice keeps its first index, as the block path does. A list that fails the
// root check fails the block the same way.
func SetCheckedBlockIndexes(txs []dbTypes.TxDBWrapper, block *cmttypes.Block) error {
	if block == nil {
		return fmt.Errorf("no block to take transaction positions from")
	}
	if err := txroot.Check(block.Height, block.Version.Block, block.DataHash, block.Txs); err != nil {
		return err
	}
	return SetBlockIndexes(txs, block.Txs)
}

// SetBlockIndexes assigns the positions from a list already checked against
// its header (SetCheckedBlockIndexes).
func SetBlockIndexes(txs []dbTypes.TxDBWrapper, block cmttypes.Txs) error {
	at := make(map[string]int, len(block))
	for i, tx := range block {
		hash := tendermintHashToHex(tx.Hash())
		if _, ok := at[hash]; !ok {
			at[hash] = i
		}
	}
	for i := range txs {
		if txs[i].BlockIndex != nil {
			continue
		}
		idx, ok := at[strings.ToUpper(txs[i].Tx.Hash)]
		if !ok {
			return fmt.Errorf("transaction %s is not in the block's list", txs[i].Tx.Hash)
		}
		txs[i].BlockIndex = &idx
	}
	return nil
}
