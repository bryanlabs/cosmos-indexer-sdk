package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Check outcomes. A wallet passes only when every applicable check passes.
// INCOMPLETE means the numbers that are known tie but a value is missing by
// design (unknown basis, an unpriced row, an untrusted balance day); it is
// never counted as a pass.
const (
	statusPass       = "PASS"
	statusFail       = "FAIL"
	statusIncomplete = "INCOMPLETE"
	statusNA         = "NOT_APPLICABLE"
	statusNotRun     = "NOT_RUN"
)

// eventRow is one row of the /events generic CSV.
type eventRow struct {
	Time              time.Time
	TxHash            string
	Category          string
	Direction         string
	Asset             string
	NFTAsset          string
	Denom             string
	Amount            decimal.Decimal
	UnitPrice         string
	Value             string
	From, To          string
	Validator         string
	RewardTrigger     string
	UserTreatment     string
	UserTag           string
	Taxable           bool
	PriceMissing      bool
	PriceImplied      bool
	DecimalsAssumed   bool
	FeeOutcomeUnknown bool
	DeclaredFee       string
	PriceSource       string
	RowKey            string
	Detail            string
}

func (r eventRow) excluded() bool { return r.UserTreatment == "exclude" }

// parseGenericCSV reads the /events?format=generic body. A missing column or
// an unparsable amount or date is an error, never a skipped row.
func parseGenericCSV(body []byte) ([]eventRow, error) {
	cr := csv.NewReader(bytes.NewReader(body))
	cr.FieldsPerRecord = -1
	head, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("generic header: %w", err)
	}
	col := map[string]int{}
	for i, h := range head {
		col[h] = i
	}
	need := []string{"date_utc", "tx_hash", "category", "direction", "asset", "denom", "amount", "unit_price_usd", "value_usd",
		"from", "to", "validator_address", "reward_trigger", "user_treatment", "user_tag", "taxable", "price_missing", "price_implied",
		"decimals_assumed", "fee_outcome_unknown", "declared_fee", "price_source", "row_key", "detail", "nft_asset"}
	for _, n := range need {
		if _, ok := col[n]; !ok {
			return nil, fmt.Errorf("generic CSV lacks column %s", n)
		}
	}
	var out []eventRow
	for line := 2; ; line++ {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("generic line %d: %w", line, err)
		}
		get := func(n string) string {
			if i := col[n]; i < len(rec) {
				return rec[i]
			}
			return ""
		}
		t, err := time.Parse(time.RFC3339, get("date_utc"))
		if err != nil {
			return nil, fmt.Errorf("generic line %d: date: %w", line, err)
		}
		amt, err := decimal.NewFromString(get("amount"))
		if err != nil {
			return nil, fmt.Errorf("generic line %d: amount: %w", line, err)
		}
		out = append(out, eventRow{
			Time: t.UTC(), TxHash: strings.ToUpper(get("tx_hash")), Category: get("category"), Direction: get("direction"),
			Asset: get("asset"), NFTAsset: get("nft_asset"), Denom: get("denom"), Amount: amt, UnitPrice: get("unit_price_usd"), Value: get("value_usd"),
			From: get("from"), To: get("to"), Validator: get("validator_address"), RewardTrigger: get("reward_trigger"),
			UserTreatment: get("user_treatment"), UserTag: get("user_tag"), Taxable: get("taxable") == "true", PriceMissing: get("price_missing") == "true",
			PriceImplied: get("price_implied") == "true", DecimalsAssumed: get("decimals_assumed") == "true",
			FeeOutcomeUnknown: get("fee_outcome_unknown") == "true", DeclaredFee: get("declared_fee"),
			PriceSource: get("price_source"), RowKey: get("row_key"), Detail: get("detail"),
		})
	}
	return out, nil
}

// toBase turns a display amount back into integer base units. A remainder
// means the display amount lost precision, which is an error.
func toBase(d decimal.Decimal, decimals int) (*big.Int, error) {
	scaled := d.Shift(int32(decimals))
	if !scaled.Equal(scaled.Truncate(0)) {
		return nil, fmt.Errorf("amount has more than %d decimals", decimals)
	}
	return scaled.BigInt(), nil
}

// flowSign is how a row moves the wallet's holdings (liquid plus bonded plus
// unbonding): +1 in, -1 out, 0 internal. known is false for a category the
// check has no rule for, which fails the check rather than being ignored.
func flowSign(category, direction string) (sign int, known bool, lsm bool) {
	dir := 0
	switch direction {
	case "in":
		dir = 1
	case "out":
		dir = -1
	}
	switch category {
	case "transfer", "reward", "commission", "ibc_in", "ibc_out", "fee", "swap", "income", "expense",
		"gov_deposit", "gov_deposit_refund", "protocol_deposit", "protocol_withdrawal":
		if dir == 0 {
			return 0, false, false
		}
		return dir, true, false
	case categoryNFTSale, categoryNFTMint:
		// The direction is the NFT's: the coins of the price move the other
		// way, out for the NFT received and in for the NFT sold.
		return -dir, dir != 0, false
	case categorySlashLoss:
		// Slashed ATOM is burned out of the wallet's stake.
		if dir != -1 {
			return 0, false, false
		}
		return dir, true, false
	case "gov_deposit_burn":
		// The coins left holdings when they were deposited.
		return 0, true, false
	case "delegate", "undelegate", "redelegate", "cancel_unbonding", "unbonding_complete", "nft_transfer", "nft_burn":
		return 0, true, false
	case "tokenize_shares", "redeem_shares", "share_record":
		return 0, true, true
	}
	return 0, false, false
}

// holdings is one stored balance day, in base units.
type holdings struct {
	Day         string
	Height      int64
	Status      string
	Reason      string
	Liquid      map[string]*big.Int
	Delegations map[string]*big.Int
	Unbonding   map[string]*big.Int
	ErrorBound  bool
}

func parseHoldings(raw []byte) (holdings, error) {
	var h holdings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]json.RawMessage
	if err := dec.Decode(&m); err != nil {
		return h, err
	}
	read := func(key string) (map[string]*big.Int, error) {
		out := map[string]*big.Int{}
		v, ok := m[key]
		if !ok || string(v) == "null" {
			return out, nil
		}
		d := json.NewDecoder(bytes.NewReader(v))
		d.UseNumber()
		var obj map[string]json.Number
		if err := d.Decode(&obj); err != nil {
			return nil, fmt.Errorf("holdings %s: %w", key, err)
		}
		for k, n := range obj {
			b, ok := new(big.Int).SetString(n.String(), 10)
			if !ok {
				return nil, fmt.Errorf("holdings %s: not an integer", key)
			}
			out[k] = b
		}
		return out, nil
	}
	var err error
	if h.Liquid, err = read("liquid"); err != nil {
		return h, err
	}
	if h.Delegations, err = read("delegations"); err != nil {
		return h, err
	}
	if h.Unbonding, err = read("unbonding"); err != nil {
		return h, err
	}
	for k, v := range m {
		switch k {
		case "liquid", "delegations", "unbonding":
		default:
			if s := strings.TrimSpace(string(v)); s != "" && s != "null" && s != "{}" && s != "[]" {
				h.ErrorBound = true
			}
		}
	}
	return h, nil
}

// totals folds holdings into one amount per denom: liquid, plus bonded and
// unbonding for the native denom.
func (h holdings) totals(native string) map[string]*big.Int {
	out := map[string]*big.Int{}
	add := func(d string, v *big.Int) {
		if out[d] == nil {
			out[d] = new(big.Int)
		}
		out[d].Add(out[d], v)
	}
	for d, v := range h.Liquid {
		add(d, v)
	}
	for _, v := range h.Delegations {
		add(native, v)
	}
	for _, v := range h.Unbonding {
		add(native, v)
	}
	return out
}

type denomResult struct {
	Denom    string `json:"denom"`
	Open     string `json:"open"`
	In       string `json:"in"`
	Out      string `json:"out"`
	Expected string `json:"expected_close"`
	Close    string `json:"close"`
	Residual string `json:"residual"`
	Reason   string `json:"reason,omitempty"`
}

type checkResult struct {
	Name    string         `json:"name"`
	Status  string         `json:"status"`
	Source  string         `json:"independent_source"`
	Counts  map[string]int `json:"counts,omitempty"`
	Reasons []string       `json:"reasons,omitempty"`
	Millis  int64          `json:"millis"`
	// Detail holds amounts and identifiers; it goes to the private file only.
	Detail any `json:"-"`
	// excess is each mismatched denom as lots and chain base units.
	excess [][3]string
}

func (c *checkResult) reason(code string) {
	for _, r := range c.Reasons {
		if r == code {
			return
		}
	}
	c.Reasons = append(c.Reasons, code)
	sort.Strings(c.Reasons)
}

func (c *checkResult) count(k string, n int) {
	if c.Counts == nil {
		c.Counts = map[string]int{}
	}
	c.Counts[k] += n
}

// worst keeps the more severe status: FAIL > INCOMPLETE > PASS.
func worst(a, b string) string {
	rank := map[string]int{statusPass: 0, statusNA: 0, statusIncomplete: 1, statusNotRun: 1, statusFail: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// conservation checks open + in - out = close per denom in base units.
// decimals maps a raw denom to the exponent its display amount used.
func conservation(open, close holdings, rows []eventRow, native string, decimals func(string) (int, bool)) checkResult {
	c := checkResult{Name: "unit_conservation", Status: statusPass}
	if open.Status != "" || close.Status != "" || open.ErrorBound || close.ErrorBound {
		c.Status = statusIncomplete
		c.reason("BALANCE_DAY_UNTRUSTED")
	}
	in, out := map[string]*big.Int{}, map[string]*big.Int{}
	unknownFee := map[string]*big.Int{}
	lsm := false
	for _, r := range rows {
		sign, known, isLSM := flowSign(r.Category, r.Direction)
		c.count("rows", 1)
		if r.Category == "swap" && r.Direction == "out" && r.RewardTrigger == "stream_exit" {
			// The coins a finished stream spent left the wallet at the
			// subscription (protocol_deposit); the exit moves none of them.
			sign = 0
			c.count("escrow_spent_rows", 1)
		}
		if r.Category == categoryNFTSale || r.Category == categoryNFTMint {
			switch nftCoinStatus(r) {
			case "":
			case "self":
				sign, known = -1, true
			case "escrow":
				// The bid left the wallet when it was escrowed; only a part of
				// it paid back by the sale moves now.
				sign = 0
				if b, ok := new(big.Int).SetString(nftDetail(r).Returned, 10); ok {
					if in[r.Denom] == nil {
						in[r.Denom] = new(big.Int)
					}
					in[r.Denom].Add(in[r.Denom], b)
				}
				c.count("nft_escrow_spent_rows", 1)
			default:
				sign = 0
				c.count("nft_rows_without_own_coins", 1)
			}
		}
		if isLSM {
			lsm = true
		}
		if !known {
			c.Status = statusFail
			c.reason("UNKNOWN_CATEGORY")
			c.count("unknown_category_rows", 1)
			continue
		}
		if r.FeeOutcomeUnknown {
			c.count("fee_outcome_unknown_rows", 1)
			if d, ok := decimals(r.Denom); ok {
				if amt, err := decimal.NewFromString(r.DeclaredFee); err == nil {
					if b, err := toBase(amt, d); err == nil {
						if unknownFee[r.Denom] == nil {
							unknownFee[r.Denom] = new(big.Int)
						}
						unknownFee[r.Denom].Add(unknownFee[r.Denom], b)
					}
				}
			}
		}
		if sign == 0 || r.Amount.IsZero() {
			continue
		}
		d, ok := decimals(r.Denom)
		if !ok {
			c.Status = statusFail
			c.reason("DECIMALS_UNKNOWN")
			c.count("decimals_unknown_rows", 1)
			continue
		}
		b, err := toBase(r.Amount, d)
		if err != nil {
			c.Status = statusFail
			c.reason("AMOUNT_PRECISION_LOSS")
			c.count("precision_loss_rows", 1)
			continue
		}
		m := in
		if sign < 0 {
			m = out
		}
		if m[r.Denom] == nil {
			m[r.Denom] = new(big.Int)
		}
		m[r.Denom].Add(m[r.Denom], b)
	}
	ot, ct := open.totals(native), close.totals(native)
	denoms := map[string]bool{}
	for _, m := range []map[string]*big.Int{ot, ct, in, out} {
		for d := range m {
			denoms[d] = true
		}
	}
	var names []string
	for d := range denoms {
		names = append(names, d)
	}
	sort.Strings(names)
	zero := new(big.Int)
	val := func(m map[string]*big.Int, d string) *big.Int {
		if v := m[d]; v != nil {
			return v
		}
		return zero
	}
	var detail []denomResult
	for _, d := range names {
		exp := new(big.Int).Add(val(ot, d), val(in, d))
		exp.Sub(exp, val(out, d))
		res := new(big.Int).Sub(val(ct, d), exp)
		dr := denomResult{Denom: d, Open: val(ot, d).String(), In: val(in, d).String(), Out: val(out, d).String(),
			Expected: exp.String(), Close: val(ct, d).String(), Residual: res.String()}
		c.count("denoms", 1)
		if res.Sign() != 0 {
			switch {
			case lsm && (d == native || strings.Contains(d, "valoper")):
				dr.Reason = "LSM_SHARES_UNMODELLED"
				c.Status = worst(c.Status, statusIncomplete)
			case unknownFee[d] != nil && new(big.Int).Neg(res).Cmp(unknownFee[d]) == 0:
				dr.Reason = "FEE_OUTCOME_UNKNOWN_EXPLAINS"
				c.Status = worst(c.Status, statusFail)
			case d == native && res.Sign() < 0:
				dr.Reason = "NATIVE_SHORTFALL_UNEXPLAINED"
				c.Status = statusFail
			default:
				dr.Reason = "RESIDUAL"
				c.Status = statusFail
			}
			c.reason(dr.Reason)
			c.count("denoms_mismatched", 1)
		} else {
			c.count("denoms_tied", 1)
		}
		detail = append(detail, dr)
	}
	if lsm {
		// Share movements (tokenize, redeem, share records) and the basis
		// they carry are not modelled independently, so the wallet cannot
		// pass on units alone.
		c.Status = worst(c.Status, statusIncomplete)
		c.reason("LSM_NOT_MODELLED")
	}
	c.Detail = detail
	return c
}

// rawReward is one withdraw_rewards (or withdraw_tokenize_share_reward)
// chain event credited to the wallet as delegator, split per coin.
type rawReward struct {
	TxHash    string
	Height    int64
	Time      time.Time
	Validator string
	Denom     string
	Amount    *big.Int
	Type      string
}

// parseCoins splits "123uatom,4ibc/ABC" into denom amounts.
func parseCoins(s string) (map[string]*big.Int, error) {
	out := map[string]*big.Int{}
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := 0
		for i < len(part) && part[i] >= '0' && part[i] <= '9' {
			i++
		}
		if i == 0 || i == len(part) {
			return nil, fmt.Errorf("coin %q", part)
		}
		b, ok := new(big.Int).SetString(part[:i], 10)
		if !ok {
			return nil, fmt.Errorf("coin %q", part)
		}
		d := part[i:]
		if out[d] == nil {
			out[d] = new(big.Int)
		}
		out[d].Add(out[d], b)
	}
	return out, nil
}

type rewardKey struct {
	Tx, Validator, Denom, Amount string
}

// rewardsOnce matches chain reward events against reward rows as a
// multiset on (tx hash, validator, denom, base amount). Every chain event
// must appear exactly once and every reward row must have its chain event.
func rewardsOnce(raw []rawReward, rows []eventRow, wallet string, decimals func(string) (int, bool)) checkResult {
	c := checkResult{Name: "rewards_once", Status: statusPass}
	want := map[rewardKey]int{}
	for _, r := range raw {
		if r.Amount.Sign() == 0 {
			c.count("chain_zero_events", 1)
			continue
		}
		want[rewardKey{strings.ToUpper(r.TxHash), r.Validator, r.Denom, r.Amount.String()}]++
		c.count("chain_events", 1)
	}
	got := map[rewardKey]int{}
	for _, r := range rows {
		if r.Category != "reward" || r.Direction != "in" {
			continue
		}
		c.count("report_rows", 1)
		d, ok := decimals(r.Denom)
		if !ok {
			c.Status = statusFail
			c.reason("DECIMALS_UNKNOWN")
			continue
		}
		b, err := toBase(r.Amount, d)
		if err != nil {
			c.Status = statusFail
			c.reason("AMOUNT_PRECISION_LOSS")
			continue
		}
		got[rewardKey{r.TxHash, r.Validator, r.Denom, b.String()}]++
	}
	type diff struct {
		Key  rewardKey `json:"key"`
		Want int       `json:"chain"`
		Got  int       `json:"report"`
	}
	var diffs []diff
	keys := map[rewardKey]bool{}
	for k := range want {
		keys[k] = true
	}
	for k := range got {
		keys[k] = true
	}
	for k := range keys {
		w, g := want[k], got[k]
		switch {
		case w == g:
			c.count("matched", w)
		case g == 0:
			c.count("missing_in_report", w)
			c.reason("REWARD_MISSING")
		case w == 0:
			c.count("extra_in_report", g)
			c.reason("REWARD_WITHOUT_CHAIN_EVENT")
		case g > w:
			c.count("duplicated_in_report", g-w)
			c.count("matched", w)
			c.reason("REWARD_DUPLICATED")
		default:
			c.count("missing_in_report", w-g)
			c.count("matched", g)
			c.reason("REWARD_MISSING")
		}
		if w != g {
			c.Status = statusFail
			diffs = append(diffs, diff{k, w, g})
		}
	}
	sort.Slice(diffs, func(i, j int) bool { return fmt.Sprint(diffs[i].Key) < fmt.Sprint(diffs[j].Key) })
	c.Detail = diffs
	return c
}

// priceDay compares each reward row's unit price with the oracle's price for
// the UTC day of the row. oracle returns usd, the day it answered for, and
// whether it had a price.
type oracleAnswer struct {
	USD   float64
	Date  string
	Found bool
}

// peg proves a day on which the row's coin was worth a dollar, for a row priced at
// exactly one dollar that the oracle has no price for.
func rewardPriceDay(rows []eventRow, oracle func(denom, day string) (oracleAnswer, error), peg func(denom, day string) error) checkResult {
	c := checkResult{Name: "reward_price_day", Status: statusPass}
	type mis struct {
		Day, Denom, Row, Oracle, OracleDate, Source string
	}
	var bad []mis
	for _, r := range rows {
		if r.Category != "reward" || r.Direction != "in" || r.excluded() {
			continue
		}
		day := r.Time.Format("2006-01-02")
		c.count("rows", 1)
		if r.PriceMissing {
			c.count("price_missing", 1)
			c.Status = worst(c.Status, statusIncomplete)
			c.reason("REWARD_UNPRICED")
			continue
		}
		a, err := oracle(r.Denom, day)
		if err != nil {
			c.Status = statusFail
			c.reason("ORACLE_UNREACHABLE")
			continue
		}
		rp, err := decimal.NewFromString(r.UnitPrice)
		if err != nil {
			c.Status = statusFail
			c.reason("ROW_PRICE_UNPARSABLE")
			continue
		}
		if !a.Found && rp.Equal(decimal.NewFromInt(1)) {
			if perr := peg(r.Denom, day); perr == nil {
				c.count("dollar_peg_proven", 1)
				continue
			}
		}
		if !a.Found {
			c.count("oracle_no_price", 1)
			c.Status = statusFail
			c.reason("ROW_PRICED_ORACLE_HAS_NONE")
			bad = append(bad, mis{day, r.Denom, r.UnitPrice, "", a.Date, r.PriceSource})
			continue
		}
		if a.Date != "" && a.Date != day {
			// The oracle filled the day from an earlier day: the row is
			// priced, but not at its own day's price.
			c.count("oracle_other_day", 1)
			c.Status = worst(c.Status, statusIncomplete)
			c.reason("ORACLE_ANSWERED_OTHER_DAY")
		}
		if !rp.Equal(decimal.NewFromFloat(a.USD)) {
			c.count("price_differs", 1)
			c.Status = statusFail
			c.reason("REWARD_PRICE_NOT_DAY_PRICE")
			bad = append(bad, mis{day, r.Denom, r.UnitPrice, decimal.NewFromFloat(a.USD).String(), a.Date, r.PriceSource})
			continue
		}
		c.count("day_price_matched", 1)
	}
	c.Detail = bad
	return c
}

// form8949Line is one Form 8949 CSV line.
type form8949Line struct {
	Address      string
	Part         string
	Quantity     decimal.Decimal
	Asset        string
	Acquired     string
	Sold         string
	Proceeds     decimal.Decimal
	Basis        decimal.Decimal
	Gain         decimal.Decimal
	BasisUnknown bool
	ProceedsUnk  bool
}

func parse8949(body []byte) ([]form8949Line, error) {
	cr := csv.NewReader(bytes.NewReader(body))
	cr.FieldsPerRecord = -1
	head, err := cr.Read()
	if err != nil {
		return nil, err
	}
	col := map[string]int{}
	for i, h := range head {
		col[h] = i
	}
	for _, n := range []string{"Address", "Part", "Description of property", "Date acquired", "Date sold", "Proceeds (USD)",
		"Cost basis (USD)", "Gain or loss (USD)", "Basis unknown", "Proceeds unknown"} {
		if _, ok := col[n]; !ok {
			return nil, fmt.Errorf("8949 lacks column %s", n)
		}
	}
	var out []form8949Line
	for line := 2; ; line++ {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		get := func(n string) string { return rec[col[n]] }
		num := func(n string) (decimal.Decimal, error) {
			v := strings.TrimSpace(get(n))
			if v == "" {
				return decimal.Zero, nil
			}
			return decimal.NewFromString(v)
		}
		l := form8949Line{Address: get("Address"), Part: get("Part"), Acquired: get("Date acquired"), Sold: get("Date sold"),
			BasisUnknown: get("Basis unknown") == "true", ProceedsUnk: get("Proceeds unknown") == "true"}
		desc := strings.Fields(get("Description of property"))
		if len(desc) >= 2 {
			if q, err := decimal.NewFromString(desc[0]); err == nil {
				l.Quantity, l.Asset = q, desc[1]
			}
		}
		// An NFT line reads "NFT <asset>" plus optional notes: one item.
		if rest, ok := strings.CutPrefix(get("Description of property"), "NFT "); ok && l.Asset == "" {
			rest, _, _ = strings.Cut(rest, " (")
			rest, _, _ = strings.Cut(rest, " | ")
			l.Quantity, l.Asset = decimal.NewFromInt(1), strings.TrimSpace(rest)
		}
		if l.Asset == "" {
			return nil, fmt.Errorf("8949 line %d: description has no quantity", line)
		}
		if l.Proceeds, err = num("Proceeds (USD)"); err != nil {
			return nil, fmt.Errorf("8949 line %d proceeds: %w", line, err)
		}
		if l.Basis, err = num("Cost basis (USD)"); err != nil {
			return nil, fmt.Errorf("8949 line %d basis: %w", line, err)
		}
		if l.Gain, err = num("Gain or loss (USD)"); err != nil {
			return nil, fmt.Errorf("8949 line %d gain: %w", line, err)
		}
		out = append(out, l)
	}
	return out, nil
}

type scheduleD struct {
	UnknownBasis    int    `json:"unknown_basis_lines"`
	UnknownProceeds int    `json:"unknown_proceeds_lines"`
	STProceeds      string `json:"short_term_proceeds"`
	STBasis         string `json:"short_term_cost_basis"`
	STGain          string `json:"short_term_gain_loss"`
	LTProceeds      string `json:"long_term_proceeds"`
	LTBasis         string `json:"long_term_cost_basis"`
	LTGain          string `json:"long_term_gain_loss"`
	Net             string `json:"net_gain_loss"`
}

// tieCents compares a total with the sum of displayed lines. tie is exact at
// the cent; drift is a difference inside the per-line rounding bound.
func tieCents(total decimal.Decimal, lines []decimal.Decimal) (tie bool, drift bool, diff decimal.Decimal) {
	sum := decimal.Zero
	for _, l := range lines {
		sum = sum.Add(l)
	}
	diff = total.Round(2).Sub(sum)
	if diff.IsZero() {
		return true, false, diff
	}
	bound := decimal.New(5, -3).Mul(decimal.NewFromInt(int64(len(lines) + 1)))
	return false, diff.Abs().LessThanOrEqual(bound), diff
}

func dec(s string) decimal.Decimal {
	d, err := decimal.NewFromString(strings.TrimSpace(s))
	if err != nil {
		return decimal.Zero
	}
	return d
}

// disposalCategory reports whether an outgoing row is a disposal that
// Form 8949 must carry. A plain transfer or IBC send out is a disposal at
// its value unless it moves a reward to the withdraw address or the user
// tagged it internal_transfer, protocol_deposit or spam (the API's rule).
func disposalCategory(r eventRow) bool {
	if r.Direction != "out" || !r.Taxable || r.excluded() || r.FeeOutcomeUnknown {
		return false
	}
	switch r.UserTag {
	case "internal_transfer", "protocol_deposit", "spam":
		return false
	}
	switch r.Category {
	case "fee", "swap", "expense", "nft_mint", "nft_sale", "gov_deposit_burn", "ibc_out":
		return true
	case "transfer":
		return r.RewardTrigger != "withdraw_address"
	}
	return false
}

const (
	categoryNFTSale = "nft_sale"
	categoryNFTMint = "nft_mint"
)

// nftPayment reports whether a row is an NFT received for coins.
func nftPayment(r eventRow) bool {
	if (r.Category != categoryNFTSale && r.Category != categoryNFTMint) || r.Direction == "out" {
		return false
	}
	switch nftCoinStatus(r) {
	case "", "escrow", "self":
	default:
		return false
	}
	return r.Taxable && !r.excluded() && r.UserTag == "" && r.Amount.IsPositive()
}

// nftCoinStatus is what the engine says of the coins of an NFT trade, empty
// when the wallet itself paid or received the row's amount in the trade.
func nftCoinStatus(r eventRow) string {
	return nftDetail(r).Coin
}

type nftDetails struct {
	Coin     string `json:"nft_coin"`
	Returned string `json:"nft_returned"`
}

func nftDetail(r eventRow) nftDetails {
	var d nftDetails
	if json.Unmarshal([]byte(r.Detail), &d) != nil {
		return nftDetails{}
	}
	return d
}

// formTies checks Form 8949 against Schedule D, and recomputes 8949
// quantities and proceeds from the exported disposal rows.
func formTies(lines []form8949Line, sd scheduleD, rows []eventRow, wallet string) checkResult {
	c := checkResult{Name: "form_8949_schedule_d", Status: statusPass}
	var stP, stB, stG, ltP, ltB, ltG []decimal.Decimal
	unknownBasis, unknownProceeds := 0, 0
	qty := map[string]decimal.Decimal{}
	proceeds := []decimal.Decimal{}
	for _, l := range lines {
		c.count("lines", 1)
		if l.BasisUnknown {
			unknownBasis++
		}
		if l.ProceedsUnk {
			unknownProceeds++
		}
		switch {
		case strings.HasPrefix(l.Part, "I "):
			stP, stB, stG = append(stP, l.Proceeds), append(stB, l.Basis), append(stG, l.Gain)
		case strings.HasPrefix(l.Part, "II "):
			ltP, ltB, ltG = append(ltP, l.Proceeds), append(ltB, l.Basis), append(ltG, l.Gain)
		default:
			c.Status = statusFail
			c.reason("PART_UNKNOWN")
		}
		if !l.Proceeds.Sub(l.Basis).Equal(l.Gain) {
			c.count("line_gain_not_proceeds_minus_basis", 1)
			c.Status = statusFail
			c.reason("LINE_GAIN_ARITHMETIC")
		}
		qty[l.Asset] = qty[l.Asset].Add(l.Quantity)
		proceeds = append(proceeds, l.Proceeds)
	}
	c.count("basis_unknown_lines", unknownBasis)
	c.count("proceeds_unknown_lines", unknownProceeds)
	if unknownBasis != sd.UnknownBasis || unknownProceeds != sd.UnknownProceeds {
		c.Status = statusFail
		c.reason("UNKNOWN_LINE_COUNT_MISMATCH")
	}
	if unknownBasis > 0 || unknownProceeds > 0 {
		c.Status = worst(c.Status, statusIncomplete)
		c.reason("BASIS_OR_PROCEEDS_UNKNOWN")
	}
	type tie struct {
		Field string `json:"field"`
		Total string `json:"schedule_d"`
		Diff  string `json:"diff"`
	}
	var ties []tie
	for _, t := range []struct {
		name  string
		total string
		lines []decimal.Decimal
	}{
		{"short_term_proceeds", sd.STProceeds, stP}, {"short_term_cost_basis", sd.STBasis, stB}, {"short_term_gain_loss", sd.STGain, stG},
		{"long_term_proceeds", sd.LTProceeds, ltP}, {"long_term_cost_basis", sd.LTBasis, ltB}, {"long_term_gain_loss", sd.LTGain, ltG},
	} {
		ok, drift, diff := tieCents(dec(t.total), t.lines)
		ties = append(ties, tie{t.name, t.total, diff.String()})
		if ok {
			c.count("totals_tied", 1)
			continue
		}
		c.Status = statusFail
		if drift {
			c.reason("SCHEDULE_D_ROUNDING_DRIFT")
			c.count("totals_rounding_drift", 1)
		} else {
			c.reason("SCHEDULE_D_MISMATCH")
			c.count("totals_mismatch", 1)
		}
	}
	if !dec(sd.STGain).Add(dec(sd.LTGain)).Equal(dec(sd.Net)) {
		c.Status = statusFail
		c.reason("NET_NOT_SHORT_PLUS_LONG")
	}
	// Recompute from the exported rows: disposal quantity per asset and
	// proceeds (the row's value at disposal).
	rowQty := map[string]decimal.Decimal{}
	var rowVals []decimal.Decimal
	rowProceeds := decimal.Zero
	for _, r := range rows {
		if !disposalCategory(r) {
			continue
		}
		c.count("disposal_rows", 1)
		if r.Category == categoryNFTSale {
			// One item is sold, whatever its price in coins.
			rowQty[r.NFTAsset] = rowQty[r.NFTAsset].Add(decimal.NewFromInt(1))
		} else {
			rowQty[r.Asset] = rowQty[r.Asset].Add(r.Amount)
		}
		if r.PriceMissing || nftCoinStatus(r) == "not_established" {
			c.count("disposal_rows_unpriced", 1)
			continue
		}
		rowVals = append(rowVals, dec(r.Value))
		rowProceeds = rowProceeds.Add(dec(r.Value))
	}
	// Coins paid for an NFT are given up at their value that day: a disposal
	// of the coin that Form 8949 must carry beside the NFT's own lot.
	paid := map[string]decimal.Decimal{}
	for _, r := range rows {
		if nftPayment(r) {
			c.count("nft_payment_rows", 1)
			paid[r.Asset] = paid[r.Asset].Add(r.Amount)
			if !r.PriceMissing {
				rowVals = append(rowVals, dec(r.Value))
				rowProceeds = rowProceeds.Add(dec(r.Value))
			}
		}
	}
	assets := map[string]bool{}
	for a := range paid {
		assets[a] = true
	}
	for a := range qty {
		assets[a] = true
	}
	for a := range rowQty {
		assets[a] = true
	}
	for a := range assets {
		switch {
		case qty[a].Equal(rowQty[a].Add(paid[a])):
			c.count("assets_quantity_tied", 1)
		case qty[a].Equal(rowQty[a]):
			c.Status = statusFail
			c.reason("NFT_PAYMENT_NOT_ON_8949")
			c.count("assets_nft_payment_missing", 1)
		default:
			c.Status = statusFail
			c.reason("DISPOSAL_QUANTITY_MISMATCH")
			c.count("assets_quantity_mismatch", 1)
		}
	}
	ok, drift, diff := tieCents(rowProceeds, proceeds)
	ties = append(ties, tie{"proceeds_from_rows", rowProceeds.String(), diff.String()})
	switch {
	case ok:
	case drift:
		// The form prints each lot line rounded to the cent and its totals
		// are the sum of those printed lines (Dan's printed-totals
		// decision), so the exact row values can differ from the printed
		// lines by at most half a cent a line. Known class F2, disclosed.
		c.count("proceeds_rows_line_rounding", 1)
	default:
		c.Status = statusFail
		c.reason("PROCEEDS_FROM_ROWS_MISMATCH")
	}
	for _, l := range lines {
		if !strings.EqualFold(l.Address, wallet) {
			c.Status = statusFail
			c.reason("LINE_FOR_OTHER_WALLET")
			c.count("lines_other_wallet", 1)
		}
	}
	c.Detail = ties
	return c
}

// incomeCSV is the /income CSV: its rows, TOTAL line and WARNING presence.
type incomeCSV struct {
	Values   []decimal.Decimal
	Unpriced int
	Total    decimal.Decimal
	HasTotal bool
	Warning  bool
}

func parseIncomeCSV(body []byte) (incomeCSV, error) {
	var out incomeCSV
	cr := csv.NewReader(bytes.NewReader(body))
	cr.FieldsPerRecord = -1
	head, err := cr.Read()
	if err != nil {
		return out, err
	}
	col := map[string]int{}
	for i, h := range head {
		col[h] = i
	}
	for _, n := range []string{"type", "value_usd", "unit_price_usd"} {
		if _, ok := col[n]; !ok {
			return out, fmt.Errorf("income CSV lacks %s", n)
		}
	}
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, err
		}
		typ := rec[col["type"]]
		val := rec[col["value_usd"]]
		switch {
		case typ == "TOTAL":
			out.Total, out.HasTotal = dec(val), true
		case strings.HasPrefix(typ, "SUBTOTAL"), typ == "RECOGNITION POLICY":
		case strings.HasPrefix(typ, "WARNING"):
			out.Warning = true
		default:
			if strings.TrimSpace(rec[col["unit_price_usd"]]) == "" {
				out.Unpriced++
				continue
			}
			out.Values = append(out.Values, dec(val))
		}
	}
	return out, nil
}

func incomeCategory(r eventRow) bool {
	if r.Direction != "in" || !r.Taxable || r.excluded() {
		return false
	}
	switch r.Category {
	case "reward", "commission", "income":
		return true
	}
	return false
}

// incomeTies checks the income TOTAL against its own rows and against the
// income rows of the exported events.
func incomeTies(inc incomeCSV, rows []eventRow) checkResult {
	c := checkResult{Name: "income_total", Status: statusPass}
	if !inc.HasTotal {
		c.Status = statusFail
		c.reason("INCOME_TOTAL_MISSING")
		return c
	}
	c.count("income_rows", len(inc.Values)+inc.Unpriced)
	c.count("income_rows_unpriced", inc.Unpriced)
	ok, drift, diff := tieCents(inc.Total, inc.Values)
	type tie struct{ Field, Total, Diff string }
	ties := []tie{{"total_vs_rows", inc.Total.String(), diff.String()}}
	if !ok {
		c.Status = statusFail
		if drift {
			c.reason("INCOME_ROUNDING_DRIFT")
		} else {
			c.reason("INCOME_TOTAL_MISMATCH")
		}
	}
	evSum := decimal.Zero
	n := 0
	unpriced := 0
	for _, r := range rows {
		if !incomeCategory(r) {
			continue
		}
		n++
		if r.PriceMissing {
			unpriced++
			continue
		}
		evSum = evSum.Add(dec(r.Value))
	}
	c.count("event_income_rows", n)
	if n != len(inc.Values)+inc.Unpriced {
		c.Status = statusFail
		c.reason("INCOME_ROW_COUNT_DIFFERS_FROM_EVENTS")
	}
	if !evSum.Round(2).Equal(inc.Total.Round(2)) {
		c.Status = statusFail
		c.reason("INCOME_TOTAL_NOT_EVENTS_TOTAL")
	}
	ties = append(ties, tie{"total_vs_events", evSum.String(), inc.Total.Round(2).Sub(evSum.Round(2)).String()})
	if unpriced > 0 || inc.Unpriced > 0 {
		c.Status = worst(c.Status, statusIncomplete)
		c.reason("INCOME_UNPRICED_ROWS")
		if !inc.Warning {
			c.Status = statusFail
			c.reason("UNPRICED_WITHOUT_WARNING")
		}
	}
	c.Detail = ties
	return c
}

// priceCoverage counts taxable rows by price state. A priced row must name
// its source; an unpriced row must carry no value.
func priceCoverage(rows []eventRow) checkResult {
	c := checkResult{Name: "price_coverage", Status: statusPass}
	for _, r := range rows {
		if !r.Taxable || r.excluded() || r.FeeOutcomeUnknown || r.Amount.IsZero() {
			continue
		}
		c.count("taxable_rows", 1)
		switch {
		case r.PriceMissing:
			c.count("unpriced", 1)
			if strings.TrimSpace(r.Value) != "" && !dec(r.Value).IsZero() {
				c.Status = statusFail
				c.reason("UNPRICED_ROW_HAS_VALUE")
			}
			c.Status = worst(c.Status, statusIncomplete)
			c.reason("UNPRICED_ROWS")
		case strings.TrimSpace(r.PriceSource) == "":
			c.count("priced_without_source", 1)
			c.Status = statusFail
			c.reason("PRICE_SOURCE_MISSING")
		default:
			c.count("priced_source_"+r.PriceSource, 1)
			if r.PriceImplied {
				c.count("price_implied", 1)
			}
		}
		if r.DecimalsAssumed {
			c.count("decimals_assumed", 1)
			c.Status = worst(c.Status, statusIncomplete)
			c.reason("DECIMALS_ASSUMED")
		}
	}
	return c
}

// positionsVsChain compares the lot engine's closing quantity per denom
// with the stored chain holdings.
type positionLine struct {
	Asset                string `json:"asset"`
	Denom                string `json:"denom"`
	Quantity             string `json:"quantity"`
	BasisUnknownQuantity string `json:"basis_unknown_quantity"`
	PriceMissing         bool   `json:"price_missing"`
}

func positionsVsChain(pos []positionLine, close holdings, native string, excluded map[string]bool, decimals func(string) (int, bool)) checkResult {
	c := checkResult{Name: "lots_vs_chain", Status: statusPass}
	ct := close.totals(native)
	seen := map[string]bool{}
	type mis struct{ Denom, Lots, Chain string }
	var bad []mis
	for _, p := range pos {
		seen[p.Denom] = true
		d, ok := decimals(p.Denom)
		if !ok {
			c.Status = statusFail
			c.reason("DECIMALS_UNKNOWN")
			continue
		}
		q, err := toBase(dec(p.Quantity), d)
		if err != nil {
			c.Status = statusFail
			c.reason("AMOUNT_PRECISION_LOSS")
			continue
		}
		chain := ct[p.Denom]
		if chain == nil {
			chain = new(big.Int)
		}
		if q.Cmp(chain) != 0 {
			c.Status = statusFail
			c.reason("LOTS_NOT_CHAIN")
			c.count("denoms_mismatch", 1)
			bad = append(bad, mis{p.Denom, q.String(), chain.String()})
			c.excess = append(c.excess, [3]string{p.Denom, q.String(), chain.String()})
		} else {
			c.count("denoms_tied", 1)
		}
		if !dec(p.BasisUnknownQuantity).IsZero() {
			c.count("denoms_with_basis_unknown_quantity", 1)
			c.Status = worst(c.Status, statusIncomplete)
			c.reason("OPEN_LOTS_BASIS_UNKNOWN")
		}
	}
	for d, v := range ct {
		if seen[d] || v.Sign() == 0 {
			continue
		}
		if excluded[d] {
			c.count("excluded_denoms_held", 1)
			continue
		}
		c.Status = statusFail
		c.reason("CHAIN_HOLDING_WITHOUT_LOTS")
		c.count("denoms_without_lots", 1)
		bad = append(bad, mis{d, "0", v.String()})
	}
	c.Detail = bad
	return c
}

// nodeVsStored compares stored closing holdings with the node's state at the
// same height, per component.
func nodeVsStored(stored, node holdings) checkResult {
	c := checkResult{Name: "close_vs_node", Status: statusPass}
	type mis struct{ Part, Key, Stored, Node string }
	var bad []mis
	cmp := func(part string, a, b map[string]*big.Int) {
		keys := map[string]bool{}
		for k := range a {
			keys[k] = true
		}
		for k := range b {
			keys[k] = true
		}
		for k := range keys {
			x, y := a[k], b[k]
			if x == nil {
				x = new(big.Int)
			}
			if y == nil {
				y = new(big.Int)
			}
			if x.Cmp(y) != 0 {
				c.Status = statusFail
				c.reason("STORED_NOT_NODE_" + strings.ToUpper(part))
				c.count(part+"_mismatch", 1)
				bad = append(bad, mis{part, k, x.String(), y.String()})
			} else if x.Sign() != 0 {
				c.count(part+"_tied", 1)
			}
		}
	}
	cmp("liquid", stored.Liquid, node.Liquid)
	cmp("delegations", stored.Delegations, node.Delegations)
	cmp("unbonding", stored.Unbonding, node.Unbonding)
	c.Detail = bad
	return c
}

// volatileKeys are response fields that carry the time a response was
// generated, not report content. generatedStamp is the same time written
// into prose, as the coverage statement's summary and text do.
var (
	volatileKeys   = map[string]bool{"generated_at": true}
	generatedStamp = regexp.MustCompile(`(?i)\b(generated )\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z| UTC)?`)
)

// normalizeVolatile drops volatileKeys from a JSON body so two fetches can
// be compared on content. A body that is not JSON comes back unchanged.
func normalizeVolatile(body []byte) []byte {
	var v any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return body
	}
	var strip func(any) any
	strip = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			for k := range t {
				if volatileKeys[k] {
					delete(t, k)
				} else {
					t[k] = strip(t[k])
				}
			}
		case []any:
			for i := range t {
				t[i] = strip(t[i])
			}
		case string:
			return generatedStamp.ReplaceAllString(t, "${1}<time>")
		}
		return x
	}
	out, err := json.Marshal(strip(v))
	if err != nil {
		return body
	}
	return out
}

func normalizeAll(m map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = normalizeVolatile(v)
	}
	return out
}

// determinism compares two fetches of each endpoint byte for byte.
func determinism(first, second map[string][]byte) checkResult {
	c := checkResult{Name: "rerun_identical", Status: statusPass}
	var names []string
	for k := range first {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if bytes.Equal(first[k], second[k]) {
			c.count("identical", 1)
			continue
		}
		c.Status = statusFail
		c.count("differs", 1)
		c.reason("RERUN_DIFFERS_" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")))
	}
	return c
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
