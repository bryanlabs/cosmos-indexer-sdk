package taxapi

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Lot selection (OPS-893, LOT-SELECTION.md). Every report identifies the
// lots a disposal takes, wallet by wallet (Rev. Proc. 2024-28), by one
// method chosen when the report is created: FIFO, the default, or HIFO, a
// standing specific identification that takes the lots of highest cost per
// unit first. HIFO applies to disposals on or after its effective date
// (lot_method_since); every earlier disposal is identified FIFO, so a period
// already filed or closed under FIFO keeps its lines and the lots it left.
//
// The method decides only which lots a disposal takes. Own transfers still
// carry the sender's lots FIFO with their dates and basis, reward moves
// take the reward lot of their message, an NFT is its own lot, and no lot
// is ever pooled across wallets.

const (
	apiLotMethod      = "lot_method"
	apiLotMethodSince = "lot_method_since"
	lotMethodFIFO     = "fifo"
	lotMethodHIFO     = "hifo"
)

// lotSelection is a report's lot method. The zero value is FIFO, which runs
// exactly the engines' FIFO code.
type lotSelection struct {
	method string
	since  time.Time
}

// fifo reports whether every disposal is identified FIFO.
func (s lotSelection) fifo() bool { return s.method == "" || s.method == lotMethodFIFO }

// hifoAt reports whether a disposal at sold is identified HIFO.
func (s lotSelection) hifoAt(sold time.Time) bool {
	return s.method == lotMethodHIFO && !sold.UTC().Before(s.since)
}

// methodAt is the method that identified a disposal at sold, as its Form
// 8949 line records it, or "" for a FIFO report, whose lines stay as they
// were before lot methods existed.
func (s lotSelection) methodAt(sold time.Time) string {
	if s.fifo() {
		return ""
	}
	if s.hifoAt(sold) {
		return lotMethodHIFO
	}
	return lotMethodFIFO
}

// keySuffix is the selection's part of a cached report's key: none for
// FIFO, so a FIFO report keeps the key it had before lot methods existed.
func (s lotSelection) keySuffix() string {
	if s.fifo() {
		return ""
	}
	return "|lots:" + s.method + ":" + s.since.Format(apiDateLayout)
}

// fields is the selection as a response names it: nothing for FIFO, so a
// FIFO response keeps its shape.
func (s lotSelection) fields() map[string]string {
	if s.fifo() {
		return nil
	}
	return map[string]string{apiLotMethod: s.method, apiLotMethodSince: s.since.Format(apiDateLayout)}
}

// lotSelectionFromQuery reads lot_method and lot_method_since. lot_method is
// fifo or hifo, fifo when absent. HIFO needs lot_method_since, the first day
// it identifies disposals on, so a report never re-identifies a disposal of
// a period filed before the method was chosen; FIFO takes none.
func lotSelectionFromQuery(q url.Values) (lotSelection, error) {
	for _, k := range []string{apiLotMethod, apiLotMethodSince} {
		if len(q[k]) > 1 {
			return lotSelection{}, assetReviewInputError{fmt.Errorf("%s must be supplied once", k)}
		}
	}
	method := strings.ToLower(strings.TrimSpace(q.Get(apiLotMethod)))
	since := strings.TrimSpace(q.Get(apiLotMethodSince))
	switch method {
	case "", lotMethodFIFO:
		if since != "" {
			return lotSelection{}, assetReviewInputError{fmt.Errorf("lot_method_since applies only to lot_method=hifo")}
		}
		return lotSelection{}, nil
	case lotMethodHIFO:
		if since == "" {
			return lotSelection{}, assetReviewInputError{fmt.Errorf("lot_method=hifo needs lot_method_since, the first day HIFO identifies disposals (YYYY-MM-DD)")}
		}
		t, err := time.Parse(apiDateLayout, since)
		if err != nil {
			return lotSelection{}, assetReviewInputError{fmt.Errorf("lot_method_since must be a date (YYYY-MM-DD)")}
		}
		return lotSelection{method: lotMethodHIFO, since: t}, nil
	}
	return lotSelection{}, assetReviewInputError{fmt.Errorf("lot_method must be fifo or hifo")}
}

// pick is the index in q, a FIFO-ordered queue of one wallet's lots of one
// asset, of the lot a disposal at sold takes next. FIFO takes the front.
func (s lotSelection) pick(q []lot, sold time.Time) int {
	if !s.hifoAt(sold) {
		return 0
	}
	return highestCostLot(q, sold)
}

// highestCostLot is HIFO's choice in q. Lots acquired on or before sold
// with a known basis go first, highest cost per unit first; lots of one
// cost go in queue order, acquisition date and then tie, the order FIFO
// takes them. Lots of unknown basis go after every lot of known basis, in
// queue order: their receipt-time price is no cost the person can stand
// behind, so HIFO never ranks them by it, and their lines stay marked basis
// unknown with no basis, never a basis of zero taken as known. A lot dated
// after the sale (a backdated basis, or an acquisition later in the same
// block) goes last, in queue order, as FIFO would reach it.
func highestCostLot(q []lot, sold time.Time) int {
	best, bestTier := 0, 3
	for i, l := range q {
		tier := 0
		switch {
		case l.date.After(sold):
			tier = 2
		case l.basisUnknown:
			tier = 1
		}
		if tier < bestTier || tier == 0 && bestTier == 0 && l.cost.GreaterThan(q[best].cost) {
			best, bestTier = i, tier
		}
	}
	return best
}

// takeLot drops q[i], whole, from q. Taking the front is q[1:], as FIFO has
// always done; taking another lot copies the rest, so no other queue that
// shares q's array sees the change.
func takeLot(q []lot, i int) []lot {
	if i == 0 {
		return q[1:]
	}
	out := make([]lot, 0, len(q)-1)
	out = append(out, q[:i]...)
	return append(out, q[i+1:]...)
}

// setLotMethodHeaders names a lot method other than FIFO on a response, so
// a CSV download carries it too. A FIFO response has no such header.
func setLotMethodHeaders(w http.ResponseWriter, s lotSelection) {
	if s.fifo() {
		return
	}
	w.Header().Set("X-Lot-Method", s.method)
	w.Header().Set("X-Lot-Method-Since", s.since.Format(apiDateLayout))
}
