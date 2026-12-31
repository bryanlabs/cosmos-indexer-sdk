package taxapi

import (
	"encoding/csv"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

const giftTestHash = "GIFTTX"

// giftSend is a send of ATOM; tag it with withTag.
func giftSend(day, qty, price string) Row {
	r := lotRow(day, apiTransfer, apiOut, apiSymbolATOM, qty, price)
	r.TxHash, r.To = giftTestHash, "recipient"
	return r
}

func withTag(r Row, tag string) Row {
	r.UserTag = tag
	return r
}

// giftLots is the list a report gives, "amount acquired basis unknown" a lot.
func giftLots(lines []Form8949Row) []string {
	_, gifts := splitGifts(lines)
	out := []string{}
	for _, g := range giftsGiven(gifts) {
		basis := g.CostBasis
		if g.BasisUnknown {
			basis = "unknown"
		}
		out = append(out, g.Amount+" "+g.Asset+" "+g.DateAcquired+" "+basis)
	}
	return out
}

func giftHistory() []Row {
	return []Row{
		lotRow("2023-01-10", apiReward, "in", apiSymbolATOM, "10", "8"),
		lotRow("2024-01-10", apiReward, "in", apiSymbolATOM, "10", "12"),
		lotRow("2025-01-10", apiTransfer, "in", apiSymbolATOM, "10", "9"),
	}
}

// A gift takes whole and partial lots in the report's order, leaves the
// form, and the next sale and the open lots are those of the same send
// untagged.
func TestGiftSentTakesLotsWithoutASale(t *testing.T) {
	send := giftSend("2025-02-01", "14.5", "9")
	sale := lotRow("2025-03-01", apiTransfer, apiOut, apiSymbolATOM, "8", "10")
	for _, tc := range []struct {
		name string
		sel  lotSelection
		want []string
		form []string
	}{
		{"fifo", lotSelection{}, []string{"10 ATOM 01/10/2023 80.00", "4.5 ATOM 01/10/2024 54.00"},
			[]string{"01/10/2024 55.00 66.00", "01/10/2025 25.00 0.00"}},
		{"hifo", lsHIFO(lotDay("2025-01-01")), []string{"10 ATOM 01/10/2024 120.00", "4.5 ATOM 01/10/2023 36.00"},
			[]string{"01/10/2023 55.00 44.00", "01/10/2025 25.00 0.00"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			untagged := append(giftHistory(), send, sale)
			gift := append(giftHistory(), withTag(send, TagGift), sale)
			lines := build8949With(gift, false, tc.sel)
			form, gifts := splitGifts(lines)
			require.Equal(t, tc.want, giftLots(lines))
			got := []string{}
			for _, l := range form {
				p, b, _ := l.printed()
				got = append(got, l.DateAcquired+" "+p.StringFixed(2)+" "+b.StringFixed(2))
			}
			require.Equal(t, tc.form, got)
			for _, g := range gifts {
				require.True(t, g.Proceeds.IsZero() && g.GainLoss.IsZero())
				require.False(t, g.ProceedsUnknown)
				require.Equal(t, "02/01/2025", g.DateSold)
				require.Equal(t, giftTestHash, g.Gift.TxHash)
				require.Equal(t, "recipient", g.Gift.To)
			}

			// The same lots as the untagged send, whose own lines are the only
			// ones that go.
			before := build8949With(untagged, false, tc.sel)
			require.Len(t, before, len(lines))
			for i := range before {
				require.Equal(t, before[i].DateAcquired, lines[i].DateAcquired)
				require.Equal(t, before[i].CostBasis.String(), lines[i].CostBasis.String())
				if lines[i].Gift == nil {
					require.Equal(t, before[i], lines[i])
				}
			}
			end := lotDay("2025-12-31")
			require.Equal(t, positionsAsOfWith(untagged, end, false, tc.sel).positions("", noPrice),
				positionsAsOfWith(gift, end, false, tc.sel).positions("", noPrice))
		})
	}
}

// Coins of unknown cost are given with an unknown basis, never 0, and a gift
// beyond the wallet's lots says so. A day without a price does not matter.
func TestGiftSentOfUnknownCost(t *testing.T) {
	rows := append(giftHistory(), withTag(giftSend("2025-02-01", "35", ""), TagGift))
	lines := Build8949(rows)
	form, gifts := splitGifts(lines)
	require.Empty(t, form)
	require.Equal(t, []string{"10 ATOM 01/10/2023 80.00", "10 ATOM 01/10/2024 120.00", "10 ATOM 01/10/2025 unknown", "5 ATOM Various unknown"}, giftLots(lines))
	s := giftsGivenSummary(gifts)
	require.Equal(t, 4, s.Lines)
	require.Equal(t, "200", s.CostBasis.String())
	require.Equal(t, 2, s.UnknownBasisLines)
	require.Zero(t, CountUnknownProceeds(gifts))
	require.Nil(t, giftsGivenSummary(nil))

	// A basis the filer entered on the send itself is the basis given.
	own := withTag(giftSend("2025-02-01", "4", "9"), TagGift)
	basis, acquired := decimal.RequireFromString("33"), lotDay("2022-05-01")
	own.ManualBasisUSD, own.ManualAcquiredDate = &basis, &acquired
	lines = Build8949(append(giftHistory(), own))
	require.Equal(t, []string{"4 ATOM 05/01/2022 33.00"}, giftLots(lines))
	require.Len(t, lines, 1)
}

// A tag on the whole transaction reaches the send and leaves the network fee
// as it was. An IBC transfer is a gift too.
func TestGiftTagLeavesTheFee(t *testing.T) {
	for _, category := range []string{apiTransfer, flowIBCOut} {
		send := giftSend("2025-02-01", "3", "9")
		send.Category = category
		fee := lotRow("2025-02-01", apiFee, apiOut, apiSymbolATOM, "0.5", "9")
		fee.TxHash = giftTestHash
		rows := append(giftHistory(), send, fee)
		feeLine := func(rows []Row) Form8949Row {
			form, _ := splitGifts(Build8949(rows))
			for _, l := range form {
				if strings.HasPrefix(l.Description, "0.5 ") {
					return l
				}
			}
			t.Fatal("no fee line")
			return Form8949Row{}
		}
		before := feeLine(rows)
		gift := ApplyTags(append([]Row(nil), rows...), UserTags{giftTestHash: TagGift})
		require.Equal(t, before, feeLine(gift))
		form, gifts := splitGifts(Build8949(gift))
		require.Len(t, form, 1)
		require.Len(t, gifts, 1)
	}
}

// The tag changes no line where something was given for the coins, where the
// row is no transfer, on a receipt, or where it is another tag. Lost stays a
// disposal at market value.
func TestGiftTagOnOtherRowsChangesNoLine(t *testing.T) {
	for _, category := range []string{apiSwap, TagExpense, apiSlashLoss, string(tax.CategoryGovDepositBurn)} {
		r := lotRow("2025-02-01", category, apiOut, apiSymbolATOM, "4", "9")
		require.Equal(t, Build8949(append(giftHistory(), r)), Build8949(append(giftHistory(), withTag(r, TagGift))), category)
	}
	nft := Row{Time: lotDay("2025-02-01"), Category: apiNFTSale, Direction: apiOut, Asset: "coll/1", ValueUSD: d(3)}
	require.Equal(t, Build8949([]Row{nft}), Build8949([]Row{withTag(nft, TagGift)}))

	send := giftSend("2025-02-01", "4", "9")
	for _, tag := range []string{TagLost, TagPayment, TagExpense} {
		require.Equal(t, Build8949(append(giftHistory(), send)), Build8949(append(giftHistory(), withTag(send, tag))), tag)
	}
	requireLines(t, []wantLine{{"4 ATOM", "01/10/2023", "36.00", "32.00", "4.00", true, false, false}}, append(giftHistory(), withTag(send, TagLost)))

	received := withTag(lotRow("2025-02-01", apiTransfer, "in", apiSymbolATOM, "4", "9"), TagGift)
	require.False(t, giftSent(received))
	requireLines(t, []wantLine{{"4 ATOM" + basisUnknownNote, "02/01/2025", "20.00", "0.00", "20.00", false, true, false}},
		[]Row{received, lotRow("2025-03-01", apiTransfer, apiOut, apiSymbolATOM, "4", "5")})
}

func TestGiftOfAnNFT(t *testing.T) {
	nft := func(day, category, direction, value string) Row {
		return Row{Time: lotDay(day), Category: category, Direction: direction, Asset: "coll/1", Amount: d(1), ValueUSD: decimal.RequireFromString(value), TxHash: giftTestHash, To: "recipient"}
	}
	buy, give := nft("2024-01-10", apiNFTSale, "in", "40"), withTag(nft("2025-02-01", apiNFTTransfer, apiOut, "0"), TagGift)
	lines := Build8949([]Row{buy, give})
	require.Equal(t, []string{"1 coll/1 01/10/2024 40.00"}, giftLots(lines))
	require.Len(t, onlyNFTLines(lines), 1)
	require.Len(t, lines, 2, "the gift and the coin paid for the NFT")

	// Without the tag the move is a record only, and the lot stays.
	sale := nft("2025-03-01", apiNFTSale, apiOut, "50")
	form := onlyNFTLines(Build8949([]Row{buy, withTag(give, ""), sale}))
	require.Len(t, form, 1)
	require.Equal(t, "40", form[0].CostBasis.String())
	// With it the lot is gone, so an NFT bought back later has its own.
	again := nft("2025-02-15", apiNFTSale, "in", "45")
	form, _ = splitGifts(Build8949([]Row{buy, give, again, sale}))
	form = onlyNFTLines(form)
	require.Len(t, form, 1)
	require.Equal(t, "45", form[0].CostBasis.String())

	// No recorded purchase, and an NFT that came from Stargaze.
	require.Equal(t, []string{"1 coll/1 Various unknown"}, giftLots(Build8949([]Row{give})))
	mint := nft("2024-06-01", apiNFTTransfer, "in", "0")
	mint.RewardTrigger = tax.TriggerStargazeMigration
	lines = Build8949([]Row{mint, give})
	require.Equal(t, []string{"1 coll/1 Various unknown"}, giftLots(lines))
	require.Contains(t, lines[0].Description, "Stargaze")
}

// In a report over two wallets of one owner a gift takes the sender's lots
// only, and its transfer is never paired.
func TestGiftInAReportOfSeveralWallets(t *testing.T) {
	at := ownDay1.AddDate(0, 0, 10)
	gift := ownLeg(ownWalletA, ownWalletA, ownOutside, "GIFT", at, 4, 3)
	gift.UserTag = TagGift
	rows := MarkOwnTransfers([]Row{
		ownReward(ownWalletA, ownDay1, 10, 5, 1),
		ownReward(ownWalletB, ownDay1, 10, 7, 2),
		gift,
	}, ownTwoWallets())
	form, gifts := splitGifts(form8949ForWallet(rows, ownWalletA, true))
	require.Empty(t, form)
	require.Len(t, gifts, 1)
	require.Equal(t, ownWalletA, gifts[0].Address)
	require.Equal(t, "20", gifts[0].CostBasis.String())
	require.Empty(t, form8949ForWallet(rows, ownWalletB, true))
}

// No export says sale for a gift: each names it a gift in its own words.
func TestGiftInExports(t *testing.T) {
	send := giftSend("2025-02-01", "3", "9")
	send.Denom = apiUatom
	export := func(format string, r Row) (map[string]string, string) {
		var b strings.Builder
		require.NoError(t, WriteCSV(&b, format, []Row{r}))
		recs, err := csv.NewReader(strings.NewReader(b.String())).ReadAll()
		require.NoError(t, err)
		require.Len(t, recs, 2, format)
		cells := map[string]string{}
		for i, h := range recs[0] {
			cells[h] = recs[1][i]
		}
		return cells, b.String()
	}
	for _, tc := range []struct{ format, column, want string }{
		{apiKoinly, "Label", "gift"},
		{apiCointracker, "Tag", "gift"},
		{apiCoinledger, apiTypeHeader, "Gift"},
		{apiCryptotaxcalculator, apiTypeHeader, "outgoing-gift"},
		{apiCryptio, apiNote, "transfer | user_tag=gift"},
		{apiBitwave, apiCategory, "transfer | user_tag=gift"},
		{apiGeneric, "taxable", apiFalse},
		{apiGeneric, "user_tag", "gift"},
	} {
		cells, text := export(tc.format, withTag(send, TagGift))
		require.Equal(t, tc.want, cells[tc.column], tc.format)
		require.NotContains(t, strings.ToLower(text), "sale", tc.format)
		require.NotContains(t, strings.ToLower(text), "sell", tc.format)
	}
	cells, _ := export(apiGeneric, send)
	require.Equal(t, "true", cells["taxable"])

	// The journal moves the coins to Gifts and books no gain line.
	lines, err := BuildJournal(append(giftHistory(), withTag(send, TagGift)), func(string) string { return "" })
	require.NoError(t, err)
	accounts := []string{}
	for _, l := range lines {
		if l.TxHash == giftTestHash {
			accounts = append(accounts, l.Account)
		}
	}
	require.Len(t, accounts, 2)
	require.Contains(t, accounts, acctGifts)
}

func TestGiftTagText(t *testing.T) {
	text := map[string]string{}
	for _, v := range TagVocabulary() {
		text[v[apiTag]] = v[apiTreatment]
	}
	require.Contains(t, text[TagGift], "no Form 8949 line, proceeds or gain")
	require.Contains(t, text[TagLost], "A disposal at fair market value on Form 8949, the same as an untagged send")
}

// Through the API: the form, Schedule D and the list agree, whichever way
// slashes are reported, and nothing outside the period is listed. A report
// job stored by the version before stays as it was stored when this version
// builds its own.
func TestGiftReportsPostgres(t *testing.T) {
	s, wallet, _ := fxHTTPFixture(t)
	at := time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC)
	sent := tax.TaxableEvent{MessageID: 2, SubIndex: 5, Category: apiTransfer, FromAddr: wallet, ToAddr: testAddress(t, 73), Amount: "2000000", Denom: apiUatom, BlockHeight: 101, Timestamp: at.Add(time.Minute), TxHash: "FXB"}
	require.NoError(t, s.db.Omit(apiMessage).Create(&sent).Error)
	q := url.Values{apiAddress: {wallet}, apiStart: {"2026-05-20"}, apiEnd: {"2026-05-23"}, "api_key": {"fx-fixture-only"}}
	sched := func() ScheduleD {
		var sd ScheduleD
		require.NoError(t, json.Unmarshal(fxHTTPCall(t, s, apiScheduleD, q).Body.Bytes(), &sd))
		return sd
	}
	untagged := fxHTTPCall(t, s, api8949Path, q)
	require.Equal(t, 3, strings.Count(untagged.Body.String(), "\n"), "two lots sold")
	require.Empty(t, untagged.Header().Get(headerGiftsLeft))
	require.Equal(t, "4", sched().ShortTermProceeds.String())
	require.NotContains(t, fxHTTPCall(t, s, apiScheduleD, q).Body.String(), apiGiftsGiven, "a wallet with no gift keeps its answer")
	require.Equal(t, 1, strings.Count(fxHTTPCall(t, s, apiGiftsGivenPath, q).Body.String(), "\n"), "the header alone")

	q.Set(apiTags, `{"FXB":"gift"}`)
	for _, slashes := range []string{slashLossesSeparate, slashLossesForm8949} {
		q.Set(apiSlashLosses, slashes)
		res := fxHTTPCall(t, s, api8949Path, q)
		require.Equal(t, 1, strings.Count(res.Body.String(), "\n"), res.Body.String())
		require.Equal(t, "2", res.Header().Get(headerGiftsLeft))
		sd := sched()
		require.True(t, sd.ShortTermProceeds.IsZero() && sd.NetGainLoss.IsZero() && sd.ShortTermCostBasis.IsZero())
		require.NotNil(t, sd.GiftsGiven)
		require.Equal(t, 2, sd.GiftsGiven.Lines)
		require.Equal(t, "4", sd.GiftsGiven.CostBasis.String())
	}
	recs, err := csv.NewReader(fxHTTPCall(t, s, apiGiftsGivenPath, q).Body).ReadAll()
	require.NoError(t, err)
	require.Len(t, recs, 3)
	total := decimal.Zero
	for _, r := range recs[1:] {
		total = total.Add(decimal.RequireFromString(r[slices.Index(recs[0], "Amount")]))
		require.Equal(t, "05/21/2026", r[slices.Index(recs[0], "Date given")])
		require.Equal(t, "05/20/2026", r[slices.Index(recs[0], "Date acquired")])
		require.Equal(t, sent.ToAddr, r[slices.Index(recs[0], "Recipient")])
	}
	require.Equal(t, "2", total.String())
	q.Set(apiFormat, "json")
	var list struct {
		Summary GiftsGivenSummary `json:"gifts_given"`
		Lots    []giftGiven       `json:"lots"`
	}
	require.NoError(t, json.Unmarshal(fxHTTPCall(t, s, apiGiftsGivenPath, q).Body.Bytes(), &list))
	require.Equal(t, 2, list.Summary.Lines)
	require.Len(t, list.Lots, 2)
	q.Del(apiFormat)
	q.Set(apiStart, "2026-05-22")
	require.Equal(t, 1, strings.Count(fxHTTPCall(t, s, apiGiftsGivenPath, q).Body.String(), "\n"), "outside the period")

	// A stored job of the version before.
	tags := UserTags{"FXB": TagGift}
	var before ReportJob
	first := waitTaggedPreview(t, s, wallet, tags)
	require.NoError(t, s.db.First(&before).Error)
	require.True(t, strings.HasPrefix(before.Key, MethodologyVersion+"|"))
	require.NoError(t, s.db.Model(&ReportJob{}).Where("id = ?", before.ID).UpdateColumns(map[string]any{
		"key": "v44" + strings.TrimPrefix(before.Key, MethodologyVersion), apiCSV: "stored by v44",
	}).Error)
	var stored, after ReportJob
	require.NoError(t, s.db.First(&stored, before.ID).Error)
	require.Equal(t, first, waitTaggedPreview(t, s, wallet, tags), "this version builds its own")
	require.NoError(t, s.db.First(&after, before.ID).Error)
	require.Equal(t, stored, after)
	var jobs int64
	require.NoError(t, s.db.Model(&ReportJob{}).Count(&jobs).Error)
	require.EqualValues(t, 2, jobs)
}
