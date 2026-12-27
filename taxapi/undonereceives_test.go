package taxapi

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The accounts of a refused receive: the escrow account it was paid from,
// the receiver, and for a forward the escrow account it was sent on to.
type refusedReceive struct {
	height           int64
	from, to, onward string
	amount           int64
	// after is a further message in the same transaction.
	after bool
}

const (
	refusedForward2022 = `{"error":"failed to forward transfer packet"}`
	refusedForward2023 = `{"error":"cannot send packet using client (07-tendermint-5) with status Expired: client is not active: insufficient funds"}`
	acceptedReceive    = `{"result":"AQ=="}`
)

func packetKV(seq int, more ...string) []string {
	return append([]string{
		"packet_sequence", fmt.Sprint(seq), "packet_src_port", "transfer", "packet_src_channel", "channel-0",
		"packet_dst_port", "transfer", "packet_dst_channel", "channel-141",
	}, more...)
}

func ackKV(seq int, ack string) []string {
	return packetKV(seq, "packet_ack", ack, "packet_ack_hex", hex.EncodeToString([]byte(ack)), "packet_connection", "connection-257")
}

// receiveEvents is the message of a receive as logs before SDK 0.50 store
// it: one event per type, sorted by type, holding every record.
func receiveEvents(seq int, r refusedReceive, ack string) []segFxEvent {
	coin := fmt.Sprintf("%duatom", r.amount)
	received := []string{"receiver", r.to, "amount", coin}
	spent := []string{"spender", r.from, "amount", coin}
	transfer := []string{"recipient", r.to, "sender", r.from, "amount", coin}
	message := []string{"action", "/ibc.core.channel.v1.MsgRecvPacket", "module", "ibc_channel", "sender", r.from}
	if r.onward != "" {
		received = append(received, "receiver", r.onward, "amount", coin)
		spent = append(spent, "spender", r.to, "amount", coin)
		transfer = append(transfer, "recipient", r.onward, "sender", r.to, "amount", coin)
		message = append(message, "sender", r.to)
	}
	return []segFxEvent{
		fxe("coin_received", received...),
		fxe("coin_spent", spent...),
		fxe("fungible_token_packet", "module", "transfer", "receiver", r.to, "denom", "transfer/channel-0/uatom", "amount", fmt.Sprint(r.amount), "success", "true"),
		fxe("message", append(message, "module", "ibc_channel")...),
		fxe("recv_packet", packetKV(seq, "packet_channel_ordering", "ORDER_UNORDERED", "packet_connection", "connection-257")...),
		fxe("transfer", transfer...),
		fxe("write_acknowledgement", ackKV(seq, ack)...),
	}
}

// ledgerOf numbers events as one message of the index holds them.
func ledgerOf(events ...segFxEvent) []ledgerEvent {
	var out []ledgerEvent
	for i, e := range events {
		out = append(out, msgEv(uint64(i+1), 1, 50, e.typ, e.kv...))
	}
	return out
}

func TestUndoneReceiveEvents(t *testing.T) {
	one := refusedReceive{from: "A", to: "E", amount: 7}
	forward := refusedReceive{from: "A", to: "B", onward: "C", amount: 7}
	merged := func(r refusedReceive, ack string, edit func([]segFxEvent) []segFxEvent) []ledgerEvent {
		events := receiveEvents(5, r, ack)
		if edit != nil {
			events = edit(events)
		}
		return ledgerOf(events...)
	}
	whole := []uint64{1, 2, 3, 4, 5, 6, 7}
	without := func(key string) func([]segFxEvent) []segFxEvent {
		return func(events []segFxEvent) []segFxEvent {
			kv := &events[len(events)-1].kv
			for i := 0; i < len(*kv); i += 2 {
				if (*kv)[i] == key {
					*kv = append((*kv)[:i:i], (*kv)[i+2:]...)
					break
				}
			}
			return events
		}
	}
	spend := func(from, to string) []segFxEvent {
		return []segFxEvent{
			fxe("coin_spent", "spender", from, "amount", "7uatom"),
			fxe("coin_received", "receiver", to, "amount", "7uatom"),
			fxe("transfer", "recipient", to, "sender", from, "amount", "7uatom"),
		}
	}
	// ordered is a receive in the order core emits it.
	ordered := func(seq int, ack string) []segFxEvent {
		return append(append([]segFxEvent{fxe("recv_packet", packetKV(seq)...)}, spend("A", "E")...), fxe("write_acknowledgement", ackKV(seq, ack)...))
	}
	join := func(parts ...[]segFxEvent) []ledgerEvent {
		var all []segFxEvent
		for _, p := range parts {
			all = append(all, p...)
		}
		return ledgerOf(all...)
	}
	exec := []segFxEvent{fxe("message", "action", "/cosmos.authz.v1beta1.MsgExec", "sender", "R")}
	v2 := packetKV(5, "encoded_acknowledgement_hex", "0a20"+strings.Repeat("ab", 32))

	for _, tc := range []struct {
		name   string
		events []ledgerEvent
		want   []uint64
	}{
		{"2022 form", merged(one, refusedForward2022, nil), whole},
		{"2023 forward", merged(forward, refusedForward2023, nil), whole},
		{"acknowledgement as text only", merged(one, refusedForward2022, without("packet_ack_hex")), whole},
		{"acknowledgement as hex only", merged(one, refusedForward2022, without("packet_ack")), whole},
		{"accepted", merged(one, acceptedReceive, nil), nil},
		{"accepted, naming an error in its result", merged(one, `{"result":"error"}`, nil), nil},
		{"acknowledgement of another packet", merged(one, refusedForward2022, func(e []segFxEvent) []segFxEvent {
			e[6] = fxe("write_acknowledgement", ackKV(6, refusedForward2022)...)
			return e
		}), nil},
		{"acknowledged later", merged(forward, "", func(e []segFxEvent) []segFxEvent { return e[:6] }), nil},
		// The Hub forwarded a packet, the forward failed or timed out, and
		// the Hub refunds and reports the failure back.
		{"refund of a forward", merged(one, refusedForward2022, func(e []segFxEvent) []segFxEvent {
			e[4] = fxe("acknowledge_packet", packetKV(9)...)
			return []segFxEvent{e[4], e[0], e[1], e[2], e[3], e[5], e[6]}
		}), nil},
		{"timeout of a forward", merged(one, refusedForward2022, func(e []segFxEvent) []segFxEvent {
			return []segFxEvent{e[0], e[1], e[2], e[3], fxe("timeout_packet", packetKV(9)...), e[5], e[6]}
		}), nil},
		// ibc-go marks what it discards; the coins beside it moved.
		{"marked by ibc-go", join(ordered(5, acceptedReceive)[:4], []segFxEvent{fxe("ibccallbackerror-coin_spent", "ibccallbackerror-spender", "A", "ibccallbackerror-amount", "7uatom")}, ordered(5, refusedForward2023)[4:]), nil},
		{"channel v2", ledgerOf(fxe("coin_received", "receiver", "E", "amount", "7uatom"), fxe("recv_packet", packetKV(5)...), fxe("write_acknowledgement", v2...)), nil},
		{"in chain order", join(ordered(5, refusedForward2023)), []uint64{1, 2, 3, 4, 5}},
		{"exec: a send, a refused and an accepted receive, a send", join(exec, spend("R", "E"), ordered(5, refusedForward2023), ordered(6, acceptedReceive), spend("R", "E")), []uint64{5, 6, 7, 8, 9}},
		{"exec: accepted, then refused", join(exec, ordered(6, acceptedReceive), ordered(5, refusedForward2023)), []uint64{7, 8, 9, 10, 11}},
		{"merged exec, cannot be told apart", merged(one, refusedForward2022, func(e []segFxEvent) []segFxEvent {
			e[3] = fxe("message", "action", "/cosmos.authz.v1beta1.MsgExec", "module", "ibc_channel")
			return e
		}), nil},
		{"merged contract message that relayed the receive", merged(one, refusedForward2022, func(e []segFxEvent) []segFxEvent {
			e[3] = fxe("message", "action", "/cosmwasm.wasm.v1.MsgExecuteContract", "module", "ibc_channel", "sender", "R")
			return e
		}), nil},
		{"merged contract message naming the receive too", merged(one, refusedForward2022, func(e []segFxEvent) []segFxEvent {
			e[3] = fxe("message", "action", "/cosmwasm.wasm.v1.MsgExecuteContract", "action", "/ibc.core.channel.v1.MsgRecvPacket", "module", "ibc_channel")
			return e
		}), nil},
		{"merged, no action", merged(one, refusedForward2022, func(e []segFxEvent) []segFxEvent {
			e[3] = fxe("message", "module", "ibc_channel")
			return e
		}), nil},
		{"merged, two packets", merged(one, refusedForward2022, func(e []segFxEvent) []segFxEvent {
			e[4] = fxe("recv_packet", append(packetKV(5), packetKV(6)...)...)
			e[6] = fxe("write_acknowledgement", append(ackKV(5, refusedForward2022), ackKV(6, acceptedReceive)...)...)
			return e
		}), nil},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, undoneReceiveEvents(tc.events)) })
	}
}

// Messages from the release that marks discarded events on are never looked
// up: with no database the read would panic.
func TestCommittedEventsAboveMarkedReceives(t *testing.T) {
	events := []ledgerEvent{msgEv(1, 1, undoneReceiveBelow, "coin_received", "receiver", "E", "amount", "7uatom")}
	got, err := committedEvents(nil, events)
	require.NoError(t, err)
	require.Equal(t, events, got)
}

// tx writes one transaction at h with a message for each list of events.
func (f *segFixture) tx(h int64, msgs ...[]segFxEvent) {
	f.cur = h
	tx := f.id()
	require.NoError(f.t, f.db.Exec("INSERT INTO txes VALUES (?, ?, ?, 0)", tx, h, fmt.Sprintf("HASH%d", tx)).Error)
	for _, events := range msgs {
		m := f.id()
		require.NoError(f.t, f.db.Exec("INSERT INTO messages VALUES (?, ?)", m, tx).Error)
		f.events(m, events...)
	}
}

// The eight refused receives the Hub index holds, with made-up accounts and
// amounts: every reader of a wallet's coin movements leaves them out and
// counts everything else in the same transaction and block.
func TestRefusedReceivesPostgres(t *testing.T) {
	sc := newSegScenario(t)
	f, s := sc.f, sc.s
	a, b, c, d, e := sc.wallets[1], sc.wallets[2], sc.wallets[3], sc.wallets[4], sc.wallets[0]
	accounts := []string{a, b, c, d, e}
	type flows struct{ in, out string }
	read := func(from, to int64) map[string]flows {
		got := map[string]flows{}
		for _, w := range accounts {
			in, out, status, err := s.nativeBankFlows(segChain, w, from, to)
			require.NoError(t, err)
			require.Equal(t, balanceExact, status)
			got[w] = flows{in.String(), out.String()}
		}
		return got
	}
	require.Equal(t, map[string]flows{a: {"0", "0"}, b: {"0", "0"}, c: {"0", "0"}, d: {"0", "0"}, e: {"0", "0"}}, read(238, 249))

	cases := []refusedReceive{
		{height: 239, from: a, to: e, amount: 101},
		{height: 240, from: a, to: e, amount: 102},
		{height: 241, from: a, to: e, amount: 103},
		{height: 242, from: a, to: b, onward: c, amount: 104, after: true},
		{height: 243, from: a, to: b, onward: c, amount: 105, after: true},
		{height: 244, from: a, to: b, onward: c, amount: 106, after: true},
		{height: 245, from: a, to: b, onward: c, amount: 107},
		{height: 246, from: a, to: d, onward: c, amount: 108, after: true},
	}
	client := []segFxEvent{fxe("message", "action", "/ibc.core.client.v1.MsgUpdateClient"), fxe("update_client", "client_id", "07-tendermint-1")}
	start := map[string]int64{}
	for _, w := range accounts {
		start[w] = f.bank[w]["uatom"].Int64()
	}
	type balances map[string]int64
	at := map[int64]balances{238: {}}
	now := balances{}
	for _, w := range accounts {
		at[238][w], now[w] = start[w], start[w]
	}
	pay := func(from, to string, n int64) {
		f.move(from, "uatom", -n)
		f.move(to, "uatom", n)
		now[from] -= n
		now[to] += n
	}
	for i, r := range cases {
		ack := refusedForward2022
		if r.onward != "" {
			ack = refusedForward2023
		}
		msgs := [][]segFxEvent{client, receiveEvents(700+i, r, ack)}
		if r.after {
			msgs = append(msgs, client)
		}
		switch r.height {
		case 240:
			// The relayer's fee, and another payment by the escrow account
			// in the same block.
			f.fee(r.height, d, 3, false)
			now[d] -= 3
			f.transfer(r.height, a, e, 5, "uatom")
			now[a] -= 5
			now[e] += 5
		case 243:
			// An accepted forward received in the same transaction.
			ok := refusedReceive{from: a, to: b, onward: c, amount: 11}
			msgs = append(msgs, receiveEvents(800, ok, acceptedReceive))
			pay(a, b, 11)
			pay(b, c, 11)
		case 245:
			// The refund of an earlier forward, reported back as an error.
			back := receiveEvents(801, refusedReceive{from: c, to: b, onward: a, amount: 13}, refusedForward2023)
			back[4] = fxe("timeout_packet", packetKV(900)...)
			msgs = append(msgs, back)
			pay(c, b, 13)
			pay(b, a, 13)
		}
		f.tx(r.height, msgs...)
		at[r.height] = balances{}
		for w, n := range now {
			at[r.height][w] = n
		}
	}

	t.Run("reconciliation", func(t *testing.T) {
		require.Equal(t, map[string]flows{
			a: {"13", "16"}, b: {"24", "24"}, c: {"11", "13"}, d: {"0", "3"}, e: {"5", "0"},
		}, read(238, 249))
	})

	var targets []heightTime
	for h := int64(238); h <= 246; h++ {
		targets = append(targets, heightTime{Height: h})
	}
	check := func(t *testing.T, name, w string, days []walletDay) {
		require.Len(t, days, len(targets), name)
		for i, day := range days {
			h := targets[i].Height
			require.Empty(t, day.Status, "%s at %d: %s", name, h, day.Reason)
			assert.Equal(t, at[h][w], day.Holdings.Liquid["uatom"].Int64(), "%s at %d", name, h)
		}
	}
	role := map[string]string{a: "escrow", b: "forwarder", c: "onward escrow", d: "second forwarder", e: "receiver"}
	for name, reader := range map[string]*Server{
		"walk":        s,
		"block reads": {db: s.db, native: s.native, readOnlyLedger: true, blockReads: true},
	} {
		t.Run(name, func(t *testing.T) {
			for _, w := range accounts {
				days, _, err := reader.rebuildHoldings(segChain, sc.ids, sc.node, w, targets)
				require.NoError(t, err)
				check(t, role[w], w, days)
			}
		})
	}
	for _, segment := range []int64{1000, 3} {
		t.Run(fmt.Sprintf("segments of %d", segment), func(t *testing.T) {
			got, _, failed, err := s.segmentedHoldings(segChain, sc.ids, sc.node, sc.wallets, targets, segment, nil)
			require.NoError(t, err)
			require.Empty(t, failed)
			for _, w := range accounts {
				check(t, role[w], w, got[w])
			}
		})
	}
}
