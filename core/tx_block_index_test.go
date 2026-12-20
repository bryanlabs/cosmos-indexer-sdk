package core

import (
	"strings"
	"testing"

	dbTypes "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	cmttypes "github.com/cometbft/cometbft/types"
)

// The transaction search path gets each transaction's index from the
// block's own list: every transaction is placed, including ones the search
// returned out of order and ones whose stored hash is lowercase, a position
// already set is kept, and a transaction the block does not list is refused.
func TestSetBlockIndexes(t *testing.T) {
	block := cmttypes.Txs{cmttypes.Tx("a"), cmttypes.Tx("b"), cmttypes.Tx("c")}
	hash := func(i int) string { return tendermintHashToHex(block[i].Hash()) }
	kept := 9
	txs := []dbTypes.TxDBWrapper{
		{Tx: models.Tx{Hash: hash(2)}},
		{Tx: models.Tx{Hash: strings.ToLower(hash(0))}},
		{Tx: models.Tx{Hash: hash(1)}, BlockIndex: &kept},
	}
	if err := SetBlockIndexes(txs, block); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{2, 0, 9} {
		if txs[i].BlockIndex == nil || *txs[i].BlockIndex != want {
			t.Fatalf("tx %d: index %v, want %d", i, txs[i].BlockIndex, want)
		}
	}
	other := []dbTypes.TxDBWrapper{{Tx: models.Tx{Hash: tendermintHashToHex(cmttypes.Tx("z").Hash())}}}
	if err := SetBlockIndexes(other, block); err == nil {
		t.Fatal("a transaction the block does not list was placed")
	}
}
