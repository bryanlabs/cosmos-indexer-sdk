// Package taxapi serves taxable-event queries + exports (CSV for the major tax
// platforms, plus a basic IRS 8949) over the data the tax indexer writes,
// enriched with USD pricing + denom resolution from the wasm-indexer oracle.
package taxapi

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// DenomMeta is the symbol + decimals for a base denom, from the oracle's
// /denoms endpoint (chain-registry + scraped IBC traces).
type DenomMeta struct {
	Symbol   string
	Decimals int
	// Verified marks a chain-registry asset; CoingeckoID is its price
	// mapping. Base is the denom on its origin chain (see lookalike.go).
	Verified    bool
	CoingeckoID string
	Base        string
}

// Oracle is a thin client for the wasm-indexer price/denom API, with a fallback
// to the chain's own bank module for denom metadata the oracle doesn't have.
type Oracle struct {
	base     string
	nodeREST string // chain REST API host for the denoms_metadata fallback; "" disables it
	http     *http.Client

	mu           sync.Mutex
	denoms       map[string]map[string]DenomMeta // chain -> denom -> meta (cached)
	at           map[string]time.Time
	bank         map[string]DenomMeta // successful point lookups (cached, no TTL)
	bankMiss     map[string]time.Time
	bankBulk     map[string]DenomMeta
	bankBulkNext time.Time
	bankBulkMu   sync.Mutex
	lookups      singleflight.Group
	balanceWarm  chan struct{}
	prices       map[string]priceCacheEntry      // "chain|denom|date" -> price (cached; see PriceAt)
	denomTraces  map[string]denomTraceCacheEntry // ibc hash -> trace (cached; see DenomTrace)
	official     map[string]officialIndexEntry   // chain -> listed symbols of the cached denoms map
	stride       strideConfig

	validatorMu     sync.Mutex
	validators      map[string]string
	validatorStatus map[string]string // operator -> bonded | unbonding | unbonded | jailed
	validatorsAt    time.Time
}

// priceMissTTL bounds how long a "no price found" result is trusted before
// PriceAt retries the oracle: a miss might just mean the oracle had not caught
// up yet, so it is worth a retry rather than a permanent no.
const priceMissTTL = 5 * time.Minute

// priceUnsettledTTL bounds how long a found price that may still be revised
// is reused before PriceAt asks the oracle again. It is long enough for one
// report to reuse a day's price across its rows and short enough that a
// revised price reaches every later report.
const priceUnsettledTTL = 10 * time.Minute

// priceSettleAfter is how long after a day ends its price is taken as final.
// The oracle refetches each asset from two days before its newest stored day
// on every refresh (six hours apart), so a day is last rewritten by the first
// refresh three days after it. A week leaves room for an oracle that was down
// for several days.
const priceSettleAfter = 7 * 24 * time.Hour

// priceSettled reports whether a found price can be kept for the life of the
// process: the oracle returned it for the requested day itself (not an
// earlier day standing in for a day it has no price for, which a later
// refresh can fill), and that day ended at least priceSettleAfter ago.
func priceSettled(requested, returned string, now time.Time) bool {
	if requested == "" || returned != requested {
		return false
	}
	day, err := time.Parse(apiDateLayout, requested)
	if err != nil {
		return false
	}
	return !now.Before(day.AddDate(0, 0, 1).Add(priceSettleAfter))
}

type priceCacheEntry struct {
	usd     float64
	source  string
	found   bool
	settled bool
	cached  time.Time
	// seededFrom identifies the oracle denom listing that proved a seeded
	// miss (see seedMissingPrice); zero for an answer from the oracle.
	seededFrom uintptr
}

// fresh reports whether the entry can be served at now without asking the
// oracle again.
func (e priceCacheEntry) fresh(now time.Time) bool {
	switch {
	case e.found && e.settled:
		return true
	case e.found:
		return now.Sub(e.cached) < priceUnsettledTTL
	default:
		return now.Sub(e.cached) < priceMissTTL
	}
}

// usable reports whether a cached price for chain can be served at now. A
// seeded miss is also dropped once the chain's denom listing has been
// replaced, so a denom the new listing names is asked for at once. o.mu must
// be held.
func (o *Oracle) usable(chain string, e priceCacheEntry, now time.Time) bool {
	if !e.fresh(now) {
		return false
	}
	if e.seededFrom != 0 {
		if cur, ok := o.denoms[chain]; ok && mapIdentity(cur) != e.seededFrom {
			return false
		}
	}
	return true
}

// denomTraceMissTTL bounds how long an unresolved trace is trusted before
// retrying. A resolved trace is permanent and cached indefinitely; some node
// REST gateways don't implement /ibc/apps/transfer/v1/denom_traces at all
// (501 Not Implemented) -- without caching that, every row for that denom
// repeats the same failing call, and a wallet with many distinct IBC assets
// can spend most of a report's time on calls that were never going to
// succeed.
const denomTraceMissTTL = 5 * time.Minute

type denomTraceCacheEntry struct {
	path   string
	found  bool
	cached time.Time
}

// NewOracle constructs a client for the wasm-indexer oracle at base. nodeREST is
// the chain's own REST API host (e.g. the same host balances.go's NODE_REST_API
// points at), used as a fallback for denom metadata the oracle hasn't indexed;
// pass "" to disable the fallback (decimals then go straight to "unknown").
func NewOracle(base, nodeREST string) *Oracle {
	transport := http.DefaultTransport
	if t, ok := transport.(*http.Transport); ok {
		pool := t.Clone()
		pool.MaxIdleConnsPerHost = max(pool.MaxIdleConnsPerHost, balancePriceWarmConcurrency)
		transport = pool
	}
	return &Oracle{
		base:        base,
		nodeREST:    nodeREST,
		http:        &http.Client{Timeout: 8 * time.Second, Transport: transport},
		denoms:      map[string]map[string]DenomMeta{},
		at:          map[string]time.Time{},
		bank:        map[string]DenomMeta{},
		bankMiss:    map[string]time.Time{},
		balanceWarm: make(chan struct{}, balancePriceWarmConcurrency),
		prices:      map[string]priceCacheEntry{},
		denomTraces: map[string]denomTraceCacheEntry{},
		official:    map[string]officialIndexEntry{},
		stride:      strideConfigFromEnv(),
	}
}

// denomsRetryAfterFailure is how soon a failed /denoms refresh is retried while
// the last good snapshot is served.
// errEmptyDenoms is an oracle answer with no denoms, treated as a failed
// refresh so it never replaces a good snapshot.
var errEmptyDenoms = errors.New("oracle /denoms returned no denoms")

const denomsRetryAfterFailure = 5 * time.Minute

// Denoms returns the chain's denom->meta map, cached for 1h. A failed refresh
// keeps serving the last good map.
func (o *Oracle) Denoms(chain string) map[string]DenomMeta {
	o.mu.Lock()
	if m, ok := o.denoms[chain]; ok && time.Since(o.at[chain]) < time.Hour {
		o.mu.Unlock()
		return m
	}
	o.mu.Unlock()

	m := map[string]DenomMeta{}
	var body struct {
		Denoms map[string]struct {
			Symbol      string `json:"symbol"`
			Decimals    int    `json:"decimals"`
			Verified    bool   `json:"verified"`
			CoingeckoID string `json:"coingecko_id"`
			Base        string `json:"base"`
			Origin      string `json:"origin"`
		} `json:"denoms"`
	}
	err := o.get(o.base, "/denoms", url.Values{apiChain: {chain}}, &body)
	if err == nil && len(body.Denoms) == 0 {
		err = errEmptyDenoms
	}
	if err != nil {
		// Keep the last good snapshot through an oracle outage, retrying in
		// five minutes: an empty map would also empty the listed-symbol
		// index and let a lookalike export under the ticker it copies.
		o.mu.Lock()
		if prev, ok := o.denoms[chain]; ok && len(prev) > 0 {
			o.at[chain] = nowUTC().Add(-time.Hour + denomsRetryAfterFailure)
			o.mu.Unlock()
			return prev
		}
		o.mu.Unlock()
	} else {
		for d, v := range body.Denoms {
			base := v.Base
			if base == "" && !v.Verified {
				// An oracle without the base field still names a trace
				// voucher's base first in its origin text.
				base, _, _ = strings.Cut(v.Origin, " · ")
			}
			m[d] = DenomMeta{Symbol: v.Symbol, Decimals: v.Decimals, Verified: v.Verified, CoingeckoID: v.CoingeckoID, Base: strings.TrimSpace(base)}
		}
	}
	index := newOfficialIndex(m)

	o.mu.Lock()
	o.denoms[chain] = m
	o.official[chain] = officialIndexEntry{meta: mapIdentity(m), index: index}
	o.at[chain] = nowUTC()
	if err != nil {
		// No good snapshot yet: retry in five minutes, not an hour, so a
		// cold-start outage does not leave every denom unlabelled.
		o.at[chain] = o.at[chain].Add(-time.Hour + denomsRetryAfterFailure)
	}
	o.mu.Unlock()
	return m
}

const cosmosHubNobleUSDCDenom = "ibc/27BCBC098A3AE31C80E18A3EA7A516F2530B7362F83D7992A4D7888DBB586D33"

// cosmosHubNobleDirectUSDCDenom is Noble's native USDC sent straight to the
// Hub: its trace is transfer/channel-536/uusdc, and Hub channel-536 is Noble's
// channel-4 on noble-1, where uusdc is Circle's USD Coin.
const cosmosHubNobleDirectUSDCDenom = "ibc/F663521BF1836B00F5F177680F74BFB9A8B5654A694D0D2BC249E03CF2509013"

// fixedUSDStablecoinPrice is deliberately an exact chain+denom allowlist, not a
// symbol check. Anyone can create a token called USDC, and other bridges carry
// their own USDC: ibc/FA33D22E... (transfer/channel-569/transfer/channel-2/uusdc)
// is Axelar's USDC routed through Neutron, a different asset that stays off the
// list and unpriced without an oracle price. Each listed voucher's IBC trace is
// pinned to Noble's uusdc: ibc/27BCBC09... through Elys
// (transfer/channel-1266/transfer/channel-2/uusdc, Elys channel-2 to Noble
// channel-117) and ibc/F663521B... directly (transfer/channel-536/uusdc). The
// oracle knows their symbol and decimals but has no CoinGecko mapping for
// them on every day.
func fixedUSDStablecoinPrice(chain, denom string) (float64, bool) {
	if isPeggedUSDC(chain, denom) {
		return 1, true
	}
	return 0, false
}

// isPeggedUSDC reports whether a denom is on the exact $1 USDC allowlist.
func isPeggedUSDC(chain, denom string) bool {
	return chain == apiMainnet && (denom == cosmosHubNobleUSDCDenom || denom == cosmosHubNobleDirectUSDCDenom)
}

// PriceAt returns the USD price for a denom on (or most recently before) a date
// (YYYY-MM-DD). The oracle is authoritative when it has a value. If it does not,
// an exact allowlist supplies the documented $1 peg for verified USD stablecoin
// vouchers. found=false for every other miss, which callers must not treat as a
// confirmed $0 (INF-201). A found price is cached for the life of the process
// only once it is settled (see priceSettled); a recent day's price, an earlier
// day's price standing in for the requested day, and the $1 peg are reused for
// priceUnsettledTTL, and misses for priceMissTTL, so a revised or late price
// is picked up.
func (o *Oracle) PriceAt(chain, denom, date string) (float64, bool) {
	usd, _, found := o.PriceAtSource(chain, denom, date)
	return usd, found
}

// PriceAtSource is PriceAt with the source the oracle stored for the price
// (such as osmosis-dex-daily-open). The source is empty for the $1 peg and
// for an oracle that does not report one.
func (o *Oracle) PriceAtSource(chain, denom, date string) (float64, string, bool) {
	base, _ := ibcBaseDenom(denom)
	if isUnverifiedJunoFactoryUatom(chain, denom, base) {
		return 0, "", false
	}
	key := chain + "|" + denom + "|" + date

	o.mu.Lock()
	if e, ok := o.prices[key]; ok && o.usable(chain, e, nowUTC()) {
		o.mu.Unlock()
		return e.usd, e.source, e.found
	}
	o.mu.Unlock()

	v, _, _ := o.lookups.Do("price:"+key, func() (any, error) {
		o.mu.Lock()
		if e, ok := o.prices[key]; ok && o.usable(chain, e, nowUTC()) {
			o.mu.Unlock()
			return e, nil
		}
		o.mu.Unlock()
		return o.fetchPrice(chain, denom, date, key), nil
	})
	e := v.(priceCacheEntry)
	return e.usd, e.source, e.found
}

func (o *Oracle) fetchPrice(chain, denom, date, key string) priceCacheEntry {
	var body struct {
		USD    float64 `json:"usd"`
		Found  bool    `json:"found"`
		Date   string  `json:"date"`
		Source string  `json:"source"`
	}
	usd, source, found, settled := 0.0, "", false, false
	if err := o.get(o.base, "/price", url.Values{apiChain: {chain}, apiDenom: {denom}, apiDate: {date}}, &body); err == nil {
		usd, found = body.USD, body.Found
		if found {
			source = body.Source
		}
		settled = found && priceSettled(date, body.Date, nowUTC())
	}
	if !found {
		usd, found = fixedUSDStablecoinPrice(chain, denom)
	}

	e := priceCacheEntry{usd: usd, source: source, found: found, settled: settled, cached: nowUTC()}
	o.mu.Lock()
	o.prices[key] = e
	o.mu.Unlock()
	return e
}

// BankMetaFallback uses an hourly bank metadata listing before the original
// per-denom fallback. Successful point lookups remain permanent; misses and
// failures retry after bankMetaMissTTL. A listing miss still gets a point lookup:
// metadata may have been registered since the listing was cached.
func (o *Oracle) BankMetaFallback(denom string) (DenomMeta, bool) {
	if o.nodeREST == "" {
		return DenomMeta{}, false
	}

	o.mu.Lock()
	if m, ok := o.bank[denom]; ok {
		o.mu.Unlock()
		return m, true
	}
	o.mu.Unlock()

	o.loadBankMetadata()
	v, _, _ := o.lookups.Do("bank:"+denom, func() (any, error) {
		o.mu.Lock()
		if m, ok := o.bank[denom]; ok {
			o.mu.Unlock()
			return bankMetaResult{m, true}, nil
		}
		if m, ok := o.bankBulk[denom]; ok {
			o.mu.Unlock()
			return bankMetaResult{m, true}, nil
		}
		if at, ok := o.bankMiss[denom]; ok && time.Since(at) < bankMetaMissTTL {
			o.mu.Unlock()
			return bankMetaResult{}, nil
		}
		o.mu.Unlock()

		var body struct {
			Metadata bankMetadata `json:"metadata"`
		}
		var result bankMetaResult
		if o.get(o.nodeREST, "/cosmos/bank/v1beta1/denoms_metadata/"+denom, nil, &body) == nil {
			result.meta, result.found = body.Metadata.label(denom)
		}
		o.mu.Lock()
		if result.found {
			o.bank[denom] = result.meta
			delete(o.bankMiss, denom)
		} else {
			o.bankMiss[denom] = nowUTC()
		}
		o.mu.Unlock()
		return result, nil
	})
	result := v.(bankMetaResult)
	return result.meta, result.found
}

// BankMetaListingOnly resolves bank metadata from the completed bulk listing
// (or permanent point cache). When a successful listing exists, a missing
// denom is recorded as a short negative miss instead of issuing the original
// per-denom point request. Used by balance warming, where a wallet may hold
// tens of thousands of unregistered IBC dust denoms and point lookups would
// dominate the response time; reports keep BankMetaFallback's point lookup.
func (o *Oracle) BankMetaListingOnly(denom string) (DenomMeta, bool) {
	if o.nodeREST == "" {
		return DenomMeta{}, false
	}
	o.loadBankMetadata()
	o.mu.Lock()
	defer o.mu.Unlock()
	if m, ok := o.bank[denom]; ok {
		return m, true
	}
	if m, ok := o.bankBulk[denom]; ok {
		return m, true
	}
	if len(o.bankBulk) > 0 {
		o.bankMiss[denom] = nowUTC()
	}
	return DenomMeta{}, false
}

// seedMissingPrice records a confirmed oracle miss for a denom that has no
// oracle metadata, avoiding a network price request for every unknown IBC dust
// denom in a large stored balance. Callers must only use it when meta, the
// chain's completed denom listing, proves the denom has no asset entry that
// /price could join to a price. The seed lasts priceMissTTL and only while
// meta is the chain's current listing. With renew, a miss already cached
// (seeded or answered) is replaced by a new seed, since this listing proves
// it again; a found price is never replaced.
func (o *Oracle) seedMissingPrice(chain string, meta map[string]DenomMeta, denom, date string, renew bool) {
	if chain == "" || denom == "" || date == "" {
		return
	}
	key := chain + "|" + denom + "|" + date
	o.mu.Lock()
	if e, ok := o.prices[key]; !ok || (renew && !e.found) {
		o.prices[key] = priceCacheEntry{found: false, cached: nowUTC(), seededFrom: mapIdentity(meta)}
	}
	o.mu.Unlock()
}

// DenomTrace resolves an "ibc/<HASH>" voucher denom to its full trace path
// (e.g. "transfer/channel-141/uosmo") via the chain's own IBC transfer
// module, for vouchers the oracle hasn't already resolved — most useful for
// an asset that arrived from a chain we've only recently started indexing
// (cross-chain IBC, INF-208). hash is the bare hash without the "ibc/"
// prefix. A resolved trace is cached indefinitely (once registered on chain
// it never changes); an unresolved one is cached for denomTraceMissTTL so a
// wallet with many rows of the same never-going-to-resolve hash (e.g. this
// node's REST gateway not implementing the endpoint at all) doesn't repeat
// the same failing call per row. ok=false when the fallback is disabled,
// unreachable, or the hash is genuinely unknown to this chain.
func (o *Oracle) DenomTrace(hash string) (string, bool) {
	if o.nodeREST == "" {
		return "", false
	}

	o.mu.Lock()
	if e, ok := o.denomTraces[hash]; ok && (e.found || time.Since(e.cached) < denomTraceMissTTL) {
		o.mu.Unlock()
		return e.path, e.found
	}
	o.mu.Unlock()

	v, _, _ := o.lookups.Do("trace:"+hash, func() (any, error) {
		o.mu.Lock()
		if e, ok := o.denomTraces[hash]; ok && (e.found || time.Since(e.cached) < denomTraceMissTTL) {
			o.mu.Unlock()
			return e, nil
		}
		o.mu.Unlock()
		return o.fetchDenomTrace(hash), nil
	})
	e := v.(denomTraceCacheEntry)
	return e.path, e.found
}

func (o *Oracle) fetchDenomTrace(hash string) denomTraceCacheEntry {
	var body struct {
		DenomTrace struct {
			Path      string `json:"path"`
			BaseDenom string `json:"base_denom"`
		} `json:"denom_trace"`
	}
	path, found := "", false
	if err := o.get(o.nodeREST, "/ibc/apps/transfer/v1/denom_traces/"+hash, nil, &body); err == nil && body.DenomTrace.Path != "" && body.DenomTrace.BaseDenom != "" {
		path, found = body.DenomTrace.Path+"/"+body.DenomTrace.BaseDenom, true
	}

	e := denomTraceCacheEntry{path: path, found: found, cached: nowUTC()}
	o.mu.Lock()
	o.denomTraces[hash] = e
	o.mu.Unlock()
	return e
}

func (o *Oracle) get(origin, path string, query url.Values, out any) error {
	return configuredJSONGet(o.http, origin, path, query, out)
}

func nowUTC() time.Time { return time.Now().UTC() }
