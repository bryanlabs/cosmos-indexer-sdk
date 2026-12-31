package taxapi

import (
	"fmt"
	"strings"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// IBC sends stored under their packet denom.
//
// A voucher leaves the Hub as ibc/HASH, but the ibc_transfer and send_packet
// events name it by its complete trace, such as "transfer/channel-141/uosmo".
// The Hub indexer before 2026-11-01 (00c810e) stored that trace on ibc_out
// rows instead of the coin the chain debited. The receipt of the same coin is
// stored as ibc/HASH, so the send took no lots from it, and a token whose
// decimals are listed under its voucher was read with six assumed decimals.
//
// ibcSendDenomRows corrects those rows at read time from the message's
// retained events, without changing stored rows. The chain's own debit of the
// row's sender decides: the row takes the ibc/HASH of its complete trace only
// when the message has a coin_spent of that sender for exactly the row's
// amount of that voucher. Every other row is left as stored.

// ibcSendCandidate reports whether e is an outbound transfer whose stored
// denom is a trace, and returns the voucher that trace hashes to. A send whose
// packet came back is already a record-only deposit when this runs.
func ibcSendCandidate(e tax.TaxableEvent) (string, bool) {
	sent := e.Category == string(tax.CategoryIBCOut) ||
		(e.Category == string(tax.CategoryProtocolDeposit) && e.RewardTrigger == ibcRefundedSend)
	if !sent || e.MessageID == 0 || e.Amount == "" || e.FromAddr == "" || strings.HasPrefix(e.Denom, "ibc/") {
		return "", false
	}
	voucher := ibcRefundDenom(e.Denom)
	return voucher, voucher != e.Denom
}

// applyIBCSendDenoms rewrites the rows the chain's debits decide. debits maps
// a message to its senders and the coins each was debited, one entry per coin
// as "<amount><denom>"; a debit is taken by one row only.
func applyIBCSendDenoms(events []tax.TaxableEvent, debits map[uint]map[string][]string) []tax.TaxableEvent {
	used := map[string]int{}
	var out []tax.TaxableEvent
	for i, e := range events {
		voucher, ok := ibcSendCandidate(e)
		if !ok {
			continue
		}
		want := e.Amount + voucher
		have := 0
		for _, coin := range debits[e.MessageID][e.FromAddr] {
			if coin == want {
				have++
			}
		}
		key := fmt.Sprintf("%d|%s|%s", e.MessageID, e.FromAddr, want)
		if have <= used[key] {
			continue
		}
		used[key]++
		if out == nil {
			out = append(out, events...)
		}
		out[i].Denom = voucher
	}
	if out == nil {
		return events
	}
	return out
}

// ibcSendDenomRows is the read-time correction loadWalletRows applies. Like
// ibcReceiptDenomRows it covers the Hub mainnet, where the earlier parser
// stored packet denoms.
func (s *Server) ibcSendDenomRows(chain string, events []tax.TaxableEvent) ([]tax.TaxableEvent, error) {
	if chain != apiMainnet {
		return events, nil
	}
	var ids []uint
	seen := map[uint]bool{}
	for _, e := range events {
		if _, ok := ibcSendCandidate(e); ok && !seen[e.MessageID] {
			seen[e.MessageID] = true
			ids = append(ids, e.MessageID)
		}
	}
	if len(ids) == 0 {
		return events, nil
	}
	debits, err := s.ibcSendDebits(ids)
	if err != nil {
		return nil, err
	}
	return applyIBCSendDenoms(events, debits), nil
}

// ibcSendDebits reads the coin_spent debits of the messages ids. Attributes
// are read per event and in index order. Each amount pairs with the spender next
// to it: the bank module writes the spender first, events a contract's message
// re-emits carry their attributes sorted with the amount first, and a legacy
// event can merge several pairs.
func (s *Server) ibcSendDebits(ids []uint) (map[uint]map[string][]string, error) {
	type attribute struct {
		MessageID uint
		EventID   uint
		Key       string
		Value     string
	}
	out := map[uint]map[string][]string{}
	for start := 0; start < len(ids); start += receiptEvidenceBatch {
		end := min(start+receiptEvidenceBatch, len(ids))
		var attrs []attribute
		if err := s.db.Raw(`
SELECT me.message_id, me.id AS event_id, k.key, a.value
FROM message_events me
JOIN message_event_types et ON et.id = me.message_event_type_id AND et.type = 'coin_spent'
JOIN LATERAL (SELECT message_event_attribute_key_id, value, index FROM message_event_attributes WHERE message_event_id = me.id OFFSET 0) a ON true
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id AND k.key IN ('spender', 'amount')
WHERE me.message_id IN ?
ORDER BY me.message_id, me.id, a.index`, ids[start:end]).Scan(&attrs).Error; err != nil {
			return nil, fmt.Errorf("ibc send evidence batch %d/%d: %w", start/receiptEvidenceBatch+1, (len(ids)+receiptEvidenceBatch-1)/receiptEvidenceBatch, err)
		}
		var lastEvent uint
		var spender, amount string
		for _, a := range attrs {
			if a.EventID != lastEvent {
				lastEvent, spender, amount = a.EventID, "", ""
			}
			if a.Key == "spender" {
				spender = a.Value
			} else {
				amount = a.Value
			}
			if spender == "" || amount == "" {
				continue
			}
			if out[a.MessageID] == nil {
				out[a.MessageID] = map[string][]string{}
			}
			for _, coin := range strings.Split(amount, ",") {
				if coin = strings.TrimSpace(coin); coin != "" {
					out[a.MessageID][spender] = append(out[a.MessageID][spender], coin)
				}
			}
			spender, amount = "", ""
		}
	}
	return out, nil
}
