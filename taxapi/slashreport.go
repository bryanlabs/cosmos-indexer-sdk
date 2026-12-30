package taxapi

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
)

// How a report shows slash losses (OPS-897). The slashed units always leave
// the wallet's lots. A slash is not a sale or exchange, which 26 USC 1222
// needs for a capital loss, so by default the lots it took are listed on
// their own (GET /slash-losses, slash_losses in Schedule D) and are on
// neither Form 8949 nor in Schedule D's totals. A filer who takes the
// position that the loss is a capital loss asks for slash_losses=form_8949.

const (
	apiSlashLosses        = "slash_losses"
	apiSlashLossesPath    = "/slash-losses"
	slashLossesSeparate   = "separate"
	slashLossesForm8949   = "form_8949"
	headerSlashLossesLeft = "X-Slash-Loss-Lines"
)

// slashOnForm8949 reads slash_losses: separate, the default, or form_8949.
func slashOnForm8949(q url.Values) (bool, error) {
	if len(q[apiSlashLosses]) > 1 {
		return false, assetReviewInputError{fmt.Errorf("slash_losses must be supplied once")}
	}
	switch q.Get(apiSlashLosses) {
	case "", slashLossesSeparate:
		return false, nil
	case slashLossesForm8949:
		return true, nil
	}
	return false, assetReviewInputError{fmt.Errorf("slash_losses must be separate or form_8949")}
}

// splitSlashLosses parts the lines of slashed units from the sales and other
// dispositions, each in its order.
func splitSlashLosses(lines []Form8949Row) (form, slashes []Form8949Row) {
	for _, l := range lines {
		if l.SlashLoss {
			slashes = append(slashes, l)
		} else {
			form = append(form, l)
		}
	}
	return form, slashes
}

// SlashLossSummary is the cost basis slashes took from a wallet in a period.
type SlashLossSummary struct {
	Lines              int             `json:"lines"`
	ShortTermCostBasis decimal.Decimal `json:"short_term_cost_basis"`
	LongTermCostBasis  decimal.Decimal `json:"long_term_cost_basis"`
	UnknownBasisLines  int             `json:"unknown_basis_lines"`
	// OnForm8949 is true when the filer asked for these lines on Form 8949,
	// where the Schedule D totals then include them.
	OnForm8949 bool `json:"on_form_8949"`
}

// slashLossSummary totals the lines as their CSV prints them, nil for none.
func slashLossSummary(lines []Form8949Row, onForm bool) *SlashLossSummary {
	if len(lines) == 0 {
		return nil
	}
	s := &SlashLossSummary{Lines: len(lines), UnknownBasisLines: CountUnknownBasis(lines), OnForm8949: onForm}
	for _, l := range lines {
		_, basis, _ := l.printed()
		if l.LongTerm {
			s.LongTermCostBasis = s.LongTermCostBasis.Add(basis)
		} else {
			s.ShortTermCostBasis = s.ShortTermCostBasis.Add(basis)
		}
	}
	return s
}

// periodDisposals is one wallet's request for its lot lines in a period: the
// Form 8949 lines, the slash lines, which are also on the form when onForm is
// true, and the gift lines, which never are.
type periodDisposals struct {
	addr                 string
	form, slashes, gifts []Form8949Row
	onForm               bool
	sel                  lotSelection
}

// disposalsForRequest answers a bad request itself and then returns false.
func (s *Server) disposalsForRequest(w http.ResponseWriter, r *http.Request) (periodDisposals, bool) {
	q := r.URL.Query()
	d := periodDisposals{addr: q.Get(apiAddress)}
	if d.addr == "" {
		http.Error(w, apiAddressRequired, http.StatusBadRequest)
		return d, false
	}
	chain := chainParam(q.Get(apiChain))
	start, end := dateParam(q.Get(apiStart), time.Time{}), dateParam(q.Get(apiEnd), nowUTC().AddDate(0, 0, 1))
	var err error
	if d.sel, err = lotSelectionFromQuery(q); err == nil {
		d.onForm, err = slashOnForm8949(q)
	}
	if err != nil {
		writeTaxError(w, err)
		return d, false
	}
	rows, joint, err := s.walletRowsForRequest(r, chain, d.addr, s.genesisLotHistoryStart(chain, start), end)
	if err != nil {
		writeTaxError(w, err)
		return d, false
	}
	// One address per response, so every lot here is computed strictly
	// per-wallet. Stamp which one for multi-address reports, which
	// concatenate several of these responses (INF-204). With own transfers
	// the other wallets are read only to carry lots across.
	lines := disposalsInPeriod(form8949ForWalletWith(rows, d.addr, joint, d.sel), start, end)
	lines, d.gifts = splitGifts(lines)
	d.form, d.slashes = splitSlashLosses(lines)
	if d.onForm {
		d.form = lines
	}
	return d, true
}

// handleSlashLosses lists the lots slashes took, whichever way the filer
// reports them.
func (s *Server) handleSlashLosses(w http.ResponseWriter, r *http.Request) {
	d, ok := s.disposalsForRequest(w, r)
	if !ok {
		return
	}
	w.Header().Set("X-Basis-Unknown-Count", strconv.Itoa(CountUnknownBasis(d.slashes)))
	setLotMethodHeaders(w, d.sel)
	if r.URL.Query().Get(apiFormat) == "json" {
		w.Header().Set(apiContentType, apiJSONContentType)
		_ = json.NewEncoder(w).Encode(map[string]any{apiAddress: d.addr, apiSlashLosses: slashLossSummary(d.slashes, d.onForm)})
		return
	}
	w.Header().Set(apiContentType, apiCSVContentType)
	w.Header().Set(apiContentDisposition, "attachment; filename=slash-losses.csv")
	_ = writeSlashLossCSV(w, d.slashes)
}

// writeSlashLossCSV writes one line per lot a slash took units from.
func writeSlashLossCSV(out io.Writer, lines []Form8949Row) error {
	w := csv.NewWriter(out)
	withMethod := false
	for _, l := range lines {
		withMethod = withMethod || l.LotMethod != ""
	}
	header := []string{"Address", "Description of property", "Date acquired", "Date slashed", "Cost basis lost (USD)", "Holding period", "Basis unknown"}
	if withMethod {
		header = append(header, "Lot method")
	}
	_ = w.Write(header)
	for _, l := range lines {
		term := "short-term"
		if l.LongTerm {
			term = "long-term"
		}
		_, basis, _ := l.printed()
		rec := []string{l.Address, l.Description, l.DateAcquired, l.DateSold, basis.StringFixed(2), term, boolStr(l.BasisUnknown)}
		if withMethod {
			rec = append(rec, l.LotMethod)
		}
		_ = w.Write(rec)
	}
	w.Flush()
	return w.Error()
}
