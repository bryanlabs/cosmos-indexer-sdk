package taxapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/DefiantLabs/cosmos-indexer/config"
	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	bank "github.com/cosmos/cosmos-sdk/x/bank/types"
	disttypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
)

// The order model of the carry check (chainOrders) against the real parser:
// each test builds a message or block whose execution order is known, runs
// tax.Parser.ParseMessage (and tax.ClassifyBlockLifecycle for block rows)
// and the report's row reader, and asserts the true order is among the
// orders the model allows.

const parsedDistribution = "cosmos1jv65s3grqf6v6jl3dp4t6c9t9rk99cd88lyufl"

// parsedFixture is one mainnet message of tax/testdata: its type, its event
// log and the message rebuilt from the log, as taxrepair replays it.
func parsedFixture(t *testing.T, path string) (string, *txlog.LogMessage, sdk.Msg) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		MessageType string                  `json:"message_type"`
		Events      []txlog.LogMessageEvent `json:"events"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if f.MessageType == "" {
		return "", nil, nil
	}
	log := &txlog.LogMessage{Events: f.Events}
	msg, err := tax.ReconstructMsg(f.MessageType, log)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return f.MessageType, log, msg
}

// parsedWallets is every account the parser's rows for msg name.
func parsedWallets(t *testing.T, msg sdk.Msg, log *txlog.LogMessage) []string {
	t.Helper()
	out, err := (&tax.Parser{}).ParseMessage(msg, log, config.IndexConfig{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var ws []string
	for _, e := range (*out).([]tax.TaxableEvent) {
		for _, a := range []string{e.FromAddr, e.ToAddr} {
			if a != "" && !seen[a] {
				seen[a] = true
				ws = append(ws, a)
			}
		}
	}
	sort.Strings(ws)
	return ws
}

// allFree reports whether n runs its rows' events in any order.
func allFree(n *orderNode) bool {
	switch {
	case n == nil || len(n.rows) > 0:
		return true
	case n.tooMany || len(n.alts) > 0:
		return false
	}
	for i, k := range n.kids {
		if len(n.after[i]) != 0 || len(k.rows) == 0 {
			return false
		}
	}
	return true
}

func allRows(rows []Row) []int {
	idx := make([]int, len(rows))
	for i := range idx {
		idx[i] = i
	}
	return idx
}

// withAuthzIndex is log with every event inside the inner message at index i
// of a MsgExec.
func withAuthzIndex(events []txlog.LogMessageEvent, i string) []txlog.LogMessageEvent {
	out := make([]txlog.LogMessageEvent, len(events))
	for k, e := range events {
		out[k] = txlog.LogMessageEvent{Type: e.Type, Attributes: append(append([]txlog.Attribute(nil), e.Attributes...), txlog.Attribute{Key: "authz_msg_index", Value: i})}
	}
	return out
}

// Every mainnet contract fixture, on its own and as the first inner message
// of a MsgExec followed by a bank send: the parser writes a contract
// message's rows by kind and its supplement rows after the whole top-level
// message, so every row it writes for a contract is marked contract written
// and the model runs every row of the message in any order.
func TestFourteenthContractFixturesRunFree(t *testing.T) {
	paths, err := filepath.Glob("../tax/testdata/*.json")
	if err != nil {
		t.Fatal(err)
	}
	a, b := parsedAddr(t, "fixture-a", 20), parsedAddr(t, "fixture-b", 20)
	checked := 0
	for _, p := range paths {
		typ, log, msg := parsedFixture(t, p)
		if !strings.HasPrefix(typ, "/cosmwasm.wasm.v1.") {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(p), ".json")
		wallets := parsedWallets(t, msg, log)
		rows := parsedRows(t, ownDay1, wallets, []parsedTx{{hash: "X", seq: -1, msgs: []parsedMsg{{msg, log, 1}}}})
		if len(rows) == 0 {
			continue
		}
		checked++
		for _, r := range rows {
			if !contractWritten(r) {
				t.Errorf("%s: row %s %s %s %s of a contract message is not marked contract written", name, r.Direction, r.Category, r.RewardTrigger, r.Denom)
			}
		}
		if !allFree(messageOrder(rows, allRows(rows))) {
			t.Errorf("%s: the message does not run free:\n%s", name, replayOrderText(rows))
		}
		exec := &authz.MsgExec{Grantee: a, Msgs: []*codectypes.Any{
			parsedAny(t, msg),
			parsedAny(t, &bank.MsgSend{FromAddress: a, ToAddress: b, Amount: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 1000000))}),
		}}
		elog := &txlog.LogMessage{Events: append(withAuthzIndex(log.Events, "0"), parsedTransfer(a, b, "1000000uatom", [2]string{"authz_msg_index", "1"}))}
		inner := parsedRows(t, ownDay1, append(append([]string(nil), wallets...), a, b), []parsedTx{{hash: "X", seq: -1, msgs: []parsedMsg{{exec, elog, 1}}}})
		contract := false
		for _, r := range inner {
			contract = contract || (r.wallet != a && r.wallet != b)
		}
		if contract && !allFree(messageOrder(inner, allRows(inner))) {
			t.Errorf("%s in a MsgExec: the message does not run free:\n%s", name, replayOrderText(inner))
		}
	}
	if checked < 50 {
		t.Fatalf("only %d contract fixtures with rows", checked)
	}
}

// parsedShape is one message shape the parser handles, with its rows and
// the order the chain ran them in.
type parsedShape struct {
	name  string
	rows  []Row
	truth func(rows []Row) []int
}

// pick is the index of the row of wallet w with direction dir, category cat
// and amount n.
func pick(t *testing.T, rows []Row, w, dir, cat string, n int64) int {
	t.Helper()
	for i, r := range rows {
		if r.wallet == w && r.Direction == dir && r.Category == cat && r.Amount.Equal(d(n)) {
			return i
		}
	}
	t.Fatalf("no %s %s row of %s for %d among:\n%s", dir, cat, w, n, replayOrderText(rows))
	return -1
}

// Each message shape the parser handles with a known execution order: the
// true order is among the orders chainOrders allows. Covered: MsgExec inside
// a MsgExec, a contract execute with supplement rows (alone and inside a
// MsgExec, TestFourteenthAuthz), a multi-send, IBC receives with a forward
// (mainnet fixtures), a transaction fee, begin- and end-block rows around a
// transaction, and a reward withdrawal paid to a withdraw address.
func TestFourteenthParserShapes(t *testing.T) {
	a, b, c := parsedAddr(t, "shape-a", 20), parsedAddr(t, "shape-b", 20), parsedAddr(t, "shape-c", 20)
	contract := parsedAddr(t, "shape-contract", 32)
	val := "cosmosvaloper1" + strings.TrimPrefix(parsedAddr(t, "shape-val", 20), "cosmos1")
	idx := func(i ...string) [][2]string {
		var out [][2]string
		for _, v := range i {
			out = append(out, [2]string{"authz_msg_index", v})
		}
		return out
	}
	send := func(from, to string, n int64) *bank.MsgSend {
		return &bank.MsgSend{FromAddress: from, ToAddress: to, Amount: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, n*1000000))}
	}
	amt := func(n int64) string { return sdk.NewInt64Coin(apiUatom, n*1000000).String() }
	h := ownDay1
	var shapes []parsedShape

	inner := &authz.MsgExec{Grantee: a, Msgs: []*codectypes.Any{parsedAny(t, send(a, b, 1))}}
	nested := &authz.MsgExec{Grantee: a, Msgs: []*codectypes.Any{parsedAny(t, inner), parsedAny(t, send(b, c, 2))}}
	nestedLog := &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		parsedTransfer(a, b, amt(1), idx("0", "0")...),
		parsedTransfer(b, c, amt(2), idx("1")...),
	}}
	shapes = append(shapes, parsedShape{"MsgExec inside a MsgExec",
		parsedRows(t, h, []string{a, b, c}, []parsedTx{{hash: "N", seq: -1, msgs: []parsedMsg{{nested, nestedLog, 1}}}}),
		func(rows []Row) []int {
			return []int{pick(t, rows, a, apiOut, apiTransfer, 1), pick(t, rows, b, "in", apiTransfer, 1), pick(t, rows, b, apiOut, apiTransfer, 2), pick(t, rows, c, "in", apiTransfer, 2)}
		}})

	execute := &wasmtypes.MsgExecuteContract{Sender: a, Contract: contract, Funds: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 1000000))}
	executeLog := &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		parsedEv("message", [2]string{"action", "/cosmwasm.wasm.v1.MsgExecuteContract"}, [2]string{"sender", a}),
		parsedTransfer(a, contract, amt(1)),
		parsedEv("execute", [2]string{"_contract_address", contract}),
		parsedTransfer(contract, a, "2000000ufoo"),
	}}
	executeRows := parsedRows(t, h, []string{a}, []parsedTx{{hash: "E", seq: -1, msgs: []parsedMsg{{execute, executeLog, 1}}}})
	if len(executeRows) != 2 || !allFree(messageOrder(executeRows, allRows(executeRows))) {
		t.Errorf("contract execute: the funds sent and the payout in another denom (so the parser does not net them) should be two rows that run free:\n%s", replayOrderText(executeRows))
	}
	shapes = append(shapes, parsedShape{"contract execute with supplement rows",
		executeRows,
		func(rows []Row) []int {
			return []int{pick(t, rows, a, apiOut, apiTransfer, 1), pick(t, rows, a, "in", apiTransfer, 2)}
		}})

	multi := &bank.MsgMultiSend{
		Inputs:  []bank.Input{{Address: a, Coins: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 3000000))}},
		Outputs: []bank.Output{{Address: b, Coins: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 1000000))}, {Address: c, Coins: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 2000000))}},
	}
	multiLog := &txlog.LogMessage{Events: []txlog.LogMessageEvent{parsedTransfer(a, b, amt(1)), parsedTransfer(a, c, amt(2))}}
	shapes = append(shapes, parsedShape{"multi-send",
		parsedRows(t, h, []string{a, b, c}, []parsedTx{{hash: "M", seq: -1, msgs: []parsedMsg{{multi, multiLog, 1}}}}),
		func(rows []Row) []int {
			return []int{pick(t, rows, a, apiOut, apiTransfer, 1), pick(t, rows, b, "in", apiTransfer, 1), pick(t, rows, a, apiOut, apiTransfer, 2), pick(t, rows, c, "in", apiTransfer, 2)}
		}})

	shapes = append(shapes, parsedShape{"fee and a send",
		parsedRows(t, h, []string{a, b}, []parsedTx{{hash: "F", seq: -1, msgs: []parsedMsg{{send(a, b, 1), &txlog.LogMessage{Events: []txlog.LogMessageEvent{parsedTransfer(a, b, amt(1))}}, 1}}, fees: []string{a}}}),
		func(rows []Row) []int {
			return []int{rowIndex(t, rows, func(r Row) bool { return r.Category == apiFee }), pick(t, rows, a, apiOut, apiTransfer, 1), pick(t, rows, b, "in", apiTransfer, 1)}
		}})

	block := []tax.BlockEvent{
		{ID: 7, Height: 10, Timestamp: h, Phase: tax.BlockPhaseBegin, Type: "withdraw_rewards", Attributes: []txlog.Attribute{{Key: "amount", Value: amt(3)}, {Key: "validator", Value: val}, {Key: "delegator", Value: a}}},
		{ID: 9, Height: 10, Timestamp: h, Phase: tax.BlockPhaseEnd, Type: "complete_unbonding", Attributes: []txlog.Attribute{{Key: "amount", Value: amt(4)}, {Key: "validator", Value: val}, {Key: "delegator", Value: a}}},
	}
	shapes = append(shapes, parsedShape{"begin- and end-block rows around a transaction",
		parsedRowsWith(t, h, []string{a, b}, []parsedTx{{hash: "B", seq: -1, msgs: []parsedMsg{{send(a, b, 1), &txlog.LogMessage{Events: []txlog.LogMessageEvent{parsedTransfer(a, b, amt(1))}}, 1}}}}, tax.ClassifyBlockLifecycle(block, a, nil)),
		func(rows []Row) []int {
			begin := rowIndex(t, rows, func(r Row) bool { return r.Amount.Equal(d(3)) })
			end := rowIndex(t, rows, func(r Row) bool { return r.Amount.Equal(d(4)) })
			return []int{begin, pick(t, rows, a, apiOut, apiTransfer, 1), pick(t, rows, b, "in", apiTransfer, 1), end}
		}})

	withdraw := &disttypes.MsgWithdrawDelegatorReward{DelegatorAddress: a, ValidatorAddress: val}
	withdrawLog := &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		parsedEv("withdraw_rewards", [2]string{"amount", amt(2)}, [2]string{"validator", val}, [2]string{"delegator", a}),
		parsedTransfer(parsedDistribution, b, amt(2)),
	}}
	shapes = append(shapes, parsedShape{"reward paid to a withdraw address",
		parsedRows(t, h, []string{a, b}, []parsedTx{{hash: "W", seq: -1, msgs: []parsedMsg{{withdraw, withdrawLog, 1}}}}),
		func(rows []Row) []int {
			reward := rowIndex(t, rows, func(r Row) bool { return r.wallet == a && r.Category == apiReward })
			out := rowIndex(t, rows, func(r Row) bool { return r.wallet == a && r.Direction == apiOut })
			in := rowIndex(t, rows, func(r Row) bool { return r.wallet == b && r.Direction == "in" })
			return []int{reward, out, in}
		}})

	for _, f := range []string{"skip-recv-forward", "skip-recv-v2"} {
		_, log, msg := parsedFixture(t, "../tax/testdata/"+f+".json")
		var hub []string
		for _, w := range parsedWallets(t, msg, log) {
			if strings.HasPrefix(w, "cosmos1") {
				hub = append(hub, w)
			}
		}
		rows := parsedRows(t, h, hub, []parsedTx{{hash: "I", seq: -1, msgs: []parsedMsg{{msg, log, 1}}}})
		shapes = append(shapes, parsedShape{"IBC receive with a forward (" + f + ")", rows,
			func(rows []Row) []int {
				in := rowIndex(t, rows, func(r Row) bool { return r.Category == "ibc_in" })
				out := rowIndex(t, rows, func(r Row) bool { return r.Category == "ibc_out" })
				if f != "skip-recv-forward" {
					return []int{in, out}
				}
				// The entry point pays the relay fee before it sends the rest on.
				paid := rowIndex(t, rows, func(r Row) bool { return r.Category == apiTransfer && r.Direction == apiOut })
				got := rowIndex(t, rows, func(r Row) bool { return r.Category == apiTransfer && r.Direction == "in" })
				return []int{in, paid, got, out}
			}})
	}

	for _, s := range shapes {
		truth := s.truth(s.rows)
		if len(truth) != len(s.rows) {
			t.Errorf("%s: %d rows, truth names %d:\n%s", s.name, len(s.rows), len(truth), replayOrderText(s.rows))
			continue
		}
		if ok, listed := chainHas(t, s.rows, truth); !ok {
			t.Errorf("%s: true order %v not among %v:\n%s", s.name, truth, listed, replayOrderText(s.rows))
		}
	}
}

// A fallback row of a contract message whose contract the parser could not
// name (fallbackRow with no contract, so its detail names an empty one) is
// still a supplement row; no mainnet fixture has one.
func TestFourteenthUnnamedContractFallbackIsContractWritten(t *testing.T) {
	r := ownLeg(ownWalletA, ownOutside, ownWalletA, "X", ownDay1, 1, 4)
	r.Detail = `{"contract":"","fallback":"bank"}`
	if !contractWritten(r) {
		t.Fatal("a bank fallback row with no contract named is not marked contract written")
	}
}

// A contract swap (a wasm event with action swap) is written as two swap
// rows that name no contract; they are still marked contract written, and
// the message runs free. No mainnet fixture has one.
func TestFourteenthContractSwapRowsRunFree(t *testing.T) {
	a, contract := parsedAddr(t, "swap-a", 20), parsedAddr(t, "swap-contract", 32)
	msg := &wasmtypes.MsgExecuteContract{Sender: a, Contract: contract, Funds: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 1000000))}
	log := &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		parsedEv("message", [2]string{"action", "/cosmwasm.wasm.v1.MsgExecuteContract"}, [2]string{"sender", a}),
		parsedTransfer(a, contract, "1000000uatom"),
		parsedEv("execute", [2]string{"_contract_address", contract}),
		parsedEv("wasm", [2]string{"_contract_address", contract}, [2]string{"action", "swap"}, [2]string{"receiver", a},
			[2]string{"offer_asset", apiUatom}, [2]string{"offer_amount", "1000000"}, [2]string{"ask_asset", "ufoo"}, [2]string{"return_amount", "2000000"}),
		parsedTransfer(contract, a, "2000000ufoo"),
	}}
	rows := parsedRows(t, ownDay1, []string{a}, []parsedTx{{hash: "W", seq: -1, msgs: []parsedMsg{{msg, log, 1}}}})
	swaps := 0
	for _, r := range rows {
		if r.Category == apiSwap {
			swaps++
		}
		if !contractWritten(r) {
			t.Errorf("row %s %s %s is not marked contract written", r.Direction, r.Category, r.Denom)
		}
	}
	if swaps == 0 {
		t.Fatalf("no swap rows:\n%s", replayOrderText(rows))
	}
	if !allFree(messageOrder(rows, allRows(rows))) {
		t.Fatalf("the message does not run free:\n%s", replayOrderText(rows))
	}
}
