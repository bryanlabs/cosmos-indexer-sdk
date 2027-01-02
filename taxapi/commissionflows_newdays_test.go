package taxapi

import (
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/stretchr/testify/require"
)

// newDaysLedger is two wallets with history before April 15 and one new day:
// a paid fee, a fee grant, a transfer, a reward payout with no row of its
// own, and a deposit from before whose proposal ends, burned, in a block
// that names nobody.
func newDaysLedger(t *testing.T) (s *Server, start, prior, end time.Time) {
	h := newEvidenceHarness(t)
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}))
	dist := moduleAddress("distribution")
	for _, sql := range []string{
		`INSERT INTO blocks (id, time_stamp, height, chain_id, tx_indexed, block_events_indexed) VALUES
		 (11, '2025-04-15T00:00:00Z', 211, 1, true, true), (12, '2025-04-15T12:00:00Z', 212, 1, true, true), (13, '2025-04-16T00:00:00Z', 213, 1, true, true)`,
		`INSERT INTO txes (id, hash, code, block_id, memo) VALUES (11, 'CC11', 0, 11, ''), (12, 'CC12', 0, 12, ''), (13, 'CC13', 0, 13, '')`,
		`INSERT INTO messages (id, tx_id, message_type_id, message_index, message_bytes) VALUES (11, 11, 1, 0, '\x01'), (12, 12, 1, 0, '\x01'), (13, 13, 1, 0, '\x01')`,
		`INSERT INTO fees (tx_id, amount, denomination_id, payer_address_id) VALUES (11, 700, 1, 1), (12, 800, 1, 2), (13, 900, 1, 1)`,
		`INSERT INTO tax_fee_grants (tx_id, granter) VALUES (12, '` + evWallet + `')`,
		`INSERT INTO taxable_events (message_id, sub_index, category, amount, denom, from_addr, to_addr, block_height, "timestamp", tx_hash, detail) VALUES
		 (2, 5, 'gov_deposit', '500', 'uatom', '` + evWallet + `', '` + moduleAddress("gov") + `', 200, '2025-04-01T00:00:00Z', 'AA02', '{"proposal_id":"77"}'),
		 (11, 0, 'transfer', '41', 'uatom', '` + evWallet + `', '` + evOther + `', 211, '2025-04-15T00:00:00Z', 'CC11', ''),
		 (13, 0, 'transfer', '43', 'uatom', '` + evWallet + `', '` + evOther + `', 213, '2025-04-16T00:00:00Z', 'CC13', '')`,
		`INSERT INTO message_event_attribute_keys (id, key) VALUES (3, 'amount')`,
		`INSERT INTO message_events (id, index, message_id, message_event_type_id) VALUES (11, 0, 12, 1)`,
		`INSERT INTO message_event_attributes (message_event_id, value, index, message_event_attribute_key_id) VALUES
		 (11, '` + evWallet + `', 0, 1), (11, '` + dist + `', 1, 2), (11, '9uatom', 2, 3)`,
		`INSERT INTO block_event_types (id, type) VALUES (2, 'active_proposal')`,
		`INSERT INTO block_event_attribute_keys (id, key) VALUES (4, 'proposal_id'), (5, 'proposal_result')`,
		`INSERT INTO block_events (id, index, lifecycle_position, block_id, block_event_type_id) VALUES (11, 0, 1, 12, 2)`,
		`INSERT INTO block_event_attributes (block_event_id, value, index, block_event_attribute_key_id) VALUES (11, '77', 0, 4), (11, 'proposal_rejected', 1, 5)`,
	} {
		h.exec(sql)
	}
	s = &Server{db: h.db, native: DefaultNativeAsset, readOnlyLedger: true}
	return s, time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 4, 15, 0, 0, 0, 0, time.UTC), time.Date(2025, 4, 16, 0, 0, 0, 0, time.UTC)
}

// A saved list followed by the events of the new days is what a full read
// makes, and only rows dated in the new days are in the second part.
func TestFlowNewDaysEqualFullReadPostgres(t *testing.T) {
	s, start, prior, end := newDaysLedger(t)
	days, err := s.readFlowNewDays(apiMainnet, prior, end)
	require.NoError(t, err)
	require.Len(t, days.tax[evWallet], 1)
	require.Len(t, days.fees[evWallet], 2, "one fee paid and one granted")
	require.Len(t, days.paid[evWallet], 1)
	require.Empty(t, days.refunds)
	for _, addr := range []string{evWallet, evOther} {
		want, err := s.sharedReader().readFlowEvents(apiMainnet, addr, start, end)
		require.NoError(t, err)
		saved, err := s.sharedReader().readFlowEvents(apiMainnet, addr, start, prior)
		require.NoError(t, err)
		added, err := s.newDaysEvents(apiMainnet, addr, days)
		require.NoError(t, err)
		require.NotEmpty(t, added)
		require.Equal(t, encodeFlowAnswerEvents(addr, start, want), encodeFlowAnswerEvents(addr, start, append(saved, added...)))
		if addr == evWallet {
			cats := map[string]int{}
			for _, e := range added {
				cats[e.Category]++
				require.False(t, e.Key.Time.Before(prior))
			}
			require.Equal(t, 1, cats["transfer"], cats)
			require.Equal(t, 1, cats["gov_deposit_burn"], cats)
			require.GreaterOrEqual(t, len(added), 5, "two fees, a transfer, a payout and a burn: %v", cats)
		}
	}
}

// A refund in the new days, whichever row form it takes, marks its wallets.
func TestFlowNewDaysRefundsPostgres(t *testing.T) {
	for name, set := range map[string]string{
		"timeout":        "reward_trigger = 'ibc_timeout_refund'",
		"error ack":      "reward_trigger = 'ibc_error_ack_refund'",
		"passed through": `detail = '{"refund_passed_through":"true"}'`,
	} {
		t.Run(name, func(t *testing.T) {
			s, _, prior, end := newDaysLedger(t)
			require.NoError(t, s.db.Exec("UPDATE taxable_events SET "+set+" WHERE tx_hash = 'CC11'").Error)
			days, err := s.readFlowNewDays(apiMainnet, prior, end)
			require.NoError(t, err)
			require.Equal(t, map[string]bool{evWallet: true, evOther: true}, days.refunds)
			out, ok, err := (flowServerReads{s}).newEvents(apiMainnet, evWallet, days)
			require.NoError(t, err)
			require.False(t, ok)
			require.Empty(t, out)
		})
	}
}

// A refund dated past the new days still undoes a send inside the window.
func TestFlowNewDaysLaterRefundPostgres(t *testing.T) {
	s, _, prior, end := newDaysLedger(t)
	require.NoError(t, s.db.Exec("UPDATE taxable_events SET reward_trigger = 'ibc_timeout_refund' WHERE tx_hash = 'CC13'").Error)
	days, err := s.readFlowNewDays(apiMainnet, prior, end)
	require.NoError(t, err)
	require.Len(t, days.tax[evWallet], 1, "the refund itself is no row of the new days")
	require.True(t, days.refunds[evWallet])
	same, err := s.readFlowNewDays(apiMainnet, end, end)
	require.NoError(t, err)
	require.True(t, same.refunds[evWallet], "nor of an empty span")
}

// A list saved for the same as-of has no new days, and no read is made.
func TestFlowNewDaysNone(t *testing.T) {
	at := answerDay(30)
	out, err := (&Server{}).newDaysEvents(apiMainnet, evWallet, &flowNewDays{start: at, end: at})
	require.NoError(t, err)
	require.Empty(t, out)
}

func TestFlowRefundOutside(t *testing.T) {
	packet := func(seq string) string {
		return `{"ibc_generation":"v1","packet_src_port":"transfer","packet_src_channel":"channel-1","packet_sequence":"` + seq + `"}`
	}
	require.NotEmpty(t, tax.IBCPacketKey(packet("7")))
	send := flowEvent{Trigger: ibcRefundedSend, Detail: packet("7")}
	require.False(t, flowRefundOutside(nil))
	require.False(t, flowRefundOutside([]flowEvent{send, {Trigger: ibcRefundReconciled, Detail: packet("7")}}))
	require.True(t, flowRefundOutside([]flowEvent{send}))
	require.True(t, flowRefundOutside([]flowEvent{send, {Trigger: ibcRefundReconciled, Detail: packet("8")}}))
	require.True(t, flowRefundOutside([]flowEvent{send, {Detail: packet("7")}}), "another row of the packet is not its refund")
	require.True(t, flowRefundOutside([]flowEvent{{Trigger: ibcRefundedSend}, {Trigger: ibcRefundReconciled, Detail: "{}"}}), "a send without its packet")
}

// A span of more than one day is the same rows as its days one by one.
func TestFlowNewDaysSpanPostgres(t *testing.T) {
	s, _, prior, end := newDaysLedger(t)
	days, err := s.readFlowNewDays(apiMainnet, prior.AddDate(0, 0, -20), end.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Len(t, days.tax[evWallet], 4, "April 1 twice, April 15 and 16")
	require.Len(t, days.fees[evWallet], 4)
	half, err := s.readFlowNewDays(apiMainnet, prior.Add(6*time.Hour), prior.Add(18*time.Hour))
	require.NoError(t, err)
	require.Empty(t, half.tax)
	require.Len(t, half.fees[evWallet], 1)
}

// The block that ends a proposal names no depositor, and a burned deposit is
// booked to one all the same, so its depositor is active that day.
func TestFlowActiveAddressesBurnedDepositPostgres(t *testing.T) {
	s, _, prior, _ := newDaysLedger(t)
	require.NoError(t, s.db.Exec("DELETE FROM taxable_events WHERE tx_hash IN ('CC11', 'CC13')").Error)
	from, to := prior.Add(6*time.Hour), prior.Add(18*time.Hour)
	require.NoError(t, s.db.Exec("DELETE FROM tax_fee_grants").Error)
	require.NoError(t, s.db.Exec("DELETE FROM message_event_attributes WHERE message_event_id = 11").Error)
	got, err := s.flowActiveAddresses(apiMainnet, from, to)
	require.NoError(t, err)
	require.True(t, got[evWallet], "the depositor of the proposal that ended")
	require.NoError(t, s.db.Exec(`UPDATE taxable_events SET detail = '{"proposal_id":"78"}' WHERE category = 'gov_deposit'`).Error)
	got, err = s.flowActiveAddresses(apiMainnet, from, to)
	require.NoError(t, err)
	require.False(t, got[evWallet], "its proposal did not end")
}
