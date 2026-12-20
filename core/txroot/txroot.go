// Package txroot checks a block's transaction list against its header, so a
// position taken from the list is the transaction's real place in the block.
package txroot

import (
	"bytes"
	"fmt"

	cmttypes "github.com/cometbft/cometbft/types"
)

// Check refuses a list whose merkle root is not the header's data_hash: a
// list out of order, incomplete or from another block. Only block versions
// 10 and 11 are accepted, the ones whose root is the merkle root of the raw
// transactions. A version 10 block with no transactions may carry no
// data_hash.
func Check(height int64, version uint64, dataHash []byte, txs cmttypes.Txs) error {
	if version != 10 && version != 11 {
		return fmt.Errorf("block %d: block version %d is not one whose transaction root is known; refused", height, version)
	}
	if len(dataHash) == 0 {
		if version == 10 && len(txs) == 0 {
			return nil
		}
		return fmt.Errorf("block %d: header has no data_hash, so the order of its %d transactions cannot be checked; refused", height, len(txs))
	}
	if got := txs.Hash(); !bytes.Equal(got, dataHash) {
		return fmt.Errorf("block %d: the merkle root of its %d listed transactions is %X but the header's data_hash is %X: the list is out of order, incomplete or not this block's; refused", height, len(txs), got, dataHash)
	}
	return nil
}
