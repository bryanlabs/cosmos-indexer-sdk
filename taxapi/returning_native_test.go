package taxapi

import (
	"bytes"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

const (
	rnWallet  = "cosmos1returnwallet"
	rnOther   = "cosmos1returnother"
	rnForward = "cosmos1pfmintermediate"
	rnSender  = "osmo1sender"
)

var rnAt = time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)

func rnIn(msg uint, denom, amount string) tax.TaxableEvent {
	return tax.TaxableEvent{ID: msg, MessageID: msg, Category: string(tax.CategoryIBCIn), Amount: amount, Denom: denom,
		FromAddr: rnSender, ToAddr: rnWallet, Timestamp: rnAt, TxHash: fmt.Sprintf("RN%d", msg)}
}

func rnEvidence(source string, credits ...[2]string) *ibcReturnEvidence {
	ev := &ibcReturnEvidence{credits: map[string][]string{}}
	if source != "" {
		ev.sources = []string{source}
	}
	for _, c := range credits {
		ev.credit(c[0], c[1])
	}
	return ev
}

// The rule reads the denom trace against the packet's own source and the
// coin the chain credited, never the symbol.
func TestReturningNativeTraceRule(t *testing.T) {
	cases := []struct {
		name  string
		row   tax.TaxableEvent
		ev    *ibcReturnEvidence
		want  returningNativeAction
		denom string
	}{
		{"returning native: hop is the packet source, wallet credited uatom",
			rnIn(1, "transfer/channel-0/uatom", "5000000"), rnEvidence("transfer/channel-0", [2]string{rnWallet, "5000000uatom"}), returningNative, apiUatom},
		{"returning native in a list of coins",
			rnIn(1, "transfer/channel-1/uatom", "7"), rnEvidence("transfer/channel-1", [2]string{rnWallet, "3ibc/ABC,7uatom"}), returningNative, apiUatom},
		{"multi-hop return unwound by the intermediate chain arrives as one hop",
			rnIn(1, "transfer/channel-141/uatom", "9"), rnEvidence("transfer/channel-141", [2]string{rnWallet, "9uatom"}), returningNative, apiUatom},
		{"genuine foreign lookalike: the hop is not the packet source, the chain minted a voucher",
			rnIn(1, "transfer/channel-0/uatom", "5000000"), rnEvidence("transfer/channel-207", [2]string{rnWallet, "5000000ibc/LOOKALIKE"}), returningKeep, "transfer/channel-0/uatom"},
		{"foreign lookalike even when a native credit of the amount is in the message",
			rnIn(1, "transfer/channel-0/uatom", "5"), rnEvidence("transfer/channel-207", [2]string{rnWallet, "5uatom"}), returningKeep, "transfer/channel-0/uatom"},
		{"multi-hop trace that does not unwind to native is a voucher of a voucher",
			rnIn(1, "transfer/channel-0/transfer/channel-141/uatom", "5"), rnEvidence("transfer/channel-0", [2]string{rnWallet, "5uatom"}), returningKeep, "transfer/channel-0/transfer/channel-141/uatom"},
		{"another chain's token routed back through the Hub stays its voucher",
			rnIn(1, "transfer/channel-569/transfer/channel-141/uosmo", "5"), rnEvidence("transfer/channel-569", [2]string{rnWallet, "5ibc/OSMOVOUCHER"}), returningKeep, "transfer/channel-569/transfer/channel-141/uosmo"},
		{"another chain's uatom routed back through the Hub stays its voucher",
			rnIn(1, "transfer/channel-569/transfer/channel-207/uatom", "5"), rnEvidence("transfer/channel-569", [2]string{rnWallet, "5uatom"}), returningKeep, "transfer/channel-569/transfer/channel-207/uatom"},
		{"one hop over another chain's token is not native",
			rnIn(1, "transfer/channel-141/uosmo", "5"), rnEvidence("transfer/channel-141", [2]string{rnWallet, "5uosmo"}), returningKeep, "transfer/channel-141/uosmo"},
		{"packet forward: the chain credited an intermediate account, not the wallet",
			rnIn(1, "transfer/channel-1/uatom", "5"), rnEvidence("transfer/channel-1", [2]string{rnForward, "5uatom"}), returningDrop, ""},
		{"error acknowledgement: bank events retained, nothing credited",
			rnIn(1, "transfer/channel-0/uatom", "5"), &ibcReturnEvidence{sources: []string{"transfer/channel-0"}, credits: map[string][]string{}, bank: true}, returningDrop, ""},
		{"credit of the amount in another denom is a contradiction, kept for review",
			rnIn(1, "transfer/channel-0/uatom", "5"), rnEvidence("transfer/channel-0", [2]string{rnWallet, "5ibc/OTHER"}), returningKeep, "transfer/channel-0/uatom"},
		{"a credit of a longer amount is not this amount",
			rnIn(1, "transfer/channel-0/uatom", "5"), rnEvidence("transfer/channel-0", [2]string{rnWallet, "55uatom"}), returningDrop, ""},
		{"no retained events proves nothing",
			rnIn(1, "transfer/channel-0/uatom", "5"), nil, returningKeep, "transfer/channel-0/uatom"},
		{"no recv_packet event proves nothing",
			rnIn(1, "transfer/channel-0/uatom", "5"), rnEvidence("", [2]string{rnWallet, "5uatom"}), returningKeep, "transfer/channel-0/uatom"},
		{"two recv_packet sources are ambiguous",
			rnIn(1, "transfer/channel-0/uatom", "5"), &ibcReturnEvidence{sources: []string{"transfer/channel-0", "transfer/channel-0"}, credits: map[string][]string{rnWallet: {"5uatom"}}, bank: true}, returningKeep, "transfer/channel-0/uatom"},
		{"an outbound row with a trace is not a receive",
			tax.TaxableEvent{MessageID: 1, Category: string(tax.CategoryIBCOut), Amount: "5", Denom: "transfer/channel-0/uatom", FromAddr: rnWallet, ToAddr: rnSender},
			rnEvidence("transfer/channel-0", [2]string{rnWallet, "5uatom"}), returningKeep, "transfer/channel-0/uatom"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := returningNativeDecision(c.row, c.ev, apiUatom, map[string]int{})
			require.Equal(t, c.want, got)
			out := applyReturningNative([]tax.TaxableEvent{c.row}, map[uint]*ibcReturnEvidence{c.row.MessageID: c.ev}, apiUatom)
			if c.denom == "" {
				require.Empty(t, out)
				return
			}
			require.Len(t, out, 1)
			require.Equal(t, c.denom, out[0].Denom)
			want := c.row
			want.Denom = c.denom
			require.Equal(t, want, out[0], "only the denom changes")
		})
	}
}

// Two rows of one message cannot both take a single credit.
func TestReturningNativeCreditsAreTakenOnce(t *testing.T) {
	a, b := rnIn(1, "transfer/channel-0/uatom", "5"), rnIn(1, "transfer/channel-0/uatom", "5")
	b.ID, b.SubIndex = 2, 1
	ev := rnEvidence("transfer/channel-0", [2]string{rnWallet, "5uatom"})
	out := applyReturningNative([]tax.TaxableEvent{a, b}, map[uint]*ibcReturnEvidence{1: ev}, apiUatom)
	require.Len(t, out, 2)
	require.Equal(t, apiUatom, out[0].Denom)
	require.Equal(t, "transfer/channel-0/uatom", out[1].Denom)
}

func rnServer() *Server {
	o := NewOracle("http://127.0.0.1:1", "")
	o.denoms[apiMainnet] = map[string]DenomMeta{apiUatom: {Symbol: apiSymbolATOM, Decimals: 6, Verified: true, CoingeckoID: "cosmos"}}
	o.at[apiMainnet] = nowUTC()
	for day := 0; day < 400; day++ {
		key := rnAt.AddDate(0, 0, day-200).Format(apiDateLayout)
		o.prices[apiMainnet+"|"+apiUatom+"|"+key] = priceCacheEntry{usd: 8, found: true, cached: nowUTC()}
	}
	return NewServer(nil, o, DefaultNativeAsset)
}

func rnRows(s *Server, addr string, events []tax.TaxableEvent) []Row {
	rows := s.priceWalletRows(apiMainnet, addr, walletRows{Events: events})
	for i := range rows {
		rows[i].wallet = addr
	}
	return rows
}

// A returning ATOM receipt is ATOM: priced as ATOM, no identity review, so
// the asset review has nothing pending and no 409. A genuine lookalike with
// the same stored denom, whose hop is not the packet source, still holds.
func TestReturningNativeGate(t *testing.T) {
	s := rnServer()
	stored := rnIn(1, "transfer/channel-0/uatom", "5000000")
	ev := map[uint]*ibcReturnEvidence{1: rnEvidence("transfer/channel-0", [2]string{rnWallet, "5000000uatom"})}

	before := rnRows(s, rnWallet, []tax.TaxableEvent{stored})
	require.NotNil(t, before[0].AssetIdentity, "the stored in-transit denom is flagged without the rule")
	pending, _ := assetReviewBody(before, readinessForRows(before), nil, nil)
	require.Equal(t, 1, pending)

	after := rnRows(s, rnWallet, applyReturningNative([]tax.TaxableEvent{stored}, ev, apiUatom))
	require.Len(t, after, 1)
	r := after[0]
	require.Nil(t, r.AssetIdentity)
	require.Equal(t, apiUatom, r.Denom)
	require.Equal(t, apiSymbolATOM, r.Symbol)
	require.False(t, r.PriceMissing)
	require.Equal(t, "5", r.Amount.String())
	require.Equal(t, "40", r.ValueUSD.String())
	pending, _ = assetReviewBody(after, readinessForRows(after), nil, nil)
	require.Zero(t, pending)
	require.True(t, readinessForRows(after).ExportReady)
	var csv bytes.Buffer
	require.NoError(t, WriteCSV(&csv, apiKoinly, after))

	lookalike := map[uint]*ibcReturnEvidence{1: rnEvidence("transfer/channel-207", [2]string{rnWallet, "5000000ibc/LOOKALIKE"})}
	held := rnRows(s, rnWallet, applyReturningNative([]tax.TaxableEvent{stored}, lookalike, apiUatom))
	require.NotNil(t, held[0].AssetIdentity)
	require.True(t, held[0].PriceMissing)
	pending, _ = assetReviewBody(held, readinessForRows(held), nil, nil)
	require.Equal(t, 1, pending)
	var blocked bytes.Buffer
	var required assetReviewRequired
	require.ErrorAs(t, WriteCSV(&blocked, apiKoinly, held), &required)
}

// The returned coins join the wallet's ATOM lots: the send out disposes of
// the earlier lot, the return opens a new ATOM lot on its day, and a later
// own transfer to another wallet of the set pairs and carries that lot.
func TestReturningNativeLotsAndOwnTransfer(t *testing.T) {
	s := rnServer()
	reward := tax.TaxableEvent{ID: 10, MessageID: 10, Category: apiReward, Amount: "5000000", Denom: apiUatom, ToAddr: rnWallet, Timestamp: rnAt.AddDate(0, 0, -30), TxHash: "RNREWARD", RewardTrigger: "claim"}
	send := tax.TaxableEvent{ID: 11, MessageID: 11, Category: string(tax.CategoryIBCOut), Amount: "5000000", Denom: apiUatom, FromAddr: rnWallet, ToAddr: rnSender, Timestamp: rnAt.AddDate(0, 0, -10), TxHash: "RNSEND"}
	back := rnIn(12, "transfer/channel-0/uatom", "5000000")
	move := tax.TaxableEvent{ID: 13, MessageID: 13, Category: apiTransfer, Amount: "5000000", Denom: apiUatom, FromAddr: rnWallet, ToAddr: rnOther, Timestamp: rnAt.AddDate(0, 0, 5), TxHash: "RNMOVE"}
	spend := tax.TaxableEvent{ID: 14, MessageID: 14, Category: apiTransfer, Amount: "5000000", Denom: apiUatom, FromAddr: rnOther, ToAddr: "cosmos1merchant", Timestamp: rnAt.AddDate(0, 0, 9), TxHash: "RNSPEND"}
	ev := map[uint]*ibcReturnEvidence{12: rnEvidence("transfer/channel-0", [2]string{rnWallet, "5000000uatom"})}

	walletEvents := applyReturningNative([]tax.TaxableEvent{reward, send, back, move}, ev, apiUatom)
	rows := append(rnRows(s, rnWallet, walletEvents), rnRows(s, rnOther, []tax.TaxableEvent{move, spend})...)
	rows = positioned(rows, "RNMOVE")
	marked := MarkOwnTransfers(rows, []string{rnWallet, rnOther})
	paired := 0
	for _, r := range marked {
		if r.TxHash == "RNMOVE" {
			require.True(t, r.OwnTransfer, "%+v", r)
			paired++
		}
	}
	require.Equal(t, 2, paired, "both legs of the own transfer pair")

	a := form8949ForWallet(marked, rnWallet, true)
	require.Len(t, a, 1, "the IBC send disposes of the reward lot: %+v", a)
	require.Equal(t, rnAt.AddDate(0, 0, -30).Format("01/02/2006"), a[0].DateAcquired)
	require.Contains(t, a[0].Description, "ATOM")
	b := form8949ForWallet(marked, rnOther, true)
	require.Len(t, b, 1, "%+v", b)
	require.Equal(t, rnAt.Format("01/02/2006"), b[0].DateAcquired, "the spend draws on the returned lot the own transfer carried")
	require.Contains(t, b[0].Description, "5 ATOM")
	require.Equal(t, "40", b[0].Proceeds.String())

	// Without the rule the return is a flagged voucher, not in the ATOM queue.
	flagged := append(rnRows(s, rnWallet, []tax.TaxableEvent{reward, send, back, move}), rnRows(s, rnOther, []tax.TaxableEvent{move, spend})...)
	for _, r := range flagged {
		if r.TxHash == back.TxHash {
			require.NotNil(t, r.AssetIdentity)
		}
	}
}

// rnHistory is a random wallet history over every category and denom shape
// the ledger stores, without a single-hop trace of the native denom on an
// ibc_in row.
func rnHistory(seed int64) []tax.TaxableEvent {
	rng := rand.New(rand.NewSource(seed))
	denoms := []string{apiUatom, "ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2", "ibc/LOOKALIKEHASH",
		"transfer/channel-0/transfer/channel-141/uatom", "transfer/channel-141/uosmo", "transfer/channel-0/factory/neutron1x/Nether",
		"factory/cosmos1issuer/uatom", "uosmo", "transfer/channel-569/transfer/channel-207/uatom", "08-wasm-1369/transfer/channel-0/uatom/extra"}
	cats := []string{apiReward, apiTransfer, string(tax.CategoryIBCIn), string(tax.CategoryIBCOut), apiSwap, "protocol_withdrawal", "protocol_deposit"}
	var out []tax.TaxableEvent
	at := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 60; i++ {
		at = at.Add(time.Duration(1+rng.Intn(72)) * time.Hour)
		cat := cats[rng.Intn(len(cats))]
		denom := denoms[rng.Intn(len(denoms))]
		e := tax.TaxableEvent{ID: uint(i + 1), MessageID: uint(i + 1), Category: cat, Amount: fmt.Sprint(1 + rng.Intn(9_000_000)), Denom: denom, Timestamp: at, TxHash: fmt.Sprintf("G%d-%d", seed, i)}
		if cat == string(tax.CategoryIBCOut) || (cat == apiTransfer && rng.Intn(2) == 0) || cat == "protocol_deposit" {
			e.FromAddr, e.ToAddr = rnWallet, "cosmos1counterparty"
		} else {
			e.FromAddr, e.ToAddr = "cosmos1counterparty", rnWallet
		}
		// ibc_out keeps any trace it was stored with, including one hop over
		// the native denom: only receives are read by the rule.
		if cat == string(tax.CategoryIBCOut) && rng.Intn(4) == 0 {
			e.Denom = "transfer/channel-0/uatom"
		}
		out = append(out, e)
	}
	return out
}

func rnRender(t *testing.T, s *Server, events []tax.TaxableEvent) []byte {
	t.Helper()
	rows := rnRows(s, rnWallet, events)
	var all bytes.Buffer
	for _, r := range rows {
		all.WriteString(renderEverything(t, r))
	}
	require.NoError(t, Write8949CSV(&all, form8949ForWallet(rows, rnWallet, false)))
	fmt.Fprintf(&all, "%+v\n", BuildPositions(rows, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), func(string) (decimal.Decimal, bool) { return decimal.Zero, false }))
	return all.Bytes()
}

// A wallet with no returning receipt reads and renders byte for byte as
// before, whatever evidence its messages carry; adding one returning receipt
// changes only that receipt's rendering and the ATOM lots it opens.
func TestReturningNativeGoldenUnchangedWithoutReceipts(t *testing.T) {
	s := rnServer()
	for seed := int64(1); seed <= 12; seed++ {
		events := rnHistory(seed)
		// Evidence that would make any one-hop row native is present for every
		// message: the rule must still leave each of these rows alone.
		ev := map[uint]*ibcReturnEvidence{}
		for _, e := range events {
			ev[e.MessageID] = rnEvidence("transfer/channel-0", [2]string{rnWallet, e.Amount + apiUatom})
		}
		stored := append([]tax.TaxableEvent(nil), events...)
		read := applyReturningNative(events, ev, apiUatom)
		require.True(t, reflect.DeepEqual(stored, read), "seed %d: rows changed", seed)
		require.Equal(t, rnRender(t, s, stored), rnRender(t, s, read), "seed %d", seed)

		withReturn := append(append([]tax.TaxableEvent(nil), events...), rnIn(1000, "transfer/channel-0/uatom", "3000000"))
		ev[1000] = rnEvidence("transfer/channel-0", [2]string{rnWallet, "3000000uatom"})
		changed := applyReturningNative(withReturn, ev, apiUatom)
		require.Len(t, changed, len(withReturn))
		for i := range changed {
			if changed[i].MessageID == 1000 {
				require.Equal(t, apiUatom, changed[i].Denom)
				continue
			}
			require.Equal(t, withReturn[i], changed[i])
		}
	}
}
