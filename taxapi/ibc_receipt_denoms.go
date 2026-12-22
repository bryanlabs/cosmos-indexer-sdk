package taxapi

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// IBC receipts stored under their packet denom.
//
// ICS-20 decides a received coin's local denom from the packet: a packet
// denom that starts with the packet's own source port and channel is coming
// back over the hop it left by, so the chain strips that hop and releases the
// rest from escrow (the native denom, or the voucher of what is left of the
// trace); any other packet denom is minted as the voucher of this chain's
// receiving port and channel over it. The Hub indexer before 2026-11-01
// (00c810e) stored the packet denom on ibc_in rows instead of the coin the
// chain credited, so native ATOM coming home reads "transfer/channel-N/uatom",
// another chain's uatom reads as plain "uatom", and any other token reads as
// its sender-side denom.
//
// ibcReceiptDenomRows corrects those rows at read time from the message's
// retained events, without changing stored rows. The chain's own credit to
// the row's receiver decides, never the symbol:
//
//   - a row whose receiver the chain credited the stored coin is already in
//     credited form and is left as stored;
//   - otherwise, when the message has one recv_packet and the chain credited
//     the receiver exactly the amount in the one ICS-20 local denom that
//     packet denom maps to over that packet's ports and channels (an IBC v2
//     packet's transfer ports and clients), the row takes that denom (native
//     for a returning token, the ibc/HASH voucher otherwise);
//   - a row whose receiver the chain credited nothing at all in the message,
//     while the message's events say what was credited (bank events, a failed
//     receive's ibccallbackerror events, or an error acknowledgement, after
//     which ibc-go keeps no receive events), moved no coin to it: a
//     packet-forward hop credits an intermediate account and a failed
//     receive's credit is reverted, and the current parser writes no row for
//     either, so it is dropped;
//   - every other row is left as stored and keeps its label review: missing
//     evidence proves nothing, and a credit in another denom contradicts the
//     trace.

// ibcPacketEnds is one recv_packet's source and destination port/channel.
// An IBC v2 packet names clients instead of channels, and ICS-20 v2 hops are
// transfer/<client>: its ends read as that.
type ibcPacketEnds struct {
	srcPort, srcChannel, dstPort, dstChannel string
	srcClient, dstClient                     string
}

// ends returns the hop ends the denom trace is read against.
func (p ibcPacketEnds) ends() (string, string, string, string) {
	if p.srcPort == "" && p.srcChannel == "" && p.dstPort == "" && p.dstChannel == "" && p.srcClient != "" && p.dstClient != "" {
		return string(tax.CategoryTransfer), p.srcClient, string(tax.CategoryTransfer), p.dstClient
	}
	return p.srcPort, p.srcChannel, p.dstPort, p.dstChannel
}

// ibcReceiptEvidence is what one message's retained events say about the
// packet it received and the coins the chain credited.
type ibcReceiptEvidence struct {
	packets []ibcPacketEnds
	// credits maps each coin_received receiver to the coins credited, one
	// entry per coin, as "<amount><denom>".
	credits map[string][]string
	// bank reports whether the retained events say what was credited: a
	// bank event, a failed receive's events, or an error acknowledgement.
	bank bool
}

// credit records the coins of one coin_received amount, a comma-separated
// list, as paid to receiver.
func (ev *ibcReceiptEvidence) credit(receiver, amount string) {
	ev.bank = true
	for _, coin := range strings.Split(amount, ",") {
		if coin = strings.TrimSpace(coin); coin != "" {
			ev.credits[receiver] = append(ev.credits[receiver], coin)
		}
	}
}

type ibcReceiptAction int

const (
	receiptKeep ibcReceiptAction = iota
	receiptRewrite
	receiptDrop
)

// ibcReceiptCandidate reports whether e is an ibc_in row whose stored denom
// can be a packet denom: a packet never carries an ibc/HASH denom.
func ibcReceiptCandidate(e tax.TaxableEvent) bool {
	return e.Category == string(tax.CategoryIBCIn) && e.MessageID != 0 && e.Amount != "" && e.ToAddr != "" &&
		e.Denom != "" && !strings.HasPrefix(e.Denom, "ibc/")
}

// ibcReceiptDecision applies the rule to one row and returns the denom it
// reads as. used counts the credits earlier rows of the same message already
// took, so two rows cannot claim one credit.
func ibcReceiptDecision(e tax.TaxableEvent, ev *ibcReceiptEvidence, used map[string]int) (ibcReceiptAction, string) {
	if !ibcReceiptCandidate(e) || ev == nil || len(ev.packets) != 1 {
		return receiptKeep, e.Denom
	}
	srcPort, srcChannel, dstPort, dstChannel := ev.packets[0].ends()
	if srcPort == "" || srcChannel == "" || dstPort == "" || dstChannel == "" {
		return receiptKeep, e.Denom
	}
	take := func(denom string) bool {
		want := e.Amount + denom
		key := fmt.Sprintf("%d|%s|%s", e.MessageID, e.ToAddr, want)
		have := 0
		for _, coin := range ev.credits[e.ToAddr] {
			if coin == want {
				have++
			}
		}
		if have > used[key] {
			used[key]++
			return true
		}
		return false
	}
	if take(e.Denom) {
		return receiptKeep, e.Denom
	}
	var local []string
	for _, d := range tax.IBCReceiveDenoms(e.Denom, srcPort, srcChannel, dstPort, dstChannel) {
		if d == e.Denom {
			continue
		}
		want := e.Amount + d
		for _, coin := range ev.credits[e.ToAddr] {
			if coin == want {
				local = append(local, d)
				break
			}
		}
	}
	if len(local) == 1 && take(local[0]) {
		return receiptRewrite, local[0]
	}
	if len(local) == 0 && ev.bank && len(ev.credits[e.ToAddr]) == 0 {
		return receiptDrop, ""
	}
	return receiptKeep, e.Denom
}

// applyIBCReceiptDenoms rewrites or drops the rows the rule decides and
// returns the rows kept. Rows it does not decide are returned unchanged and in
// order.
func applyIBCReceiptDenoms(events []tax.TaxableEvent, evidence map[uint]*ibcReceiptEvidence) []tax.TaxableEvent {
	used := map[string]int{}
	out := events[:0:0]
	changed := false
	for _, e := range events {
		if !ibcReceiptCandidate(e) {
			out = append(out, e)
			continue
		}
		switch action, denom := ibcReceiptDecision(e, evidence[e.MessageID], used); action {
		case receiptRewrite:
			e.Denom = denom
			changed = true
		case receiptDrop:
			changed = true
			continue
		}
		out = append(out, e)
	}
	if !changed {
		return events
	}
	return out
}

// ibcReceiptDenomRows is the read-time correction loadWalletRows applies. It
// covers the Hub mainnet, where the earlier parser stored packet denoms, and
// is keyed on the chain because the read-snapshot reader carries no native
// asset.
func (s *Server) ibcReceiptDenomRows(chain string, events []tax.TaxableEvent) ([]tax.TaxableEvent, error) {
	if chain != apiMainnet {
		return events, nil
	}
	var ids []uint
	seen := map[uint]bool{}
	for _, e := range events {
		if ibcReceiptCandidate(e) && !seen[e.MessageID] {
			seen[e.MessageID] = true
			ids = append(ids, e.MessageID)
		}
	}
	if len(ids) == 0 {
		return events, nil
	}
	evidence, err := s.ibcReceiptEvidence(ids)
	if err != nil {
		return nil, err
	}
	return applyIBCReceiptDenoms(events, evidence), nil
}

// receiptFailedReceive prefixes the type of every event a failed receive
// retains (ibccallbackerror-fungible_token_packet, -coin_received, ...): the
// receive wrote an error acknowledgement and its state changes, the credit
// among them, were reverted.
const receiptFailedReceive = "ibccallbackerror-"

// receiptErrorAck reports whether a write_acknowledgement attribute carries an
// error acknowledgement.
func receiptErrorAck(key, value string) bool {
	switch key {
	case "packet_ack":
		return tax.IsErrorAcknowledgement([]byte(value))
	case "packet_ack_hex":
		raw, err := hex.DecodeString(value)
		return err == nil && tax.IsErrorAcknowledgement(raw)
	}
	return false
}

// receiptEvidenceBatch keeps each read on per-event indexed attribute
// lookups.
const receiptEvidenceBatch = 256

// ibcReceiptEvidence reads the recv_packet ends and coin_received credits of
// the messages ids, and whether the receive failed. Attributes are read per
// event (LATERAL with OFFSET 0) and in index order, so a legacy event that
// merged several receivers pairs each amount with the receiver before it.
func (s *Server) ibcReceiptEvidence(ids []uint) (map[uint]*ibcReceiptEvidence, error) {
	type attribute struct {
		MessageID uint
		EventID   uint
		Type      string
		Key       string
		Value     string
	}
	out := map[uint]*ibcReceiptEvidence{}
	for start := 0; start < len(ids); start += receiptEvidenceBatch {
		end := min(start+receiptEvidenceBatch, len(ids))
		var attrs []attribute
		if err := s.db.Raw(`
SELECT me.message_id, me.id AS event_id, et.type, k.key, a.value
FROM message_events me
JOIN message_event_types et ON et.id = me.message_event_type_id AND (et.type IN ('recv_packet', 'coin_received', 'write_acknowledgement') OR starts_with(et.type, ?))
JOIN LATERAL (SELECT message_event_attribute_key_id, value, index FROM message_event_attributes WHERE message_event_id = me.id OFFSET 0) a ON true
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id AND (k.key IN ('packet_src_port', 'packet_src_channel', 'packet_dst_port', 'packet_dst_channel', 'packet_source_client', 'packet_dest_client', 'receiver', 'amount', 'packet_ack', 'packet_ack_hex') OR starts_with(et.type, ?))
WHERE me.message_id IN ?
ORDER BY me.message_id, me.id, a.index`, receiptFailedReceive, receiptFailedReceive, ids[start:end]).Scan(&attrs).Error; err != nil {
			return nil, fmt.Errorf("ibc receipt evidence batch %d/%d: %w", start/receiptEvidenceBatch+1, (len(ids)+receiptEvidenceBatch-1)/receiptEvidenceBatch, err)
		}
		var lastEvent uint
		var packet *ibcPacketEnds
		var receiver string
		for _, a := range attrs {
			ev := out[a.MessageID]
			if ev == nil {
				ev = &ibcReceiptEvidence{credits: map[string][]string{}}
				out[a.MessageID] = ev
			}
			if a.EventID != lastEvent {
				lastEvent, packet, receiver = a.EventID, nil, ""
				if a.Type == "recv_packet" {
					ev.packets = append(ev.packets, ibcPacketEnds{})
					packet = &ev.packets[len(ev.packets)-1]
				}
			}
			switch {
			case packet != nil && a.Key == "packet_src_port":
				packet.srcPort = a.Value
			case packet != nil && a.Key == "packet_src_channel":
				packet.srcChannel = a.Value
			case packet != nil && a.Key == "packet_dst_port":
				packet.dstPort = a.Value
			case packet != nil && a.Key == "packet_dst_channel":
				packet.dstChannel = a.Value
			case packet != nil && a.Key == "packet_source_client":
				packet.srcClient = a.Value
			case packet != nil && a.Key == "packet_dest_client":
				packet.dstClient = a.Value
			case a.Type == "coin_received" && a.Key == "receiver":
				receiver = a.Value
				ev.bank = true
			case a.Type == "coin_received" && a.Key == "amount" && receiver != "":
				ev.credit(receiver, a.Value)
				receiver = ""
			case a.Type == "write_acknowledgement" && receiptErrorAck(a.Key, a.Value):
				// An error acknowledgement: the receive failed, and ibc-go
				// discarded its events with its credit.
				ev.bank = true
			case strings.HasPrefix(a.Type, receiptFailedReceive):
				// The receive failed and its credit was reverted: the
				// retained events pay nobody.
				ev.bank = true
			}
		}
	}
	return out, nil
}
