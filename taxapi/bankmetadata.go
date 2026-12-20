package taxapi

import (
	"errors"
	"net/url"
	"time"
)

const bankMetaMissTTL = 5 * time.Minute
const bankMetadataTTL = time.Hour

// Both bank endpoints use exactly the same symbol and maximum-exponent rules.
// In particular, exponent zero alone is unknown, not a decimals guess.
type bankMetadata struct {
	Base       string `json:"base"`
	Symbol     string `json:"symbol"`
	DenomUnits []struct {
		Exponent int `json:"exponent"`
	} `json:"denom_units"`
}

func (m bankMetadata) label(denom string) (DenomMeta, bool) {
	decimals := 0
	for _, u := range m.DenomUnits {
		decimals = max(decimals, u.Exponent)
	}
	if decimals == 0 {
		return DenomMeta{}, false
	}
	symbol := m.Symbol
	if symbol == "" {
		symbol = denom
	}
	return DenomMeta{Symbol: symbol, Decimals: decimals}, true
}

type bankMetaResult struct {
	meta  DenomMeta
	found bool
}

// loadBankMetadata publishes only complete listings. A failed refresh retains
// the last good map and retries in five minutes, with point lookups still
// available. The bulk lock coalesces concurrent loads without blocking prices
// or other Oracle caches during HTTP calls.
func (o *Oracle) loadBankMetadata() {
	o.mu.Lock()
	fresh := time.Now().Before(o.bankBulkNext)
	o.mu.Unlock()
	if fresh || o.nodeREST == "" {
		return
	}
	o.bankBulkMu.Lock()
	defer o.bankBulkMu.Unlock()
	o.mu.Lock()
	fresh = time.Now().Before(o.bankBulkNext)
	o.mu.Unlock()
	if fresh {
		return
	}
	m, err := o.fetchBankMetadata()
	o.mu.Lock()
	defer o.mu.Unlock()
	if err != nil {
		o.bankBulkNext = nowUTC().Add(bankMetaMissTTL)
		return
	}
	o.bankBulk = m
	o.bankBulkNext = nowUTC().Add(bankMetadataTTL)
	// Expired negative entries need not accumulate across listing refreshes.
	for denom, at := range o.bankMiss {
		if time.Since(at) >= bankMetaMissTTL {
			delete(o.bankMiss, denom)
		}
	}
}

func (o *Oracle) fetchBankMetadata() (map[string]DenomMeta, error) {
	m := make(map[string]DenomMeta)
	key := ""
	seen := make(map[string]bool)
	for i := 0; i < 1000; i++ {
		var body struct {
			Metadatas  []bankMetadata `json:"metadatas"`
			Pagination pageResp       `json:"pagination"`
		}
		q := url.Values{apiPaginationLimit: {"1000"}}
		if key != "" {
			q.Set("pagination.key", key)
		}
		if err := o.get(o.nodeREST, "/cosmos/bank/v1beta1/denoms_metadata", q, &body); err != nil {
			return nil, err
		}
		for _, entry := range body.Metadatas {
			if entry.Base != "" {
				if meta, ok := entry.label(entry.Base); ok {
					m[entry.Base] = meta
				}
			}
		}
		key = body.Pagination.NextKey
		if key == "" {
			return m, nil
		}
		if seen[key] {
			break
		}
		seen[key] = true
	}
	return nil, errors.New("bank metadata listing did not finish paging")
}
