package txroot

import (
	"strings"
	"testing"

	cmttypes "github.com/cometbft/cometbft/types"
)

func TestCheck(t *testing.T) {
	txs := cmttypes.Txs{[]byte("a"), []byte("b"), []byte("c")}
	root := txs.Hash()
	swapped := cmttypes.Txs{txs[1], txs[0], txs[2]}
	cases := []struct {
		name    string
		version uint64
		hash    []byte
		txs     cmttypes.Txs
		refuse  string
	}{
		{"matching root", 11, root, txs, ""},
		{"matching root v10", 10, root, txs, ""},
		{"out of order", 11, root, swapped, "merkle root"},
		{"missing tx", 11, root, txs[:2], "merkle root"},
		{"empty v10 block without hash", 10, nil, nil, ""},
		{"empty v11 block without hash", 11, nil, nil, "no data_hash"},
		{"txs without hash", 10, nil, txs, "no data_hash"},
		{"unknown version", 12, root, txs, "block version"},
	}
	for _, c := range cases {
		err := Check(7, c.version, c.hash, c.txs)
		switch {
		case c.refuse == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refuse != "" && (err == nil || !strings.Contains(err.Error(), c.refuse)):
			t.Errorf("%s: want refusal %q, got %v", c.name, c.refuse, err)
		}
	}
}
