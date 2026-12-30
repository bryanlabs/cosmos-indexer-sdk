package taxapi

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/shopspring/decimal"
)

// How a report shows gifts (OPS-897). A transfer the filer sent and tagged
// gift takes the wallet's lots by the report's lot method, but a gift is not
// a sale: nothing was received, so there is no Form 8949 line, no proceeds
// and no gain or loss. The recipient of a gift takes over the giver's basis
// and acquisition date, so the lots given are listed on their own (GET
// /gifts-given, and gifts_given beside the Schedule D totals).

const (
	apiGiftsGiven     = "gifts_given"
	apiGiftsGivenPath = "/gifts-given"
	headerGiftsLeft   = "X-Gift-Lines"

	// giftNote marks a line for coins or an NFT given away.
	giftNote = " (gift, not a sale)"
)

// giftSent reports whether a row is a gift the filer sent: a plain or IBC
// transfer, or an NFT moved without payment, that leaves the wallet and is
// tagged gift. The tag on any other row leaves its treatment as it is: a swap
// leg, an NFT sale or a fee was given for something, so it is not a gift.
func giftSent(r Row) bool {
	return r.UserTag == TagGift && r.Direction == apiOut &&
		(r.Category == apiTransfer || r.Category == flowIBCOut || r.Category == apiNFTTransfer)
}

// GiftLine names the gift a lot line belongs to.
type GiftLine struct {
	TxHash string
	To     string
	Asset  string
	Amount string
}

// giftLine is the line of one lot, or part of one, a gift took.
func giftLine(r Row, amount decimal.Decimal, asset, desc, acquired string, cost decimal.Decimal, longTerm, basisUnknown bool) Form8949Row {
	return Form8949Row{
		Description:  desc + giftNote,
		DateAcquired: acquired,
		DateSold:     r.Time.UTC().Format(apiUSDateLayout),
		CostBasis:    cost,
		LongTerm:     longTerm,
		BasisUnknown: basisUnknown,
		Gift:         &GiftLine{TxHash: r.TxHash, To: r.To, Asset: asset, Amount: amount.String()},
	}
}

// giveNFT takes the lot of an NFT given away. An NFT with no recorded mint or
// purchase, or one that came from Stargaze, has an unknown basis.
func (e *engine8949) giveNFT(r Row) {
	k := e.key(r, r.Asset)
	desc, one := "NFT "+r.Asset, decimal.NewFromInt(1)
	q := e.nftLots[k]
	if len(q) == 0 {
		e.out = append(e.out, giftLine(r, one, r.Asset, desc+basisUnknownNote, apiVariousDates, decimal.Zero, false, true))
		return
	}
	l := q[0]
	e.nftLots[k] = q[1:]
	if l.basisUnknown {
		e.out = append(e.out, giftLine(r, one, r.Asset, desc+stargazeBasisNote, apiVariousDates, decimal.Zero, false, true))
		return
	}
	if l.userPriced {
		desc += userReceiptPriceNote
	}
	e.out = append(e.out, giftLine(r, one, r.Asset, desc, l.date.UTC().Format(apiUSDateLayout), l.cost, lotLongTerm(r.Time, l), false))
}

// splitGifts parts the lines of gifts from the rest, each in its order.
func splitGifts(lines []Form8949Row) (rest, gifts []Form8949Row) {
	for _, l := range lines {
		if l.Gift != nil {
			gifts = append(gifts, l)
		} else {
			rest = append(rest, l)
		}
	}
	return rest, gifts
}

// GiftsGivenSummary is the cost basis that went to recipients of a wallet's
// gifts in a period.
type GiftsGivenSummary struct {
	Lines             int             `json:"lines"`
	CostBasis         decimal.Decimal `json:"cost_basis"`
	UnknownBasisLines int             `json:"unknown_basis_lines"`
}

// giftsGivenSummary totals the lines as their CSV prints them, nil for none.
func giftsGivenSummary(lines []Form8949Row) *GiftsGivenSummary {
	if len(lines) == 0 {
		return nil
	}
	s := &GiftsGivenSummary{Lines: len(lines), UnknownBasisLines: CountUnknownBasis(lines)}
	for _, l := range lines {
		_, basis, _ := l.printed()
		s.CostBasis = s.CostBasis.Add(basis)
	}
	return s
}

// giftGiven is one lot of a gift as the list gives it. CostBasis is empty
// where the basis is unknown, never 0.
type giftGiven struct {
	Address      string `json:"address"`
	Description  string `json:"description"`
	Asset        string `json:"asset"`
	Amount       string `json:"amount"`
	DateGiven    string `json:"date_given"`
	DateAcquired string `json:"date_acquired"`
	CostBasis    string `json:"cost_basis"`
	BasisUnknown bool   `json:"basis_unknown"`
	To           string `json:"to"`
	TxHash       string `json:"tx_hash"`
	ChainID      string `json:"chain_id,omitempty"`
	LotMethod    string `json:"lot_method,omitempty"`
}

func giftsGiven(lines []Form8949Row) []giftGiven {
	out := make([]giftGiven, 0, len(lines))
	for _, l := range lines {
		g := giftGiven{
			Address: l.Address, Description: l.Description, Asset: l.Gift.Asset, Amount: l.Gift.Amount,
			DateGiven: l.DateSold, DateAcquired: l.DateAcquired, BasisUnknown: l.BasisUnknown,
			To: l.Gift.To, TxHash: l.Gift.TxHash, ChainID: l.ChainID, LotMethod: l.LotMethod,
		}
		if !l.BasisUnknown {
			_, basis, _ := l.printed()
			g.CostBasis = basis.StringFixed(2)
		}
		out = append(out, g)
	}
	return out
}

// handleGiftsGiven lists the lots of the wallet's gifts in the period.
func (s *Server) handleGiftsGiven(w http.ResponseWriter, r *http.Request) {
	d, ok := s.disposalsForRequest(w, r)
	if !ok {
		return
	}
	w.Header().Set("X-Basis-Unknown-Count", strconv.Itoa(CountUnknownBasis(d.gifts)))
	setLotMethodHeaders(w, d.sel)
	if r.URL.Query().Get(apiFormat) == "json" {
		w.Header().Set(apiContentType, apiJSONContentType)
		_ = json.NewEncoder(w).Encode(map[string]any{apiAddress: d.addr, apiGiftsGiven: giftsGivenSummary(d.gifts), "lots": giftsGiven(d.gifts)})
		return
	}
	w.Header().Set(apiContentType, apiCSVContentType)
	w.Header().Set(apiContentDisposition, "attachment; filename=gifts-given.csv")
	_ = writeGiftsGivenCSV(w, d.gifts)
}

// writeGiftsGivenCSV writes one line per lot a gift took units from.
func writeGiftsGivenCSV(out io.Writer, lines []Form8949Row) error {
	w := csv.NewWriter(out)
	withChain, withMethod := false, false
	for _, l := range lines {
		withChain = withChain || l.ChainID != ""
		withMethod = withMethod || l.LotMethod != ""
	}
	header := []string{"Address", "Description of property", "Asset", "Amount", "Date given", "Date acquired", "Cost basis (USD)", "Basis unknown", "Recipient", "Tx hash"}
	if withChain {
		header = append(header, "Chain ID")
	}
	if withMethod {
		header = append(header, "Lot method")
	}
	_ = w.Write(header)
	for _, g := range giftsGiven(lines) {
		rec := []string{g.Address, g.Description, spreadsheetLabel(g.Asset), g.Amount, g.DateGiven, g.DateAcquired, g.CostBasis, boolStr(g.BasisUnknown), g.To, g.TxHash}
		if withChain {
			rec = append(rec, g.ChainID)
		}
		if withMethod {
			rec = append(rec, g.LotMethod)
		}
		_ = w.Write(rec)
	}
	w.Flush()
	return w.Error()
}
