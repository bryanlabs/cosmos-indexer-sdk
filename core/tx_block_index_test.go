package core

import (
	"strings"
	"testing"

	dbTypes "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	cmtversion "github.com/cometbft/cometbft/proto/tendermint/version"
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

// Positions are taken only from a list whose merkle root is the header's
// data_hash: a reordered list under the same header is refused and places
// nothing.
func TestSetCheckedBlockIndexes(t *testing.T) {
	list := cmttypes.Txs{cmttypes.Tx("a"), cmttypes.Tx("b")}
	header := cmttypes.Header{Version: cmtversion.Consensus{Block: 11}, Height: 5, DataHash: list.Hash()}
	txs := []dbTypes.TxDBWrapper{{Tx: models.Tx{Hash: tendermintHashToHex(list[1].Hash())}}}
	if err := SetCheckedBlockIndexes(txs, &cmttypes.Block{Header: header, Data: cmttypes.Data{Txs: list}}); err != nil {
		t.Fatal(err)
	}
	if txs[0].BlockIndex == nil || *txs[0].BlockIndex != 1 {
		t.Fatalf("index %v, want 1", txs[0].BlockIndex)
	}
	swapped := cmttypes.Txs{list[1], list[0]}
	txs[0].BlockIndex = nil
	err := SetCheckedBlockIndexes(txs, &cmttypes.Block{Header: header, Data: cmttypes.Data{Txs: swapped}})
	if err == nil || !strings.Contains(err.Error(), "merkle root") {
		t.Fatalf("reordered list: %v", err)
	}
	if txs[0].BlockIndex != nil {
		t.Fatal("a refused list placed a transaction")
	}
	if err := SetCheckedBlockIndexes(txs, nil); err == nil {
		t.Fatal("no block placed transactions")
	}
}
