package taxapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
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

	// rnOSMO is OSMO on the Hub, the voucher of transfer/channel-141/uosmo.
	rnOSMO = "ibc/14F9BC3E44B8A9C1BE1FB08980FAB87034C9905EF17CF2F5008FC085218811CC"
)

var rnAt = time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)

func rnIn(msg uint, denom, amount string) tax.TaxableEvent {
	return tax.TaxableEvent{ID: msg, MessageID: msg, Category: string(tax.CategoryIBCIn), Amount: amount, Denom: denom,
		FromAddr: rnSender, ToAddr: rnWallet, Timestamp: rnAt, TxHash: fmt.Sprintf("RN%d", msg)}
}

// rnEvidence is one recv_packet from source over the Hub's dest, plus the
// given credits. An empty source leaves the packet out.
func rnEvidence(source, dest string, credits ...[2]string) *ibcReceiptEvidence {
	ev := &ibcReceiptEvidence{credits: map[string][]string{}}
	if source != "" {
		var p ibcPacketEnds
		p.srcPort, p.srcChannel, _ = strings.Cut(source, "/")
		p.dstPort, p.dstChannel, _ = strings.Cut(dest, "/")
		ev.packets = []ibcPacketEnds{p}
	}
	for _, c := range credits {
		ev.credit(c[0], c[1])
	}
	return ev
}

// rnVoucher is the Hub voucher of path, as ICS-20 names it.
func rnVoucher(t *testing.T, path string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(path))
	return "ibc/" + strings.ToUpper(hex.EncodeToString(sum[:]))
}

// The rule reads the denom trace against the packet's own ports and channels
// and the coin the chain credited the receiver, never the symbol.
func TestIBCReceiptDenomRule(t *testing.T) {
	require.Equal(t, []string{rnOSMO}, tax.IBCReceiveDenoms("uosmo", "transfer", "channel-0", "transfer", "channel-141"), "ICS-20 names OSMO on the Hub")
	require.Equal(t, rnOSMO, rnVoucher(t, "transfer/channel-141/uosmo"))
	foreignATOM := rnVoucher(t, "transfer/channel-207/uatom")
	wasm := "transfer/08-wasm-1369/0xc02aaa39b223fe8d0a0e5c4f27ead9083c756cc2"
	cases := []struct {
		name  string
		row   tax.TaxableEvent
		ev    *ibcReceiptEvidence
		want  ibcReceiptAction
		denom string
	}{
		{"returning native: hop is the packet source, wallet credited uatom",
			rnIn(1, "transfer/channel-0/uatom", "5000000"), rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "5000000uatom"}), receiptRewrite, apiUatom},
		{"returning native in a list of coins",
			rnIn(1, "transfer/channel-1/uatom", "7"), rnEvidence("transfer/channel-1", "transfer/channel-2", [2]string{rnWallet, "3ibc/ABC,7uatom"}), receiptRewrite, apiUatom},
		{"multi-hop return unwound by the intermediate chain arrives as one hop",
			rnIn(1, "transfer/channel-141/uatom", "9"), rnEvidence("transfer/channel-141", "transfer/channel-0", [2]string{rnWallet, "9uatom"}), receiptRewrite, apiUatom},
		{"returning Hub factory token is the native factory denom",
			rnIn(1, "transfer/channel-0/factory/cosmos1issuer/coin", "4"), rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "4factory/cosmos1issuer/coin"}), receiptRewrite, "factory/cosmos1issuer/coin"},
		{"another chain's uatom stored plain takes the voucher the chain credited, never ATOM",
			rnIn(1, apiUatom, "5"), rnEvidence("transfer/channel-0", "transfer/channel-207", [2]string{rnWallet, "5" + foreignATOM}), receiptRewrite, foreignATOM},
		{"another chain's token stored by its sender-side denom is its Hub voucher",
			rnIn(1, "uosmo", "5"), rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "5" + rnOSMO}), receiptRewrite, rnOSMO},
		{"a Hub voucher coming back unwinds one hop to that voucher",
			rnIn(1, "transfer/channel-569/transfer/channel-141/uosmo", "5"), rnEvidence("transfer/channel-569", "transfer/channel-2", [2]string{rnWallet, "5" + rnOSMO}), receiptRewrite, rnOSMO},
		{"another chain's uatom routed back through the Hub is its voucher, not ATOM",
			rnIn(1, "transfer/channel-569/transfer/channel-207/uatom", "5"), rnEvidence("transfer/channel-569", "transfer/channel-2", [2]string{rnWallet, "5" + foreignATOM}), receiptRewrite, foreignATOM},
		{"a v2 client hop: the credit picks the voucher reading",
			rnIn(1, "transfer/channel-0/"+wasm, "6"), rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "6" + rnVoucher(t, wasm)}), receiptRewrite, rnVoucher(t, wasm)},
		{"an IBC v2 packet reads its ends as transfer/<client>",
			rnIn(1, "uosmo", "5"), &ibcReceiptEvidence{packets: []ibcPacketEnds{{srcClient: "08-wasm-1369", dstClient: "07-tendermint-1"}}, credits: map[string][]string{rnWallet: {"5" + rnVoucher(t, "transfer/07-tendermint-1/uosmo")}}, bank: true}, receiptRewrite, rnVoucher(t, "transfer/07-tendermint-1/uosmo")},
		{"an IBC v2 plain uatom credited a voucher is never ATOM",
			rnIn(1, apiUatom, "5"), &ibcReceiptEvidence{packets: []ibcPacketEnds{{srcClient: "08-wasm-1369", dstClient: "07-tendermint-1"}}, credits: map[string][]string{rnWallet: {"5" + rnVoucher(t, "transfer/07-tendermint-1/uatom")}}, bank: true}, receiptRewrite, rnVoucher(t, "transfer/07-tendermint-1/uatom")},
		{"a v2 packet with one client proves nothing",
			rnIn(1, "uosmo", "5"), &ibcReceiptEvidence{packets: []ibcPacketEnds{{srcClient: "08-wasm-1369"}}, credits: map[string][]string{rnWallet: {"5ibc/X"}}, bank: true}, receiptKeep, "uosmo"},
		{"genuine foreign lookalike credited a voucher that is not its trace stays flagged",
			rnIn(1, "transfer/channel-0/uatom", "5000000"), rnEvidence("transfer/channel-207", "transfer/channel-1", [2]string{rnWallet, "5000000ibc/LOOKALIKE"}), receiptKeep, "transfer/channel-0/uatom"},
		{"a native credit cannot make a lookalike native: the trace says voucher",
			rnIn(1, "transfer/channel-0/uatom", "5"), rnEvidence("transfer/channel-207", "transfer/channel-1", [2]string{rnWallet, "5uatom"}), receiptKeep, "transfer/channel-0/uatom"},
		{"row already in credited form is left as stored",
			rnIn(1, apiUatom, "5"), rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "5uatom"}), receiptKeep, apiUatom},
		{"packet forward: the chain credited an intermediate account, not the wallet",
			rnIn(1, "transfer/channel-1/uatom", "5"), rnEvidence("transfer/channel-1", "transfer/channel-2", [2]string{rnForward, "5uatom"}), receiptDrop, ""},
		{"failed receive: events retained, nothing credited",
			rnIn(1, "uosmo", "5"), &ibcReceiptEvidence{packets: []ibcPacketEnds{{srcPort: "transfer", srcChannel: "channel-0", dstPort: "transfer", dstChannel: "channel-141"}}, credits: map[string][]string{}, bank: true}, receiptDrop, ""},
		{"error acknowledgement with no events kept: nothing credited",
			rnIn(1, "transfer/channel-0/uatom", "5"), &ibcReceiptEvidence{packets: []ibcPacketEnds{{srcPort: "transfer", srcChannel: "channel-0", dstPort: "transfer", dstChannel: "channel-141"}}, credits: map[string][]string{}, bank: receiptErrorAck("packet_ack_hex", hex.EncodeToString([]byte(`{"error":"x"}`)))}, receiptDrop, ""},
		{"a result acknowledgement with no bank events proves nothing",
			rnIn(1, "transfer/channel-0/uatom", "5"), &ibcReceiptEvidence{packets: []ibcPacketEnds{{srcPort: "transfer", srcChannel: "channel-0", dstPort: "transfer", dstChannel: "channel-141"}}, credits: map[string][]string{}, bank: receiptErrorAck("packet_ack", `{"result":"AQ=="}`)}, receiptKeep, "transfer/channel-0/uatom"},
		{"credit of the amount in another denom contradicts the trace, kept for review",
			rnIn(1, "transfer/channel-0/uatom", "5"), rnEvidence("transfer/channel-0", "transfer/channel-1", [2]string{rnWallet, "5ibc/OTHER"}), receiptKeep, "transfer/channel-0/uatom"},
		{"a credit of another amount to the receiver is not nothing, kept for review",
			rnIn(1, "transfer/channel-0/uatom", "5"), rnEvidence("transfer/channel-0", "transfer/channel-1", [2]string{rnWallet, "55uatom"}), receiptKeep, "transfer/channel-0/uatom"},
		{"no retained events proves nothing",
			rnIn(1, "transfer/channel-0/uatom", "5"), nil, receiptKeep, "transfer/channel-0/uatom"},
		{"no recv_packet event proves nothing",
			rnIn(1, "transfer/channel-0/uatom", "5"), rnEvidence("", "", [2]string{rnWallet, "5uatom"}), receiptKeep, "transfer/channel-0/uatom"},
		{"a recv_packet without its channels proves nothing",
			rnIn(1, "transfer/channel-0/uatom", "5"), &ibcReceiptEvidence{packets: []ibcPacketEnds{{srcPort: "transfer", srcChannel: "channel-0"}}, credits: map[string][]string{}, bank: true}, receiptKeep, "transfer/channel-0/uatom"},
		{"two recv_packet events are ambiguous",
			rnIn(1, "transfer/channel-0/uatom", "5"), &ibcReceiptEvidence{packets: []ibcPacketEnds{{srcPort: "transfer", srcChannel: "channel-0", dstPort: "transfer", dstChannel: "channel-1"}, {srcPort: "transfer", srcChannel: "channel-0", dstPort: "transfer", dstChannel: "channel-1"}}, credits: map[string][]string{rnWallet: {"5uatom"}}, bank: true}, receiptKeep, "transfer/channel-0/uatom"},
		{"an ibc/HASH row is never a packet denom",
			rnIn(1, rnOSMO, "5"), rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnForward, "5" + rnOSMO}), receiptKeep, rnOSMO},
		{"an outbound row with a trace is not a receive",
			tax.TaxableEvent{MessageID: 1, Category: string(tax.CategoryIBCOut), Amount: "5", Denom: "transfer/channel-0/uatom", FromAddr: rnWallet, ToAddr: rnSender},
			rnEvidence("transfer/channel-0", "transfer/channel-1", [2]string{rnWallet, "5uatom"}), receiptKeep, "transfer/channel-0/uatom"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _ := ibcReceiptDecision(c.row, c.ev, map[string]int{})
			require.Equal(t, c.want, got)
			out := applyIBCReceiptDenoms([]tax.TaxableEvent{c.row}, map[uint]*ibcReceiptEvidence{c.row.MessageID: c.ev})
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
func TestIBCReceiptCreditsAreTakenOnce(t *testing.T) {
	a, b := rnIn(1, "transfer/channel-0/uatom", "5"), rnIn(1, "transfer/channel-0/uatom", "5")
	b.ID, b.SubIndex = 2, 1
	ev := rnEvidence("transfer/channel-0", "transfer/channel-1", [2]string{rnWallet, "5uatom"})
	out := applyIBCReceiptDenoms([]tax.TaxableEvent{a, b}, map[uint]*ibcReceiptEvidence{1: ev})
	require.Len(t, out, 2)
	require.Equal(t, apiUatom, out[0].Denom)
	require.Equal(t, "transfer/channel-0/uatom", out[1].Denom)
}

func rnServer(extra map[string]DenomMeta) *Server {
	o := NewOracle("http://127.0.0.1:1", "")
	o.denoms[apiMainnet] = map[string]DenomMeta{apiUatom: {Symbol: apiSymbolATOM, Decimals: 6, Verified: true, CoingeckoID: "cosmos"}}
	for d, m := range extra {
		o.denoms[apiMainnet][d] = m
	}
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
func TestIBCReceiptReturningATOMGate(t *testing.T) {
	s := rnServer(nil)
	stored := rnIn(1, "transfer/channel-0/uatom", "5000000")
	ev := map[uint]*ibcReceiptEvidence{1: rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "5000000uatom"})}

	before := rnRows(s, rnWallet, []tax.TaxableEvent{stored})
	require.NotNil(t, before[0].AssetIdentity, "the stored in-transit denom is flagged without the rule")
	pending, _ := assetReviewBody(before, readinessForRows(before), nil, nil)
	require.Equal(t, 1, pending)

	after := rnRows(s, rnWallet, applyIBCReceiptDenoms([]tax.TaxableEvent{stored}, ev))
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

	lookalike := map[uint]*ibcReceiptEvidence{1: rnEvidence("transfer/channel-207", "transfer/channel-1", [2]string{rnWallet, "5000000ibc/LOOKALIKE"})}
	held := rnRows(s, rnWallet, applyIBCReceiptDenoms([]tax.TaxableEvent{stored}, lookalike))
	require.NotNil(t, held[0].AssetIdentity)
	require.True(t, held[0].PriceMissing)
	pending, _ = assetReviewBody(held, readinessForRows(held), nil, nil)
	require.Equal(t, 1, pending)
	var blocked bytes.Buffer
	var required assetReviewRequired
	require.ErrorAs(t, WriteCSV(&blocked, apiKoinly, held), &required)
}

// Another chain's uatom stored plain is ATOM-priced without the rule, the
// worst direction. With the rule it is the voucher the chain credited, never
// ATOM: unlabelled it is unpriced, and labelled from its trace (base uatom)
// the ATOM gate holds it.
func TestIBCReceiptForeignUatomIsNeverATOM(t *testing.T) {
	foreignATOM := rnVoucher(t, "transfer/channel-207/uatom")
	stored := rnIn(1, apiUatom, "5000000")
	ev := map[uint]*ibcReceiptEvidence{1: rnEvidence("transfer/channel-0", "transfer/channel-207", [2]string{rnWallet, "5000000" + foreignATOM})}

	s := rnServer(nil)
	before := rnRows(s, rnWallet, []tax.TaxableEvent{stored})
	require.Equal(t, apiSymbolATOM, before[0].Symbol, "without the rule the foreign coin reads as ATOM")
	require.Equal(t, "40", before[0].ValueUSD.String())

	read := applyIBCReceiptDenoms([]tax.TaxableEvent{stored}, ev)
	require.Equal(t, foreignATOM, read[0].Denom)
	unlabelled := rnRows(s, rnWallet, read)
	require.NotEqual(t, apiSymbolATOM, unlabelled[0].Symbol)
	require.True(t, unlabelled[0].PriceMissing)
	require.True(t, unlabelled[0].ValueUSD.IsZero())

	labelled := rnServer(map[string]DenomMeta{foreignATOM: {Symbol: apiSymbolATOM, Decimals: 6, Base: apiUatom}})
	held := rnRows(labelled, rnWallet, read)
	require.NotNil(t, held[0].AssetIdentity, "a voucher whose trace ends in uatom is held by the ATOM gate")
	require.True(t, held[0].PriceMissing)
	pending, _ := assetReviewBody(held, readinessForRows(held), nil, nil)
	require.Equal(t, 1, pending)
	var blocked bytes.Buffer
	var required assetReviewRequired
	require.ErrorAs(t, WriteCSV(&blocked, apiKoinly, held), &required)
}

// The returned coins join the wallet's ATOM lots: the send out disposes of
// the earlier lot, the return opens a new ATOM lot on its day, and a later
// own transfer to another wallet of the set pairs and carries that lot.
func TestIBCReceiptLotsAndOwnTransfer(t *testing.T) {
	s := rnServer(nil)
	reward := tax.TaxableEvent{ID: 10, MessageID: 10, Category: apiReward, Amount: "5000000", Denom: apiUatom, ToAddr: rnWallet, Timestamp: rnAt.AddDate(0, 0, -30), TxHash: "RNREWARD", RewardTrigger: "claim"}
	send := tax.TaxableEvent{ID: 11, MessageID: 11, Category: string(tax.CategoryIBCOut), Amount: "5000000", Denom: apiUatom, FromAddr: rnWallet, ToAddr: rnSender, Timestamp: rnAt.AddDate(0, 0, -10), TxHash: "RNSEND"}
	back := rnIn(12, "transfer/channel-0/uatom", "5000000")
	move := tax.TaxableEvent{ID: 13, MessageID: 13, Category: apiTransfer, Amount: "5000000", Denom: apiUatom, FromAddr: rnWallet, ToAddr: rnOther, Timestamp: rnAt.AddDate(0, 0, 5), TxHash: "RNMOVE"}
	spend := tax.TaxableEvent{ID: 14, MessageID: 14, Category: apiTransfer, Amount: "5000000", Denom: apiUatom, FromAddr: rnOther, ToAddr: "cosmos1merchant", Timestamp: rnAt.AddDate(0, 0, 9), TxHash: "RNSPEND"}
	ev := map[uint]*ibcReceiptEvidence{12: rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "5000000uatom"})}

	walletEvents := applyIBCReceiptDenoms([]tax.TaxableEvent{reward, send, back, move}, ev)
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
// the ledger stores in credited form, with the evidence the chain retains for
// it: each ibc_in row's receiver was credited its stored coin, or no evidence
// was retained.
func rnHistory(seed int64) ([]tax.TaxableEvent, map[uint]*ibcReceiptEvidence) {
	rng := rand.New(rand.NewSource(seed))
	denoms := []string{apiUatom, rnOSMO, "ibc/LOOKALIKEHASH", "factory/cosmos1issuer/uatom", "factory/cosmos1issuer/coin",
		"transfer/channel-0/transfer/channel-141/uatom", "transfer/channel-141/uosmo", "uosmo"}
	cats := []string{apiReward, apiTransfer, string(tax.CategoryIBCIn), string(tax.CategoryIBCOut), apiSwap, "protocol_withdrawal", "protocol_deposit"}
	var out []tax.TaxableEvent
	ev := map[uint]*ibcReceiptEvidence{}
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
		// ibc_out keeps any trace it was stored with: only receives are
		// read by the rule.
		if cat == string(tax.CategoryIBCOut) && rng.Intn(4) == 0 {
			e.Denom = "transfer/channel-0/uatom"
		}
		switch rng.Intn(3) {
		case 0:
			// The chain credited the stored coin: the row is in credited form.
			ev[e.MessageID] = rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{e.ToAddr, e.Amount + e.Denom}, [2]string{"cosmos1relayer", "1uatom"})
		case 1:
			// Evidence that would rewrite a packet denom, on a row that is
			// not one.
			if cat != string(tax.CategoryIBCIn) {
				ev[e.MessageID] = rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{e.ToAddr, e.Amount + apiUatom})
			}
		}
		out = append(out, e)
	}
	return out, ev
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

// A wallet with no packet-form receipt reads and renders byte for byte as
// before, whatever evidence its messages carry; adding one packet-form
// receipt changes only that receipt.
func TestIBCReceiptGoldenUnchangedWithoutPacketForms(t *testing.T) {
	s := rnServer(nil)
	for seed := int64(1); seed <= 12; seed++ {
		events, ev := rnHistory(seed)
		stored := append([]tax.TaxableEvent(nil), events...)
		read := applyIBCReceiptDenoms(events, ev)
		require.True(t, reflect.DeepEqual(stored, read), "seed %d: rows changed", seed)
		require.Equal(t, rnRender(t, s, stored), rnRender(t, s, read), "seed %d", seed)

		withReturn := append(append([]tax.TaxableEvent(nil), events...), rnIn(1000, "transfer/channel-0/uatom", "3000000"), rnIn(1001, "uosmo", "2000000"))
		ev[1000] = rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "3000000uatom"})
		ev[1001] = rnEvidence("transfer/channel-0", "transfer/channel-141", [2]string{rnWallet, "2000000" + rnOSMO})
		changed := applyIBCReceiptDenoms(withReturn, ev)
		require.Len(t, changed, len(withReturn))
		for i := range changed {
			switch changed[i].MessageID {
			case 1000:
				require.Equal(t, apiUatom, changed[i].Denom)
			case 1001:
				require.Equal(t, rnOSMO, changed[i].Denom)
			default:
				require.Equal(t, withReturn[i], changed[i])
			}
		}
	}
}
