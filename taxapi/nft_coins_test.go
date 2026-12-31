package taxapi

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

const (
	ncWallet  = "cosmos1me"
	ncOther   = "cosmos1other"
	ncThird   = "cosmos1third"
	ncUSDC    = "ibc/F663521BF1836B00F5F177680F74BFB9A8B5654A694D0D2BC249E03CF2509013"
	ncNoPrice = "ibc/0000000000000000000000000000000000000000000000000000000000000000"
	ncAsset   = "coll/7"
	ncHouse   = "cosmos1pppppppppppppppppppppppppppppppppppppppppppppppppppppppppp"
	ncAuction = `{"collection":"coll","contract":"` + ncHouse + `","sale":"auction","token_id":"7"}`
)

// ncContract is an address of a contract, which is longer than an account's.
var ncContract = "cosmos1" + strings.Repeat("q", 58)

// ncServer prices ATOM at 2 USD in 2025 and 5 USD from 2026, USDC at 1, and
// nothing else.
func ncServer(t *testing.T) *Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(apiContentType, apiJSONContentType)
		if r.URL.Path == "/denoms" {
			_, _ = w.Write([]byte(`{"denoms":{"uatom":{"symbol":"ATOM","decimals":6},"` + ncUSDC + `":{"symbol":"USDC","decimals":6},"` + ncNoPrice + `":{"symbol":"NOPE","decimals":6}}}`))
			return
		}
		q := r.URL.RawQuery
		switch {
		case strings.Contains(q, "NOPE") || strings.Contains(q, "0000000000000000"):
			_, _ = w.Write([]byte(`{"found":false}`))
		case strings.Contains(q, "F663521B") || strings.Contains(q, "usdc"):
			_, _ = w.Write([]byte(`{"usd":1,"found":true}`))
		case strings.Contains(q, "2025-"):
			_, _ = w.Write([]byte(`{"usd":2,"found":true}`))
		default:
			_, _ = w.Write([]byte(`{"usd":5,"found":true}`))
		}
	}))
	t.Cleanup(srv.Close)
	return NewServer(nil, NewOracle(srv.URL, ""), DefaultNativeAsset)
}

// ncRow is a stored row of message msg, one message a day from 2026-01-01.
func ncRow(msg uint, sub int, category, from, to, amount, denom, asset, detail string) tax.TaxableEvent {
	return tax.TaxableEvent{
		ID: msg*10 + uint(sub), MessageID: msg, SubIndex: sub, Category: category, FromAddr: from, ToAddr: to,
		Amount: amount, Denom: denom, Asset: asset, Detail: detail, BlockHeight: int64(msg), TxHash: fmt.Sprintf("NFTTX%d", msg),
		Timestamp: time.Date(2026, 1, int(msg), 12, 0, 0, 0, time.UTC),
	}
}

// ncLot is 100 ATOM bought in 2025 at 2 USD.
func ncLot(denom string) tax.TaxableEvent {
	e := ncRow(1, 0, "income", ncThird, ncWallet, "100000000", denom, "", "")
	e.ID, e.MessageID, e.TxHash, e.Timestamp = 1, 0, "LOT", time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	return e
}

// ncMoves reads "from>to 5uatom; ..." as the bank events of message msg.
func ncMoves(msg uint, moves string) []bankMove {
	var out []bankMove
	for _, m := range strings.Split(moves, ";") {
		who, coin, ok := strings.Cut(strings.TrimSpace(m), " ")
		if !ok {
			continue
		}
		from, to, _ := strings.Cut(who, ">")
		out = append(out, bankMove{msg, from, coin, false}, bankMove{msg, to, coin, true})
	}
	return out
}

func ncRead(events []tax.TaxableEvent, moves []bankMove, bids ...nftBid) []tax.TaxableEvent {
	messages := nftMessages(moves)
	for _, e := range events {
		if m := messages[e.MessageID]; m != nil && e.Category == apiNFTMint {
			m.mints++
		}
	}
	return applyNFTCoins(ncWallet, events, messages, bids)
}

func ncForm(rows []Row) []string {
	out := []string{}
	for _, l := range Build8949(rows) {
		p, b, _ := l.printed()
		proceeds, basis := p.StringFixed(2), b.StringFixed(2)
		if l.ProceedsUnknown {
			proceeds = "unknown"
		}
		if l.BasisUnknown {
			basis = "unknown"
		}
		out = append(out, fmt.Sprintf("%s | %s | %s | %s", l.Description, l.DateAcquired, proceeds, basis))
	}
	return out
}

// ncOpen is the open coins, "quantity asset cost".
func ncOpen(rows []Row) []string {
	out := []string{}
	for _, p := range positionsAsOfWith(rows, lotDay("2026-12-31"), false, lotSelection{}).positions("", noPrice) {
		s := p.Quantity.String() + " " + p.Asset + " " + p.CostBasisUSD.StringFixed(2)
		if p.BasisUnknownQty.IsPositive() {
			s += " unknown " + p.BasisUnknownQty.String()
		}
		out = append(out, s)
	}
	return out
}

// ncImport is a Koinly download, "sent|received|label" of each row but the
// opening lot.
func ncImport(t *testing.T, rows []Row) []string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, WriteCSV(&buf, apiKoinly, rows))
	recs, err := csv.NewReader(&buf).ReadAll()
	require.NoError(t, err)
	at := func(rec []string, name string) string {
		for i, h := range recs[0] {
			if h == name {
				return rec[i]
			}
		}
		t.Fatalf("no column %s in %v", name, recs[0])
		return ""
	}
	out := []string{}
	for _, r := range recs[1:] {
		if at(r, "TxHash") == "LOT" {
			continue
		}
		out = append(out, strings.TrimSpace(at(r, "Sent Amount")+" "+at(r, "Sent Currency"))+"|"+strings.TrimSpace(at(r, "Received Amount")+" "+at(r, "Received Currency"))+"|"+at(r, "Label"))
	}
	return out
}

func ncJournal(t *testing.T, rows []Row) []string {
	t.Helper()
	lines, err := BuildJournal(rows, nil)
	require.NoError(t, err)
	out := []string{}
	for _, l := range lines {
		if l.TxHash == "LOT" || !isNFTTrade(l.Category) {
			continue
		}
		side := "memo"
		if l.Debit != "" {
			side = "D " + l.Debit
		} else if l.Credit != "" {
			side = "C " + l.Credit
		}
		out = append(out, l.Account+" "+side+" "+l.Quantity)
	}
	return out
}

func TestNFTCoins(t *testing.T) {
	s := ncServer(t)
	market := ncContract
	buy := func(amount, denom, detail string) tax.TaxableEvent {
		return ncRow(5, 0, apiNFTSale, ncOther, ncWallet, amount, denom, ncAsset, detail)
	}
	sell := func(msg uint, amount, denom string) tax.TaxableEvent {
		return ncRow(msg, 0, apiNFTSale, ncWallet, ncOther, amount, denom, ncAsset, "")
	}
	mint := func(sub int, amount, denom, asset string) tax.TaxableEvent {
		return ncRow(5, sub, apiNFTMint, "", ncWallet, amount, denom, asset, "")
	}
	later := ncRow(20, 0, apiTransfer, ncWallet, ncOther, "1000000", apiUatom, "", "")
	laterMoves := ncMoves(20, ncWallet+">"+ncOther+" 1000000uatom")
	bid := func(category, to, amount, detail string, msg uint) nftBid {
		return nftBid{ID: 900 + msg, MessageID: msg, Category: category, ToAddr: to, Amount: amount, Denom: apiUatom, Detail: detail, Timestamp: time.Date(2026, 1, int(msg), 0, 0, 0, 0, time.UTC)}
	}
	escrowed := bid("protocol_deposit", ncHouse, "10000000", `{"collection":"coll","contract":"`+ncHouse+`","token_id":"7"}`, 3)
	depositRow := ncRow(3, 0, "protocol_deposit", ncWallet, ncHouse, "10000000", apiUatom, "", escrowed.Detail)
	paidNFT := func(qty, proceeds, basis string) string {
		return qty + " (paid for an NFT) | 06/01/2025 | " + proceeds + " | " + basis
	}

	for _, tc := range []struct {
		name    string
		events  []tax.TaxableEvent
		moves   []bankMove
		bids    []nftBid
		tags    UserTags
		status  string
		form    []string
		open    []string
		imports []string
		journal []string
	}{
		{
			name:    "bought",
			events:  []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, "")},
			moves:   ncMoves(5, ncWallet+">"+market+" 10000000uatom; "+market+">"+ncOther+" 9300000uatom; "+market+">"+ncThird+" 700000uatom"),
			form:    []string{paidNFT("10 ATOM", "50.00", "20.00")},
			open:    []string{"90 ATOM 180.00"},
			imports: []string{"10 ATOM||nft"},
			journal: []string{"Digital Collectibles: coll/7 D 50.00 10", "Digital Assets: ATOM C 50.00 10"},
		},
		{
			name:   "bought, then sold net of fees, then the coins sold",
			events: []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, ""), sell(9, "20000000", apiUatom), ncRow(20, 0, apiTransfer, ncWallet, ncOther, "108600000", apiUatom, "", "")},
			moves: append(append(ncMoves(5, ncWallet+">"+market+" 10000000uatom; "+market+">"+ncOther+" 10000000uatom"),
				ncMoves(9, ncOther+">"+market+" 20000000uatom; "+market+">"+ncWallet+" 18600000uatom; "+market+">"+ncThird+" 1400000uatom")...),
				ncMoves(20, ncWallet+">"+ncOther+" 108600000uatom")...),
			form: []string{
				paidNFT("10 ATOM", "50.00", "20.00"), "NFT coll/7 | 01/05/2026 | 93.00 | 50.00",
				"90 ATOM | 06/01/2025 | 450.00 | 180.00", "18.6 ATOM | 01/09/2026 | 93.00 | 93.00",
			},
			open:    []string{},
			imports: []string{"10 ATOM||nft", "|18.6 ATOM|nft", "108.6 ATOM||send"},
			journal: []string{"Digital Collectibles: coll/7 D 50.00 10", "Digital Assets: ATOM C 50.00 10", "Digital Assets: ATOM D 93.00 18.6", "Digital Collectibles: coll/7 C 93.00 18.6"},
		},
		{
			name:    "a royalty comes back to the buyer",
			events:  []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, "")},
			moves:   ncMoves(5, ncWallet+">"+market+" 10000000uatom; "+market+">"+ncOther+" 9300000uatom; "+market+">"+ncWallet+" 700000uatom"),
			form:    []string{paidNFT("9.3 ATOM", "46.50", "18.60")},
			open:    []string{"90.7 ATOM 181.40"},
			imports: []string{"9.3 ATOM||nft"},
			journal: []string{"Digital Collectibles: coll/7 D 46.50 9.3", "Digital Assets: ATOM C 46.50 9.3"},
		},
		{
			name: "an accepted bid already released from escrow",
			events: []tax.TaxableEvent{
				ncLot(apiUatom), ncRow(3, 0, "protocol_deposit", ncWallet, market, "10000000", apiUatom, "", ""),
				buy("10000000", apiUatom, ""), ncRow(5, 1, "protocol_withdrawal", market, ncWallet, "10000000", apiUatom, "", ""),
			},
			moves:   append(ncMoves(3, ncWallet+">"+market+" 10000000uatom"), ncMoves(5, market+">"+ncOther+" 10000000uatom")...),
			form:    []string{paidNFT("10 ATOM", "50.00", "20.00")},
			open:    []string{"90 ATOM 180.00"},
			imports: []string{"10 ATOM||nft"},
			journal: []string{"Digital Collectibles: coll/7 D 50.00 10", "Digital Assets: ATOM C 50.00 10"},
		},
		{
			name: "outbid, refunded, then the winning bid pays once",
			events: []tax.TaxableEvent{
				ncLot(apiUatom),
				ncRow(2, 0, "protocol_deposit", ncWallet, ncHouse, "8000000", apiUatom, "", escrowed.Detail),
				ncRow(3, 1, "protocol_withdrawal", ncHouse, ncWallet, "8000000", apiUatom, "", ""),
				depositRow, buy("10000000", apiUatom, ncAuction),
			},
			moves:   ncMoves(5, ncHouse+">"+ncOther+" 9300000uatom; "+ncHouse+">"+ncThird+" 700000uatom"),
			bids:    []nftBid{escrowed, bid("protocol_deposit", ncHouse, "8000000", escrowed.Detail, 2)},
			status:  nftCoinEscrow,
			form:    []string{paidNFT("10 ATOM", "50.00", "20.00")},
			open:    []string{"90 ATOM 180.00"},
			imports: []string{"10 ATOM||nft"},
			journal: []string{"Digital Collectibles: coll/7 D 50.00 10", "Digital Assets in Protocol: ATOM C 50.00 10"},
		},
		{
			name:    "the auction pays the winner a royalty back",
			events:  []tax.TaxableEvent{ncLot(apiUatom), depositRow, buy("10000000", apiUatom, ncAuction)},
			moves:   ncMoves(5, ncHouse+">"+ncOther+" 9500000uatom; "+ncHouse+">"+ncWallet+" 500000uatom"),
			bids:    []nftBid{escrowed},
			status:  nftCoinEscrow,
			form:    []string{paidNFT("9.5 ATOM", "47.50", "19.00")},
			open:    []string{"90.5 ATOM 181.00"},
			imports: []string{"9.5 ATOM||nft"},
			journal: []string{"Digital Collectibles: coll/7 D 47.50 9.5", "Digital Assets in Protocol: ATOM C 47.50 9.5", "Digital Assets: ATOM D 2.50 0.5", "Digital Assets in Protocol: ATOM C 2.50 0.5"},
		},
		{
			name:    "an auction bid of another token is not this one's",
			events:  []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, ncAuction)},
			moves:   ncMoves(5, ncHouse+">"+ncOther+" 10000000uatom"),
			bids:    []nftBid{bid("protocol_deposit", ncHouse, "10000000", `{"collection":"coll","contract":"`+ncHouse+`","token_id":"8"}`, 3)},
			status:  nftCoinUnknown,
			form:    []string{},
			open:    []string{"100 ATOM 200.00"},
			imports: []string{},
			journal: []string{"Digital Collectibles memo 1"},
		},
		{
			name: "paid by an earlier transfer that was a disposal then",
			events: []tax.TaxableEvent{
				ncLot(apiUatom), ncRow(3, 0, apiTransfer, ncWallet, ncHouse, "10000000", apiUatom, "", ""),
				buy("10000000", apiUatom, ncAuction),
			},
			moves:   append(ncMoves(3, ncWallet+">"+ncHouse+" 10000000uatom"), ncMoves(5, ncHouse+">"+ncOther+" 10000000uatom")...),
			bids:    []nftBid{bid(apiTransfer, ncHouse, "10000000", "", 3)},
			status:  nftCoinEarlier,
			form:    []string{"10 ATOM | 06/01/2025 | 50.00 | 20.00"},
			open:    []string{"90 ATOM 180.00"},
			imports: []string{"10 ATOM||send"},
			journal: []string{"Digital Collectibles: coll/7 D 50.00 10", "Transfers Out Clearing C 50.00 10"},
		},
		{
			name:    "part of an auction price is not guessed",
			events:  []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, ncAuction)},
			moves:   ncMoves(5, ncWallet+">"+ncHouse+" 4000000uatom; "+ncHouse+">"+ncOther+" 10000000uatom"),
			status:  nftCoinUnknown,
			form:    []string{},
			open:    []string{"100 ATOM 200.00"},
			imports: []string{},
			journal: []string{"Digital Collectibles memo 1"},
		},
		{
			name:    "minted",
			events:  []tax.TaxableEvent{ncLot(apiUatom), mint(0, "3000000", apiUatom, ncAsset)},
			moves:   ncMoves(5, ncWallet+">"+market+" 3000000uatom"),
			form:    []string{paidNFT("3 ATOM", "15.00", "6.00")},
			open:    []string{"97 ATOM 194.00"},
			imports: []string{"3 ATOM||nft"},
			journal: []string{"Digital Collectibles: coll/7 D 15.00 3", "Digital Assets: ATOM C 15.00 3"},
		},
		{
			name:    "several mints share the one payment each row carries",
			events:  []tax.TaxableEvent{ncLot(apiUatom), mint(0, "10000000", apiUatom, "coll/1"), mint(1, "10000000", apiUatom, "coll/2"), mint(2, "10000000", apiUatom, "coll/3")},
			moves:   ncMoves(5, ncWallet+">"+market+" 10000000uatom"),
			form:    []string{paidNFT("3.333333 ATOM", "16.67", "6.67"), paidNFT("3.333333 ATOM", "16.67", "6.67"), paidNFT("3.333334 ATOM", "16.67", "6.67")},
			open:    []string{"90 ATOM 180.00"},
			imports: []string{"3.333333 ATOM||nft", "3.333333 ATOM||nft", "3.333334 ATOM||nft"},
			journal: []string{"Digital Collectibles: coll/1 D 16.67 3.333333", "Digital Assets: ATOM C 16.67 3.333333", "Digital Collectibles: coll/2 D 16.67 3.333333", "Digital Assets: ATOM C 16.67 3.333333", "Digital Collectibles: coll/3 D 16.67 3.333334", "Digital Assets: ATOM C 16.67 3.333334"},
		},
		{
			name: "the mint price is another row of the message",
			events: []tax.TaxableEvent{
				ncLot(apiUatom), mint(0, "3000000", apiUatom, ncAsset),
				ncRow(5, 1, apiTransfer, ncWallet, market, "3000000", apiUatom, "", ""),
			},
			moves:   ncMoves(5, ncWallet+">"+market+" 3000000uatom"),
			status:  nftCoinOtherRow,
			form:    []string{"3 ATOM | 06/01/2025 | 15.00 | 6.00"},
			open:    []string{"97 ATOM 194.00"},
			imports: []string{"3 ATOM||send"},
			journal: []string{"Digital Collectibles: coll/7 D 15.00 3", "Transfers Out Clearing C 15.00 3"},
		},
		{
			name:    "a free mint, sold",
			events:  []tax.TaxableEvent{ncLot(apiUatom), mint(0, "", "", ncAsset), sell(9, "10000000", apiUatom)},
			moves:   ncMoves(9, ncOther+">"+market+" 10000000uatom; "+market+">"+ncWallet+" 9000000uatom; "+market+">"+ncThird+" 1000000uatom"),
			form:    []string{"NFT coll/7 | 01/05/2026 | 45.00 | 0.00"},
			open:    []string{"109 ATOM 245.00"},
			imports: []string{"|0|nft", "|9 ATOM|nft"},
			journal: []string{"Digital Collectibles: coll/7 D 0.00 0", "Digital Assets:  C 0.00 0", "Digital Assets: ATOM D 45.00 9", "Digital Collectibles: coll/7 C 45.00 9"},
		},
		{
			name:    "a mint another account paid for",
			events:  []tax.TaxableEvent{ncLot(apiUatom), mint(0, "", "", ncAsset), sell(9, "10000000", apiUatom)},
			moves:   append(ncMoves(5, ncOther+">"+market+" 3000000uatom"), ncMoves(9, ncOther+">"+ncWallet+" 9000000uatom")...),
			status:  nftCoinOtherAddress,
			form:    []string{"NFT coll/7 (paid for by another address) | 01/05/2026 | 45.00 | 15.00"},
			open:    []string{"109 ATOM 245.00"},
			imports: []string{"|9 ATOM|nft"},
			journal: []string{"Digital Collectibles: coll/7 D 15.00 3", "Transfers In Clearing C 15.00 3", "Digital Assets: ATOM D 45.00 9", "Digital Collectibles: coll/7 C 45.00 9"},
		},
		{
			name:    "two mints another account paid for together",
			events:  []tax.TaxableEvent{ncLot(apiUatom), mint(0, "", "", "coll/1"), mint(1, "", "", "coll/2")},
			moves:   ncMoves(5, ncOther+">"+market+" 3000000uatom"),
			status:  nftCoinUnknown,
			form:    []string{},
			open:    []string{"100 ATOM 200.00"},
			imports: []string{},
			journal: []string{"Digital Collectibles memo 1", "Digital Collectibles memo 1"},
		},
		{
			name:    "a purchase another account paid for",
			events:  []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, ""), sell(9, "10000000", apiUatom)},
			moves:   append(ncMoves(5, ncThird+">"+market+" 10000000uatom; "+market+">"+ncOther+" 10000000uatom"), ncMoves(9, ncOther+">"+ncWallet+" 9000000uatom")...),
			status:  nftCoinOtherAddress,
			form:    []string{"NFT coll/7 (paid for by another address) | 01/05/2026 | 45.00 | 50.00"},
			open:    []string{"109 ATOM 245.00"},
			imports: []string{"|9 ATOM|nft"},
			journal: []string{"Digital Collectibles: coll/7 D 50.00 10", "Transfers In Clearing C 50.00 10", "Digital Assets: ATOM D 45.00 9", "Digital Collectibles: coll/7 C 45.00 9"},
		},
		{
			name: "bought and sold to the same wallet",
			events: []tax.TaxableEvent{
				ncLot(apiUatom), mint(0, "3000000", apiUatom, ncAsset),
				ncRow(7, 0, apiNFTSale, ncWallet, ncWallet, "10000000", apiUatom, ncAsset, ""), sell(9, "10000000", apiUatom),
			},
			moves: append(append(ncMoves(5, ncWallet+">"+market+" 3000000uatom"),
				ncMoves(7, ncWallet+">"+market+" 10000000uatom; "+market+">"+ncWallet+" 9300000uatom; "+market+">"+ncThird+" 700000uatom")...),
				ncMoves(9, ncOther+">"+ncWallet+" 9000000uatom")...),
			status:  nftCoinSelf,
			form:    []string{paidNFT("3 ATOM", "15.00", "6.00"), "0.7 ATOM (fees on an NFT sold to the same wallet) | 06/01/2025 | 3.50 | 1.40", "NFT coll/7 | 01/05/2026 | 45.00 | 15.00"},
			open:    []string{"105.3 ATOM 237.60"},
			imports: []string{"3 ATOM||nft", "0.7 ATOM||nft", "|9 ATOM|nft"},
			journal: []string{"Digital Collectibles: coll/7 D 15.00 3", "Digital Assets: ATOM C 15.00 3", "Expense: Protocol Fees: NFT Sale D 3.50 0.7", "Digital Assets: ATOM C 3.50 0.7", "Digital Assets: ATOM D 45.00 9", "Digital Collectibles: coll/7 C 45.00 9"},
		},
		{
			name:    "another coin",
			events:  []tax.TaxableEvent{ncLot(ncUSDC), buy("10000000", ncUSDC, ""), sell(9, "20000000", ncUSDC)},
			moves:   append(ncMoves(5, ncWallet+">"+ncOther+" 10000000"+ncUSDC), ncMoves(9, ncOther+">"+ncWallet+" 19000000"+ncUSDC)...),
			form:    []string{paidNFT("10 USDC", "10.00", "10.00"), "NFT coll/7 | 01/05/2026 | 19.00 | 10.00"},
			open:    []string{"109 USDC 109.00"},
			imports: []string{"10 USDC||nft", "|19 USDC|nft"},
			journal: []string{"Digital Collectibles: coll/7 D 10.00 10", "Digital Assets: USDC C 10.00 10", "Digital Assets: USDC D 19.00 19", "Digital Collectibles: coll/7 C 19.00 19"},
		},
		{
			name:   "no price is unknown on both sides, never zero",
			events: []tax.TaxableEvent{ncLot(ncNoPrice), buy("10000000", ncNoPrice, ""), sell(9, "20000000", ncNoPrice), ncRow(12, 0, apiNFTSale, ncWallet, ncOther, "20000000", ncNoPrice, "coll/8", "")},
			moves:  append(append(ncMoves(5, ncWallet+">"+ncOther+" 10000000"+ncNoPrice), ncMoves(9, ncOther+">"+ncWallet+" 19000000"+ncNoPrice)...), ncMoves(12, ncOther+">"+ncWallet+" 20000000"+ncNoPrice)...),
			form: []string{
				"10 NOPE (basis unknown, complete in your aggregator) (no USD price on the sale date, proceeds unknown) (paid for an NFT) | 06/01/2025 | unknown | unknown",
				"NFT coll/7 (no USD price on the sale date, proceeds unknown) (no USD price on the purchase date, basis unknown) | Various | unknown | unknown",
				"NFT coll/8 (no USD price on the sale date, proceeds unknown) (basis unknown, complete in your aggregator) | Various | unknown | unknown",
			},
			open:    []string{"129 NOPE 0.00 unknown 129"},
			imports: []string{"10 NOPE||nft", "|19 NOPE|nft", "|20 NOPE|nft"},
		},
		{
			name:    "no chain record of the sale",
			events:  []tax.TaxableEvent{ncLot(apiUatom), mint(0, "3000000", apiUatom, ncAsset), sell(9, "10000000", apiUatom)},
			moves:   ncMoves(5, ncWallet+">"+market+" 3000000uatom"),
			status:  nftCoinUnknown,
			form:    []string{paidNFT("3 ATOM", "15.00", "6.00"), "NFT coll/7 (what the wallet received is not established on chain, proceeds unknown) | 01/05/2026 | unknown | 15.00"},
			open:    []string{"97 ATOM 194.00"},
			imports: []string{"3 ATOM||nft"},
			journal: []string{"Digital Collectibles: coll/7 D 15.00 3", "Digital Assets: ATOM C 15.00 3", "Digital Collectibles memo 1"},
		},
		{
			name:    "sold for more than the price is not guessed",
			events:  []tax.TaxableEvent{ncLot(apiUatom), sell(9, "10000000", apiUatom)},
			moves:   ncMoves(9, ncOther+">"+ncWallet+" 12000000uatom"),
			status:  nftCoinUnknown,
			form:    []string{"NFT coll/7 (what the wallet received is not established on chain, proceeds unknown) (basis unknown, complete in your aggregator) | Various | unknown | unknown"},
			open:    []string{"100 ATOM 200.00"},
			imports: []string{},
			journal: []string{"Digital Collectibles memo 1"},
		},
		{
			name:   "the marketplace fee comes to the seller",
			events: []tax.TaxableEvent{ncLot(apiUatom), sell(9, "10000000", apiUatom)},
			moves:  ncMoves(9, ncOther+">"+market+" 10000000uatom; "+market+">"+ncWallet+" 9300000uatom; "+market+">"+ncWallet+" 700000uatom"),
			form:   []string{"NFT coll/7 (basis unknown, complete in your aggregator) | Various | 50.00 | unknown"},
			open:   []string{"110 ATOM 250.00"}, imports: []string{"|10 ATOM|nft"},
			journal: []string{"Digital Assets: ATOM D 50.00 10", "Digital Collectibles: coll/7 C 50.00 10"},
		},
		{
			name: "the royalty is a row of its own",
			events: []tax.TaxableEvent{
				ncLot(apiUatom), sell(9, "10000000", apiUatom),
				ncRow(9, 1, "income", market, ncWallet, "700000", apiUatom, "", ""),
			},
			moves:   ncMoves(9, ncOther+">"+market+" 10000000uatom; "+market+">"+ncWallet+" 9300000uatom; "+market+">"+ncWallet+" 700000uatom"),
			form:    []string{"NFT coll/7 (basis unknown, complete in your aggregator) | Various | 46.50 | unknown"},
			open:    []string{"110 ATOM 250.00"},
			imports: []string{"|9.3 ATOM|nft", "|0.7 ATOM|income"},
			journal: []string{"Digital Assets: ATOM D 46.50 9.3", "Digital Collectibles: coll/7 C 46.50 9.3"},
		},
		{
			name:    "a gift tag leaves the trade a trade",
			events:  []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, "")},
			moves:   ncMoves(5, ncWallet+">"+ncOther+" 10000000uatom"),
			tags:    UserTags{"NFTTX5": TagGift},
			form:    []string{paidNFT("10 ATOM", "50.00", "20.00")},
			open:    []string{"90 ATOM 180.00"},
			imports: []string{"10 ATOM||nft"},
		},
		{
			name:   "spam keeps both sides out",
			events: []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, "")},
			moves:  ncMoves(5, ncWallet+">"+ncOther+" 10000000uatom"),
			tags:   UserTags{"NFTTX5": TagSpam},
			form:   []string{},
			open:   []string{"100 ATOM 200.00"},
		},
		{
			name:   "internal transfer keeps both sides out",
			events: []tax.TaxableEvent{ncLot(apiUatom), buy("10000000", apiUatom, "")},
			moves:  ncMoves(5, ncWallet+">"+ncOther+" 10000000uatom"),
			tags:   UserTags{"NFTTX5": TagInternalTransfer},
			form:   []string{},
			open:   []string{"100 ATOM 200.00"},
		},
		{
			name: "a Stargaze migration mint keeps its unknown basis",
			events: []tax.TaxableEvent{ncLot(apiUatom), func() tax.TaxableEvent {
				e := ncRow(5, 0, apiNFTTransfer, "", ncWallet, "", "", ncAsset, "")
				e.RewardTrigger = tax.TriggerStargazeMigration
				return e
			}(), sell(9, "10000000", apiUatom)},
			moves:   ncMoves(9, ncOther+">"+ncWallet+" 9000000uatom"),
			form:    []string{"NFT coll/7" + stargazeBasisNote + " | Various | 45.00 | unknown"},
			open:    []string{"109 ATOM 245.00"},
			imports: []string{"|9 ATOM|nft"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := append([]tax.TaxableEvent(nil), tc.events...)
			got := ncRead(tc.events, tc.moves, tc.bids...)
			require.Equal(t, stored, tc.events, "stored rows are never edited")
			status := ""
			for i, e := range got {
				if v := detailValue(e.Detail, nftCoinKey); v != "" {
					require.True(t, isNFTTrade(e.Category))
					status = v
				}
				if !isNFTTrade(e.Category) {
					require.Equal(t, tc.events[i], e, "only trade rows change")
				}
			}
			require.Equal(t, tc.status, status)
			rows := ApplyTags(s.priceWalletRows(apiMainnet, ncWallet, walletRows{Events: got}), tc.tags)
			require.Equal(t, tc.form, ncForm(rows))
			require.Equal(t, tc.open, ncOpen(rows))
			if tc.imports != nil {
				require.Equal(t, tc.imports, ncImport(t, rows))
			}
			journal := ncJournal(t, rows)
			if tc.journal != nil {
				require.Equal(t, tc.journal, journal)
			}
			// The Generic CSV keeps every row, the NFT on it.
			var generic bytes.Buffer
			require.NoError(t, WriteCSV(&generic, apiGeneric, rows))
			require.Equal(t, len(rows)+1, strings.Count(generic.String(), "\n"))
			// What the engines hold is what the coins the chain moved left.
			if tc.name == "bought" {
				rows = append(rows, s.priceWalletRows(apiMainnet, ncWallet, walletRows{Events: ncRead([]tax.TaxableEvent{later}, laterMoves)})...)
				require.Equal(t, "1 ATOM | 06/01/2025 | 5.00 | 2.00", ncForm(rows)[1])
			}
		})
	}
}

// Highest cost first picks the lot of a coin paid for an NFT too.
func TestNFTCoinsLotMethod(t *testing.T) {
	buy := lotRow("2025-03-01", apiNFTSale, "in", apiSymbolATOM, "5", "10")
	buy.Asset = ncAsset
	rows := append(giftHistory(), buy)
	require.Equal(t, []string{"5 ATOM (paid for an NFT) | 01/10/2023 | 50.00 | 40.00"}, ncForm(rows))
	lines := build8949With(rows, false, lsHIFO(lotDay("2025-01-01")))
	require.Len(t, lines, 1)
	require.Equal(t, "01/10/2024", lines[0].DateAcquired)
	require.Equal(t, "60", lines[0].CostBasis.String())
}

// A user's price for the row values the coins and the NFT alike, and its
// cost basis on a purchase is that of the coins paid. On a sale it says
// nothing of the coins received.
func TestNFTCoinsUserValues(t *testing.T) {
	s := ncServer(t)
	events := []tax.TaxableEvent{
		ncLot(ncNoPrice), ncRow(5, 0, apiNFTSale, ncOther, ncWallet, "10000000", ncNoPrice, ncAsset, ""),
		ncRow(9, 0, apiNFTSale, ncWallet, ncOther, "10000000", ncNoPrice, ncAsset, ""),
	}
	moves := append(ncMoves(5, ncWallet+">"+ncOther+" 10000000"+ncNoPrice), ncMoves(9, ncOther+">"+ncWallet+" 9000000"+ncNoPrice)...)
	exec := execPositions{txSeq: map[string]uint64{}, msgIndex: map[uint]int{5: 0, 9: 0}}
	rows := s.priceWalletRows(apiMainnet, ncWallet, walletRows{Events: ncRead(events, moves), Exec: exec})
	key := rows[1].rowKey()
	require.NotEmpty(t, key)
	stored := s.priceWalletRows(apiMainnet, ncWallet, walletRows{Events: events, Exec: exec})
	require.Equal(t, stored[2].rowKey(), rows[2].rowKey(), "keys saved before the change still match")
	rows, err := ApplyAssetDecisions(rows, AssetDecisions{
		DecisionKeyPricePrefix + key:              {Mode: AssetDecisionOverride, ValueUSD: "30"},
		DecisionKeyPricePrefix + rows[2].rowKey(): {Mode: AssetDecisionOverride, ValueUSD: "45"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"10 NOPE (basis unknown, complete in your aggregator) (user-supplied sale price) (paid for an NFT) | 06/01/2025 | 30.00 | unknown",
		"NFT coll/7 (user-supplied sale price) (user-supplied receipt price) | 01/05/2026 | 45.00 | 30.00",
	}, ncForm(rows))
	require.Equal(t, []string{"99 NOPE 45.00 unknown 90"}, ncOpen(rows))

	basis, acquired := decimal.NewFromInt(4), lotDay("2024-02-01")
	for i := range rows[1:] {
		rows[i+1].ManualBasisUSD, rows[i+1].ManualAcquiredDate = &basis, &acquired
	}
	require.Equal(t, []string{
		"10 NOPE (user-supplied basis/value) (paid for an NFT) | 02/01/2024 | 30.00 | 4.00",
		"NFT coll/7 (user-supplied sale price) (user-supplied receipt price) | 01/05/2026 | 45.00 | 30.00",
	}, ncForm(rows))
	require.Equal(t, []string{"99 NOPE 45.00 unknown 90"}, ncOpen(rows), "the coins received keep their value as basis")
}

// Buyer and seller in one report: one event read from each side, the buyer's
// coins leaving at the price and the seller's arriving net.
func TestNFTCoinsBothSidesInOneReport(t *testing.T) {
	s := ncServer(t)
	mint := ncRow(3, 0, apiNFTMint, "", ncOther, "", "", ncAsset, "")
	sale := ncRow(5, 0, apiNFTSale, ncOther, ncWallet, "10000000", apiUatom, ncAsset, "")
	messages := nftMessages(ncMoves(5, ncWallet+">"+ncContract+" 10000000uatom; "+ncContract+">"+ncOther+" 9300000uatom; "+ncContract+">"+ncThird+" 700000uatom"))
	var rows []Row
	for _, w := range []struct {
		addr   string
		events []tax.TaxableEvent
	}{{ncWallet, []tax.TaxableEvent{ncLot(apiUatom), sale}}, {ncOther, []tax.TaxableEvent{mint, sale}}} {
		part := s.priceWalletRows(apiMainnet, w.addr, walletRows{Events: applyNFTCoins(w.addr, w.events, messages, nil)})
		for i := range part {
			part[i].wallet = w.addr
		}
		rows = append(rows, part...)
	}
	form := []string{}
	for _, l := range build8949(rows, true) {
		p, b, _ := l.printed()
		form = append(form, l.Description+" "+p.StringFixed(2)+" "+b.StringFixed(2))
	}
	require.ElementsMatch(t, []string{"10 ATOM (paid for an NFT) 50.00 20.00", "NFT coll/7 46.50 0.00"}, form)
	idx := []int{}
	for i, r := range rows {
		if r.Category == apiNFTSale {
			idx = append(idx, i)
		}
	}
	require.Len(t, events(rows, idx), 1, "one chain event")
	end := positionsAsOfWith(rows, lotDay("2026-12-31"), true, lotSelection{})
	require.Equal(t, "90", end.positions(ncWallet, noPrice)[0].Quantity.String())
	require.Equal(t, "9.3", end.positions(ncOther, noPrice)[0].Quantity.String())
}

// A given-away NFT passes on what was paid for it, and says when that is not
// known.
func TestNFTCoinsGiftOfBoughtNFT(t *testing.T) {
	s := ncServer(t)
	give := ncRow(9, 0, apiNFTTransfer, ncWallet, ncOther, "", "", ncAsset, "")
	for want, moves := range map[string][]bankMove{
		"50.00":   ncMoves(5, ncWallet+">"+ncOther+" 10000000uatom"),
		"unknown": nil,
	} {
		read := ncRead([]tax.TaxableEvent{ncLot(apiUatom), ncRow(5, 0, apiNFTSale, ncOther, ncWallet, "10000000", apiUatom, ncAsset, ""), give}, moves)
		rows := ApplyTags(s.priceWalletRows(apiMainnet, ncWallet, walletRows{Events: read}), UserTags{"NFTTX9": TagGift})
		_, gifts := splitGifts(Build8949(rows))
		require.Len(t, gifts, 1)
		basis := giftsGiven(gifts)[0].CostBasis
		if giftsGiven(gifts)[0].BasisUnknown {
			basis = "unknown"
		}
		require.Equal(t, want, basis)
	}
}

// Income and rewards are the rows' own: a trade adds none, before or after.
func TestNFTCoinsAreNoIncome(t *testing.T) {
	s := ncServer(t)
	events := []tax.TaxableEvent{ncLot(apiUatom), ncRow(9, 0, apiNFTSale, ncWallet, ncOther, "10000000", apiUatom, ncAsset, "")}
	rows := s.priceWalletRows(apiMainnet, ncWallet, walletRows{Events: ncRead(events, ncMoves(9, ncOther+">"+ncWallet+" 9000000uatom"))})
	for _, l := range buildJournal(rows[1:], nil) {
		require.NotContains(t, l.Account, "Income", l.Account)
	}
	require.Equal(t, "9", rows[1].Amount.String())
	require.Equal(t, "10000000uatom", detailValue(rows[1].Detail, nftPriceKey))
}

// Every import format carries the coins the right way round, once, and the
// formats that name a type say what happened to the coins.
func TestNFTCoinsEveryImport(t *testing.T) {
	s := ncServer(t)
	events := []tax.TaxableEvent{
		ncLot(apiUatom), ncRow(5, 0, apiNFTSale, ncOther, ncWallet, "10000000", apiUatom, ncAsset, ""),
		ncRow(9, 0, apiNFTSale, ncWallet, ncOther, "20000000", apiUatom, ncAsset, ""),
	}
	moves := append(ncMoves(5, ncWallet+">"+ncOther+" 10000000uatom"), ncMoves(9, ncOther+">"+ncWallet+" 18000000uatom")...)
	rows := s.priceWalletRows(apiMainnet, ncWallet, walletRows{Events: ncRead(events, moves)})
	for _, format := range append(lookalikeExportFormats, "unknown-format") {
		if format == apiGeneric {
			continue
		}
		t.Run(format, func(t *testing.T) {
			kept := exportRows(format, rows)
			require.Len(t, kept, 3)
			require.Equal(t, apiOut, kept[1].Direction)
			require.Equal(t, "in", kept[2].Direction)
			require.Equal(t, ncWallet, kept[1].From)
			require.Equal(t, ncWallet, kept[2].To)
			var buf, direct bytes.Buffer
			require.NoError(t, WriteCSV(&buf, format, rows))
			require.NoError(t, writeCSV(&direct, format, kept))
			require.Equal(t, direct.String(), buf.String(), "turned once")
		})
	}
}

func TestNFTDetail(t *testing.T) {
	require.JSONEq(t, `{"a":"b","nft_coin":"escrow"}`, setDetail(`{"a":"b"}`, nftCoinKey, nftCoinEscrow))
	require.JSONEq(t, `{"nft_coin":"escrow"}`, setDetail("", nftCoinKey, nftCoinEscrow))
	require.JSONEq(t, `{"detail":"text","nft_coin":"escrow"}`, setDetail("text", nftCoinKey, nftCoinEscrow))
	var m map[string]string
	require.NoError(t, json.Unmarshal([]byte(setDetail("", nftPriceKey, "1uatom")), &m))
}

// Through the real read path: the bank events set each trade's coins, a bid
// from before the period pays for an auction, someone else's payment is not
// the wallet's, and the commission-flow reader keeps the stored price.
func TestNFTCoinsReadPathPostgres(t *testing.T) {
	s := refundCachePGFixture(t)
	const other = "other-wallet"
	for _, sql := range []string{
		"INSERT INTO pg_temp.message_event_types VALUES (1,'recv_packet'),(2,'coin_received'),(3,'coin_spent')",
		"INSERT INTO pg_temp.message_event_attribute_keys VALUES (1,'spender'),(2,'amount'),(3,'receiver')",
		"INSERT INTO pg_temp.txes VALUES (10,3,'NFTPG10',0,''),(11,3,'NFTPG11',0,''),(12,3,'NFTPG12',0,''),(13,3,'NFTPG13',0,'')",
		"INSERT INTO pg_temp.messages(id,tx_id,opaque) VALUES (10,10,false),(11,11,false),(12,12,false),(13,13,false)",
	} {
		require.NoError(t, s.db.Exec(sql).Error, sql)
	}
	jan2 := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	row := func(id uint, category, amount, denom, from, to, asset, detail string, at time.Time) {
		e := tax.TaxableEvent{ID: id, MessageID: id, Category: category, FromAddr: from, ToAddr: to, Amount: amount, Denom: denom, Asset: asset, Detail: detail, Timestamp: at, TxHash: fmt.Sprintf("NFTPG%d", id)}
		require.NoError(t, s.db.Omit("Message").Create(&e).Error)
	}
	event := uint(100)
	coin := func(msg uint, from, to, amount string) {
		for typ, who := range map[int]string{3: from, 2: to} {
			event++
			key := map[int]int{3: 1, 2: 3}[typ]
			require.NoError(t, s.db.Exec("INSERT INTO pg_temp.message_events (id, message_id, message_event_type_id, index) VALUES (?, ?, ?, 0)", event, msg, typ).Error)
			// One event the bank module's way, one a contract re-emitted.
			first, second := 0, 1
			if typ == 2 {
				first, second = 1, 0
			}
			require.NoError(t, s.db.Exec("INSERT INTO pg_temp.message_event_attributes VALUES (?, ?, ?, ?), (?, 2, ?, ?)", event, key, first, who, event, second, amount).Error)
		}
	}
	row(1, "income", "100000000", apiUatom, other, apiWallet, "", "", time.Date(2025, 12, 30, 1, 0, 0, 0, time.UTC))
	row(2, "protocol_deposit", "10000000", apiUatom, apiWallet, ncHouse, "", `{"collection":"coll","contract":"`+ncHouse+`","token_id":"7"}`, time.Date(2025, 12, 30, 12, 0, 0, 0, time.UTC))
	row(10, apiNFTSale, "10000000", apiUatom, other, apiWallet, "coll/7", ncAuction, jan2)
	coin(10, ncHouse, other, "9000000uatom")
	row(11, apiNFTSale, "20000000", apiUatom, apiWallet, other, "coll/7", "", jan2.Add(time.Hour))
	coin(11, other, ncContract, "20000000uatom")
	coin(11, ncContract, apiWallet, "18600000uatom")
	coin(11, ncContract, "cosmos1creator", "1400000uatom")
	row(12, apiNFTMint, "", "", "", apiWallet, "coll/8", "", jan2.Add(2*time.Hour))
	coin(12, other, ncContract, "3000000uatom")
	row(13, apiNFTMint, "5000000", apiUatom, "", apiWallet, "coll/9", "", jan2.Add(3*time.Hour))
	coin(13, apiWallet, ncContract, "5000000uatom")

	from, to := jan2.AddDate(0, 0, -1), jan2.AddDate(0, 0, 1)
	want := map[uint][3]string{10: {"10000000", nftCoinEscrow, ""}, 11: {"18600000", "", "20000000uatom"}, 12: {"3000000", nftCoinOtherAddress, ""}, 13: {"5000000", "", ""}}
	read := func() map[uint][3]string {
		rows, err := s.loadWalletRows(apiMainnet, apiWallet, from, to, nil)
		require.NoError(t, err)
		got := map[uint][3]string{}
		for _, e := range rows.Events {
			got[e.ID] = [3]string{e.Amount, detailValue(e.Detail, nftCoinKey), detailValue(e.Detail, nftPriceKey)}
		}
		return got
	}
	require.Equal(t, want, read())
	s.nftCoinsOff = true
	require.Equal(t, map[uint][3]string{10: {"10000000", "", ""}, 11: {"20000000", "", ""}, 12: {"", "", ""}, 13: {"5000000", "", ""}}, read())
	s.nftCoinsOff = false
	stored := ""
	require.NoError(t, s.db.Raw("SELECT amount FROM pg_temp.taxable_events WHERE id = 11").Scan(&stored).Error)
	require.Equal(t, "20000000", stored, "the stored row is untouched")

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, api8949Path+"?address="+apiWallet+"&chain=mainnet&start=2025-12-01&end=2026-01-03", nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	recs, err := csv.NewReader(rr.Body).ReadAll()
	require.NoError(t, err)
	got := []string{}
	for _, r := range recs[1:] {
		got = append(got, strings.Join(r[2:7], " | "))
	}
	require.Equal(t, []string{
		"10 ATOM (paid for an NFT) | 12/30/2025 | 01/02/2026 | 20.00 | 10.00",
		"NFT coll/7 | 01/02/2026 | 01/02/2026 | 37.20 | 20.00",
		"5 ATOM (paid for an NFT) | 12/30/2025 | 01/02/2026 | 10.00 | 5.00",
	}, got)
}

// A report stored by the version before stays as it was built, and this
// version builds its own beside it.
func TestNFTCoinsStoredReportPostgres(t *testing.T) {
	s, wallet, _ := fxHTTPFixture(t)
	at := time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC)
	mint := tax.TaxableEvent{MessageID: 2, SubIndex: 5, Category: apiNFTMint, ToAddr: wallet, Amount: "2000000", Denom: apiUatom, Asset: ncAsset, BlockHeight: 101, Timestamp: at.Add(time.Minute), TxHash: "FXB"}
	require.NoError(t, s.db.Omit(apiMessage).Create(&mint).Error)
	first := waitTaggedPreview(t, s, wallet, nil)
	var before ReportJob
	require.NoError(t, s.db.First(&before).Error)
	require.True(t, strings.HasPrefix(before.Key, "v47|"))
	require.NoError(t, s.db.Model(&ReportJob{}).Where("id = ?", before.ID).UpdateColumns(map[string]any{
		"key": "v46" + strings.TrimPrefix(before.Key, "v47"), apiCSV: "stored by v46",
	}).Error)
	var stored, after ReportJob
	require.NoError(t, s.db.First(&stored, before.ID).Error)
	require.Equal(t, first, waitTaggedPreview(t, s, wallet, nil), "this version builds its own")
	require.NoError(t, s.db.First(&after, before.ID).Error)
	require.Equal(t, stored, after)
	var jobs int64
	require.NoError(t, s.db.Model(&ReportJob{}).Count(&jobs).Error)
	require.EqualValues(t, 2, jobs)
}

// An NFT bought and sold in a block whose transaction order is unknown: the
// purchase still waits for the coins the block brought, and the sale for the
// purchase.
func TestNFTResaleInAnOpenBlock(t *testing.T) {
	at := lotDay("2025-01-01")
	row := func(hash, category, direction string, amount, value int64, asset string) Row {
		return Row{Time: at, TxHash: hash, MessageID: uint(len(hash)), Category: category, Direction: direction, Symbol: apiSymbolATOM, Denom: apiUatom, Amount: d(amount), PriceUSD: d(value / amount), ValueUSD: d(value), Asset: asset}
	}
	sale := row("CCC", apiNFTSale, apiOut, 5, 30, "coll/1")
	buy := row("BB", apiNFTSale, "in", 4, 24, "coll/1")
	reward := row("A", apiReward, "in", 4, 24, "")
	form := Build8949([]Row{sale, buy, reward})
	require.Len(t, form, 2)
	for _, f := range form {
		require.False(t, f.BasisUnknown, f.Description)
		require.Equal(t, "24", f.CostBasis.String(), f.Description)
	}
}

// onlyNFTLines is the lines of NFTs themselves, without those of the coins
// paid for them.
func onlyNFTLines(form []Form8949Row) []Form8949Row {
	var out []Form8949Row
	for _, f := range form {
		if strings.Contains(f.Description, "NFT ") && !strings.Contains(f.Description, "(paid for an NFT)") {
			out = append(out, f)
		}
	}
	return out
}
