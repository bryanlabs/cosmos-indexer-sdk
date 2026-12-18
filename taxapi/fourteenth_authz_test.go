package taxapi

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/DefiantLabs/cosmos-indexer/config"
	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/cosmos/cosmos-sdk/x/authz"
	bank "github.com/cosmos/cosmos-sdk/x/bank/types"
)

// parsedAddr is a valid synthetic address of n bytes.
func parsedAddr(t *testing.T, seed string, n int) string {
	t.Helper()
	h := sha256.Sum256([]byte("fourteenth-review:" + seed))
	s, err := bech32.ConvertAndEncode("cosmos", h[:n])
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func parsedEv(typ string, attrs ...[2]string) txlog.LogMessageEvent {
	e := txlog.LogMessageEvent{Type: typ}
	for _, a := range attrs {
		e.Attributes = append(e.Attributes, txlog.Attribute{Key: a[0], Value: a[1]})
	}
	return e
}

func parsedTransfer(from, to, amount string, extra ...[2]string) txlog.LogMessageEvent {
	return parsedEv("transfer", append([][2]string{{"recipient", to}, {"sender", from}, {"amount", amount}}, extra...)...)
}

func parsedAny(t *testing.T, m sdk.Msg) *codectypes.Any {
	t.Helper()
	a, err := codectypes.NewAnyWithValue(m)
	if err != nil {
		t.Fatal(err)
	}
	return &codectypes.Any{TypeUrl: a.TypeUrl, Value: append([]byte(nil), a.Value...)}
}

// parsedMsg is one stored message: the message, its log, its stored id and
// its index in its transaction.
type parsedMsg struct {
	msg sdk.Msg
	log *txlog.LogMessage
	id  uint
}

// parsedTx is one transaction as the indexer stores it: its messages in
// order, the wallets that paid its fee, and its stored position in the
// block (none when seq is negative).
type parsedTx struct {
	hash string
	seq  int
	msgs []parsedMsg
	fees []string
}

// parsedRows runs the real parser on every message and the report's row
// reader (priceWalletRows, with ATOM at 5 on every day) for each wallet, as
// a report over the wallet set reads them. Every transaction is in one
// block at at.
func parsedRows(t *testing.T, at time.Time, wallets []string, txs []parsedTx) []Row {
	t.Helper()
	return parsedRowsWith(t, at, wallets, txs, nil)
}

// parsedRowsWith is parsedRows with the block's begin- and end-block rows
// (tax.ClassifyBlockLifecycle) read beside the transactions.
func parsedRowsWith(t *testing.T, at time.Time, wallets []string, txs []parsedTx, block []tax.TaxableEvent) []Row {
	t.Helper()
	oracle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(apiContentType, apiJSONContentType)
		if r.URL.Path == "/denoms" {
			fmt.Fprint(w, `{"denoms":{"uatom":{"symbol":"ATOM","decimals":6}}}`)
			return
		}
		if r.URL.Query().Get("denom") == "uatom" {
			fmt.Fprint(w, `{"usd":5,"found":true}`)
			return
		}
		fmt.Fprint(w, `{"found":false}`)
	}))
	t.Cleanup(oracle.Close)
	s := NewServer(nil, NewOracle(oracle.URL, ""), DefaultNativeAsset)
	var events []tax.TaxableEvent
	exec := execPositions{txSeq: map[string]uint64{}, msgIndex: map[uint]int{}}
	for _, tx := range txs {
		if tx.seq >= 0 {
			exec.txSeq[tx.hash] = uint64(tx.seq)
		}
		for i, m := range tx.msgs {
			out, err := (&tax.Parser{}).ParseMessage(m.msg, m.log, config.IndexConfig{})
			if err != nil {
				t.Fatal(err)
			}
			for sub, e := range (*out).([]tax.TaxableEvent) {
				e.MessageID, e.SubIndex, e.Timestamp, e.TxHash = m.id, sub, at, tx.hash
				events = append(events, e)
			}
			exec.msgIndex[m.id] = i
		}
	}
	events = append(events, block...)
	var rows []Row
	for _, w := range wallets {
		var mine []tax.TaxableEvent
		for _, e := range events {
			if e.FromAddr == w || e.ToAddr == w {
				mine = append(mine, e)
			}
		}
		var fees []feeRec
		for _, tx := range txs {
			for _, payer := range tx.fees {
				if payer == w {
					fees = append(fees, feeRec{Amount: "10000", Denom: apiUatom, Ts: at, Hash: tx.hash})
				}
			}
		}
		for _, r := range s.priceWalletRows(apiMainnet, w, walletRows{Events: mine, Fees: fees, Exec: exec}) {
			setRowWallet(&r, w)
			rows = append(rows, r)
		}
	}
	return rows
}

// chainHas reports whether order, a list of row indexes, is one of the
// orders chainOrders gives the block of rows.
func chainHas(t *testing.T, rows []Row, order []int) (bool, [][]int) {
	t.Helper()
	blocks := chainOrders(rows)
	if len(blocks) != 1 {
		t.Fatalf("%d blocks", len(blocks))
	}
	listed, ok := enumerateOrders(blocks[0], 100000)
	if !ok {
		t.Fatal("too many orders to list")
	}
	want := fmt.Sprint(order)
	for _, o := range listed {
		if fmt.Sprint(o) == want {
			return true, listed
		}
	}
	return false, listed
}

// rowIndex is the index of the first row of rows that match picks.
func rowIndex(t *testing.T, rows []Row, match func(Row) bool) int {
	t.Helper()
	for i, r := range rows {
		if match(r) {
			return i
		}
	}
	t.Fatal("no row matches")
	return -1
}

// Finding 1: in one MsgExec, A runs a contract that pays A one ATOM, which
// A records as income at 5, and then sends one ATOM to B. B sells it for 9
// the next day. The parser stores the contract's payment after the send
// (supplement rows go after every inner message), so the stored order is
// not the order the chain ran them in. The model of the carry check must
// allow the true order, and a kept carry must give B the true basis, 5.
func TestFourteenthAuthz(t *testing.T) {
	a, b, contract := parsedAddr(t, "a", 20), parsedAddr(t, "b", 20), parsedAddr(t, "contract", 32)
	idx := func(i string) [2]string { return [2]string{"authz_msg_index", i} }
	execMsg := &authz.MsgExec{Grantee: a, Msgs: []*codectypes.Any{
		parsedAny(t, &wasmtypes.MsgExecuteContract{Sender: a, Contract: contract}),
		parsedAny(t, &bank.MsgSend{FromAddress: a, ToAddress: b, Amount: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 1000000))}),
	}}
	log := &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		parsedEv("execute", [2]string{"_contract_address", contract}, idx("0")),
		parsedTransfer(contract, a, "1000000uatom", idx("0")),
		parsedTransfer(a, b, "1000000uatom", idx("1")),
	}}
	h := ownDay1
	rows := parsedRows(t, h, []string{a, b}, []parsedTx{{hash: "X", seq: -1, msgs: []parsedMsg{{execMsg, log, 11}}}})
	if len(rows) != 3 {
		t.Fatalf("%d rows: %s", len(rows), replayOrderText(rows))
	}
	pay := rowIndex(t, rows, func(r Row) bool { return r.wallet == a && r.Direction == "in" })
	sendA := rowIndex(t, rows, func(r Row) bool { return r.wallet == a && r.Direction == apiOut })
	sendB := rowIndex(t, rows, func(r Row) bool { return r.wallet == b })
	if rows[pay].SubIndex < rows[sendA].SubIndex {
		t.Fatalf("the parser now stores the payment first; the finding needs it stored after the send")
	}
	rows[pay].UserTag = TagIncome
	truth := []int{pay, sendA, sendB}
	ok, listed := chainHas(t, rows, truth)
	sale := ownSale(b, h.AddDate(0, 0, 1), 1, 9)
	all := append(append([]Row(nil), rows...), sale)
	markOrderUnconfirmed(all)
	all = MarkOwnTransfers(all, []string{a, b})
	lines := form8949ForWallet(all, b, true)
	if len(lines) != 1 {
		t.Fatalf("B's lines %+v", lines)
	}
	paired := hasOwnTransfer(all)
	if !ok || (paired && !lines[0].CostBasis.Equal(d(5))) {
		state := "unpaired"
		if paired {
			state = "paired"
		}
		t.Fatalf("%s; modeled orders %v, actual %v; B sale basis=%s vs chain=5, gain=%s vs 4", state, listed, truth, lines[0].CostBasis, lines[0].GainLoss)
	}
	if len(listed) < 2 {
		t.Fatalf("one order modeled: %v", listed)
	}
}
