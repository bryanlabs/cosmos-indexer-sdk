package taxapi

import (
	"bytes"
	"encoding/json"
	"io"
	"math/big"
	"strconv"
)

// The heaviest stored balance day holds about 29,000 lines: its stored text
// is about 2 MB and its response about 8 MB. encoding/json spends most of a
// warm read reflecting over those lines. The fast paths below read and write
// the same bytes as encoding/json for the plain text a stored day and its
// lines carry, and hand anything else to encoding/json.

// decodeHoldingsFast reads stored holdings text: the compact text
// encodeHoldings writes, or the same object as Postgres returns it from jsonb
// (a space after each colon and comma). ok is false for any other text
// (escapes, bytes outside printable ASCII, unknown or repeated keys, a value
// that is not a base-10 integer), which decodeHoldings then reads with
// encoding/json, so a stored day decodes to the same holdings, or the same
// error, either way.
func decodeHoldingsFast(height int64, text string) (h ledgerHoldings, ok bool) {
	p := holdingsParser{s: text}
	h.Height = height
	if !p.byte('{') {
		return h, false
	}
	seen := map[string]bool{}
	for !p.byte('}') {
		key, ok := p.str()
		if !ok || seen[key] || !p.byte(':') {
			return h, false
		}
		seen[key] = true
		var dst *map[string]*big.Int
		switch key {
		case "liquid":
			dst = &h.Liquid
		case "delegations":
			dst = &h.Delegations
		case "unbonding":
			dst = &h.Unbonding
		case "delegation_error":
			dst = &h.DelegationError
		case "unbonding_error":
			dst = &h.UnbondingError
		default:
			return h, false
		}
		m, ok := p.amounts()
		if !ok {
			return h, false
		}
		*dst = m
		if p.byte(',') {
			if p.peek('}') {
				return h, false
			}
			continue
		}
		if !p.byte('}') {
			return h, false
		}
		break
	}
	if !p.end() {
		return h, false
	}
	// decodeHoldings gives every bucket a map, empty when the text has none.
	for _, m := range []*map[string]*big.Int{&h.Liquid, &h.Delegations, &h.Unbonding, &h.DelegationError, &h.UnbondingError} {
		if *m == nil {
			*m = map[string]*big.Int{}
		}
	}
	return h, true
}

type holdingsParser struct {
	s string
	i int
}

// space skips JSON whitespace between tokens, which encoding/json ignores.
func (p *holdingsParser) space() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *holdingsParser) peek(c byte) bool {
	p.space()
	return p.i < len(p.s) && p.s[p.i] == c
}

func (p *holdingsParser) byte(c byte) bool {
	if p.peek(c) {
		p.i++
		return true
	}
	return false
}

func (p *holdingsParser) end() bool {
	p.space()
	return p.i == len(p.s)
}

// str reads a string with no escapes and only printable ASCII.
func (p *holdingsParser) str() (string, bool) {
	if !p.byte('"') {
		return "", false
	}
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == '"':
			out := p.s[start:p.i]
			p.i++
			return out, true
		case c == '\\' || c < 0x20 || c >= 0x7f:
			return "", false
		}
		p.i++
	}
	return "", false
}

func (p *holdingsParser) amounts() (map[string]*big.Int, bool) {
	if !p.byte('{') {
		return nil, false
	}
	out := map[string]*big.Int{}
	if p.byte('}') {
		return out, true
	}
	for {
		k, ok := p.str()
		if !ok || !p.byte(':') {
			return nil, false
		}
		v, ok := p.str()
		if !ok {
			return nil, false
		}
		n, ok := new(big.Int).SetString(v, 10)
		if !ok {
			return nil, false
		}
		if _, dup := out[k]; dup {
			return nil, false
		}
		out[k] = n
		if p.byte(',') {
			continue
		}
		return out, p.byte('}')
	}
}

// writeBalanceJSON writes a /balance body exactly as writeJSON would. When
// holdings are plain BalanceLines it encodes them with appendBalanceLines and
// the rest of the body with encoding/json; map keys are sorted, so the keys
// before and after "holdings" are written around it in the same order.
func writeBalanceJSON(w io.Writer, body map[string]any) {
	lines, ok := body["holdings"].([]BalanceLine)
	if !ok {
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	head, tail := map[string]any{}, map[string]any{}
	for k, v := range body {
		switch {
		case k < "holdings":
			head[k] = v
		case k > "holdings":
			tail[k] = v
		}
	}
	hb, err := json.Marshal(head)
	if err != nil {
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	tb, err := json.Marshal(tail)
	if err != nil {
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	buf := make([]byte, 0, len(hb)+len(tb)+len(lines)*300+32)
	buf = append(buf, '{')
	if len(head) > 0 {
		buf = append(buf, hb[1:len(hb)-1]...)
		buf = append(buf, ',')
	}
	buf = append(buf, `"holdings":`...)
	buf, err = appendBalanceLines(buf, lines)
	if err != nil {
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	if len(tail) > 0 {
		buf = append(buf, ',')
		buf = append(buf, tb[1:len(tb)-1]...)
	}
	buf = append(buf, '}', '\n')
	_, _ = w.Write(buf)
}

// appendBalanceLines appends lines as encoding/json encodes []BalanceLine:
// fields in declaration order, omitempty fields left out when empty, a nil
// price as null and decimals through their own MarshalJSON.
func appendBalanceLines(buf []byte, lines []BalanceLine) ([]byte, error) {
	if lines == nil {
		return append(buf, "null"...), nil
	}
	buf = append(buf, '[')
	var err error
	for i := range lines {
		if i > 0 {
			buf = append(buf, ',')
		}
		l := &lines[i]
		buf = append(buf, `{"bucket":`...)
		buf = appendJSONString(buf, l.Bucket)
		if l.Validator != "" {
			buf = append(buf, `,"validator":`...)
			buf = appendJSONString(buf, l.Validator)
		}
		buf = append(buf, `,"denom":`...)
		buf = appendJSONString(buf, l.Denom)
		buf = append(buf, `,"symbol":`...)
		buf = appendJSONString(buf, l.Symbol)
		buf = append(buf, `,"amount_base":`...)
		buf = appendJSONString(buf, l.AmountBase)
		buf = append(buf, `,"quantity":`...)
		if buf, err = appendJSONMarshaler(buf, l.Quantity); err != nil {
			return nil, err
		}
		buf = append(buf, `,"price_usd":`...)
		if l.PriceUSD == nil {
			buf = append(buf, "null"...)
		} else if buf, err = appendJSONMarshaler(buf, *l.PriceUSD); err != nil {
			return nil, err
		}
		buf = append(buf, `,"value_usd":`...)
		if l.ValueUSD == nil {
			buf = append(buf, "null"...)
		} else if buf, err = appendJSONMarshaler(buf, *l.ValueUSD); err != nil {
			return nil, err
		}
		buf = append(buf, `,"price_missing":`...)
		buf = strconv.AppendBool(buf, l.PriceMissing)
		if l.DecimalsAssumed {
			buf = append(buf, `,"decimals_assumed":true`...)
		}
		if l.Approximate {
			buf = append(buf, `,"approximate":true`...)
		}
		if l.MaxErrorBase != "" {
			buf = append(buf, `,"max_error_base":`...)
			buf = appendJSONString(buf, l.MaxErrorBase)
		}
		buf = append(buf, '}')
	}
	return append(buf, ']'), nil
}

// appendJSONString writes printable ASCII with nothing to escape directly
// and leaves every other string to encoding/json, which escapes HTML
// characters, control characters, U+2028, U+2029 and invalid UTF-8.
func appendJSONString(buf []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			b, _ := json.Marshal(s)
			return append(buf, b...)
		}
	}
	buf = append(buf, '"')
	buf = append(buf, s...)
	return append(buf, '"')
}

// appendJSONMarshaler appends a value's MarshalJSON output as encoding/json
// does: valid output that is already compact and has no HTML characters is
// copied, anything else goes through encoding/json's own compaction.
func appendJSONMarshaler(buf []byte, v json.Marshaler) ([]byte, error) {
	b, err := v.MarshalJSON()
	if err != nil {
		return nil, err
	}
	if plainNumberString(b) || (bytes.IndexAny(b, " \t\r\n<>&") < 0 && json.Valid(b)) {
		return append(buf, b...), nil
	}
	out, err := json.Marshal(json.RawMessage(b))
	if err != nil {
		return nil, err
	}
	return append(buf, out...), nil
}

// plainNumberString reports whether b is a quoted decimal such as "-12.5",
// the form decimal.Decimal marshals to, which encoding/json copies unchanged.
func plainNumberString(b []byte) bool {
	if len(b) < 3 || b[0] != '"' || b[len(b)-1] != '"' {
		return false
	}
	for _, c := range b[1 : len(b)-1] {
		if (c < '0' || c > '9') && c != '.' && c != '-' {
			return false
		}
	}
	return true
}
