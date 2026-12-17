package taxapi

// GET /staking/unbonding: how much ATOM finishes unbonding on each of the
// next 21 UTC days on cosmoshub-4 (INF-748). Unbonding ATOM becomes liquid on
// its completion day.
//
// Every unbonding record is read from the staking store at the latest height
// in one pass (abci_query /store/staking/subspace, prefix 0x32), whatever
// validator it belongs to. Listing them validator by validator misses the
// records of a validator that left the set while delegators were still
// unbonding from it (the 480.951900 ATOM gap of the 2026-11-22 cross-check).
//
// A read is served only when it balances: the chain's not-bonded pool must
// equal every unbonding entry plus the tokens of every validator that is not
// bonded, to the uatom, at the same height. Redelegations move no tokens out
// of a validator, so they are not in the pool and not in the calendar.
//
// The API keeps the last balanced read in memory for ten minutes and writes
// nothing. Only totals per day are served: no wallet, validator or address.

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/cosmos/cosmos-sdk/types/kv"
	"github.com/cosmos/cosmos-sdk/types/query"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
)

const (
	// unbondingWindowDays is how many UTC days the calendar shows, starting
	// with the day of the read.
	unbondingWindowDays = 21
	unbondingCacheTTL   = 10 * time.Minute
	// unbondingKeepFor is how long a balanced read is served while newer
	// reads fail.
	unbondingKeepFor = 2 * time.Hour
	// unbondingTries is how many reads are tried before giving up; a block
	// that lands between the store read and the pool read can unbalance one.
	unbondingTries = 3
)

// unbondingStorePrefix is the staking store's unbonding delegation key prefix.
var unbondingStorePrefix = []byte{0x32}

// unbondingRead is one read of the chain at one height.
type unbondingRead struct {
	Height    int64
	BlockTime time.Time
	// ReadAt is when the read finished.
	ReadAt  time.Time
	Records int
	Entries []unbondingCalEntry
	// Pool is the not-bonded pool balance in uatom.
	Pool *big.Int
	// NotBondedTokens is the tokens of every validator not bonded (unbonding
	// or unbonded), which also sit in the not-bonded pool.
	NotBondedTokens     *big.Int
	Validators          int
	NotBondedValidators int
}

type unbondingCalEntry struct {
	Completion time.Time
	Balance    *big.Int
}

// unbondingSource reads the chain once; tests replace it.
type unbondingSource interface {
	read() (*unbondingRead, error)
}

type unbondingCalendar struct {
	src unbondingSource
	now func() time.Time

	mu      sync.Mutex
	checked time.Time
	last    *unbondingCalendarData
	lastErr string
}

type unbondingDay struct {
	Date    string `json:"date"`
	Atom    string `json:"atom"`
	Entries int    `json:"entries"`
}

type unbondingCheck struct {
	NotBondedPool        string `json:"not_bonded_pool_atom"`
	UnbondingEntries     string `json:"unbonding_entries_atom"`
	NotBondedValidators  string `json:"not_bonded_validator_tokens_atom"`
	Difference           string `json:"difference_atom"`
	NotBondedValidatorsN int    `json:"not_bonded_validators"`
	Validators           int    `json:"validators"`
	Balanced             bool   `json:"balanced"`
}

type unbondingCalendarData struct {
	Chain    string            `json:"chain"`
	AsOf     string            `json:"as_of"`
	Height   int64             `json:"height"`
	ReadAt   string            `json:"read_at"`
	Unit     string            `json:"unit"`
	Days     []unbondingDay    `json:"days"`
	Window   string            `json:"window_atom"`
	After    string            `json:"after_window_atom"`
	Due      string            `json:"due_atom"`
	Total    string            `json:"total_atom"`
	Records  int               `json:"records"`
	EntriesN int               `json:"entries"`
	Check    unbondingCheck    `json:"check"`
	Method   map[string]string `json:"method"`
	readAt   time.Time
}

var unbondingMethod = map[string]string{
	"question": "How much ATOM finishes unbonding on each of the next 21 days. Unbonding ATOM becomes liquid on its completion day.",
	"source":   "Every unbonding record in the chain's staking store, read in one pass from our own Cosmos Hub node at the height shown, whatever validator it belongs to. Each entry's current balance (after any slashing) is counted on the UTC day of its completion time.",
	"check":    "The total must match the chain: the not-bonded pool holds every unbonding entry plus the tokens of every validator that is not bonded. A read that does not balance to the uatom is not served. Redelegations move no tokens and are not counted.",
	"window":   "days covers the UTC day of the read and the 20 days after it; the first day counts only entries that have not completed yet. after_window_atom is unbonding that started after 00:00 UTC on the day of the read and completes after the window, and due_atom is any entry past its completion time that the chain has not paid out yet. total_atom is all three together.",
	"refresh":  "Read again from the node at most every ten minutes.",
	"scope":    "cosmoshub-4 only. Totals per day only: no wallet, validator or address.",
}

func newUnbondingCalendarFromEnv() *unbondingCalendar {
	origin := os.Getenv("NODE_RPC_API")
	if origin == "" {
		rest := os.Getenv("NODE_REST_API")
		if rest == "" {
			return nil
		}
		u, err := url.Parse(rest)
		if err != nil {
			return nil
		}
		u.Host = u.Hostname() + ":26657"
		origin = u.String()
	}
	src, err := newUnbondingNode(origin)
	if err != nil {
		log.Printf("unbonding calendar: %v", err)
		return nil
	}
	return &unbondingCalendar{src: src, now: time.Now}
}

func (s *Server) handleStakingUnbonding(w http.ResponseWriter, _ *http.Request) {
	c := s.unbonding
	if c == nil {
		http.Error(w, "unbonding data unavailable: no node configured", http.StatusServiceUnavailable)
		return
	}
	d, err := c.current()
	if err != nil {
		http.Error(w, "unbonding data unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, d)
}

// current returns a balanced calendar no older than unbondingKeepFor,
// reading the node again once the last read is ten minutes old.
func (c *unbondingCalendar) current() (*unbondingCalendarData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.last != nil && now.Sub(c.checked) < unbondingCacheTTL {
		return c.last, nil
	}
	if c.last == nil && c.lastErr != "" && now.Sub(c.checked) < time.Minute {
		return nil, errors.New(c.lastErr)
	}
	c.checked = now
	var err error
	for try := 1; try <= unbondingTries; try++ {
		var r *unbondingRead
		r, err = c.src.read()
		if err == nil {
			var d *unbondingCalendarData
			d, err = buildUnbondingCalendar(r)
			if err == nil {
				if c.lastErr != "" || c.last == nil {
					log.Printf("unbonding calendar: balanced read at height %d (%d records)", d.Height, d.Records)
				}
				c.last, c.lastErr = d, ""
				return d, nil
			}
		}
		log.Printf("unbonding calendar: read %d of %d refused: %v", try, unbondingTries, err)
	}
	c.lastErr = err.Error()
	if c.last != nil && now.Sub(c.last.readAt) < unbondingKeepFor {
		return c.last, nil
	}
	c.last = nil
	return nil, err
}

// buildUnbondingCalendar sums one read by completion day. It refuses a read
// that does not balance against the not-bonded pool.
func buildUnbondingCalendar(r *unbondingRead) (*unbondingCalendarData, error) {
	if r.Pool == nil || r.NotBondedTokens == nil {
		return nil, errors.New("read has no pool figures")
	}
	if r.BlockTime.IsZero() || r.Height <= 0 {
		return nil, errors.New("read has no height or block time")
	}
	total := new(big.Int)
	for _, e := range r.Entries {
		if e.Balance == nil || e.Balance.Sign() < 0 {
			return nil, errors.New("an unbonding entry has no balance")
		}
		total.Add(total, e.Balance)
	}
	diff := new(big.Int).Sub(r.Pool, total)
	diff.Sub(diff, r.NotBondedTokens)
	check := unbondingCheck{NotBondedPool: atomString(r.Pool), UnbondingEntries: atomString(total), NotBondedValidators: atomString(r.NotBondedTokens),
		Difference: atomString(diff), NotBondedValidatorsN: r.NotBondedValidators, Validators: r.Validators, Balanced: diff.Sign() == 0}
	if !check.Balanced {
		return nil, fmt.Errorf("height %d does not balance: not-bonded pool %s ATOM, unbonding entries %s ATOM, not-bonded validator tokens %s ATOM, difference %s ATOM",
			r.Height, check.NotBondedPool, check.UnbondingEntries, check.NotBondedValidators, check.Difference)
	}
	at := r.BlockTime.UTC()
	first := at.Truncate(24 * time.Hour)
	sums := make([]*big.Int, unbondingWindowDays)
	counts := make([]int, unbondingWindowDays)
	for i := range sums {
		sums[i] = new(big.Int)
	}
	after, due, window := new(big.Int), new(big.Int), new(big.Int)
	for _, e := range r.Entries {
		ct := e.Completion.UTC()
		if !ct.After(at) {
			due.Add(due, e.Balance)
			continue
		}
		i := int(ct.Truncate(24*time.Hour).Sub(first) / (24 * time.Hour))
		if i >= unbondingWindowDays {
			after.Add(after, e.Balance)
			continue
		}
		sums[i].Add(sums[i], e.Balance)
		counts[i]++
		window.Add(window, e.Balance)
	}
	days := make([]unbondingDay, unbondingWindowDays)
	for i := range days {
		days[i] = unbondingDay{Date: first.AddDate(0, 0, i).Format(time.DateOnly), Atom: atomString(sums[i]), Entries: counts[i]}
	}
	readAt := r.ReadAt
	if readAt.IsZero() {
		readAt = at
	}
	return &unbondingCalendarData{Chain: StakingChain, AsOf: at.Format(time.RFC3339), Height: r.Height, ReadAt: readAt.UTC().Format(time.RFC3339),
		Unit: "ATOM", Days: days, Window: atomString(window), After: atomString(after), Due: atomString(due), Total: atomString(total),
		Records: r.Records, EntriesN: len(r.Entries), Check: check, Method: unbondingMethod, readAt: readAt}, nil
}

// unbondingNode reads our own node's CometBFT RPC.
type unbondingNode struct {
	rpc *servicehttp.Endpoint
	now func() time.Time
}

func newUnbondingNode(origin string) (*unbondingNode, error) {
	rpc, err := servicehttp.New(&http.Client{Timeout: 30 * time.Second}, origin)
	if err != nil {
		return nil, err
	}
	return &unbondingNode{rpc: rpc, now: time.Now}, nil
}

type abciAnswer struct {
	Result struct {
		Response struct {
			Code   uint32 `json:"code"`
			Log    string `json:"log"`
			Value  string `json:"value"`
			Height string `json:"height"`
		} `json:"response"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Data    string `json:"data"`
	} `json:"error"`
}

// abci runs one abci_query; height 0 asks for the latest state. It returns
// the value and the height the node answered at.
func (n *unbondingNode) abci(path string, data []byte, height int64) ([]byte, int64, error) {
	q := url.Values{"path": {`"` + path + `"`}, "data": {"0x" + hex.EncodeToString(data)}}
	if height > 0 {
		q.Set(rpcHeightParam, strconv.FormatInt(height, 10))
	}
	var a abciAnswer
	if err := n.rpc.GetJSON("/abci_query", q, &a); err != nil {
		return nil, 0, fmt.Errorf("%s: %w", path, err)
	}
	if a.Error != nil {
		return nil, 0, fmt.Errorf("%s: %s %s", path, a.Error.Message, a.Error.Data)
	}
	r := a.Result.Response
	if r.Code != 0 {
		return nil, 0, fmt.Errorf("%s: code %d", path, r.Code)
	}
	h, err := strconv.ParseInt(r.Height, 10, 64)
	if err != nil || h <= 0 {
		return nil, 0, fmt.Errorf("%s: answered at height %q", path, r.Height)
	}
	if height > 0 && h != height {
		return nil, 0, fmt.Errorf("%s: asked height %d, answered %d", path, height, h)
	}
	v, err := base64.StdEncoding.DecodeString(r.Value)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: value: %w", path, err)
	}
	return v, h, nil
}

func (n *unbondingNode) grpc(method string, req, resp proto.Message, height int64) error {
	bz, err := proto.Marshal(req)
	if err != nil {
		return err
	}
	v, _, err := n.abci(method, bz, height)
	if err != nil {
		return err
	}
	return proto.Unmarshal(v, resp)
}

func (n *unbondingNode) read() (*unbondingRead, error) {
	raw, height, err := n.abci("/store/staking/subspace", unbondingStorePrefix, 0)
	if err != nil {
		return nil, err
	}
	var pairs kv.Pairs
	if err := pairs.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("unbonding store: %w", err)
	}
	r := &unbondingRead{Height: height, Records: len(pairs.Pairs), Pool: new(big.Int), NotBondedTokens: new(big.Int)}
	for _, p := range pairs.Pairs {
		if len(p.Key) == 0 || p.Key[0] != unbondingStorePrefix[0] {
			return nil, errors.New("unbonding store: a key outside the unbonding prefix")
		}
		var u stakingtypes.UnbondingDelegation
		if err := u.Unmarshal(p.Value); err != nil {
			return nil, fmt.Errorf("unbonding store: record: %w", err)
		}
		if len(u.Entries) == 0 {
			return nil, errors.New("unbonding store: a record with no entries")
		}
		for _, e := range u.Entries {
			if e.Balance.IsNil() {
				return nil, errors.New("unbonding store: an entry with no balance")
			}
			r.Entries = append(r.Entries, unbondingCalEntry{Completion: e.CompletionTime, Balance: e.Balance.BigInt()})
		}
	}
	var header struct {
		Result struct {
			Header struct {
				Height string    `json:"height"`
				Time   time.Time `json:"time"`
			} `json:"header"`
		} `json:"result"`
	}
	if err := n.rpc.GetJSON("/header", url.Values{rpcHeightParam: {strconv.FormatInt(height, 10)}}, &header); err != nil {
		return nil, fmt.Errorf("header %d: %w", height, err)
	}
	if header.Result.Header.Height != strconv.FormatInt(height, 10) || header.Result.Header.Time.IsZero() {
		return nil, fmt.Errorf("header %d: no block time", height)
	}
	r.BlockTime = header.Result.Header.Time
	var pool stakingtypes.QueryPoolResponse
	if err := n.grpc("/cosmos.staking.v1beta1.Query/Pool", &stakingtypes.QueryPoolRequest{}, &pool, height); err != nil {
		return nil, err
	}
	if pool.Pool.NotBondedTokens.IsNil() {
		return nil, errors.New("pool: no not-bonded figure")
	}
	r.Pool = pool.Pool.NotBondedTokens.BigInt()
	var key []byte
	for page := 0; ; page++ {
		if page > 100 {
			return nil, errors.New("validators: too many pages")
		}
		var vr stakingtypes.QueryValidatorsResponse
		if err := n.grpc("/cosmos.staking.v1beta1.Query/Validators", &stakingtypes.QueryValidatorsRequest{Pagination: &query.PageRequest{Key: key, Limit: 1000}}, &vr, height); err != nil {
			return nil, err
		}
		for _, v := range vr.Validators {
			if v.Tokens.IsNil() {
				return nil, errors.New("validators: a validator with no tokens figure")
			}
			r.Validators++
			if v.Status != stakingtypes.Bonded {
				r.NotBondedValidators++
				r.NotBondedTokens.Add(r.NotBondedTokens, v.Tokens.BigInt())
			}
		}
		if vr.Pagination == nil || len(vr.Pagination.NextKey) == 0 {
			break
		}
		key = vr.Pagination.NextKey
	}
	r.ReadAt = n.now()
	return r, nil
}
