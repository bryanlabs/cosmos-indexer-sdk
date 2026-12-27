package taxapi

import (
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// A receive the chain refused (MsgRecvPacket answered with an error
// acknowledgement) moved no coins: core IBC runs the application in a cached
// context and throws its state away. Until ibc-go marked them, core still
// emitted that context's events unchanged, so the message shows coin_spent,
// coin_received and transfer records for payments that never happened, and
// fungible_token_packet even says success=true. cosmoshub-4 has them between
// Gaia v6 and Gaia v15 (block 19639600). From then on the discarded events
// carry the ibccallbackerror- prefix on their type and are never read as coin
// movements, so an unprefixed event beside one is a real movement.
//
// Only a message that itself received the packet can hold undone events. An
// acknowledgement or timeout of a packet the Hub sent, or forwarded, also
// writes an error acknowledgement when it reports the failure back, and the
// refund in that message is real. It has no recv_packet event.
//
// Before Gaia v6 (SDK 0.42) core ran the application without a cached
// context, so nothing was thrown away and prev6Events needs no such rule.
const (
	ibcRecvPacketEvent      = "recv_packet"
	ibcWriteAckEvent        = "write_acknowledgement"
	ibcDiscardedEventPrefix = "ibccallbackerror-"
	ibcRecvPacketAction     = "/ibc.core.channel.v1.MsgRecvPacket"
	// undoneReceiveBelow is the first cosmoshub-4 height whose refused
	// receives mark their discarded events, so later messages are not looked
	// up. Testnets upgraded at other heights and are not covered by it.
	undoneReceiveBelow = hubStakingDelegatorFrom
)

// messageLedgerEvents groups addr's message event rows into the events the
// ledger walks: those the chain committed, with each share record reward
// counted once.
func messageLedgerEvents(db *gorm.DB, rows []ledgerAttrRow, addr, bondDenom string) ([]ledgerEvent, error) {
	events, err := committedEvents(db, groupLedgerRows(rows))
	if err != nil {
		return nil, err
	}
	return settleShareRewards(events, addr, bondDenom), nil
}

// committedEvents leaves out of message events those a refused receive
// emitted and the chain undid. Every other event is kept, in order.
func committedEvents(db *gorm.DB, events []ledgerEvent) ([]ledgerEvent, error) {
	var msgs []uint64
	seen := map[uint64]bool{}
	for _, ev := range events {
		if ev.Height < undoneReceiveBelow && !seen[ev.Msg] {
			seen[ev.Msg] = true
			msgs = append(msgs, ev.Msg)
		}
	}
	undone := map[uint64]bool{}
	if err := inChunks(msgs, func(chunk []uint64) error {
		var refused []uint64
		if err := db.Raw(refusedReceivesQuery, map[string]any{"msgs": chunk}).Scan(&refused).Error; err != nil {
			return fmt.Errorf("refused receives: %w", err)
		}
		if len(refused) == 0 {
			return nil
		}
		var rows []ledgerAttrRow
		if err := db.Raw(messageEventsQuery, map[string]any{"msgs": refused}).Scan(&rows).Error; err != nil {
			return fmt.Errorf("refused receive events: %w", err)
		}
		byMsg := map[uint64][]ledgerEvent{}
		for _, ev := range groupLedgerRows(rows) {
			byMsg[ev.Msg] = append(byMsg[ev.Msg], ev)
		}
		for _, msg := range byMsg {
			for _, id := range undoneReceiveEvents(msg) {
				undone[id] = true
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(undone) == 0 {
		return events, nil
	}
	kept := make([]ledgerEvent, 0, len(events))
	for _, ev := range events {
		if !undone[ev.ID] {
			kept = append(kept, ev)
		}
	}
	return kept, nil
}

// refusedReceivesQuery is the messages of @msgs that received a packet and
// wrote an acknowledgement that mentions an error (6572726f72 is "error" in
// hex). undoneReceiveEvents reads the acknowledgement itself. The lookups run
// once per message on the message and event indexes; OFFSET 0 keeps the
// planner from reading the event tables whole.
const refusedReceivesQuery = `
SELECT m.id FROM messages m
WHERE m.id IN @msgs
AND EXISTS (SELECT 1 FROM (SELECT e.message_event_type_id AS typ FROM message_events e WHERE e.message_id = m.id OFFSET 0) e
  WHERE e.typ = ANY (ARRAY(SELECT id FROM message_event_types WHERE type = 'recv_packet')))
AND EXISTS (SELECT 1 FROM (SELECT e.id, e.message_event_type_id AS typ FROM message_events e WHERE e.message_id = m.id OFFSET 0) e
  CROSS JOIN LATERAL (SELECT a.value, a.message_event_attribute_key_id AS key FROM message_event_attributes a WHERE a.message_event_id = e.id OFFSET 0) a
  WHERE e.typ = ANY (ARRAY(SELECT id FROM message_event_types WHERE type = 'write_acknowledgement'))
  AND a.key = ANY (ARRAY(SELECT id FROM message_event_attribute_keys WHERE key IN ('packet_ack', 'packet_ack_hex')))
  AND (a.value LIKE '%error%' OR lower(a.value) LIKE '%6572726f72%'))`

// messageEventsQuery is every event of the messages @msgs, in chain order:
// the indexer inserts a message's events by index, so their ids follow it.
const messageEventsQuery = `
SELECT e.id AS event_id, m.id AS message_id, 1 AS phase, t.type, k.key, a.value
FROM messages m
CROSS JOIN LATERAL (SELECT e.id, e.message_event_type_id FROM message_events e WHERE e.message_id = m.id OFFSET 0) e
JOIN message_event_types t ON t.id = e.message_event_type_id
CROSS JOIN LATERAL (SELECT a.index, a.value, a.message_event_attribute_key_id FROM message_event_attributes a WHERE a.message_event_id = e.id OFFSET 0) a
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id
WHERE m.id IN @msgs
ORDER BY m.id, e.id, a.index`

// undoneReceiveEvents is the ids of one message's events that a refused
// receive emitted and the chain undid. events are all of the message's
// events, in chain order.
//
// Core emits recv_packet, then what the application emitted, then
// write_acknowledgement, so the undone events are those between a packet's
// receipt and its error acknowledgement. Logs before SDK 0.50 merge a
// message's events into one per type, sorted by type, which loses that order.
// A merged MsgRecvPacket did nothing but receive its one packet, so all of it
// is undone. Any other merged message that received a packet (an authz exec, a
// contract that relays), or one that received several, may hold committed
// movements that cannot be told apart, and is left as it was read.
func undoneReceiveEvents(events []ledgerEvent) []uint64 {
	type packetAt struct {
		at     int
		packet map[string]string
	}
	var received, answered []packetAt
	merged, recvAction, otherAction := true, false, false
	for i, ev := range events {
		if strings.HasPrefix(ev.Type, ibcDiscardedEventPrefix) {
			return nil
		}
		if i > 0 && ev.Type <= events[i-1].Type {
			merged = false
		}
		for _, a := range ev.Attrs {
			if ev.Type == "message" && a.Key == "action" {
				if a.Value == ibcRecvPacketAction {
					recvAction = true
				} else {
					otherAction = true
				}
			}
		}
		switch ev.Type {
		case ibcRecvPacketEvent:
			for _, rec := range ev.records() {
				received = append(received, packetAt{i, rec})
			}
		case ibcWriteAckEvent:
			for _, rec := range ev.records() {
				answered = append(answered, packetAt{i, rec})
			}
		}
	}
	var undone []uint64
	if merged {
		if !recvAction || otherAction || len(received) != 1 || len(answered) != 1 || !samePacket(received[0].packet, answered[0].packet) || !refusedPacket(answered[0].packet) {
			return nil
		}
		for _, ev := range events {
			undone = append(undone, ev.ID)
		}
		return undone
	}
	for i, r := range received {
		end := len(events)
		if i+1 < len(received) {
			end = received[i+1].at
		}
		for _, a := range answered {
			if a.at < r.at || a.at >= end || !samePacket(r.packet, a.packet) {
				continue
			}
			if refusedPacket(a.packet) {
				for _, ev := range events[r.at : a.at+1] {
					undone = append(undone, ev.ID)
				}
			}
			break
		}
	}
	return undone
}

// samePacket reports whether two packet records name one packet: no
// identifying attribute both carry differs.
func samePacket(a, b map[string]string) bool {
	for _, k := range []string{"packet_sequence", "packet_src_port", "packet_src_channel", "packet_dst_port", "packet_dst_channel"} {
		if a[k] != "" && b[k] != "" && a[k] != b[k] {
			return false
		}
	}
	return true
}

// refusedPacket reports whether a write_acknowledgement record is an error.
func refusedPacket(ack map[string]string) bool {
	return receiptErrorAck("packet_ack", ack["packet_ack"]) || receiptErrorAck("packet_ack_hex", ack["packet_ack_hex"])
}
