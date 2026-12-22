package taxapi

import (
	"fmt"
	"strings"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	clienttypes "github.com/cosmos/ibc-go/v7/modules/core/02-client/types"
	channeltypes "github.com/cosmos/ibc-go/v7/modules/core/04-channel/types"
)

// Returning native coin under its in-transit denom.
//
// ICS-20 decides a received coin's local denom from the packet alone: a
// packet denom that starts with the packet's own source port and channel is
// coming back over the hop it left by, so the chain strips that hop and
// releases the rest from escrow; any other packet denom is minted as a
// voucher under this chain's receiving port and channel. The Hub indexer
// before 2026-11-01 (00c810e) stored the packet denom on ibc_in rows instead
// of the coin the chain credited, so a native ATOM coming home is stored as
// "transfer/channel-N/uatom" and every label rule then reads it as a voucher
// that claims to be ATOM.
//
// returningNativeRows applies the ICS-20 rule to those rows at read time,
// from the message's retained events, without changing stored rows. The test
// is the denom trace, never the symbol:
//
//   - the stored denom is exactly one hop over the native denom, and
//   - the message's one recv_packet names that hop as the packet's source
//     port and channel, and
//   - the chain credited the row's receiver exactly that amount of the
//     native denom in that message.
//
// Such a row is the native denom. A row that passes the first two tests but
// whose receiver the chain credited nothing of that amount, while the
// message's bank credits are retained, moved no coin to it (a packet-forward
// hop credits an intermediate account and sends the coins on, and a failed
// receive's credit is reverted; the current parser writes no row for
// either), so it is dropped. Every other row is left as
// stored: a hop that is not the packet's source is a voucher the chain
// minted, a longer trace is a voucher of a voucher, and missing evidence
// proves nothing, so those keep their label and the asset review keeps
// holding any that claim ATOM.

// ibcReturnEvidence is what one message's retained events say about the
// packet it received and the coins the chain credited.
type ibcReturnEvidence struct {
	// sources lists the source port/channel of every recv_packet event.
	sources []string
	// credits maps each coin_received receiver to the coins credited, one
	// entry per coin, as "<amount><denom>".
	credits map[string][]string
	// bank reports whether any coin_received event was retained.
	bank bool
}

// credit records the coins of one coin_received amount, a comma-separated
// list, as paid to receiver.
func (ev *ibcReturnEvidence) credit(receiver, amount string) {
	ev.bank = true
	for _, coin := range strings.Split(amount, ",") {
		if coin = strings.TrimSpace(coin); coin != "" {
			ev.credits[receiver] = append(ev.credits[receiver], coin)
		}
	}
}

type returningNativeAction int

const (
	returningKeep returningNativeAction = iota
	returningNative
	returningDrop
)

// returningNativeHop returns the port/channel prefix of a stored denom that is
// exactly one ICS-20 hop over native, such as "transfer/channel-0/" for
// "transfer/channel-0/uatom".
func returningNativeHop(denom, native string) (string, bool) {
	parts := strings.Split(denom, "/")
	if len(parts) != 3 || native == "" || parts[2] != native || parts[0] == "" {
		return "", false
	}
	if !channeltypes.IsValidChannelID(parts[1]) && !clienttypes.IsValidClientID(parts[1]) {
		return "", false
	}
	return parts[0] + "/" + parts[1] + "/", true
}

// returningNativeCandidate reports whether e is an ibc_in row the rule reads
// evidence for.
func returningNativeCandidate(e tax.TaxableEvent, native string) bool {
	if e.Category != string(tax.CategoryIBCIn) || e.MessageID == 0 || e.Amount == "" || e.ToAddr == "" {
		return false
	}
	_, ok := returningNativeHop(e.Denom, native)
	return ok
}

// returningNativeDecision applies the rule to one row. used counts the native
// credits earlier rows of the same message already took, so two rows cannot
// claim one credit.
func returningNativeDecision(e tax.TaxableEvent, ev *ibcReturnEvidence, native string, used map[string]int) returningNativeAction {
	hop, ok := returningNativeHop(e.Denom, native)
	if !ok || e.Category != string(tax.CategoryIBCIn) || ev == nil || len(ev.sources) != 1 || ev.sources[0]+"/" != hop {
		return returningKeep
	}
	want := e.Amount + native
	key := fmt.Sprintf("%d|%s|%s", e.MessageID, e.ToAddr, want)
	matching, sameAmount := 0, 0
	for _, coin := range ev.credits[e.ToAddr] {
		if coin == want {
			matching++
		}
		if strings.HasPrefix(coin, e.Amount) && len(coin) > len(e.Amount) && !isDigit(coin[len(e.Amount)]) {
			sameAmount++
		}
	}
	if matching > used[key] {
		used[key]++
		return returningNative
	}
	if ev.bank && sameAmount == 0 {
		return returningDrop
	}
	return returningKeep
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// applyReturningNative rewrites or drops the rows the rule decides, in place
// of the stored denom, and returns the rows kept. Rows it does not decide are
// returned unchanged and in order.
func applyReturningNative(events []tax.TaxableEvent, evidence map[uint]*ibcReturnEvidence, native string) []tax.TaxableEvent {
	used := map[string]int{}
	out := events[:0:0]
	changed := false
	for _, e := range events {
		if !returningNativeCandidate(e, native) {
			out = append(out, e)
			continue
		}
		switch returningNativeDecision(e, evidence[e.MessageID], native, used) {
		case returningNative:
			e.Denom = native
			changed = true
		case returningDrop:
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

// returningNativeRows is the read-time correction loadWalletRows applies. It
// covers the chain and denom the ATOM label gate covers (official uatom on
// mainnet), and is keyed on the chain rather than the Server's native asset
// because the read-snapshot reader does not carry one.
func (s *Server) returningNativeRows(chain string, events []tax.TaxableEvent) ([]tax.TaxableEvent, error) {
	if chain != apiMainnet {
		return events, nil
	}
	native := apiUatom
	var ids []uint
	seen := map[uint]bool{}
	for _, e := range events {
		if returningNativeCandidate(e, native) && !seen[e.MessageID] {
			seen[e.MessageID] = true
			ids = append(ids, e.MessageID)
		}
	}
	if len(ids) == 0 {
		return events, nil
	}
	evidence, err := s.ibcReturnEvidence(ids)
	if err != nil {
		return nil, err
	}
	return applyReturningNative(events, evidence, native), nil
}

// returningFailedReceive prefixes the type of every event a failed receive
// retains (ibccallbackerror-fungible_token_packet, -coin_received, ...): the
// receive wrote an error acknowledgement and its state changes, the credit
// among them, were reverted.
const returningFailedReceive = "ibccallbackerror-"

// returningEvidenceBatch keeps each read on per-event indexed attribute
// lookups.
const returningEvidenceBatch = 256

// ibcReturnEvidence reads the recv_packet source and coin_received credits of
// the messages ids, and whether the receive failed. Attributes are read per
// event (LATERAL with OFFSET 0) and in index order, so a legacy event that
// merged several receivers pairs each amount with the receiver before it.
func (s *Server) ibcReturnEvidence(ids []uint) (map[uint]*ibcReturnEvidence, error) {
	type attribute struct {
		MessageID uint
		EventID   uint
		Type      string
		Key       string
		Value     string
	}
	out := map[uint]*ibcReturnEvidence{}
	for start := 0; start < len(ids); start += returningEvidenceBatch {
		end := min(start+returningEvidenceBatch, len(ids))
		var attrs []attribute
		if err := s.db.Raw(`
SELECT me.message_id, me.id AS event_id, et.type, k.key, a.value
FROM message_events me
JOIN message_event_types et ON et.id = me.message_event_type_id AND (et.type IN ('recv_packet', 'coin_received') OR starts_with(et.type, ?))
JOIN LATERAL (SELECT message_event_attribute_key_id, value, index FROM message_event_attributes WHERE message_event_id = me.id OFFSET 0) a ON true
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id AND (k.key IN ('packet_src_port', 'packet_src_channel', 'receiver', 'amount') OR starts_with(et.type, ?))
WHERE me.message_id IN ?
ORDER BY me.message_id, me.id, a.index`, returningFailedReceive, returningFailedReceive, ids[start:end]).Scan(&attrs).Error; err != nil {
			return nil, fmt.Errorf("returning native evidence batch %d/%d: %w", start/returningEvidenceBatch+1, (len(ids)+returningEvidenceBatch-1)/returningEvidenceBatch, err)
		}
		var lastEvent uint
		var port, receiver string
		for _, a := range attrs {
			ev := out[a.MessageID]
			if ev == nil {
				ev = &ibcReturnEvidence{credits: map[string][]string{}}
				out[a.MessageID] = ev
			}
			if a.EventID != lastEvent {
				lastEvent, port, receiver = a.EventID, "", ""
			}
			switch {
			case a.Type == "recv_packet" && a.Key == "packet_src_port":
				port = a.Value
			case a.Type == "recv_packet" && a.Key == "packet_src_channel":
				ev.sources = append(ev.sources, port+"/"+a.Value)
				port = ""
			case a.Type == "coin_received" && a.Key == "receiver":
				receiver = a.Value
				ev.bank = true
			case a.Type == "coin_received" && a.Key == "amount" && receiver != "":
				ev.credit(receiver, a.Value)
				receiver = ""
			case strings.HasPrefix(a.Type, returningFailedReceive):
				// The receive failed and its credit was reverted: the
				// retained events pay nobody.
				ev.bank = true
			}
		}
	}
	return out, nil
}
