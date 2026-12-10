package taxapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	querytypes "github.com/cosmos/cosmos-sdk/types/query"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/shopspring/decimal"
)

// FlowArchiveReceipt retains the exact response, not merely an inferred rate.
// Endpoint credentials are never included in evidence or returned errors.
type FlowArchiveReceipt struct {
	Address     string
	Height      int64
	Method      string
	QueryPath   string
	RequestData string
	SHA256      string
	Response    string
	// Reused marks an exact-height header shared from this endpoint's cache.
	Reused bool `json:",omitempty"`
}

type flowArchive struct {
	rpc          *servicehttp.Endpoint
	origin       string
	mu           sync.Mutex
	receipts     []FlowArchiveReceipt
	holdings     map[string]flowHoldings
	headers      flowHeaderCache
	callAttempts atomic.Int64
	callRetries  atomic.Int64
	causeMu      sync.Mutex
	causes       map[string]int64
	headerReuses atomic.Int64
	// pace, ahead and disk change only when a request is sent, never what
	// the trace reads or retains.
	pace  *tokenBucket
	ahead *flowArchiveAhead
	disk  *flowArchiveDisk
	stats flowArchiveStats
	// gaveUp is set once a request got no answer after every attempt.
	gaveUp atomic.Bool
}

func newFlowArchive(origin string) (*flowArchive, error) {
	// The archive has slow spells of several minutes in which a block takes
	// longer than 30 seconds; a request abandoned early only adds to its load.
	rpc, err := servicehttp.New(&http.Client{Timeout: 120 * time.Second}, origin)
	if err != nil {
		return nil, fmt.Errorf("invalid commission archive configuration")
	}
	return &flowArchive{rpc: rpc, origin: origin, holdings: map[string]flowHoldings{}}, nil
}

func (a *flowArchive) response(addr string, height int64, method string, q url.Values, out any, local ...*[]FlowArchiveReceipt) error {
	var raw json.RawMessage
	if err := a.getJSON(method, q, &raw); err != nil {
		return err
	}
	a.retainResponse(addr, height, method, q, string(raw), false, local...)
	var envelope struct{ Error json.RawMessage }
	if err := json.Unmarshal(raw, &envelope); err != nil || (len(envelope.Error) > 0 && string(envelope.Error) != "null") {
		return fmt.Errorf("invalid commission archive %s envelope", method)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("invalid commission archive %s response", method)
	}
	return nil
}

// flowArchiveAttempts bounds how often one archive request is sent. Only a
// request that got no usable body is sent again: the archive answers a fixed
// height, so a later answer is the same bytes, and only the answer that is
// used is retained as evidence. A JSON-RPC error inside a 200 body is an
// answer, not a failed request, and is never retried here.
//
// Forty attempts of up to two minutes each, with the wait between them capped
// at a minute, wait out more than half an hour of a slow or refusing archive.
// Five attempts covered under three minutes, and an eight minute slow spell
// on Dec 3, 2026 failed two roots hours into their traces. A request that
// still has no answer is an outage, not a finding: the trace that asked
// stores nothing.
var flowArchiveAttempts = 40

var flowArchiveBackoff = func(attempt int) time.Duration {
	if attempt >= 6 {
		return time.Minute
	}
	return time.Duration(1<<attempt) * time.Second
}

func (a *flowArchive) getJSON(method string, q url.Values, out *json.RawMessage) error {
	began := time.Now()
	defer func() { a.stats.inlineNanos.Add(int64(time.Since(began))) }()
	key := flowArchiveKey(method, q)
	if raw, ok := a.taken(key); ok {
		*out = raw
		return nil
	}
	if a.disk != nil {
		if raw, ok := a.disk.get(key, method, q); ok {
			a.stats.diskHits.Add(1)
			*out = raw
			return nil
		}
	}
	var cause string
	for attempt := 1; attempt <= flowArchiveAttempts; attempt++ {
		err := a.send(method, q, out)
		if err == nil {
			if a.disk != nil && a.disk.put(key, method, q, *out) {
				a.stats.diskWrites.Add(1)
			}
			return nil
		}
		cause = flowArchiveCause(err)
		a.countCause(cause)
		if attempt < flowArchiveAttempts {
			a.callRetries.Add(1)
			wait := flowArchiveBackoff(attempt)
			log.Printf("commission archive %s attempt %d of %d failed: %s; retrying in %s", method, attempt, flowArchiveAttempts, cause, wait)
			time.Sleep(wait)
			a.stats.retryNanos.Add(int64(wait))
		}
	}
	log.Printf("commission archive %s failed after %d attempts: %s", method, flowArchiveAttempts, cause)
	a.gaveUp.Store(true)
	return &flowSourceUnavailableError{msg: fmt.Sprintf("commission archive %s request failed after %d attempts: %s", method, flowArchiveAttempts, cause)}
}

// flowArchiveCause names why one archive request got no usable body, without
// any part of the request URL (the archive path is a credential): timeout, an
// HTTP status as status_<code>, decode for a body that is not complete JSON,
// or transport for any other connection failure.
func flowArchiveCause(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	if code, ok := strings.CutPrefix(err.Error(), "service HTTP status "); ok {
		if _, perr := strconv.Atoi(code); perr == nil {
			return "status_" + code
		}
	}
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	if errors.As(err, &syn) || errors.As(err, &typ) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return "decode"
	}
	return "transport"
}

func (a *flowArchive) countCause(cause string) {
	a.causeMu.Lock()
	defer a.causeMu.Unlock()
	if a.causes == nil {
		a.causes = map[string]int64{}
	}
	a.causes[cause]++
}

func (a *flowArchive) causeCounts() map[string]int64 {
	a.causeMu.Lock()
	defer a.causeMu.Unlock()
	out := make(map[string]int64, len(a.causes))
	for k, v := range a.causes {
		out[k] = v
	}
	return out
}

func (a *flowArchive) retainResponse(addr string, height int64, method string, q url.Values, raw string, reused bool, local ...*[]FlowArchiveReceipt) {
	hash := sha256.Sum256([]byte(raw))
	receipt := FlowArchiveReceipt{Address: addr, Height: height, Method: method, QueryPath: q.Get("path"), RequestData: q.Get("data"), SHA256: hex.EncodeToString(hash[:]), Response: raw, Reused: reused}
	a.mu.Lock()
	a.receipts = append(a.receipts, receipt)
	a.mu.Unlock()
	for _, dst := range local {
		*dst = append(*dst, receipt)
	}
}

func (a *flowArchive) header(addr string, height int64, local ...*[]FlowArchiveReceipt) (time.Time, error) {
	q := flowArchiveHeaderQuery(height)
	raw, reused, err := a.headers.get(height, func() (string, error) {
		var body json.RawMessage
		if err := a.getJSON("block", q, &body); err != nil {
			return "", err
		}
		_, err := flowArchiveHeader(string(body), height)
		return string(body), err
	})
	if reused {
		a.headerReuses.Add(1)
	}
	// Failed responses and cache hits both retain the exact bytes in every
	// requesting wallet's evidence, not just the first caller's receipts.
	if raw != "" {
		a.retainResponse(addr, height, "block", q, raw, reused, local...)
	}
	if err != nil {
		return time.Time{}, err
	}
	return flowArchiveHeader(raw, height)
}

func flowArchiveHeader(raw string, height int64) (time.Time, error) {
	var body struct {
		Error  json.RawMessage
		Result struct {
			Block struct {
				Header struct {
					ChainID string    `json:"chain_id"`
					Height  string    `json:"height"`
					Time    time.Time `json:"time"`
				} `json:"header"`
			} `json:"block"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil || (len(body.Error) > 0 && string(body.Error) != "null") {
		return time.Time{}, fmt.Errorf("invalid commission archive block envelope")
	}
	h := body.Result.Block.Header
	if h.ChainID != "cosmoshub-4" || h.Height != strconv.FormatInt(height, 10) || h.Time.IsZero() {
		return time.Time{}, fmt.Errorf("commission archive chain or header height mismatch")
	}
	return h.Time, nil
}

type flowProtoRequest interface{ Marshal() ([]byte, error) }
type flowProtoResponse interface{ Unmarshal([]byte) error }

func (a *flowArchive) query(addr string, height int64, path string, request flowProtoRequest, response flowProtoResponse, local ...*[]FlowArchiveReceipt) error {
	q, err := flowArchiveStateQuery(path, height, request)
	if err != nil {
		return err
	}
	var body struct {
		Result struct {
			Response struct {
				Code   uint32 `json:"code"`
				Height string `json:"height"`
				Value  string `json:"value"`
			} `json:"response"`
		} `json:"result"`
	}
	if err := a.response(addr, height, "abci_query", q, &body, local...); err != nil {
		return err
	}
	r := body.Result.Response
	if r.Code != 0 || r.Height != strconv.FormatInt(height, 10) {
		return fmt.Errorf("commission archive state unavailable at requested height")
	}
	value, err := base64.StdEncoding.DecodeString(r.Value)
	if err != nil || len(value) == 0 {
		return fmt.Errorf("invalid or missing commission archive state encoding")
	}
	if err := response.Unmarshal(value); err != nil {
		return fmt.Errorf("invalid commission archive state payload")
	}
	return nil
}

func (a *flowArchive) cachedHoldings(addr string, day time.Time) (flowHoldings, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	h, ok := a.holdings[addr+"|"+flowDay(day).Format(time.DateOnly)]
	return h, ok
}

func (a *flowArchive) holdingSource(addr string, day time.Time) CommissionFlowHoldingSource {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.holdings[addr+"|"+flowDay(day).Format(time.DateOnly)].Source
}

func (a *flowArchive) holdingsAt(s *Server, chain, addr string, day time.Time) (flowHoldings, error) {
	if chain != apiMainnet {
		return flowHoldings{}, fmt.Errorf("commission archive supports only the verified Hub chain")
	}
	if h, ok := a.cachedHoldings(addr, day); ok {
		return h, nil
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return flowHoldings{Liquid: decimal.Zero, Staked: map[string]decimal.Decimal{}, Unbonding: map[string]decimal.Decimal{}}, err
	}
	last, err := s.dayEndBlock(ids, day)
	if err != nil {
		return flowHoldings{Liquid: decimal.Zero, Staked: map[string]decimal.Decimal{}, Unbonding: map[string]decimal.Decimal{}}, err
	}
	return a.holdingsAtBlock(addr, day, last, s.native.Denom)
}

// holdingsAtBlock reads addr's holdings from the archive at the day's last
// indexed block.
func (a *flowArchive) holdingsAtBlock(addr string, day time.Time, last heightTime, denom string) (flowHoldings, error) {
	h := flowHoldings{Liquid: decimal.Zero, Staked: map[string]decimal.Decimal{}, Unbonding: map[string]decimal.Decimal{}}
	end := flowDay(day).AddDate(0, 0, 1)
	// This wallet's first requests are sent together; they are still read
	// below one at a time, in the same order, each exactly as it was asked.
	defer a.forget(a.warmHoldingsAt(addr, last.Height))
	var localReceipts []FlowArchiveReceipt
	at, err := a.header(addr, last.Height, &localReceipts)
	if err != nil {
		return h, err
	}
	next, err := a.header(addr, last.Height+1, &localReceipts)
	if err != nil {
		return h, err
	}
	// PostgreSQL timestamps retain microseconds, while block headers retain
	// nanoseconds. Compare at the database's precision, not by rounding heights.
	if !flowArchiveDayBoundary(at, next, last.TimeStamp, end) {
		return h, fmt.Errorf("commission archive day boundary differs from indexed boundary")
	}
	// Each endpoint pages at exactly the same application version. No rate
	// sample is extrapolated, and no current-state response can be accepted.
	var key []byte
	for page := 0; page < 1000; page++ {
		var response banktypes.QueryAllBalancesResponse
		if err := a.query(addr, last.Height, flowArchiveBalancesPath, flowArchiveBalancesRequest(addr, key), &response, &localReceipts); err != nil {
			return h, err
		}
		for _, coin := range response.Balances {
			if coin.Denom == denom {
				h.Liquid = h.Liquid.Add(decimal.RequireFromString(coin.Amount.String()))
			}
		}
		key, err = flowArchivePageKey(response.Pagination)
		if err != nil {
			return h, err
		}
		if len(key) == 0 {
			break
		}
	}
	if len(key) > 0 {
		return h, fmt.Errorf("commission archive bank pagination did not finish")
	}
	for page := 0; page < 1000; page++ {
		var response stakingtypes.QueryDelegatorDelegationsResponse
		if err := a.query(addr, last.Height, flowArchiveDelegationsPath, flowArchiveDelegationsRequest(addr, key), &response, &localReceipts); err != nil {
			return h, err
		}
		for _, d := range response.DelegationResponses {
			if d.Balance.Denom != denom {
				return h, fmt.Errorf("commission archive delegation denomination mismatch")
			}
			h.Staked[d.Delegation.ValidatorAddress] = h.Staked[d.Delegation.ValidatorAddress].Add(decimal.RequireFromString(d.Balance.Amount.String()))
		}
		key, err = flowArchivePageKey(response.Pagination)
		if err != nil {
			return h, err
		}
		if len(key) == 0 {
			break
		}
	}
	if len(key) > 0 {
		return h, fmt.Errorf("commission archive delegation pagination did not finish")
	}
	for page := 0; page < 1000; page++ {
		var response stakingtypes.QueryDelegatorUnbondingDelegationsResponse
		if err := a.query(addr, last.Height, flowArchiveUnbondingsPath, flowArchiveUnbondingsRequest(addr, key), &response, &localReceipts); err != nil {
			return h, err
		}
		for _, d := range response.UnbondingResponses {
			for _, entry := range d.Entries {
				h.Unbonding[d.ValidatorAddress] = h.Unbonding[d.ValidatorAddress].Add(decimal.RequireFromString(entry.Balance.String()))
			}
		}
		key, err = flowArchivePageKey(response.Pagination)
		if err != nil {
			return h, err
		}
		if len(key) == 0 {
			break
		}
	}
	if len(key) > 0 {
		return h, fmt.Errorf("commission archive unbonding pagination did not finish")
	}
	// The chain lists a delegation whose shares are now worth no tokens, and
	// the index does not. Holding the same amounts, both reads must say the
	// same thing, whichever one a run happens to make.
	for _, m := range []map[string]decimal.Decimal{h.Staked, h.Unbonding} {
		for v, amount := range m {
			if amount.IsZero() {
				delete(m, v)
			}
		}
	}
	a.mu.Lock()
	keyName := addr + "|" + flowDay(day).Format(time.DateOnly)
	source := CommissionFlowHoldingSource{Kind: "archive_exact", Height: last.Height}
	seen := map[string]bool{}
	for _, receipt := range localReceipts {
		if receipt.Address == addr && (receipt.Height == last.Height || receipt.Height == last.Height+1) && !seen[receipt.SHA256] {
			source.ReceiptHashes = append(source.ReceiptHashes, receipt.SHA256)
			seen[receipt.SHA256] = true
		}
	}
	h.Source = source
	a.holdings[keyName] = h
	a.mu.Unlock()
	return h, nil
}

func flowArchivePageKey(page *querytypes.PageResponse) ([]byte, error) {
	if page == nil {
		return nil, fmt.Errorf("commission archive pagination missing")
	}
	return page.NextKey, nil
}

func flowArchiveDayBoundary(at, next, indexed, end time.Time) bool {
	return at.Sub(indexed).Abs() < time.Microsecond && at.Before(end) && !next.Before(end)
}

func (a *flowArchive) evidence(addresses map[string]bool) []FlowArchiveReceipt {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []FlowArchiveReceipt
	for _, r := range a.receipts {
		if addresses == nil || addresses[r.Address] {
			out = append(out, r)
		}
	}
	return out
}
