package taxapi

import (
	"sync"
	"time"
)

// Kept separate from report warming. The Oracle-wide slots also bound aggregate
// balance warming across simultaneous requests, not just a single wallet.
const balancePriceWarmConcurrency = 32

// prewarmBalancePrices warms metadata, traces and both buildRow price keys.
// Raw denoms are distinct within a request; different trace paths resolving to
// the same base share one price lookup. Final lines still use buildRow, so
// identity flags, quantities, missing values and source selection are unchanged.
//
// It returns each denom's label when the bank metadata listing is loaded. The
// label then equals the one buildRow would make: its point fallback answers
// from the same permanent cache and listing, and a denom missing from both is
// the short miss recorded here, so buildRow reuses it instead of labelling
// every denom a second time. Without a listing it returns nil and buildRow
// labels each denom with its point fallback as before.
func (s *Server) prewarmBalancePrices(chain string, meta map[string]DenomMeta, denoms []string, day time.Time) *balanceLabels {
	date := day.UTC().Format(apiDateLayout)
	s.oracle.loadBankMetadata()
	s.oracle.mu.Lock()
	listed := len(s.oracle.bankBulk) > 0
	s.oracle.mu.Unlock()
	var labels *balanceLabels
	if listed {
		labels = &balanceLabels{index: make(map[string]int, len(denoms)), labels: make([]denomLabel, len(denoms))}
		for i, d := range denoms {
			labels.index[d] = i
		}
	}
	type result struct {
		once  sync.Once
		found bool
	}
	var prices sync.Map
	price := func(denom string) bool {
		v, _ := prices.LoadOrStore(denom, &result{})
		r := v.(*result)
		r.once.Do(func() { _, _, r.found = s.oracle.PriceAtSource(chain, denom, date) })
		return r.found
	}
	jobs := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < min(balancePriceWarmConcurrency, len(denoms)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for denom := range jobs {
				s.oracle.balanceWarm <- struct{}{}
				label := s.labelDenomUsing(chain, meta, denom, s.oracle.BankMetaListingOnly)
				if labels != nil {
					labels.labels[labels.index[denom]] = label
				}
				known := false
				for _, d := range []string{label.base, denom} {
					if _, ok := meta[d]; ok {
						known = true
						break
					}
					if _, ok := fixedUSDStablecoinPrice(chain, d); ok {
						known = true
						break
					}
				}
				if !known || label.flagged() {
					// An unlisted denom's miss is proved again by this
					// listing on every request, so it is renewed rather
					// than asked of the oracle once it ages out.
					s.oracle.seedMissingPrice(chain, meta, label.base, date, !known)
					if label.base != denom {
						s.oracle.seedMissingPrice(chain, meta, denom, date, !known)
					}
					<-s.oracle.balanceWarm
					continue
				}
				if !price(label.base) && label.base != denom {
					price(denom)
				}
				if zone, ok := strideVoucherZone(chain, denom); ok && s.oracle.stride.applies(zone.name, date) {
					price(zone.underlying)
				}
				<-s.oracle.balanceWarm
			}
		}()
	}
	for _, denom := range denoms {
		jobs <- denom
	}
	close(jobs)
	wg.Wait()
	return labels
}

// balanceLabels are the labels prewarmBalancePrices made, by denom.
type balanceLabels struct {
	index  map[string]int
	labels []denomLabel
}

func (b *balanceLabels) get(denom string) (denomLabel, bool) {
	if b == nil {
		return denomLabel{}, false
	}
	i, ok := b.index[denom]
	if !ok {
		return denomLabel{}, false
	}
	return b.labels[i], true
}
