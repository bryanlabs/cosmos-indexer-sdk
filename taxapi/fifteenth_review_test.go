package taxapi

import (
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	bank "github.com/cosmos/cosmos-sdk/x/bank/types"
	disttypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	"github.com/cosmos/gogoproto/proto"
	icatypes "github.com/cosmos/ibc-go/v7/modules/apps/27-interchain-accounts/types"
	chantypes "github.com/cosmos/ibc-go/v7/modules/core/04-channel/types"
)

// Finding 1: in one MsgExec a contract pays A one ATOM, tagged income at 5,
// and B pays A one ATOM of unknown basis. The parser stores the contract's
// payment last. A sends both to C, and C sells one exactly at the next UTC
// midnight. Both orders end the day with the same position but a different
// first lot in C's queue, so a kept carry must not give C one of them
// silently.
func TestFifteenthDayEndLotOrder(t *testing.T) {
	a, b, contract := parsedAddr(t, "a", 20), parsedAddr(t, "b", 20), parsedAddr(t, "contract", 32)
	idx := func(i string) [2]string { return [2]string{"authz_msg_index", i} }
	execMsg := &authz.MsgExec{Grantee: a, Msgs: []*codectypes.Any{
		parsedAny(t, &wasmtypes.MsgExecuteContract{Sender: a, Contract: contract}),
		parsedAny(t, &bank.MsgSend{FromAddress: b, ToAddress: a, Amount: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 1000000))}),
	}}
	log := &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		parsedEv("execute", [2]string{"_contract_address", contract}, idx("0")),
		parsedTransfer(contract, a, "1000000uatom", idx("0")),
		parsedTransfer(b, a, "1000000uatom", idx("1")),
	}}
	h := ownDay1
	rows := parsedRows(t, h, []string{a}, []parsedTx{{hash: "X", seq: -1, msgs: []parsedMsg{{execMsg, log, 11}}}})
	c := parsedAddr(t, "c", 20)
	u := h.Add(time.Hour)
	for i := range rows {
		if rows[i].From == contract {
			rows[i].UserTag = TagIncome
		}
	}
	rows = append(rows, ownLeg(a, a, c, "T", u, 2, 5), ownLeg(c, a, c, "T", u, 2, 5), ownSale(c, h.Add(24*time.Hour), 1, 9))
	for i := range rows {
		rows[i].ChainID = apiMainnet
	}
	markOrderUnconfirmed(rows)
	MarkOwnTransfers(rows, []string{a, c})
	l := form8949ForWallet(rows, c, true)[0]
	if hasOwnTransfer(rows) && !hasOrderUnconfirmed(rows) && !l.CostBasis.Equal(d(5)) {
		t.Fatalf("paired with no marks: basis %s gain %s, want 5 and 4", l.CostBasis, l.GainLoss)
	}
}

// Finding 2: the verdict must not depend on the order the rows were read
// in. B holds four lots and sells in one block of three positioned
// transactions and one unpositioned one; moving the unpositioned one from
// the start of the input to the end must not change the carry's verdict.
func TestFifteenthReadOrderVerdict(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u, v := h.Add(time.Hour), h.Add(2*time.Hour)
	r := []Row{ownReward(b, h, 1, 5, 1), ownReward(a, h.Add(time.Minute), 1, 5, 2), ownLeg(a, a, b, "T", u, 1, 5), ownLeg(b, a, b, "T", u, 1, 5), ownReward(b, u.Add(time.Minute), 1, 5, 3), ownLeg(b, ownOutside, b, "R", u.Add(2*time.Minute), 1, 5)}
	r[4].TxHash = "Q"
	r[5].MessageID = 8
	s := ownSale(b, v, 1, 5)
	p := []Row{s, s, s}
	for i := range p {
		p[i].TxHash = string(rune('X' + i))
		p[i].MessageID = uint(10 + i)
		p[i].txSeq = uint64(i + 1)
		p[i].hasTxSeq = true
	}
	run := func(z ...Row) string {
		q := append(append([]Row(nil), r...), z...)
		markOrderUnconfirmed(q)
		MarkOwnTransfers(q, ownTwoWallets())
		return fmt.Sprintf("paired=%v mark=%q A disposals=%d", q[2].OwnTransfer, q[2].OwnTransferUnpaired, len(form8949ForWallet(q, a, true)))
	}
	first, last := run(s, p[0], p[1], p[2]), run(p[0], p[1], p[2], s)
	if first != last {
		t.Fatalf("unpositioned first: %s; unpositioned last: %s", first, last)
	}
}

// Finding 3: the parser sorts tokenized-share rewards by validator, so the
// stored order of their rows is not the order they were paid in. The model
// must allow the paid order (1 then 2), and B's sale must not be booked on
// an order the chain may not have run.
func TestFifteenthLSMSettlementOrder(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	l := &txlog.LogMessage{}
	for i, v := range []string{"cosmosvaloper1nuhls0wyf8slhmuasha5pz0u89jrf9nnugq8ak", "cosmosvaloper18m9wncg0w74vusm4xu0mk6ha2lpdrqq7c9cjq3"} {
		r := parsedAddr(t, v, 32)
		m := fmt.Sprintf("%d000000uatom", i+1)
		l.Events = append(l.Events, parsedEv("withdraw_rewards", [2]string{"amount", m}, [2]string{"validator", v}, [2]string{"delegator", r}), parsedTransfer(r, a, m))
	}
	l.Events = append(l.Events, parsedEv("withdraw_tokenize_share_reward", [2]string{"withdraw_address", a}, [2]string{"amount", "3000000uatom"}))
	q := parsedRows(t, h, ownTwoWallets(), []parsedTx{{hash: "X", msgs: []parsedMsg{{&tax.MsgWithdrawAllTokenizeShareRecordReward{OwnerAddress: a}, l, 11}}}})
	ok, list := chainHas(t, q, []int{1, 0})
	u := h.Add(time.Minute)
	q = append(q, ownLeg(a, a, b, "T", u, 2, 5), ownLeg(b, a, b, "T", u, 2, 5), ownSale(b, h.Add(time.Hour), 2, 9))
	MarkOwnTransfers(q, ownTwoWallets())
	if !ok && hasOwnTransfer(q) {
		t.Fatalf("paid 1,2 stored %s,%s modeled %v paired: %d disposal lines, want 2", q[0].Amount, q[1].Amount, list, len(form8949ForWallet(q, b, true)))
	}
}

// Finding 4: a carry on day one whose lots are all gone by day two must not
// change day two's figures. A's day-two transfer is unpaired, so A's day
// two must be exactly what own transfers off gives. Day two's block has no
// given order and lies in the day-one carry's component, so the carry rule
// unpairs both, and all of A's lines are those of own transfers off.
func TestFifteenthExhaustedCarryIsOff(t *testing.T) {
	a, b, h := ownWalletA, ownWalletB, ownDay1
	u := h.Add(25 * time.Hour)
	r := []Row{ownReward(a, h, 1, 4, 5), ownLeg(a, a, b, "P", h.Add(time.Minute), 1, 4), ownLeg(b, a, b, "P", h.Add(time.Minute), 1, 4), ownReward(a, h.Add(24*time.Hour), 1, 5, 1), ownLeg(a, ownOutside, a, "R", u.Add(-time.Minute), 1, 0), ownLeg(a, a, b, "T", u, 1, 4), ownLeg(b, a, b, "T", u, 1, 4), ownFee(a, "T", u), ownFee(a, "F", u)}
	r[0].TxHash = "Q"
	r[1].MessageID = 2
	r[2].MessageID = 2
	r[4].MessageID = 3
	markOrderUnconfirmed(r)
	off := form8949ForWallet(rowsOfWallet(r, a), a, false)
	MarkOwnTransfers(r, ownTwoWallets())
	on := form8949ForWallet(r, a, true)
	if r[1].OwnTransfer {
		off = off[1:]
	}
	if r[5].OwnTransfer || fmt.Sprint(off) != fmt.Sprint(on) {
		t.Fatalf("P paired=%t T mark=%s day two lines off=%d auto=%d", r[1].OwnTransfer, r[5].OwnTransferUnpaired, len(off), len(on))
	}
}

// reversedEvents is the order of rows that runs their chain events in the
// reverse of their stored order, each event's rows as events gives them.
func reversedEvents(rows []Row) []int {
	all := make([]int, len(rows))
	for i := range all {
		all[i] = i
	}
	leaves := events(rows, all)
	var out []int
	for k := len(leaves) - 1; k >= 0; k-- {
		out = append(out, leaves[k].rows...)
	}
	return out
}

// The parser writes these rows in no order the chain ran them in (sorted by
// denom or validator, or read from a map), so the order model must allow
// their events in reverse. A staking reward withdrawal from two validators,
// read in log order, keeps its order, and the coins of one withdrawal run in
// any order.
func TestFifteenthUnorderedRowKinds(t *testing.T) {
	a, b, c, mod := parsedAddr(t, "a", 20), parsedAddr(t, "b", 20), parsedAddr(t, "c", 20), parsedAddr(t, "module", 20)
	const ibcAtom = "ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2"
	vals := []string{"cosmosvaloper1nuhls0wyf8slhmuasha5pz0u89jrf9nnugq8ak", "cosmosvaloper18m9wncg0w74vusm4xu0mk6ha2lpdrqq7c9cjq3"}
	lsm := &txlog.LogMessage{}
	for i, v := range vals {
		r := parsedAddr(t, v, 32)
		m := fmt.Sprintf("%d000000uatom", i+1)
		lsm.Events = append(lsm.Events, parsedEv("withdraw_rewards", [2]string{"amount", m}, [2]string{"validator", v}, [2]string{"delegator", r}), parsedTransfer(r, a, m))
	}
	lsm.Events = append(lsm.Events, parsedEv("withdraw_tokenize_share_reward", [2]string{"withdraw_address", a}, [2]string{"amount", "3000000uatom"}))
	claim := func(amounts ...string) *txlog.LogMessage {
		l := &txlog.LogMessage{}
		for i, m := range amounts {
			l.Events = append(l.Events, parsedEv("withdraw_rewards", [2]string{"amount", m}, [2]string{"validator", vals[i]}, [2]string{"delegator", a}), parsedTransfer(mod, a, m))
		}
		return l
	}
	icaSend := func(to string) *codectypes.Any {
		v, err := proto.Marshal(&bank.MsgSend{FromAddress: a, ToAddress: to, Amount: sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 1000000))})
		if err != nil {
			t.Fatal(err)
		}
		return &codectypes.Any{TypeUrl: "/cosmos.bank.v1beta1.MsgSend", Value: v}
	}
	icaTx, err := proto.Marshal(&icatypes.CosmosTx{Messages: []*codectypes.Any{icaSend(b), icaSend(c)}})
	if err != nil {
		t.Fatal(err)
	}
	icaPacket := chantypes.Packet{SourcePort: "icacontroller-1", DestinationPort: "icahost", Data: []byte(fmt.Sprintf(`{"type":"TYPE_EXECUTE_TX","data":%q,"memo":""}`, base64.StdEncoding.EncodeToString(icaTx)))}
	two := sdk.NewCoins(sdk.NewInt64Coin(apiUatom, 1000000), sdk.NewInt64Coin(ibcAtom, 2000000))
	cases := []struct {
		name    string
		msg     sdk.Msg
		log     *txlog.LogMessage
		rows    int
		ordered bool
	}{
		{"tokenized-share rewards of two records", &tax.MsgWithdrawAllTokenizeShareRecordReward{OwnerAddress: a}, lsm, 2, false},
		{"tokenized-share reward of one record", &tax.MsgWithdrawTokenizeShareRecordReward{OwnerAddress: a, RecordID: 1}, lsm, 2, false},
		{"send of two denoms", &bank.MsgSend{FromAddress: a, ToAddress: b, Amount: two}, &txlog.LogMessage{}, 4, false},
		{"multi-send to two wallets", &bank.MsgMultiSend{Inputs: []bank.Input{{Address: c, Coins: two}}, Outputs: []bank.Output{{Address: a, Coins: two}, {Address: b, Coins: two}}}, &txlog.LogMessage{}, 4, false},
		{"commission to two receivers", &disttypes.MsgWithdrawValidatorCommission{ValidatorAddress: vals[0]}, &txlog.LogMessage{Events: []txlog.LogMessageEvent{parsedEv("coin_received", [2]string{"receiver", a}, [2]string{"amount", "1000000uatom"}), parsedEv("coin_received", [2]string{"receiver", b}, [2]string{"amount", "2000000uatom"})}}, 2, false},
		{"burn paid to two receivers", &tax.MsgTFBurn{Sender: a}, &txlog.LogMessage{Events: []txlog.LogMessageEvent{parsedTransfer(a, mod, "1000000uatom"), parsedTransfer(a, b, "2000000uatom")}}, 3, false},
		{"denom creation fee paid to two receivers", &tax.MsgTFCreateDenom{Sender: a, Subdenom: "x"}, &txlog.LogMessage{Events: []txlog.LogMessageEvent{parsedTransfer(a, mod, "1000000uatom"), parsedTransfer(a, b, "2000000uatom")}}, 3, false},
		{"ICA host packet of two sends", &chantypes.MsgRecvPacket{Packet: icaPacket}, &txlog.LogMessage{Events: []txlog.LogMessageEvent{parsedEv("ics27_packet", [2]string{"success", "true"})}}, 3, false},
		{"rewards of one withdrawal in two denoms", &disttypes.MsgWithdrawDelegatorReward{DelegatorAddress: a, ValidatorAddress: vals[0]}, claim("1000000uatom,2000000" + ibcAtom), 2, false},
		{"rewards from two validators", &disttypes.MsgWithdrawDelegatorReward{DelegatorAddress: a, ValidatorAddress: vals[0]}, claim("1000000uatom", "2000000uatom"), 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := parsedRows(t, ownDay1, []string{a, b}, []parsedTx{{hash: "X", seq: -1, msgs: []parsedMsg{{tc.msg, tc.log, 11}}}})
			if len(q) != tc.rows {
				t.Fatalf("%d rows, want %d: %+v", len(q), tc.rows, q)
			}
			ok, list := chainHas(t, q, reversedEvents(q))
			if ok == tc.ordered {
				t.Fatalf("reverse of the stored events allowed %t, want %t: %v", ok, !tc.ordered, list)
			}
		})
	}
}

// Rows the order model cannot run through the parser here with a known
// order (an IBC receive and its Skip forward, an ICS-721 receive) are of
// kinds that hold no stored order: the model runs them anywhere in their
// message.
func TestFifteenthPacketRowsFree(t *testing.T) {
	a := ownWalletA
	in := ownLeg(a, ownOutside, a, "X", ownDay1, 1, 5)
	in.Category, in.MessageID, in.SubIndex = "ibc_in", 11, 0
	fwd := in
	fwd.Category, fwd.Direction, fwd.From, fwd.To, fwd.SubIndex, fwd.RewardTrigger = "ibc_out", apiOut, a, ownOutside, 1, "skip_forward"
	nft := in
	nft.Category, nft.SubIndex, nft.Asset = apiNFTTransfer, 2, "c/1"
	q := []Row{in, fwd, nft}
	if ok, list := chainHas(t, q, []int{2, 1, 0}); !ok {
		t.Fatalf("packet rows kept their stored order: %v", list)
	}
}
