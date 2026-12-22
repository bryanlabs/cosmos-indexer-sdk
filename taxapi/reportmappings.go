package taxapi

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// Report mappings are caller-owned annotations. They are never stored in the
// index, server state or a report cache. The site supplies its entity's mappings
// on each request, including each poll of a cached report preview.
type CounterpartyLabel struct {
	Name string `json:"name"`
	Type string `json:"type"`
}
type CounterpartyLabels map[string]CounterpartyLabel

type LedgerAccount struct {
	Code string `json:"code"`
	Name string `json:"name"`
}
type AccountMapping map[string]LedgerAccount

const maxReportMappingBytes = 64 << 10

var counterpartyTypes = map[string]bool{
	"exchange_deposit": true, "payroll": true, "vendor": true,
	"own_cold_wallet": true, "own_wallet": true, "customer": true,
	"exchange": true, "contract": true, "other": true,
}

// strictMapping rejects duplicate keys at every level, unknown fields, nulls,
// malformed UTF-8 and trailing data. encoding/json alone silently accepts
// duplicate fields, which makes a financial annotation ambiguous.
func strictMapping[T any](q url.Values, key string, maxEntries int, fields ...string) (map[string]T, error) {
	values := q[key]
	if len(values) == 0 {
		return nil, nil
	}
	fail := func() (map[string]T, error) {
		return nil, assetReviewInputError{fmt.Errorf("%s must be one JSON object with at most %d entries and %d bytes, unique keys and valid fields", key, maxEntries, maxReportMappingBytes)}
	}
	if len(values) != 1 || len(values[0]) > maxReportMappingBytes || !utf8.ValidString(values[0]) {
		return fail()
	}
	raw := values[0]
	allowed := map[string]bool{}
	for _, field := range fields {
		allowed[field] = true
	}
	d := json.NewDecoder(strings.NewReader(raw))
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 4 {
			return fmt.Errorf("nested mapping")
		}
		tok, err := d.Token()
		if err != nil {
			return err
		}
		if tok == nil {
			return fmt.Errorf("null mapping")
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		if delim != '{' {
			return fmt.Errorf("object required")
		}
		seen := map[string]bool{}
		for d.More() {
			tok, err := d.Token()
			if err != nil {
				return err
			}
			k, ok := tok.(string)
			if !ok || seen[k] || (depth == 1 && !allowed[k]) {
				return fmt.Errorf("duplicate or unknown key")
			}
			seen[k] = true
			if err := walk(depth + 1); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	}
	if err := walk(0); err != nil {
		return fail()
	}
	if _, err := d.Token(); err != io.EOF {
		return fail()
	}
	out := map[string]T{}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil || out == nil || len(out) > maxEntries {
		return fail()
	}
	return out, nil
}

func mappingText(s string, max int) bool {
	if s == "" || strings.TrimSpace(s) != s || len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if unicode.IsControl(c) || unicode.In(c, unicode.Cf) || c == '\u2028' || c == '\u2029' || c == unicode.ReplacementChar {
			return false
		}
	}
	return true
}

func counterpartyLabelsFromQuery(q url.Values) (CounterpartyLabels, error) {
	labels, err := strictMapping[CounterpartyLabel](q, "counterparty_labels", 256, "name", "type")
	if err != nil {
		return nil, err
	}
	for addr, l := range labels {
		if !validReportAccount(addr) || !mappingText(l.Name, 120) || !counterpartyTypes[l.Type] {
			return nil, assetReviewInputError{fmt.Errorf("invalid counterparty_labels entry (account checksum, name or type)")}
		}
	}
	return labels, nil
}

func validReportAccount(addr string) bool {
	if len(addr) > 128 || addr != strings.ToLower(addr) {
		return false
	}
	hrp, b, err := bech32.DecodeAndConvert(addr)
	return err == nil && (len(b) == 20 || len(b) == 32) && !strings.HasSuffix(hrp, "valoper") && !strings.HasSuffix(hrp, "valcons")
}

// Account classes use the journal's existing stable names. A class mapping
// applies to dynamic children too (Digital Assets: ATOM, Income: Protocol: ...),
// but never changes the original account column or amounts.
var journalAccountClasses = []string{
	acctDigitalAssets, acctStakedAssets, acctUnbondingAssets, acctLiquidShares,
	acctInProtocol, acctGovDeposits, acctNFTAssets, acctTransfersIn, acctTransfersOut,
	acctInternal, acctStakingIncome, acctCommission, acctProtocolIncome, acctOtherIncome,
	acctFees, acctProtocolFees, acctOtherExpense, acctGifts, acctLosses, acctGovDepositBurns,
	acctSlashLosses, acctSwapDifference, acctSpam,
}

// Category aliases map to one existing posting class, never both sides of an
// entry. Controllers can also use the stable account name directly.
var journalCategoryAccounts = map[string]string{
	"reward": acctStakingIncome, "commission": acctCommission, "fee": acctFees,
	"transfer_in": acctTransfersIn, "transfer_out": acctTransfersOut,
	"internal_transfer": acctInternal, "protocol_income": acctProtocolIncome,
	"protocol_expense": acctProtocolFees, "other_income": acctOtherIncome,
	"other_expense": acctOtherExpense, "delegate": acctStakedAssets,
	"undelegate": acctUnbondingAssets, "gov_deposit": acctGovDeposits,
	"gift": acctGifts, "lost": acctLosses, "swap_difference": acctSwapDifference,
}

func accountMappingFromQuery(q url.Values) (AccountMapping, error) {
	mapping, err := strictMapping[LedgerAccount](q, "account_mapping", 64, "code", "name")
	if err != nil {
		return nil, err
	}
	valid := map[string]bool{}
	for _, name := range journalAccountClasses {
		valid[name] = true
	}
	out := AccountMapping{}
	for key, a := range mapping {
		if alias, ok := journalCategoryAccounts[key]; ok {
			key = alias
		}
		if !valid[key] || !mappingText(a.Code, 40) || !mappingText(a.Name, 120) {
			return nil, assetReviewInputError{fmt.Errorf("invalid account_mapping entry; use a journal category or account class, code (1..40 bytes) and name (1..120 bytes)")}
		}
		if _, exists := out[key]; exists {
			return nil, assetReviewInputError{fmt.Errorf("account_mapping repeats an account class through a category alias")}
		}
		out[key] = a
	}
	return out, nil
}

func applyCounterpartyLabels(rows []Row, labels CounterpartyLabels) []Row {
	if len(labels) == 0 {
		return rows
	}
	out := append([]Row(nil), rows...)
	for i := range out {
		out[i].reportLabels = true
		out[i].FromLabel, out[i].ToLabel = nil, nil
		if l, ok := labels[out[i].From]; ok {
			label := l
			out[i].FromLabel = &label
		}
		if l, ok := labels[out[i].To]; ok {
			label := l
			out[i].ToLabel = &label
		}
	}
	return out
}

func rowCounterpartyLabel(r Row) *CounterpartyLabel {
	switch {
	case r.Category == apiReward || r.Category == apiCommission || r.Category == apiFee:
		return nil
	case r.Direction == "in":
		return r.FromLabel
	case r.Direction == apiOut:
		return r.ToLabel
	}
	return nil
}

func labelCells(from, to *CounterpartyLabel) []string {
	cells := make([]string, 4)
	if from != nil {
		cells[0], cells[1] = spreadsheetLabel(from.Name), from.Type
	}
	if to != nil {
		cells[2], cells[3] = spreadsheetLabel(to.Name), to.Type
	}
	return cells
}

func hasReportLabels(rows []Row) bool {
	for _, r := range rows {
		if r.reportLabels || r.FromLabel != nil || r.ToLabel != nil {
			return true
		}
	}
	return false
}

// labelPreviewCSV overlays labels on a response-local copy of cached CSV. The
// cached preview and its key never contain the caller's labels.
func labelPreviewCSV(input string, labels CounterpartyLabels) (string, error) {
	if len(labels) == 0 {
		return input, nil
	}
	records, err := csv.NewReader(strings.NewReader(input)).ReadAll()
	if err != nil || len(records) == 0 {
		return "", fmt.Errorf("cached preview is not valid CSV")
	}
	from, to := -1, -1
	for i, h := range records[0] {
		if h == apiFromOptional {
			from = i
		}
		if h == apiToOptional {
			to = i
		}
	}
	if from < 0 || to < 0 {
		return "", fmt.Errorf("cached preview has no address columns")
	}
	records[0] = append(records[0], "From Label", "From Type", "To Label", "To Type")
	for i := 1; i < len(records); i++ {
		f, fok := labels[records[i][from]]
		t, tok := labels[records[i][to]]
		var fp, tp *CounterpartyLabel
		if fok {
			fp = &f
		}
		if tok {
			tp = &t
		}
		records[i] = append(records[i], labelCells(fp, tp)...)
	}
	var out bytes.Buffer
	err = csv.NewWriter(&out).WriteAll(records)
	return out.String(), err
}

func applyJournalMappings(lines []JournalLine, mapping AccountMapping, withLabels bool) []JournalLine {
	out := append([]JournalLine(nil), lines...)
	for i := range out {
		out[i].reportLabels, out[i].reportAccounts = withLabels, len(mapping) > 0
		// Choose the longest matching account class, not map iteration order.
		best := ""
		for key := range mapping {
			if (out[i].Account == key || strings.HasPrefix(out[i].Account, key+": ")) && len(key) > len(best) {
				best = key
			}
		}
		if best != "" {
			out[i].AccountCode, out[i].AccountName = mapping[best].Code, mapping[best].Name
		}
	}
	return out
}
