package taxapi

import (
	_ "embed"
	"encoding/csv"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// stride_redemption_rates.csv is each Stride zone's redemption rate (underlying
// coins per stToken) at 00:00 UTC on the 2026 days it is evidenced, with the
// source of that rate:
//
//	stride-ica-oracle         the last push at or before 00:00 UTC of Stride's
//	                          ICA oracle on Osmosis, for days inside the pushes
//	                          the contract still holds
//	defillama-tvl-supply      DefiLlama's Stride TVL in native coins over
//	                          CoinGecko's stToken supply, for stATOM, stOSMO,
//	                          stJUNO and stINJ before those pushes (at most 0.13%,
//	                          0.08%, 0.06% and 0.96% from the oracle where both exist)
//	stride-ica-oracle-frozen  the last push, for every day after it: Stride froze
//	                          every rate on 2026-10-12, and the stEVMOS, stSTARS
//	                          and stUMEE rates had already stopped moving (100
//	                          pushes from 2026-06-22 to 2026-07-17 with one value)
//
// A day whose rate is more than 1% from the median of its three evidenced
// neighbours on each side is a data error and is left out. A day missing from
// the table has no evidenced rate and gets no derived price. The table is
// built by bare-metal cluster/apps/wasm-indexer/ops895-stride-prices.
//
//go:embed pricedata/stride_redemption_rates.csv
var strideRateCSV string

// priceSourceStrideRedemption is a Stride token's price derived as its
// redemption rate times the underlying coin's reference price.
const priceSourceStrideRedemption = "stride-redemption-rate"

// strideRedemptionNote is how exports and the journal name that price.
const strideRedemptionNote = "Stride redemption rate x underlying price"

// The band a Stride token's market price must fall in, as a multiple of its
// redemption value (rate times the underlying's price). Over 2026 stATOM's
// CoinGecko price sat a median 1.1% under that value (0.895 to 1.186, 99% of
// 348 days within 0.947 to 1.067) and stOSMO's 1.9% under before the freeze;
// a market price above the value is capped by minting, so the top stays close.
// A token priced as its underlying sits at one over the rate (0.52 to 0.70 for
// stATOM, stOSMO, stJUNO and stINJ), far below the bottom.
const (
	strideBandLow  = 0.80
	strideBandHigh = 1.10
)

// strideCheckFrom is the first day the Stride check applies to: the table
// covers 2026, and earlier years keep the prices they were reported with.
const strideCheckFrom = "2026-01-01"

type strideZone struct {
	name string
	// underlying is the Hub denom of the staked coin whose reference price
	// the redemption value multiplies.
	underlying string
}

// strideVouchers lists the exact verified Stride vouchers on the Cosmos Hub, as
// fixedUSDStablecoinPrice lists the pegged USDC: another token named stATOM,
// or the same base denom over an unlisted route, is never priced this way.
var strideVouchers = func() map[string]strideZone {
	zones := []struct {
		zone      strideZone
		ibcHashes []string
	}{
		{strideZone{"stATOM", apiUatom}, []string{
			"B05539B66B72E2739B986B86391E5D08F12B8D5D2C2A7F8F8CF9ADF674DFA231",
			"F03737E0987091168D116A94C58E99C76C3D92D1A457CB000D6C40AD96F59313",
			"34572F3C8CBA1E82335D5A11F7A3F4731D5327402D4D3C3315DF5CB79DD3A569",
			"3E550E416D841B0251B674E13550CA5ED1EEED90CA1158AF3F5FB037172609C4",
			"AB336AB0AC6DB08A6C672A8EF1F83BDFA9D519D4704F611443D4D840562A3C71",
			"E2FCD599E3FFCD97442CED9A407BA6CF932A7E17E646686807825AFE99BB7D47",
		}},
		{strideZone{"stOSMO", "ibc/14F9BC3E44B8A9C1BE1FB08980FAB87034C9905EF17CF2F5008FC085218811CC"}, []string{
			"054892D6BB43AF8B93AAC28AA5FD7019D2C59A15DAFD6F45C1FA2BF9BDA22454",
			"68CD3DBF06D5FF68EFDC6084CCC67938C9C87225B752CA49804E0F08B885E824",
			"DB05FAA28AFE2EF698C584AB816C5EC1BE08FD4F97C03A67219B15F6990BD56D",
		}},
		{strideZone{"stJUNO", "ibc/CDAB23DA5495290063363BD1C3499E26189036302DC689985A7E23F8DF8D8DB0"}, []string{
			"88DCAA43A9CD099E1F9BBB80B9A90F64782EBA115A84B2CD8398757ADA4F4B40",
		}},
		{strideZone{"stINJ", "ibc/6469BDA6F62C4F4B8F76629FA1E72A02A3D1DD9E2B22DDB3C3B2296DEAD29AB8"}, []string{
			"B011C1A0AD5E717F674BA59FD8E05B2F946E4FD41C9CB3311C95F7ED4B815620",
		}},
		{strideZone{"stEVMOS", "ibc/19DD710119533524061885A6F190B18AF28D9537E2BAE37F32A62C1A25979287"}, []string{
			"B38AAA0F7A3EC4D7C8E12DFA33FF93205FE7A42738A4B0590E2FF15BC60A612B",
		}},
		{strideZone{"stUMEE", "ibc/DEC41A02E47658D40FC71E5A35A9C807111F5A6662A3FB5DA84C4E6F53E616B3"}, []string{
			"D41ECC8FEF1B7E9C4BCC58B1362588420853A9D0B898EDD513D9B79AFFA195C8",
		}},
		{strideZone{"stCMDX", "ibc/C9868A2ABD38AC41FB3F0F3ADFD9478878413BE8812980CFB83DEDFB9806D47E"}, []string{
			"E92E07E68705FAD13305EE9C73684B30A7B66A52F54C9890327E0A4C0F1D22E3",
		}},
		{strideZone{"stSOMM", "ibc/A53CB948901A06E1FA71D4B284933114125575375AA9A9B239D9A96C5DCBEC06"}, []string{
			"A4D99E716D91A579AC3A9684AAB7B5CB0A0861DD3DD942901D970EDB6787860E",
			"C6E8E280FD1047F12A53334F91E9B28677CE6DDF3639B9EFA5F7956C64C1574B",
		}},
		{strideZone{"stLUNA", "ibc/34CEF8B6A6424C45FE3CCC4A02C9DF9BB38BACC323E08DFFEFE9E4B18BB89AC4"}, []string{
			"5CAE744C89BC70AE7B38019A1EDF83199B7E10F00F160E7F4F12BCA7A32A7EE5",
		}},
		{strideZone{"stSTARS", "factory/cosmos1s8qx0zvz8yd6e4x0mqmqf7fr9vvfn6226hkvrq/ustars"}, []string{
			"715BD634CF4D914C3EE93B0F8A9D2514B743F6FE36BC80263D1BC5EE4B3C5D40",
			"32847C674551C4589A1EB81477A66EC53699B67CC71ED599383D106EBE19F6E7",
		}},
	}
	out := map[string]strideZone{}
	for _, z := range zones {
		for _, h := range z.ibcHashes {
			out["ibc/"+h] = z.zone
		}
	}
	return out
}()

// strideVoucherZone reports the Stride zone of an exact listed voucher.
func strideVoucherZone(chain, denom string) (strideZone, bool) {
	if chain != apiMainnet {
		return strideZone{}, false
	}
	z, ok := strideVouchers[denom]
	return z, ok
}

type strideRateDay struct {
	day    string
	rate   float64
	source string
}

// strideRateTable holds each zone's evidenced days in day order.
type strideRateTable map[string][]strideRateDay

func parseStrideRates(text string) (strideRateTable, error) {
	records, err := csv.NewReader(strings.NewReader(text)).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) == 0 || strings.Join(records[0], ",") != "zone,day,rate,rate_source" {
		return nil, fmt.Errorf("stride rates: unexpected header")
	}
	t := strideRateTable{}
	for _, r := range records[1:] {
		rate, err := strconv.ParseFloat(r[2], 64)
		if err != nil || rate < 1 {
			return nil, fmt.Errorf("stride rates: %s %s: bad rate %q", r[0], r[1], r[2])
		}
		t[r[0]] = append(t[r[0]], strideRateDay{day: r[1], rate: rate, source: r[3]})
	}
	for z, days := range t {
		sort.Slice(days, func(i, j int) bool { return days[i].day < days[j].day })
		for i := 1; i < len(days); i++ {
			if days[i].day == days[i-1].day {
				return nil, fmt.Errorf("stride rates: %s %s listed twice", z, days[i].day)
			}
		}
	}
	return t, nil
}

var strideRates = func() strideRateTable {
	t, err := parseStrideRates(strideRateCSV)
	if err != nil {
		panic(err)
	}
	return t
}()

// rate is the zone's evidenced rate on day.
func (t strideRateTable) rate(zone, day string) (strideRateDay, bool) {
	days := t[zone]
	i := sort.Search(len(days), func(i int) bool { return days[i].day >= day })
	if i < len(days) && days[i].day == day {
		return days[i], true
	}
	return strideRateDay{}, false
}

// bounds brackets the rate on a day with no evidenced rate: a redemption rate
// only rises as rewards accrue, so it is at least the last evidenced rate
// before the day (one, where there is none) and at most the next one after it.
// ok is false when no evidenced rate follows the day.
func (t strideRateTable) bounds(zone, day string) (lo, hi float64, ok bool) {
	days := t[zone]
	i := sort.Search(len(days), func(i int) bool { return days[i].day >= day })
	lo = 1
	if i > 0 {
		lo = days[i-1].rate
	}
	if i == len(days) {
		return lo, 0, false
	}
	return lo, days[i].rate, true
}

// strideOutcome is what the Stride check made of one voucher day.
type strideOutcome int

const (
	// strideUnchecked: no underlying price, or no evidenced rate on or after
	// the day, so the market price (or its absence) stands as the oracle gave it.
	strideUnchecked strideOutcome = iota
	// strideMarketKept: the market price is inside the band.
	strideMarketKept
	// strideDerived: no market price; priced at the redemption value.
	strideDerived
	// strideMarketRejectedDerived: the market price is a feed error (see
	// strideFeedError) and the day's rate is evidenced, so the row takes the
	// redemption value.
	strideMarketRejectedDerived
	// strideMarketRejectedMissing: the market price is a feed error and the
	// day's rate is not evidenced, so the row stays unpriced: a wrong price is
	// worse than a missing one.
	strideMarketRejectedMissing
	// strideMarketFlagged: the market price is outside the band but is not a
	// feed error, so it may be a real discount or premium (stOSMO after the
	// rates froze traded near 0.70 of redemption value on DefiLlama too), or the
	// day is after the freeze and before redemption was proven. The row keeps
	// the market price and is flagged.
	strideMarketFlagged
	// strideNoRate: no market price and no evidenced rate; unpriced.
	strideNoRate
	// strideUnprovenNoMarket: no market price on a day after the freeze and
	// before the zone's redemption is proven, so no holder is shown to have
	// been able to get the rate and rate times underlying would be a guess;
	// unpriced.
	strideUnprovenNoMarket
)

var strideOutcomeNames = map[strideOutcome]string{
	strideUnchecked:             "unchecked",
	strideMarketKept:            "market_kept",
	strideDerived:               "derived",
	strideMarketRejectedDerived: "market_rejected_derived",
	strideMarketRejectedMissing: "market_rejected_missing",
	strideMarketFlagged:         "market_flagged",
	strideNoRate:                "no_rate",
	strideUnprovenNoMarket:      "unproven_no_market",
}

type strideDecision struct {
	usd     float64
	found   bool
	source  string
	outcome strideOutcome
	// ratio is the market price over the redemption value (or over the
	// underlying's price times the bracketing rate) when it was checked.
	ratio float64
}

// rejected reports whether the oracle's market price was set aside.
func (o strideOutcome) rejected() bool {
	return o == strideMarketRejectedDerived || o == strideMarketRejectedMissing
}

// strideFeedErrorBand is how close to the underlying's own price a Stride
// market price must be to count as the feed serving the underlying's price:
// every set-aside 2026 stATOM, stOSMO and stINJ day but 12 sat within 2% of it.
const (
	strideFeedErrorLow  = 0.98
	strideFeedErrorHigh = 1.02
	strideFeedErrorJump = 10.0
)

// strideFeedError reports whether a market price outside the band is a feed
// error rather than a possible real dislocation: it equals the underlying's
// price (ratio to the underlying 0.98 to 1.02), or it is more than 10 times
// above or below the reference value lo to hi.
func strideFeedError(market, underlying, lo, hi float64) bool {
	toUnderlying := market / underlying
	if toUnderlying >= strideFeedErrorLow && toUnderlying <= strideFeedErrorHigh {
		return true
	}
	return market > strideFeedErrorJump*hi || market < lo/strideFeedErrorJump
}

// strideFrozen is the day Stride froze its redemption rates. After it a
// token could leave at the rate only through a funded redemption pool on
// Osmosis, so until that is proven the market was the only exit and its price
// is the token's value, however far from the rate.
const strideFrozen = "2026-10-12"

// strideRedemptionProvenFrom is the first day each zone's redemption pool is
// proven to pay out: stATOM pool 3634 was empty until it was funded on
// 2026-11-10 17:40 UTC; stOSMO pool 3647 already held 2.5M OSMO at the oldest
// queryable state, 2026-11-05 08:00 UTC (its funding date is not
// recoverable), and is taken from 2026-11-08. Other zones have no proven date.
var strideRedemptionProvenFrom = map[string]string{
	"stATOM": "2026-11-11",
	"stOSMO": "2026-11-08",
}

// strideRedemptionUnproven reports whether the day falls after the freeze and
// before the zone's redemption is proven, when a stored market price is never
// set aside and a missing one is not replaced by the redemption value.
func strideRedemptionUnproven(zone, day string) bool {
	if day <= strideFrozen {
		return false
	}
	from, ok := strideRedemptionProvenFrom[zone]
	return !ok || day < from
}

// decideStridePrice applies the Stride rule to one voucher day: the market
// price when it is inside the band around the redemption value, or outside it
// but not a feed error, or on a day whose redemption is unproven (flagged); for
// a feed error, or no market price, the redemption value where the day's rate
// is evidenced and redemption is not unproven, otherwise no price.
func decideStridePrice(t strideRateTable, zone, day string, market float64, marketSource string, marketFound bool, underlying float64, underlyingFound bool) strideDecision {
	keep := strideDecision{usd: market, found: marketFound, source: marketSource, outcome: strideUnchecked}
	if !underlyingFound || underlying <= 0 {
		return keep
	}
	r, evidenced := t.rate(zone, day)
	if evidenced {
		value := r.rate * underlying
		derived := strideDecision{usd: value, found: true, source: priceSourceStrideRedemption, outcome: strideDerived}
		if !marketFound {
			if strideRedemptionUnproven(zone, day) {
				return strideDecision{outcome: strideUnprovenNoMarket}
			}
			return derived
		}
		ratio := market / value
		if ratio >= strideBandLow && ratio <= strideBandHigh {
			keep.outcome, keep.ratio = strideMarketKept, ratio
			return keep
		}
		if !strideFeedError(market, underlying, value, value) || strideRedemptionUnproven(zone, day) {
			keep.outcome, keep.ratio = strideMarketFlagged, ratio
			return keep
		}
		derived.outcome, derived.ratio = strideMarketRejectedDerived, ratio
		return derived
	}
	if !marketFound {
		return strideDecision{outcome: strideNoRate}
	}
	lo, hi, ok := t.bounds(zone, day)
	if !ok {
		return keep
	}
	ratio := market / underlying
	if ratio >= strideBandLow*lo && ratio <= strideBandHigh*hi {
		keep.outcome, keep.ratio = strideMarketKept, ratio
		return keep
	}
	if !strideFeedError(market, underlying, lo*underlying, hi*underlying) || strideRedemptionUnproven(zone, day) {
		keep.outcome, keep.ratio = strideMarketFlagged, ratio
		return keep
	}
	return strideDecision{outcome: strideMarketRejectedMissing, ratio: ratio}
}

// strideConfig is where the Stride check is on. TAX_STRIDE_PRICES unset or
// "on" turns it on for every zone; "off" turns it off, leaving every price as
// the oracle gives it; a comma list of zone or zone:YYYY-MM entries (such as
// "stATOM:2026-01") turns it on for just those, for a first small rollout.
type strideConfig struct {
	off   bool
	only  map[string]bool
	rates strideRateTable
}

func parseStrideConfig(v string) strideConfig {
	v = strings.TrimSpace(v)
	switch v {
	case "", "on":
		return strideConfig{rates: strideRates}
	case "off":
		return strideConfig{off: true}
	}
	only := map[string]bool{}
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			only[part] = true
		}
	}
	return strideConfig{only: only, rates: strideRates}
}

func strideConfigFromEnv() strideConfig { return parseStrideConfig(os.Getenv("TAX_STRIDE_PRICES")) }

func (c strideConfig) applies(zone, day string) bool {
	if c.off || day < strideCheckFrom {
		return false
	}
	if c.only == nil {
		return true
	}
	return c.only[zone] || (len(day) >= 7 && c.only[zone+":"+day[:7]])
}

// stridePrice applies the Stride check to a voucher's oracle answer. Other
// denoms, and days the check does not apply to, pass through unchanged.
func (o *Oracle) stridePrice(chain, denom, date string, usd float64, source string, found bool) (float64, string, bool, strideOutcome) {
	zone, ok := strideVoucherZone(chain, denom)
	if !ok || !o.stride.applies(zone.name, date) {
		return usd, source, found, strideUnchecked
	}
	under, _, underFound := o.PriceAtSource(chain, zone.underlying, date)
	d := decideStridePrice(o.stride.rates, zone.name, date, usd, source, found, under, underFound)
	noteStrideOutcome(zone.name, date, usd, d)
	return d.usd, d.source, d.found, d.outcome
}

// ReferencePrice is the reference price of a denom on a day as reports use
// it: the oracle's price for the trace base, then for the exact voucher, then
// the Stride check for a listed Stride voucher, with what that check made of
// the day.
func (o *Oracle) ReferencePrice(chain, base, denom, date string) (usd float64, source string, found bool, stride strideOutcome) {
	usd, source, found = o.PriceAtSource(chain, base, date)
	if !found && base != denom {
		usd, source, found = o.PriceAtSource(chain, denom, date)
	}
	return o.stridePrice(chain, denom, date, usd, source, found)
}

var (
	strideSeen     sync.Map
	strideCounts   = map[string]*atomic.Int64{}
	strideCountsMu sync.Mutex
)

// noteStrideOutcome counts each zone day once per outcome, and logs each
// market price it set aside, so a held price is never silent.
func noteStrideOutcome(zone, day string, market float64, d strideDecision) {
	name := strideOutcomeNames[d.outcome]
	if _, dup := strideSeen.LoadOrStore(zone+"|"+day+"|"+name, true); dup {
		return
	}
	strideCountsMu.Lock()
	c, ok := strideCounts[zone+"|"+name]
	if !ok {
		c = &atomic.Int64{}
		strideCounts[zone+"|"+name] = c
	}
	strideCountsMu.Unlock()
	c.Add(1)
	switch d.outcome {
	case strideMarketRejectedDerived:
		log.Printf("stride price: %s %s market %g is %.3f times the redemption value; priced at the redemption value %g", zone, day, market, d.ratio, d.usd)
	case strideMarketRejectedMissing:
		log.Printf("stride price: %s %s market %g is %.3f times the underlying, outside the rates around a day with no evidenced rate; left unpriced", zone, day, market, d.ratio)
	case strideMarketFlagged:
		log.Printf("stride price: %s %s market %g is outside the redemption band (ratio %.3f) but not a feed error; kept and flagged", zone, day, market, d.ratio)
	case strideUnprovenNoMarket:
		log.Printf("stride price: %s %s has no market price and redemption is unproven after the rate freeze; left unpriced", zone, day)
	}
}

// writeStrideMetrics writes the distinct zone days the Stride check has seen
// since start, by outcome.
func writeStrideMetrics(w http.ResponseWriter) {
	fmt.Fprintln(w, "# HELP tax_stride_price_days_total Stride voucher days priced since start, by zone and outcome (market_rejected_* are market prices set aside, market_flagged are kept outside the band).")
	fmt.Fprintln(w, "# TYPE tax_stride_price_days_total counter")
	strideCountsMu.Lock()
	keys := make([]string, 0, len(strideCounts))
	for k := range strideCounts {
		keys = append(keys, k)
	}
	strideCountsMu.Unlock()
	sort.Strings(keys)
	for _, k := range keys {
		zone, outcome, _ := strings.Cut(k, "|")
		strideCountsMu.Lock()
		n := strideCounts[k].Load()
		strideCountsMu.Unlock()
		fmt.Fprintf(w, "tax_stride_price_days_total{zone=%q,outcome=%q} %d\n", zone, outcome, n)
	}
}
