package taxapi

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/stretchr/testify/require"
)

// rnPGEvents stores a message's recv_packet (arriving on the Hub's
// transfer/channel-141) and coin_received events the way
// the indexer does: one row per event, attributes in index order, and a
// legacy coin_received that merged several receivers into one event.
func rnPGEvents(t *testing.T, s *Server, msg uint, srcPort, srcChannel string, credits ...[2]string) {
	t.Helper()
	base := msg * 10
	exec := func(sql string, args ...any) {
		require.NoError(t, s.db.Exec(sql, args...).Error, sql)
	}
	exec("INSERT INTO pg_temp.message_events (id, message_id, message_event_type_id, index) VALUES (?, ?, 1, 0), (?, ?, 2, 1)", base, msg, base+1, msg)
	exec("INSERT INTO pg_temp.message_event_attributes VALUES (?, 1, 0, 'payload'), (?, 2, 1, ?), (?, 3, 2, ?), (?, 4, 3, 'transfer'), (?, 8, 4, 'channel-141')", base, base, srcPort, base, srcChannel, base, base)
	for i, c := range credits {
		exec("INSERT INTO pg_temp.message_event_attributes VALUES (?, 5, ?, ?), (?, 6, ?, ?)", base+1, 2*i, c[0], base+1, 2*i+1, c[1])
	}
}

func rnPGRow(t *testing.T, s *Server, id uint, category, amount, denom, from, to string, at time.Time) {
	t.Helper()
	e := tax.TaxableEvent{ID: id, MessageID: id, Category: category, FromAddr: from, ToAddr: to, Amount: amount, Denom: denom, Timestamp: at, TxHash: fmt.Sprintf("RNPG%d", id)}
	require.NoError(t, s.db.Omit("Message").Create(&e).Error)
}

// Through the real read path: a native ATOM coming home under its in-transit
// denom is ATOM in the asset review, Form 8949 and the export, with lots in
// the ATOM queue; a packet-forward hop that never credited the wallet is not
// a receipt, nor is a failed receive; another chain's uatom stored plain reads
// as its voucher; a lookalike stored with the same denom shape still answers
// 409.
func TestIBCReceiptReadPathPostgres(t *testing.T) {
	s := refundCachePGFixture(t)
	for _, sql := range []string{
		"INSERT INTO pg_temp.message_event_types VALUES (1,'recv_packet'),(2,'coin_received')",
		"INSERT INTO pg_temp.message_event_attribute_keys VALUES (1,'packet_data'),(2,'packet_src_port'),(3,'packet_src_channel'),(4,'packet_dst_port'),(5,'receiver'),(6,'amount'),(8,'packet_dst_channel')",
		"INSERT INTO pg_temp.txes VALUES (5,3,'forward',0,''),(6,3,'lookalike',0,'')",
		"INSERT INTO pg_temp.messages(id,tx_id,opaque) VALUES (5,5,false),(6,6,false)",
	} {
		require.NoError(t, s.db.Exec(sql).Error, sql)
	}
	dec30 := time.Date(2025, 12, 30, 12, 0, 0, 0, time.UTC)
	jan2 := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	rnPGRow(t, s, 1, apiReward, "100000000", apiUatom, "", apiWallet, dec30)
	rnPGRow(t, s, 2, string(tax.CategoryIBCOut), "100000000", apiUatom, apiWallet, rnSender, dec30.Add(24*time.Hour))
	// The return: the hop is the packet's source and the chain paid the
	// wallet exactly that much uatom, after paying a relayer in the same
	// merged coin_received event.
	rnPGRow(t, s, 3, string(tax.CategoryIBCIn), "100000000", "transfer/channel-0/uatom", rnSender, apiWallet, jan2)
	rnPGEvents(t, s, 3, "transfer", "channel-0", [2]string{"cosmos1relayer", "1uatom"}, [2]string{apiWallet, "100000000uatom"})
	rnPGRow(t, s, 4, apiTransfer, "100000000", apiUatom, apiWallet, "merchant", jan2.Add(24*time.Hour))
	// A packet-forward hop: the chain credited an intermediate account and
	// sent the coins on. The wallet never held them.
	rnPGRow(t, s, 5, string(tax.CategoryIBCIn), "40000000", "transfer/channel-1/uatom", rnSender, apiWallet, jan2)
	rnPGEvents(t, s, 5, "transfer", "channel-1", [2]string{rnForward, "40000000uatom"})
	// A lookalike: the same stored shape, but the hop is not the packet's
	// source, so the chain minted a voucher.
	rnPGRow(t, s, 6, string(tax.CategoryIBCIn), "100000000", "transfer/channel-0/uatom", rnSender, testOtherWallet, jan2)
	rnPGEvents(t, s, 6, "transfer", "channel-207", [2]string{testOtherWallet, "100000000ibc/LOOKALIKE"})

	// A failed receive: the chain wrote an error acknowledgement, reverted
	// the credit and kept only the error events.
	rnPGRow(t, s, 7, string(tax.CategoryIBCIn), "30000000", "transfer/channel-0/uatom", rnSender, apiWallet, jan2)
	for _, sql := range []string{
		"INSERT INTO pg_temp.txes VALUES (7,3,'failed',0,'')",
		"INSERT INTO pg_temp.messages(id,tx_id,opaque) VALUES (7,7,false)",
		"INSERT INTO pg_temp.message_event_types VALUES (3,'ibccallbackerror-fungible_token_packet')",
		"INSERT INTO pg_temp.message_event_attribute_keys VALUES (7,'success')",
		"INSERT INTO pg_temp.message_events (id, message_id, message_event_type_id, index) VALUES (70, 7, 1, 0), (71, 7, 3, 1)",
		"INSERT INTO pg_temp.message_event_attributes VALUES (70, 2, 0, 'transfer'), (70, 3, 1, 'channel-0'), (70, 4, 2, 'transfer'), (70, 8, 3, 'channel-141'), (71, 5, 0, 'wallet'), (71, 6, 1, '30000000'), (71, 7, 2, 'false')",
	} {
		require.NoError(t, s.db.Exec(sql).Error, sql)
	}

	// Another chain's uatom stored plain: the chain credited its voucher.
	foreignATOM := rnVoucher(t, "transfer/channel-141/uatom")
	require.NoError(t, s.db.Exec("INSERT INTO pg_temp.txes VALUES (8,3,'foreign',0,'')").Error)
	require.NoError(t, s.db.Exec("INSERT INTO pg_temp.messages(id,tx_id,opaque) VALUES (8,8,false)").Error)
	rnPGRow(t, s, 8, string(tax.CategoryIBCIn), "5000000", apiUatom, rnSender, rnOther, jan2)
	rnPGEvents(t, s, 8, "transfer", "channel-0", [2]string{rnOther, "5000000" + foreignATOM})

	// A failed receive before ibc-go kept error events: only the error
	// acknowledgement says the chain credited nothing.
	rnPGRow(t, s, 9, string(tax.CategoryIBCIn), "20000000", "transfer/channel-0/uatom", rnSender, apiWallet, jan2)
	for _, sql := range []string{
		"INSERT INTO pg_temp.txes VALUES (9,3,'errorack',0,'')",
		"INSERT INTO pg_temp.messages(id,tx_id,opaque) VALUES (9,9,false)",
		"INSERT INTO pg_temp.message_event_types VALUES (4,'write_acknowledgement')",
		"INSERT INTO pg_temp.message_event_attribute_keys VALUES (9,'packet_ack_hex')",
		"INSERT INTO pg_temp.message_events (id, message_id, message_event_type_id, index) VALUES (90, 9, 1, 0), (91, 9, 4, 1)",
		"INSERT INTO pg_temp.message_event_attributes VALUES (90, 2, 0, 'transfer'), (90, 3, 1, 'channel-0'), (90, 4, 2, 'transfer'), (90, 8, 3, 'channel-141'), (91, 9, 0, ?)",
	} {
		if strings.Contains(sql, "?") {
			require.NoError(t, s.db.Exec(sql, hex.EncodeToString([]byte(`{"error":"ABCI code: 1: error handling packet: see events for details"}`))).Error, sql)
			continue
		}
		require.NoError(t, s.db.Exec(sql).Error, sql)
	}

	get := func(path, addr string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path+"?address="+addr+"&chain=mainnet&start=2025-01-01&end=2027-01-01", nil))
		return rr
	}
	review := get("/asset-review", apiWallet)
	require.Equal(t, http.StatusOK, review.Code, review.Body.String())
	require.NotContains(t, review.Body.String(), "transfer/channel-")
	form := get("/8949", apiWallet)
	require.Equal(t, http.StatusOK, form.Code, form.Body.String())
	lines := strings.Split(strings.TrimSpace(form.Body.String()), "\n")
	require.Len(t, lines, 3, "the send and the spend: %v", lines)
	require.Contains(t, lines[1], "100 ATOM")
	require.Contains(t, lines[1], "12/30/2025", "the IBC send disposes of the reward lot")
	require.Contains(t, lines[2], "100 ATOM")
	require.Contains(t, lines[2], "01/02/2026", "the spend draws on the returned lot")
	events := get("/events", apiWallet)
	require.Equal(t, http.StatusOK, events.Code, events.Body.String())
	require.NotContains(t, events.Body.String(), "40000000", "the forwarded hop is no receipt")
	require.NotContains(t, events.Body.String(), "RNPG7", "the failed receive is no receipt")
	require.NotContains(t, events.Body.String(), "RNPG9", "the error-acknowledged receive is no receipt")
	require.NotContains(t, events.Body.String(), "transfer/channel-")

	held := get("/asset-review", testOtherWallet)
	require.Equal(t, http.StatusConflict, held.Code, held.Body.String())
	require.Contains(t, held.Body.String(), "transfer/channel-0/uatom")
	blocked := get("/8949", testOtherWallet)
	require.Equal(t, http.StatusConflict, blocked.Code, blocked.Body.String())
	other := get("/events", rnOther)
	require.Equal(t, http.StatusOK, other.Code, other.Body.String())
	require.Contains(t, other.Body.String(), foreignATOM, "the foreign coin reads as the voucher the chain credited")
	require.NotContains(t, other.Body.String(), `"denom":"uatom"`)
}
