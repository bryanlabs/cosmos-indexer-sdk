// Package sanctions reads the official sanctions lists (OFAC SDN, EU, UK and
// UN consolidated lists) for the crypto addresses they publish, and classifies
// address-like strings found in indexed data so they can be compared with
// them. It does no I/O beyond fetching the lists; the tax layer stores and
// screens (taxapi/sanctions*.go).
package sanctions

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

var base58Index = func() [256]int {
	var idx [256]int
	for i := range idx {
		idx[i] = -1
	}
	for i := 0; i < len(base58Alphabet); i++ {
		idx[base58Alphabet[i]] = i
	}
	return idx
}()

// base58Decode decodes a Bitcoin-alphabet base58 string.
func base58Decode(s string) ([]byte, bool) {
	if s == "" {
		return nil, false
	}
	out := []byte{0}
	for i := 0; i < len(s); i++ {
		v := base58Index[s[i]]
		if v < 0 {
			return nil, false
		}
		carry := v
		for j := len(out) - 1; j >= 0; j-- {
			carry += int(out[j]) * 58
			out[j] = byte(carry)
			carry >>= 8
		}
		for carry > 0 {
			out = append([]byte{byte(carry)}, out...)
			carry >>= 8
		}
	}
	// Strip the working zero, then restore one zero byte per leading '1'.
	for len(out) > 0 && out[0] == 0 {
		out = out[1:]
	}
	zeros := 0
	for zeros < len(s) && s[zeros] == '1' {
		zeros++
	}
	return append(make([]byte, zeros), out...), true
}

// base58CheckPayload returns the payload of a valid base58check string
// (version byte included, checksum removed).
func base58CheckPayload(s string) ([]byte, bool) {
	b, ok := base58Decode(s)
	if !ok || len(b) < 5 {
		return nil, false
	}
	body, sum := b[:len(b)-4], b[len(b)-4:]
	first := sha256.Sum256(body)
	second := sha256.Sum256(first[:])
	for i := 0; i < 4; i++ {
		if second[i] != sum[i] {
			return nil, false
		}
	}
	return body, true
}

const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

const (
	bech32Const  = 1
	bech32mConst = 0x2bc830a3
)

func bech32Polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := 0; i < 5; i++ {
			if (top>>uint(i))&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	return chk
}

func bech32HRPExpand(hrp string) []byte {
	out := make([]byte, 0, len(hrp)*2+1)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]>>5)
	}
	out = append(out, 0)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]&31)
	}
	return out
}

// bech32Decode returns the human-readable part and the 5-bit data (checksum
// removed) of a bech32 or bech32m string. Mixed case is invalid.
func bech32Decode(s string) (hrp string, data []byte, m bool, ok bool) {
	if len(s) < 8 || len(s) > 120 {
		return "", nil, false, false
	}
	if strings.ToLower(s) != s && strings.ToUpper(s) != s {
		return "", nil, false, false
	}
	s = strings.ToLower(s)
	pos := strings.LastIndexByte(s, '1')
	if pos < 1 || pos+7 > len(s) {
		return "", nil, false, false
	}
	hrp = s[:pos]
	for i := 0; i < len(hrp); i++ {
		if hrp[i] < 33 || hrp[i] > 126 {
			return "", nil, false, false
		}
	}
	for i := pos + 1; i < len(s); i++ {
		c := strings.IndexByte(bech32Charset, s[i])
		if c < 0 {
			return "", nil, false, false
		}
		data = append(data, byte(c))
	}
	switch bech32Polymod(append(bech32HRPExpand(hrp), data...)) {
	case bech32Const:
	case bech32mConst:
		m = true
	default:
		return "", nil, false, false
	}
	return hrp, data[:len(data)-6], m, true
}

// convertBits regroups bits; pad=false rejects leftover non-zero bits.
func convertBits(data []byte, from, to uint, pad bool) ([]byte, bool) {
	acc, bits := uint(0), uint(0)
	maxv := uint(1)<<to - 1
	var out []byte
	for _, v := range data {
		acc = acc<<from | uint(v)
		bits += from
		for bits >= to {
			bits -= to
			out = append(out, byte(acc>>bits&maxv))
		}
	}
	if pad {
		if bits > 0 {
			out = append(out, byte(acc<<(to-bits)&maxv))
		}
	} else if bits >= from || acc<<(to-bits)&maxv != 0 {
		return nil, false
	}
	return out, true
}

// Bech32Payload decodes a Cosmos-style bech32 address into its prefix and
// account bytes.
func Bech32Payload(s string) (hrp string, payload []byte, ok bool) {
	hrp, data, m, ok := bech32Decode(s)
	if !ok || m {
		return "", nil, false
	}
	payload, ok = convertBits(data, 5, 8, false)
	if !ok || len(payload) == 0 {
		return "", nil, false
	}
	return hrp, payload, true
}

// Bech32Encode encodes account bytes under a prefix (bech32, not bech32m).
func Bech32Encode(hrp string, payload []byte) string {
	data, _ := convertBits(payload, 8, 5, true)
	values := append(bech32HRPExpand(hrp), data...)
	values = append(values, 0, 0, 0, 0, 0, 0)
	mod := bech32Polymod(values) ^ bech32Const
	var b strings.Builder
	b.WriteString(hrp)
	b.WriteByte('1')
	for _, d := range data {
		b.WriteByte(bech32Charset[d])
	}
	for i := 0; i < 6; i++ {
		b.WriteByte(bech32Charset[(mod>>uint(5*(5-i)))&31])
	}
	return b.String()
}

var evmHex = regexp.MustCompile(`^0[xX][0-9a-fA-F]{40}$`)

// segwitHRPs are the bitcoin-family prefixes whose bech32 addresses lists publish.
var segwitHRPs = map[string]bool{"bc": true, "ltc": true, "tb": true}

// Kind names an address form.
const (
	KindEVM     = "evm"    // 0x + 20 bytes (Ethereum and EVM chains, TRON hex excluded)
	KindSegwit  = "segwit" // bc1..., ltc1...
	KindBase58  = "base58" // base58check: BTC, LTC, DOGE, DASH, BCH legacy, TRON
	KindBech32  = "bech32" // any other bech32 (Cosmos chains)
	KindListRaw = "listed" // a list entry kept exactly as published (XMR, XRP, ...)
)

// MatchKey is the form two spellings of the same address share: 0x and
// bech32 forms are case-insensitive and lowercased, base58 and anything else
// is case-sensitive and kept as is.
func MatchKey(addr string) string {
	addr = strings.TrimSpace(addr)
	if evmHex.MatchString(addr) {
		return "0x" + strings.ToLower(addr[2:])
	}
	if _, _, _, ok := bech32Decode(addr); ok {
		return strings.ToLower(addr)
	}
	return addr
}

// EVMKey is the 0x form of 20 account bytes.
func EVMKey(payload []byte) string {
	return "0x" + hex.EncodeToString(payload)
}

// Classify says whether a token found in indexed data is a checksummed
// address. It returns the match keys the token stands for: its own MatchKey,
// plus the 0x form when it is a bech32 address of 20 account bytes (the same
// account on chains whose accounts use Ethereum-style keys).
func Classify(token string) (kind string, keys []string) {
	switch {
	case evmHex.MatchString(token):
		return KindEVM, []string{MatchKey(token)}
	}
	if hrp, data, m, ok := bech32Decode(token); ok {
		if segwitHRPs[hrp] {
			return KindSegwit, []string{strings.ToLower(token)}
		}
		if m {
			return "", nil
		}
		payload, ok := convertBits(data, 5, 8, false)
		if !ok {
			return "", nil
		}
		keys = []string{strings.ToLower(token)}
		if len(payload) == 20 {
			keys = append(keys, EVMKey(payload))
		}
		return KindBech32, keys
	}
	if len(token) >= 25 && len(token) <= 35 {
		if body, ok := base58CheckPayload(token); ok && len(body) == 21 {
			return KindBase58, []string{token}
		}
	}
	return "", nil
}

var tokenRe = regexp.MustCompile(`[0-9A-Za-z@]{25,100}`)

// Tokens returns the checksummed addresses in free text, each with its kind
// and match keys, in order of first appearance and without repeats.
func Tokens(text string) []Token {
	var out []Token
	seen := map[string]bool{}
	for _, tok := range tokenRe.FindAllString(text, -1) {
		if seen[tok] {
			continue
		}
		seen[tok] = true
		kind, keys := Classify(tok)
		if kind == "" {
			// In raw message bytes a field's tag and length bytes can be
			// letters or digits glued to the address next to them.
			for _, v := range unglued(tok)[1:] {
				if k, ks := Classify(v); k != "" {
					tok, kind, keys = v, k, ks
					break
				}
			}
			if kind == "" || seen[tok] {
				continue
			}
			seen[tok] = true
		}
		out = append(out, Token{Text: tok, Kind: kind, Keys: keys})
	}
	return out
}

// unglued is a word and the words left after dropping up to two characters
// from either end, longest first.
func unglued(w string) []string {
	out := []string{w}
	for cut := 1; cut <= 4; cut++ {
		for lead := 0; lead <= 2 && lead <= cut; lead++ {
			trail := cut - lead
			if trail > 2 || len(w)-cut < 25 {
				continue
			}
			out = append(out, w[lead:len(w)-trail])
		}
	}
	return out
}

// Words returns every address-length word in text, with the variants
// unglued gives, for exact comparison with listed strings.
func Words(text string) []string {
	var out []string
	for _, w := range tokenRe.FindAllString(text, -1) {
		out = append(out, unglued(w)...)
	}
	return out
}

// Token is one address found in text.
type Token struct {
	Text string
	Kind string
	Keys []string
}
