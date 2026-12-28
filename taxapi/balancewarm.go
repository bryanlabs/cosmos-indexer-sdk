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
func (s *Server) prewarmBalancePrices(chain string, meta map[string]DenomMeta, denoms []string, day time.Time) {
	date := day.UTC().Format(apiDateLayout)
	s.oracle.loadBankMetadata()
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
					s.oracle.seedMissingPrice(chain, label.base, date)
					if label.base != denom {
						s.oracle.seedMissingPrice(chain, denom, date)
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
}
