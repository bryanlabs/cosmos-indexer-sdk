package tax

import (
	"encoding/hex"
	"testing"

	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	chantypes "github.com/cosmos/ibc-go/v7/modules/core/04-channel/types"
)

// refusedReceiveLog is a refused receive as cosmoshub-4 logged it between
// Gaia v6 and v15: the discarded application events unmarked, one merged
// event per type, and success=true from the transfer application.
func refusedReceiveLog(ack string, forwarded bool) *txlog.LogMessage {
	const coin = "100" + fixtureNativeDenom
	received := [][2]string{{attributeReceiver, del}, {attributeAmount, coin}}
	spent := [][2]string{{"spender", "escrow"}, {attributeAmount, coin}}
	moved := [][2]string{{attributeRecipient, del}, {attributeSender, "escrow"}, {attributeAmount, coin}}
	if forwarded {
		received = append(received, [2]string{attributeReceiver, "onward escrow"}, [2]string{attributeAmount, coin})
		spent = append(spent, [2]string{"spender", del}, [2]string{attributeAmount, coin})
		moved = append(moved, [2]string{attributeRecipient, "onward escrow"}, [2]string{attributeSender, del}, [2]string{attributeAmount, coin})
	}
	return &txlog.LogMessage{Events: []txlog.LogMessageEvent{
		ev(eventCoinReceived, received...),
		ev("coin_spent", spent...),
		safetyReceive(safetyNativeReturn),
		ev("recv_packet", [2]string{attributeIBCPacketSequence, "23"}),
		ev(string(CategoryTransfer), moved...),
		ev("write_acknowledgement", [2]string{attributeIBCPacketSequence, "23"}, [2]string{"packet_ack", ack}, [2]string{"packet_ack_hex", hex.EncodeToString([]byte(ack))}),
	}}
}

// A refused receive gives nobody a received transfer or income, although its
// log says the coins arrived. The same log with an accepted acknowledgement
// does.
func TestRefusedForwardReceiveBooksNothing(t *testing.T) {
	msg := &chantypes.MsgRecvPacket{Packet: safetyPacket(t, safetyNativeReturn)}
	for _, tc := range []struct {
		name, ack string
		forwarded bool
		want      int
	}{
		{"2022 form", `{"error":"failed to forward transfer packet"}`, false, 0},
		{"2023 forward", `{"error":"cannot send packet using client (07-tendermint-5) with status Expired: client is not active: insufficient funds"}`, true, 0},
		{"accepted", `{"result":"AQ=="}`, false, 1},
	} {
		if out := safetyParseReceive(t, msg, refusedReceiveLog(tc.ack, tc.forwarded), false); len(out) != tc.want {
			t.Fatalf("%s: got %d rows, want %d: %+v", tc.name, len(out), tc.want, out)
		}
	}
}
