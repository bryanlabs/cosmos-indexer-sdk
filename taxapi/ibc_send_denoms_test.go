package taxapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/stretchr/testify/require"
)

const (
	sdUSDC  = "transfer/channel-536/uusdc"
	sdWSTE  = "transfer/08-wasm-1369/0x7f39c581f595b53c5cb19bd0b3f8da6c935e2ca0"
	sdOther = "ibc/0000000000000000000000000000000000000000000000000000000000000000"
)

func sdOut(id, msg uint, denom, amount string) tax.TaxableEvent {
	return tax.TaxableEvent{ID: id, MessageID: msg, Category: string(tax.CategoryIBCOut), Amount: amount, Denom: denom,
		FromAddr: rnWallet, ToAddr: rnSender, Timestamp: rnAt, TxHash: "SEND"}
}

// The chain's own debit decides: a stored trace becomes its voucher only when
// the sender was debited exactly that amount of exactly that voucher.
func TestIBCSendDenomRule(t *testing.T) {
	usdc, wste := rnVoucher(t, sdUSDC), rnVoucher(t, sdWSTE)
	refunded := sdOut(1, 1, sdUSDC, "5")
	refunded.Category, refunded.RewardTrigger = string(tax.CategoryProtocolDeposit), ibcRefundedSend
	deposit := sdOut(1, 1, sdUSDC, "5")
	deposit.Category = string(tax.CategoryProtocolDeposit)
	receipt := rnIn(1, sdUSDC, "5")
	noSender := sdOut(1, 1, sdUSDC, "5")
	noSender.FromAddr = ""

	for name, tc := range map[string]struct {
		event  tax.TaxableEvent
		debits map[string][]string
		want   string
	}{
		"debited voucher":           {sdOut(1, 1, sdUSDC, "5"), map[string][]string{rnWallet: {"5" + usdc}}, usdc},
		"IBC v2 client hop":         {sdOut(1, 1, sdWSTE, "5"), map[string][]string{rnWallet: {"5" + wste}}, wste},
		"among other debits":        {sdOut(1, 1, sdUSDC, "5"), map[string][]string{rnWallet: {"9uatom", "5" + usdc}}, usdc},
		"refunded send":             {refunded, map[string][]string{rnWallet: {"5" + usdc}}, usdc},
		"no evidence":               {sdOut(1, 1, sdUSDC, "5"), nil, sdUSDC},
		"another amount":            {sdOut(1, 1, sdUSDC, "5"), map[string][]string{rnWallet: {"15" + usdc, "6" + usdc}}, sdUSDC},
		"another voucher":           {sdOut(1, 1, sdUSDC, "5"), map[string][]string{rnWallet: {"5" + sdOther}}, sdUSDC},
		"another account's debit":   {sdOut(1, 1, sdUSDC, "5"), map[string][]string{rnOther: {"5" + usdc}}, sdUSDC},
		"already a voucher":         {sdOut(1, 1, usdc, "5"), map[string][]string{rnWallet: {"5" + usdc}}, usdc},
		"native coin":               {sdOut(1, 1, apiUatom, "5"), map[string][]string{rnWallet: {"5uatom"}}, apiUatom},
		"factory denom":             {sdOut(1, 1, "factory/cosmos1x/coin", "5"), map[string][]string{rnWallet: {"5factory/cosmos1x/coin"}}, "factory/cosmos1x/coin"},
		"other deposits":            {deposit, map[string][]string{rnWallet: {"5" + usdc}}, sdUSDC},
		"receipts are not sends":    {receipt, map[string][]string{rnWallet: {"5" + usdc}}, sdUSDC},
		"a row without a sender":    {noSender, map[string][]string{"": {"5" + usdc}}, sdUSDC},
		"message without a voucher": {sdOut(1, 0, sdUSDC, "5"), map[string][]string{rnWallet: {"5" + usdc}}, sdUSDC},
	} {
		t.Run(name, func(t *testing.T) {
			in := []tax.TaxableEvent{tc.event}
			got := applyIBCSendDenoms(in, map[uint]map[string][]string{tc.event.MessageID: tc.debits})
			require.Equal(t, tc.want, got[0].Denom)
			require.Equal(t, tc.event, in[0], "stored rows are never edited")
			tc.event.Denom = tc.want
			require.Equal(t, tc.event, got[0], "only the denom changes")
		})
	}
}

// One debit proves one row. Two rows for the same coin need two debits.
func TestIBCSendDenomDebitUsedOnce(t *testing.T) {
	usdc := rnVoucher(t, sdUSDC)
	rows := []tax.TaxableEvent{sdOut(1, 1, sdUSDC, "5"), sdOut(2, 1, sdUSDC, "5")}
	one := applyIBCSendDenoms(rows, map[uint]map[string][]string{1: {rnWallet: {"5" + usdc}}})
	require.Equal(t, []string{usdc, sdUSDC}, []string{one[0].Denom, one[1].Denom})
	two := applyIBCSendDenoms(rows, map[uint]map[string][]string{1: {rnWallet: {"5" + usdc, "5" + usdc}}})
	require.Equal(t, []string{usdc, usdc}, []string{two[0].Denom, two[1].Denom})
}

// Through the real read path: a voucher received as ibc/HASH and sent on under
// its stored trace takes the lot it was received in, so no lot stays open and
// the export names one asset. A send the chain did not debit stays as stored.
func TestIBCSendReadPathPostgres(t *testing.T) {
	s := refundCachePGFixture(t)
	usdc := rnVoucher(t, sdUSDC)
	for _, sql := range []string{
		"INSERT INTO pg_temp.message_event_types VALUES (1,'recv_packet'),(2,'coin_received'),(3,'coin_spent')",
		"INSERT INTO pg_temp.message_event_attribute_keys VALUES (1,'spender'),(2,'amount')",
	} {
		require.NoError(t, s.db.Exec(sql).Error, sql)
	}
	jan2 := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	rnPGRow(t, s, 1, string(tax.CategoryIBCIn), "5000000", usdc, rnSender, apiWallet, jan2)
	rnPGRow(t, s, 2, string(tax.CategoryIBCOut), "3000000", sdUSDC, apiWallet, rnSender, jan2.Add(time.Hour))
	rnPGRow(t, s, 3, string(tax.CategoryIBCOut), "2000000", sdUSDC, apiWallet, rnSender, jan2.Add(2*time.Hour))
	rnPGRow(t, s, 4, string(tax.CategoryIBCOut), "7", sdUSDC, apiWallet, rnSender, jan2.Add(3*time.Hour))
	spent := func(event, msg uint, attrs ...[2]any) {
		require.NoError(t, s.db.Exec("INSERT INTO pg_temp.message_events (id, message_id, message_event_type_id, index) VALUES (?, ?, 3, 0)", event, msg).Error)
		for i, a := range attrs {
			require.NoError(t, s.db.Exec("INSERT INTO pg_temp.message_event_attributes VALUES (?, ?, ?, ?)", event, a[0], i, a[1]).Error)
		}
	}
	// The bank module's order, merged with another account's debit.
	spent(20, 2, [2]any{1, "cosmos1relayer"}, [2]any{2, "1uatom"}, [2]any{1, apiWallet}, [2]any{2, "9uatom,3000000" + usdc})
	// A contract's re-emitted event: attributes sorted, the amount first.
	spent(30, 3, [2]any{2, "2000000" + usdc}, [2]any{1, apiWallet})
	// The debit was another account's.
	spent(40, 4, [2]any{1, "cosmos1relayer"}, [2]any{2, "7" + usdc})

	rows, err := s.loadWalletRows(apiMainnet, apiWallet, jan2.AddDate(0, 0, -1), jan2.AddDate(0, 0, 1), nil)
	require.NoError(t, err)
	denoms := map[uint]string{}
	for _, e := range rows.Events {
		denoms[e.ID] = e.Denom
	}
	require.Equal(t, map[uint]string{1: usdc, 2: usdc, 3: usdc, 4: sdUSDC}, denoms)

	stored := ""
	require.NoError(t, s.db.Raw("SELECT denom FROM pg_temp.taxable_events WHERE id = 2").Scan(&stored).Error)
	require.Equal(t, sdUSDC, stored, "the stored row is untouched")

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/positions?address="+apiWallet+"&chain=mainnet&start=2025-01-01&end=2027-01-01", nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.NotContains(t, rr.Body.String(), usdc, "both sends took the lot, nothing stays open")
}
