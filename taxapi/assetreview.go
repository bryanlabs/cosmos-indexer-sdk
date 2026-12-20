package taxapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	// MaxAssetDecisionsJSONBytes bounds a user-supplied asset-review payload.
	// It is sized for MaxUserPrices price: keys of about 130 bytes each.
	MaxAssetDecisionsJSONBytes = 4 << 20
	MaxAssetDecisions          = 500
	MaxAssetDecisionRecordID   = 256
	MaxAssetDecisionToken      = 32
	// MaxUserPrices bounds the price: keys, which do not count toward
	// MaxAssetDecisions: one wallet can have thousands of unpriced days.
	MaxUserPrices = 25000
	// MaxSemanticDecisions bounds the semantic record IDs, which do not count
	// toward MaxAssetDecisions: one wallet can hold thousands of contract
	// rows waiting on classification.
	MaxSemanticDecisions = 10000
)

const (
	AssetDecisionExclude  = "exclude"
	AssetDecisionOverride = "override"
)

// AssetDecision is an explicit treatment for a flagged receipt. An omitted
// map entry is unreviewed, never an implicit exclusion or override.
//
// A decision uses one of these key families; identity rules use most specific first:
//
//	<record_id>          one receipt (quantity, value_usd, cost_basis_usd and
//	                     acquired_date are totals for that receipt)
//	denom:<raw_denom>    every flagged receipt of that token in the report;
//	                     an override carries token and unit_value_usd, and each
//	                     receipt's value and basis are quantity times that unit
//	                     price on its own receipt date
//	policy:spam          every receipt flagged with the spam_memo reason that
//	                     has no more specific decision; exclude only
//	price:<raw_denom>@<YYYY-MM-DD>
//	                     an override with unit_value_usd: the user's USD unit
//	                     price for every unpriced row of that on-chain denom
//	                     on that UTC day
//	price:<HASH>#<m>#<s> an override with value_usd: the user's total USD value
//	                     for one unpriced row, keyed like a row tag
//	genesis:<address>   optional Hub 1 opening basis: acquired_date and exactly
//	                     one of total cost_basis_usd or unit_value_usd per ATOM
//	<semantic_record_id> one row waiting on classification review
//	                     (semantic_decision.go); it carries classification and
//	                     no mode
//
// A price: decision only fills a price the reference sources left missing; it
// never replaces an oracle, pegged or implied price, and it never reaches a
// flagged receipt, which is valued through its identity decision instead. It
// sets the value only: the row keeps its own token, quantity and date, and its
// basis follows the methodology (the value for income, unknown for a
// transfer in), so it carries no token, quantity, cost_basis_usd or
// acquired_date.
//
// Classification settles the semantic review of the row its record key
// names: on a semantic record ID, or on a flagged receipt's record ID beside
// its mode. Denom, policy and price keys never carry it (semantic_decision.go).
//
// AppliedFrom is set by the server on the materialized per-receipt decision to
// say which key produced it; a request must not set it.
type AssetDecision struct {
	Mode           string `json:"mode"`
	Token          string `json:"token,omitempty"`
	Quantity       string `json:"quantity,omitempty"`
	ValueUSD       string `json:"value_usd,omitempty"`
	CostBasisUSD   string `json:"cost_basis_usd,omitempty"`
	AcquiredDate   string `json:"acquired_date,omitempty"`
	UnitValueUSD   string `json:"unit_value_usd,omitempty"`
	Classification string `json:"classification,omitempty"`
	AppliedFrom    string `json:"applied_from,omitempty"`
}

// AssetDecisions is keyed by record ID, denom:<raw_denom>, policy:spam,
// price:<raw_denom>@<day> and price:<row key>, genesis:<address>, or a semantic record ID.
// This package deliberately does not infer record IDs or asset values.
type AssetDecisions map[string]AssetDecision

const (
	DecisionKeyDenomPrefix = "denom:"
	DecisionKeySpamPolicy  = "policy:spam"
	DecisionKeyPricePrefix = "price:"
	decisionKindPrice      = "price"
)

// decisionKeyKind classifies a decision key: "record", "denom", "policy",
// "price", "genesis" or "semantic".
func decisionKeyKind(key string) string {
	switch {
	case strings.HasPrefix(key, DecisionKeyGenesisPrefix):
		return decisionKindGenesis
	case key == DecisionKeySpamPolicy:
		return "policy"
	case strings.HasPrefix(key, DecisionKeyPricePrefix):
		return decisionKindPrice
	case strings.HasPrefix(key, DecisionKeyDenomPrefix):
		return apiDenom
	case strings.Contains(key, semanticRecordMarker):
		return decisionKindSemantic
	default:
		return apiRecord
	}
}

// ParseAssetDecisions parses and normalizes a bounded user-supplied JSON map.
// It rejects unknown fields, malformed treatments, and ambiguous exclusions.
func ParseAssetDecisions(input string) (AssetDecisions, error) {
	if len(input) > MaxAssetDecisionsJSONBytes {
		return nil, fmt.Errorf("asset decisions JSON exceeds %d bytes", MaxAssetDecisionsJSONBytes)
	}

	if err := checkDecisionJSON(json.NewDecoder(strings.NewReader(input)), 0); err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	decoder := json.NewDecoder(strings.NewReader(input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode asset decisions: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return nil, fmt.Errorf("decode asset decisions: %w", err)
	}
	if raw == nil {
		return nil, fmt.Errorf("decode asset decisions: expected JSON object")
	}
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	if err := checkDecisionCounts(keys); err != nil {
		return nil, err
	}

	out := make(AssetDecisions, len(raw))
	for recordID, value := range raw {
		if err := validateRecordID(recordID); err != nil {
			return nil, err
		}
		var decision AssetDecision
		valueDecoder := json.NewDecoder(bytes.NewReader(value))
		valueDecoder.DisallowUnknownFields()
		if err := valueDecoder.Decode(&decision); err != nil {
			return nil, fmt.Errorf(apiAssetDecisionErrorFormat, recordID, err)
		}
		if err := requireJSONEOF(valueDecoder); err != nil {
			return nil, fmt.Errorf(apiAssetDecisionErrorFormat, recordID, err)
		}
		if decision.AppliedFrom != "" {
			return nil, fmt.Errorf("asset decision %q: applied_from is set by the server", recordID)
		}
		normalized, err := NormalizeKeyedDecision(recordID, decision)
		if err != nil {
			return nil, fmt.Errorf(apiAssetDecisionErrorFormat, recordID, err)
		}
		if decisionKeyKind(recordID) == decisionKindGenesis {
			recordID, err = genesisDecisionKey(recordID)
			if err != nil {
				return nil, err
			}
			if _, exists := out[recordID]; exists {
				return nil, fmt.Errorf("duplicate normalized genesis key")
			}
		}
		out[recordID] = normalized
	}
	if err := checkUserPriceDays(out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkDecisionCounts bounds each key family: the identity keys by
// MaxAssetDecisions and the semantic record IDs by MaxSemanticDecisions. The
// price: keys are bounded by checkUserPriceDays.
func checkDecisionCounts(keys []string) error {
	identity, semantic := 0, 0
	for _, key := range keys {
		switch decisionKeyKind(key) {
		case decisionKindPrice:
		case decisionKindSemantic:
			semantic++
		default:
			identity++
		}
	}
	if identity > MaxAssetDecisions {
		return fmt.Errorf("asset decisions exceed %d entries", MaxAssetDecisions)
	}
	if semantic > MaxSemanticDecisions {
		return fmt.Errorf("semantic decisions exceed %d entries", MaxSemanticDecisions)
	}
	return nil
}

// checkUserPriceDays bounds the price: keys.
func checkUserPriceDays(decisions AssetDecisions) error {
	n := 0
	for key := range decisions {
		if decisionKeyKind(key) == decisionKindPrice {
			n++
		}
	}
	if n > MaxUserPrices {
		return fmt.Errorf("user prices exceed %d entries", MaxUserPrices)
	}
	return nil
}

// userPriceRowKey reports whether a price: key names one row (a row tag key
// HASH#message#sub) rather than a denom.
func userPriceRowKey(key string) bool {
	return strings.Contains(strings.TrimPrefix(key, DecisionKeyPricePrefix), rowKeySep)
}

// userPriceDenomDay splits a price:<raw_denom>@<YYYY-MM-DD> key.
func userPriceDenomDay(key string) (denom, day string, ok bool) {
	target := strings.TrimPrefix(key, DecisionKeyPricePrefix)
	at := strings.LastIndexByte(target, '@')
	if at <= 0 {
		return "", "", false
	}
	return target[:at], target[at+1:], true
}

// normalizeUserPrice validates a price: decision. It is an override that sets
// a value only: value_usd (the row's total) on a row key, unit_value_usd on a
// denom and day key. Values are nonnegative USD, with explicit zero allowed.
func normalizeUserPrice(key string, decision AssetDecision) (AssetDecision, error) {
	target := strings.TrimPrefix(key, DecisionKeyPricePrefix)
	if target == "" {
		return AssetDecision{}, fmt.Errorf("price key needs <raw_denom>@<YYYY-MM-DD> or a row key after %q", DecisionKeyPricePrefix)
	}
	if decision.Classification != "" {
		return AssetDecision{}, fmt.Errorf("a price: key sets a value only; classification belongs on the row's record ID")
	}
	if decision.Mode != AssetDecisionOverride {
		return AssetDecision{}, fmt.Errorf("a price: key takes mode %q", AssetDecisionOverride)
	}
	if decision.Token != "" || decision.Quantity != "" || decision.CostBasisUSD != "" || decision.AcquiredDate != "" {
		return AssetDecision{}, fmt.Errorf("a user price sets the value only (value_usd on a row key, unit_value_usd on a denom and day key); the row keeps its token, quantity and date, and its basis follows the methodology")
	}
	if userPriceRowKey(key) {
		canonical, err := normalizeTagKey(target)
		if err != nil || canonical != target {
			return AssetDecision{}, fmt.Errorf("price row key must be HASH#message_index#sub_index with an uppercase hash")
		}
		if decision.UnitValueUSD != "" {
			return AssetDecision{}, fmt.Errorf("a price row key carries value_usd, the row's total; unit_value_usd belongs on price:<raw_denom>@<YYYY-MM-DD>")
		}
		if err := validateDecimal(decision.ValueUSD, false); err != nil {
			return AssetDecision{}, fmt.Errorf("value_usd: %w", err)
		}
		return AssetDecision{Mode: AssetDecisionOverride, ValueUSD: decision.ValueUSD, AppliedFrom: decision.AppliedFrom}, nil
	}
	denom, day, ok := userPriceDenomDay(key)
	if !ok || strings.ContainsAny(denom, "@ ") {
		return AssetDecision{}, fmt.Errorf("price key must be price:<raw_denom>@<YYYY-MM-DD> or price:<row key>")
	}
	if err := validateDate(day); err != nil {
		return AssetDecision{}, fmt.Errorf("price key day: %w", err)
	}
	if decision.ValueUSD != "" {
		return AssetDecision{}, fmt.Errorf("a price:<raw_denom>@<YYYY-MM-DD> key carries unit_value_usd; a row total belongs on a row key")
	}
	if err := validateDecimal(decision.UnitValueUSD, false); err != nil {
		return AssetDecision{}, fmt.Errorf("unit_value_usd: %w", err)
	}
	return AssetDecision{Mode: AssetDecisionOverride, UnitValueUSD: decision.UnitValueUSD, AppliedFrom: decision.AppliedFrom}, nil
}

// NormalizeKeyedDecision validates a decision against the shape its key
// allows: a receipt override carries totals, a denom override carries a unit
// price, and the spam policy can only exclude.
func NormalizeKeyedDecision(key string, decision AssetDecision) (AssetDecision, error) {
	kind := decisionKeyKind(key)
	switch kind {
	case decisionKindGenesis:
		return normalizeGenesisDecision(key, decision)
	case decisionKindPrice:
		return normalizeUserPrice(key, decision)
	case decisionKindSemantic:
		return normalizeSemanticDecision(decision)
	}
	if kind != apiRecord && decision.Classification != "" {
		return AssetDecision{}, fmt.Errorf("classification belongs on one row's record ID, not on a %s rule", kind)
	}
	switch kind {
	case "policy":
		if decision.Mode != AssetDecisionExclude {
			return AssetDecision{}, fmt.Errorf("policy:spam can only exclude (mode %q)", AssetDecisionExclude)
		}
		return NormalizeAssetDecision(decision)
	case apiDenom:
		if len(key) <= len(DecisionKeyDenomPrefix) {
			return AssetDecision{}, fmt.Errorf("denom key needs a raw denomination after %q", DecisionKeyDenomPrefix)
		}
		if decision.Mode == AssetDecisionOverride {
			if decision.Quantity != "" || decision.ValueUSD != "" || decision.CostBasisUSD != "" || decision.AcquiredDate != "" {
				return AssetDecision{}, fmt.Errorf("a denom override carries token and unit_value_usd only; per-receipt totals belong on a record ID")
			}
			decision.Token = strings.ToUpper(strings.TrimSpace(decision.Token))
			if err := validateToken(decision.Token); err != nil {
				return AssetDecision{}, err
			}
			if err := validateDecimal(decision.UnitValueUSD, false); err != nil {
				return AssetDecision{}, fmt.Errorf("unit_value_usd: %w", err)
			}
			return AssetDecision{Mode: AssetDecisionOverride, Token: decision.Token, UnitValueUSD: decision.UnitValueUSD}, nil
		}
		return NormalizeAssetDecision(decision)
	default:
		if decision.UnitValueUSD != "" {
			return AssetDecision{}, fmt.Errorf("unit_value_usd belongs on a denom: key; a receipt override carries value_usd and cost_basis_usd totals")
		}
		return NormalizeAssetDecision(decision)
	}
}

// NormalizeAssetDecision validates a per-receipt decision and returns its
// canonical form. Tokens are trimmed and uppercased. Decimal strings remain
// exactly as supplied after validation so manually entered totals retain
// their explicit precision. AppliedFrom passes through untouched.
func NormalizeAssetDecision(decision AssetDecision) (AssetDecision, error) {
	applied, class := decision.AppliedFrom, decision.Classification
	if class != "" {
		if err := validateClassification(class); err != nil {
			return AssetDecision{}, err
		}
		if class == ClassExclude && decision.Mode != AssetDecisionExclude {
			return AssetDecision{}, fmt.Errorf("a flagged receipt is left out with mode %q; classification %q goes with it", AssetDecisionExclude, ClassExclude)
		}
	}
	switch decision.Mode {
	case AssetDecisionExclude:
		if decision.Token != "" || decision.Quantity != "" || decision.ValueUSD != "" || decision.CostBasisUSD != "" || decision.AcquiredDate != "" || decision.UnitValueUSD != "" {
			return AssetDecision{}, fmt.Errorf("exclude must not include override fields")
		}
		return AssetDecision{Mode: AssetDecisionExclude, Classification: class, AppliedFrom: applied}, nil
	case AssetDecisionOverride:
		if decision.UnitValueUSD != "" {
			return AssetDecision{}, fmt.Errorf("unit_value_usd belongs on a denom: key")
		}
		decision.Token = strings.ToUpper(strings.TrimSpace(decision.Token))
		if err := validateToken(decision.Token); err != nil {
			return AssetDecision{}, err
		}
		if err := validateDecimal(decision.Quantity, true); err != nil {
			return AssetDecision{}, fmt.Errorf("quantity: %w", err)
		}
		if err := validateDecimal(decision.ValueUSD, false); err != nil {
			return AssetDecision{}, fmt.Errorf("value_usd: %w", err)
		}
		if err := validateDecimal(decision.CostBasisUSD, false); err != nil {
			return AssetDecision{}, fmt.Errorf("cost_basis_usd: %w", err)
		}
		if err := validateDate(decision.AcquiredDate); err != nil {
			return AssetDecision{}, fmt.Errorf("acquired_date: %w", err)
		}
		return decision, nil
	default:
		return AssetDecision{}, fmt.Errorf("mode must be %q or %q", AssetDecisionExclude, AssetDecisionOverride)
	}
}

// ValidateAssetDecisions validates an in-memory decision map. It does not
// mutate it; callers that need normalized tokens should use ParseAssetDecisions
// or NormalizeAssetDecision.
func ValidateAssetDecisions(decisions AssetDecisions) error {
	keys := make([]string, 0, len(decisions))
	for key := range decisions {
		keys = append(keys, key)
	}
	if err := checkDecisionCounts(keys); err != nil {
		return err
	}
	if err := checkUserPriceDays(decisions); err != nil {
		return err
	}
	for recordID, decision := range decisions {
		if err := validateRecordID(recordID); err != nil {
			return err
		}
		if decisionKeyKind(recordID) == decisionKindGenesis {
			canonical, err := genesisDecisionKey(recordID)
			if err != nil {
				return err
			}
			if canonical != recordID {
				return fmt.Errorf("in-memory genesis key must be canonical; use ParseAssetDecisions to normalize input")
			}
		}
		if _, err := NormalizeKeyedDecision(recordID, decision); err != nil {
			return fmt.Errorf(apiAssetDecisionErrorFormat, recordID, err)
		}
	}
	return nil
}

// CanonicalAssetDecisionsJSON validates, normalizes, and serializes decisions
// with sorted RecordID keys. Use its output in report-cache keys.
func CanonicalAssetDecisionsJSON(decisions AssetDecisions) (string, error) {
	if err := ValidateAssetDecisions(decisions); err != nil {
		return "", err
	}
	keys := make([]string, 0, len(decisions))
	for key := range decisions {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var out bytes.Buffer
	out.WriteByte('{')
	for i, key := range keys {
		if i != 0 {
			out.WriteByte(',')
		}
		canonicalKey := key
		if decisionKeyKind(key) == decisionKindGenesis {
			canonicalKey, _ = genesisDecisionKey(key)
		}
		keyJSON, _ := json.Marshal(canonicalKey)
		normalized, _ := NormalizeKeyedDecision(key, decisions[key])
		decisionJSON, _ := json.Marshal(normalized)
		out.Write(keyJSON)
		out.WriteByte(':')
		out.Write(decisionJSON)
	}
	out.WriteByte('}')
	return out.String(), nil
}

// Duplicate keys are ambiguous financial instructions, not last-key-wins data.
func checkDecisionJSON(decoder *json.Decoder, depth int) error {
	if depth > 16 {
		return fmt.Errorf("asset decisions JSON is too deeply nested")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok {
				return fmt.Errorf("invalid decision key")
			}
			if seen[name] {
				return fmt.Errorf("duplicate asset decision field or record: %s", name)
			}
			seen[name] = true
			if err := checkDecisionJSON(decoder, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := checkDecisionJSON(decoder, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("invalid asset decision JSON")
	}
	_, err = decoder.Token()
	return err
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("trailing JSON data")
		}
		return err
	}
	return nil
}

func validateRecordID(recordID string) error {
	if recordID == "" || len(recordID) > MaxAssetDecisionRecordID {
		return fmt.Errorf("record ID must be 1 through %d bytes", MaxAssetDecisionRecordID)
	}
	return nil
}

func validateToken(token string) error {
	if token == "" || len(token) > MaxAssetDecisionToken {
		return fmt.Errorf("token must be 1 through %d bytes", MaxAssetDecisionToken)
	}
	if (token[0] < 'A' || token[0] > 'Z') && (token[0] < '0' || token[0] > '9') {
		return fmt.Errorf("token must start with a letter or digit")
	}
	for _, r := range token {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-' {
			return fmt.Errorf("token contains unsafe ticker characters")
		}
	}
	return nil
}

// validateDecimal accepts only finite, nonnegative plain decimal notation. It
// deliberately rejects signs and exponents, preventing NaN/Infinity and values
// whose displayed magnitude differs from their submitted text.
func validateDecimal(value string, positive bool) error {
	if value == "" {
		return fmt.Errorf("must be a decimal")
	}
	integerDigits, fractionalDigits := 0, 0
	seenDot := false
	for _, r := range value {
		if r == '.' && !seenDot {
			seenDot = true
			continue
		}
		if !unicode.IsDigit(r) || r > '9' {
			return fmt.Errorf("must be a finite plain decimal")
		}
		if seenDot {
			fractionalDigits++
		} else {
			integerDigits++
		}
	}
	if integerDigits == 0 || (seenDot && fractionalDigits == 0) {
		return fmt.Errorf("must be a finite plain decimal")
	}
	if integerDigits+fractionalDigits > 38 || fractionalDigits > 18 {
		return fmt.Errorf("must have at most 38 digits and 18 decimal places")
	}
	if positive {
		for _, r := range value {
			if r >= '1' && r <= '9' {
				return nil
			}
		}
		return fmt.Errorf("must be positive")
	}
	return nil
}

func validateDate(value string) error {
	if len(value) != len(apiDateLayout) {
		return errors.New(apiMustUseYYYYMMDD)
	}
	for i, r := range value {
		if i == 4 || i == 7 {
			if r != '-' {
				return errors.New(apiMustUseYYYYMMDD)
			}
		} else if r < '0' || r > '9' {
			return errors.New(apiMustUseYYYYMMDD)
		}
	}
	if _, err := time.Parse(apiDateLayout, value); err != nil {
		return fmt.Errorf("must be a valid calendar date")
	}
	return nil
}
