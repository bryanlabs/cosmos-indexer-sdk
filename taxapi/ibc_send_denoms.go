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

// ibcSendDebits reads the coin_spent debits of the messages ids, by message
// and spender (bankMoves).
func (s *Server) ibcSendDebits(ids []uint) (map[uint]map[string][]string, error) {
	moves, err := s.bankMoves(ids, false)
	if err != nil {
		return nil, err
	}
	out := map[uint]map[string][]string{}
	for _, m := range moves {
		if out[m.MessageID] == nil {
			out[m.MessageID] = map[string][]string{}
		}
		out[m.MessageID][m.Address] = append(out[m.MessageID][m.Address], m.Coin)
	}
	return out, nil
}
