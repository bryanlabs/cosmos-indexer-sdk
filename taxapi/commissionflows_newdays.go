package taxapi

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// A busy wallet has rows on most days, so an earlier run's event list for it
// never covers today. Its rows before that run's as-of are unchanged all the
// same, and a flow event comes from rows of its own message or block alone,
// so the list for the longer window is the saved one followed by the events
// of the new days.
//
// Reading only the new days is no faster when the query begins with every
// row the wallet ever had. flowNewDays is what the whole chain did in those
// days, read once for a process, so each wallet's read begins with its own
// new rows. The reads themselves, and every check they make, are the ones a
// full read makes.
//
// One thing reaches back: an IBC refund rewrites the send it returned, which
// may be older than the saved as-of, whatever the refund's own date. A wallet
// with a refund dated since the saved as-of, past the new days too, is read
// in full, and so is one whose saved list has a refunded send without its
// refund (flowRefundOutside).

// flowNewDays is which rows of each address are dated in [start, end).
type flowNewDays struct {
	start, end time.Time
	// tax is the taxable rows naming an address, fees the transactions whose
	// fee it paid or granted, paid the transfer events that paid it.
	tax, fees, paid map[string][]uint
	// refunds are the addresses an IBC refund dated from start on names, with
	// no end: a later refund undoes a send inside the window.
	refunds map[string]bool
}

// covers reports whether n is a list of the rows of exactly [start, end).
func (n *flowNewDays) covers(start, end time.Time) bool {
	return n != nil && n.start.Equal(start) && n.end.Equal(end)
}

// flowIDs is ids as a Postgres array, which has no limit on its length as a
// list of parameters does.
func flowIDs(ids []uint) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(id), 10))
	}
	b.WriteByte('}')
	return b.String()
}

// readFlowNewDays reads the rows dated in [start, end), a day at a time: the
// plan for one day reads each block's rows by id, and a longer span may be
// planned as a scan of the whole attribute table.
func (s *Server) readFlowNewDays(chain string, start, end time.Time) (*flowNewDays, error) {
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return nil, err
	}
	n := &flowNewDays{start: start, end: end, tax: map[string][]uint{}, fees: map[string][]uint{}, paid: map[string][]uint{}, refunds: map[string]bool{}}
	for from := start; from.Before(end); {
		to := from.Truncate(24*time.Hour).AddDate(0, 0, 1)
		if to.After(end) {
			to = end
		}
		if err := s.addFlowNewDay(n, ids, from, to); err != nil {
			return nil, fmt.Errorf("commission new days: %w", err)
		}
		from = to
	}
	var refunds []struct{ FromAddr, ToAddr string }
	if err := s.db.Raw(`
SELECT DISTINCT from_addr, to_addr FROM taxable_events
WHERE timestamp >= @start AND (reward_trigger IN @refunds OR detail LIKE @passed)`,
		map[string]any{"start": start, "refunds": []string{ibcTimeoutRefund, ibcErrorAckRefund}, "passed": "%" + ibcRefundPassedThrough + "%"}).Scan(&refunds).Error; err != nil {
		return nil, fmt.Errorf("commission new refunds: %w", err)
	}
	for _, r := range refunds {
		for _, addr := range []string{r.FromAddr, r.ToAddr} {
			if addr != "" {
				n.refunds[addr] = true
			}
		}
	}
	return n, nil
}

// flowRefundOutside is whether events has a send a refund undid without that
// refund. It was dated after the list ends, and may have been deleted since:
// the change journal names no wallet for a deleted row.
func flowRefundOutside(events []flowEvent) bool {
	back := map[string]bool{}
	for _, e := range events {
		if e.Trigger == ibcRefundReconciled {
			if key := tax.IBCPacketKey(e.Detail); key != "" {
				back[key] = true
			}
		}
	}
	for _, e := range events {
		if e.Trigger == ibcRefundedSend && !back[tax.IBCPacketKey(e.Detail)] {
			return true
		}
	}
	return false
}

func (s *Server) addFlowNewDay(n *flowNewDays, ids []int64, from, to time.Time) error {
	args := map[string]any{"ids": ids, "start": from, "end": to}
	var rows []struct {
		ID       uint
		FromAddr string
		ToAddr   string
	}
	if err := s.db.Raw(`
SELECT id, from_addr, to_addr FROM taxable_events WHERE timestamp >= @start AND timestamp < @end ORDER BY id`, args).Scan(&rows).Error; err != nil {
		return err
	}
	for _, r := range rows {
		for i, addr := range []string{r.FromAddr, r.ToAddr} {
			if addr == "" || (i == 1 && r.ToAddr == r.FromAddr) {
				continue
			}
			n.tax[addr] = append(n.tax[addr], r.ID)
		}
	}
	type named struct {
		Addr string
		ID   uint
	}
	var fees []named
	if err := s.db.Raw(`
SELECT a.address AS addr, x.id FROM blocks b
  JOIN txes x ON x.block_id = b.id
  JOIN fees f ON f.tx_id = x.id
  JOIN addresses a ON a.id = f.payer_address_id
  WHERE b.chain_id IN @ids AND b.time_stamp >= @start AND b.time_stamp < @end
UNION SELECT g.granter, x.id FROM blocks b
  JOIN txes x ON x.block_id = b.id
  JOIN tax_fee_grants g ON g.tx_id = x.id
  WHERE b.chain_id IN @ids AND b.time_stamp >= @start AND b.time_stamp < @end`, args).Scan(&fees).Error; err != nil {
		return err
	}
	for _, r := range fees {
		n.fees[r.Addr] = append(n.fees[r.Addr], r.ID)
	}
	var paid []named
	if err := s.db.Raw(`
SELECT DISTINCT r.value AS addr, me.id FROM blocks b
  JOIN txes x ON x.block_id = b.id
  JOIN messages m ON m.tx_id = x.id
  JOIN message_events me ON me.message_id = m.id
  JOIN message_event_types t ON t.id = me.message_event_type_id AND t.type = 'transfer'
  JOIN message_event_attributes r ON r.message_event_id = me.id
  JOIN message_event_attribute_keys kr ON kr.id = r.message_event_attribute_key_id AND kr.key = 'recipient'
  WHERE b.chain_id IN @ids AND b.time_stamp >= @start AND b.time_stamp < @end`, args).Scan(&paid).Error; err != nil {
		return err
	}
	for _, r := range paid {
		n.paid[r.Addr] = append(n.paid[r.Addr], r.ID)
	}
	return nil
}

// newDaysEvents is addr's events in the new days alone.
func (s *Server) newDaysEvents(chain, addr string, n *flowNewDays) ([]flowEvent, error) {
	// An answer saved for this same as-of has no new days.
	if !n.start.Before(n.end) {
		return nil, nil
	}
	r := s.sharedReader()
	r.flowNew = n
	out, err := r.readFlowEvents(chain, addr, n.start, n.end)
	if err == nil {
		s.mergePrefetchReceipts(r)
	}
	return out, err
}
