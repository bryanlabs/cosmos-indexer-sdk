// taxarchive compares a public wallet's stored tax_balance_days holdings
// with an archive node's state at the closing block of chosen days. For OPS-809.
//
// For each day it finds the closing block in the index (the last block
// before the next UTC midnight, with the block after it indexed), checks the
// archive's block at that height (chain id cosmoshub-4, time equal to the
// index's to the microsecond, hash equal to a second archive's), then asks
// the archive by abci_query at that height for the wallet's bank balances,
// delegations (valued from each validator's tokens and shares at that
// height, truncated as the chain truncates) and unbonding entries. Every
// answer must carry the asked height. The stored row compared is the one in
// force for the day, as the API picks it.
//
// The archive URLs come from -rpc (or $ARCHIVE_RPC, to keep a URL that
// carries a key off the command line) and -xcheck-rpc, and are never printed.
// Requests are paced at -rate per second. Output is per-day verdicts with
// hashes, digit counts and statuses only.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/query"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/jackc/pgx/v5"
)

type archive struct {
	rpc, xcheck string
	client      *http.Client
	gap         time.Duration
	last        time.Time
	requests    int
}

func quiet() {
	for {
		if m := time.Now().UTC().Minute(); m < 20 || m >= 40 {
			return
		}
		time.Sleep(30 * time.Second)
	}
}

func (a *archive) fetch(ctx context.Context, base, path string, out any) error {
	quiet()
	if wait := a.gap - time.Since(a.last); wait > 0 {
		time.Sleep(wait)
	}
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 3 * time.Second)
		}
		a.last = time.Now()
		a.requests++
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return err
		}
		resp, err := a.client.Do(req)
		if err != nil {
			last = errors.New("archive request failed")
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			last = fmt.Errorf("archive status %d", resp.StatusCode)
			continue
		}
		return json.Unmarshal(body, out)
	}
	return last
}

type blockInfo struct {
	ChainID string
	Time    time.Time
	Hash    string
	Height  string
}

func (a *archive) block(ctx context.Context, base string, h int64) (blockInfo, error) {
	var r struct {
		Result struct {
			BlockID struct {
				Hash string `json:"hash"`
			} `json:"block_id"`
			Block struct {
				Header struct {
					ChainID string    `json:"chain_id"`
					Height  string    `json:"height"`
					Time    time.Time `json:"time"`
				} `json:"header"`
			} `json:"block"`
		} `json:"result"`
	}
	if err := a.fetch(ctx, base, "/block?height="+strconv.FormatInt(h, 10), &r); err != nil {
		return blockInfo{}, err
	}
	hd := r.Result.Block.Header
	return blockInfo{hd.ChainID, hd.Time, r.Result.BlockID.Hash, hd.Height}, nil
}

type marshaler interface{ Marshal() ([]byte, error) }
type unmarshaler interface{ Unmarshal([]byte) error }

// abci runs one gRPC query through abci_query at h and requires the answer
// to name h.
func (a *archive) abci(ctx context.Context, path string, req marshaler, h int64, out unmarshaler) error {
	data, err := req.Marshal()
	if err != nil {
		return err
	}
	var r struct {
		Result struct {
			Response struct {
				Code   int    `json:"code"`
				Log    string `json:"log"`
				Value  []byte `json:"value"`
				Height string `json:"height"`
			} `json:"response"`
		} `json:"result"`
	}
	p := "/abci_query?path=" + url.QueryEscape(`"`+path+`"`) + "&data=0x" + hex.EncodeToString(data) + "&height=" + strconv.FormatInt(h, 10)
	if err := a.fetch(ctx, a.rpc, p, &r); err != nil {
		return err
	}
	resp := r.Result.Response
	if resp.Code != 0 {
		return fmt.Errorf("archive refused %s with code %d", path, resp.Code)
	}
	if resp.Height != strconv.FormatInt(h, 10) {
		return fmt.Errorf("archive answered %s at another height", path)
	}
	return out.Unmarshal(resp.Value)
}

type holdings struct {
	Liquid          map[string]string `json:"liquid,omitempty"`
	Delegations     map[string]string `json:"delegations,omitempty"`
	Unbonding       map[string]string `json:"unbonding,omitempty"`
	DelegationError map[string]string `json:"delegation_error,omitempty"`
	UnbondingError  map[string]string `json:"unbonding_error,omitempty"`
}

func (a *archive) state(ctx context.Context, addr string, h int64, closeTime time.Time) (holdings, error) {
	out := holdings{Liquid: map[string]string{}, Delegations: map[string]string{}, Unbonding: map[string]string{}}
	var key []byte
	for {
		var r banktypes.QueryAllBalancesResponse
		if err := a.abci(ctx, "/cosmos.bank.v1beta1.Query/AllBalances",
			&banktypes.QueryAllBalancesRequest{Address: addr, Pagination: &query.PageRequest{Key: key, Limit: 1000}}, h, &r); err != nil {
			return out, err
		}
		for _, c := range r.Balances {
			if c.Amount.IsPositive() {
				out.Liquid[c.Denom] = c.Amount.String()
			}
		}
		if r.Pagination == nil || len(r.Pagination.NextKey) == 0 {
			break
		}
		key = r.Pagination.NextKey
	}
	var d stakingtypes.QueryDelegatorDelegationsResponse
	if err := a.abci(ctx, "/cosmos.staking.v1beta1.Query/DelegatorDelegations",
		&stakingtypes.QueryDelegatorDelegationsRequest{DelegatorAddr: addr, Pagination: &query.PageRequest{Limit: 1000}}, h, &d); err != nil {
		return out, err
	}
	if d.Pagination != nil && len(d.Pagination.NextKey) > 0 {
		return out, errors.New("more than 1000 delegations")
	}
	for _, r := range d.DelegationResponses {
		var v stakingtypes.QueryValidatorResponse
		if err := a.abci(ctx, "/cosmos.staking.v1beta1.Query/Validator",
			&stakingtypes.QueryValidatorRequest{ValidatorAddr: r.Delegation.ValidatorAddress}, h, &v); err != nil {
			return out, err
		}
		val := stakingtypes.Validator{Tokens: v.Validator.Tokens, DelegatorShares: v.Validator.DelegatorShares}
		if val.DelegatorShares.IsZero() {
			continue
		}
		tokens := val.TokensFromShares(r.Delegation.Shares).TruncateInt()
		// The response's own balance is the cross-check of that valuation.
		if !tokens.Equal(r.Balance.Amount) {
			return out, errors.New("delegation valuation disagrees with the archive's balance")
		}
		if tokens.IsPositive() {
			out.Delegations[r.Delegation.ValidatorAddress] = tokens.String()
		}
	}
	var u stakingtypes.QueryDelegatorUnbondingDelegationsResponse
	if err := a.abci(ctx, "/cosmos.staking.v1beta1.Query/DelegatorUnbondingDelegations",
		&stakingtypes.QueryDelegatorUnbondingDelegationsRequest{DelegatorAddr: addr, Pagination: &query.PageRequest{Limit: 1000}}, h, &u); err != nil {
		return out, err
	}
	for _, r := range u.UnbondingResponses {
		sum := math.ZeroInt()
		for _, e := range r.Entries {
			if e.CompletionTime.After(closeTime) {
				sum = sum.Add(e.Balance)
			}
		}
		if sum.IsPositive() {
			out.Unbonding[r.ValidatorAddress] = sum.String()
		}
	}
	return out, nil
}

func compare(chain, stored, bound map[string]string) string {
	keys := map[string]bool{}
	for k := range chain {
		keys[k] = true
	}
	for k := range stored {
		keys[k] = true
	}
	differ, within, maxDigits := 0, 0, 0
	for k := range keys {
		c, _ := new(big.Int).SetString(orZero(chain[k]), 10)
		s, _ := new(big.Int).SetString(orZero(stored[k]), 10)
		gap := new(big.Int).Abs(new(big.Int).Sub(c, s))
		if gap.Sign() == 0 {
			continue
		}
		if b, ok := new(big.Int).SetString(orZero(bound[k]), 10); ok && b.Sign() > 0 && gap.Cmp(b) <= 0 {
			within++
			continue
		}
		differ++
		if n := len(gap.String()); n > maxDigits {
			maxDigits = n
		}
	}
	switch {
	case differ == 0 && within == 0:
		return "equal"
	case differ == 0:
		return fmt.Sprintf("within stored bound on %d keys", within)
	default:
		return fmt.Sprintf("differs on %d of %d keys, largest gap %d digits", differ, len(keys), maxDigits)
	}
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

type db struct {
	conn    *pgx.Conn
	chainID int64
	stmts   int
}

func (d *db) query(ctx context.Context, scan func(pgx.Rows) error, sql string, args ...any) error {
	quiet()
	d.stmts++
	tx, err := d.conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 60000"); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// closing finds the last indexed block before the midnight ending day.
func (d *db) closing(ctx context.Context, day time.Time) (int64, time.Time, error) {
	cutoff := day.AddDate(0, 0, 1)
	first := func(from int64) (int64, time.Time, bool, error) {
		var h int64
		var t time.Time
		ok := false
		err := d.query(ctx, func(r pgx.Rows) error { ok = true; return r.Scan(&h, &t) },
			`SELECT height, time_stamp FROM blocks WHERE chain_id = $1 AND height >= $2 ORDER BY height LIMIT 1`, d.chainID, from)
		return h, t, ok, err
	}
	var tip int64
	if err := d.query(ctx, func(r pgx.Rows) error { return r.Scan(&tip) },
		`SELECT height FROM blocks WHERE chain_id = $1 ORDER BY height DESC LIMIT 1`, d.chainID); err != nil {
		return 0, time.Time{}, err
	}
	l, r := int64(1), tip
	for l < r {
		mid := l + (r-l)/2
		_, t, ok, err := first(mid)
		if err != nil {
			return 0, time.Time{}, err
		}
		if ok && !t.Before(cutoff) {
			r = mid
		} else {
			l = mid + 1
		}
	}
	next, _, ok, err := first(l)
	if err != nil || !ok {
		return 0, time.Time{}, errors.New("day boundary not indexed")
	}
	var t time.Time
	found := false
	if err := d.query(ctx, func(r pgx.Rows) error { found = true; return r.Scan(&t) },
		`SELECT time_stamp FROM blocks WHERE chain_id = $1 AND height = $2`, d.chainID, next-1); err != nil || !found || !t.Before(cutoff) {
		return 0, time.Time{}, errors.New("closing block not indexed")
	}
	return next - 1, t, nil
}

type verdict struct {
	Day          string
	Close        int64
	Identity     bool
	IdentityNote string `json:",omitempty"`
	StoredRowDay string
	StoredStatus string
	Liquid       string
	Delegations  string
	Unbonding    string
	Bounds       int
	ChainKeys    [3]int
	ArchiveCalls int
	Note         string `json:",omitempty"`
}

func main() {
	walletFile := flag.String("wallet", "", "file holding one public wallet address (private, never printed)")
	days := flag.String("days", "", "comma separated UTC days")
	rpc := flag.String("rpc", os.Getenv("ARCHIVE_RPC"), "archive RPC base URL, default $ARCHIVE_RPC (never printed)")
	xcheck := flag.String("xcheck-rpc", "", "second archive RPC for the block hash")
	rate := flag.Float64("rate", 1, "archive requests per second")
	flag.Parse()
	if err := run(*walletFile, *days, *rpc, *xcheck, *rate); err != nil {
		fmt.Fprintln(os.Stderr, "taxarchive:", err)
		os.Exit(1)
	}
}

func run(walletFile, days, rpc, xcheck string, rate float64) error {
	ctx := context.Background()
	f, err := os.Open(walletFile)
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(f)
	addr := ""
	if sc.Scan() {
		addr = strings.TrimSpace(sc.Text())
	}
	f.Close()
	if addr == "" || rpc == "" || xcheck == "" || days == "" || rate <= 0 {
		return errors.New("need -wallet, -days, -rpc and -xcheck-rpc")
	}
	conn, err := pgx.Connect(ctx, "")
	if err != nil {
		return errors.New("database connect failed")
	}
	defer conn.Close(ctx)
	d := &db{conn: conn}
	if err := d.query(ctx, func(r pgx.Rows) error { return r.Scan(&d.chainID) }, `SELECT id FROM chains WHERE chain_id = 'cosmoshub-4'`); err != nil || d.chainID == 0 {
		return errors.New("chain row missing")
	}
	var from, to time.Time
	if err := d.query(ctx, func(r pgx.Rows) error { return r.Scan(&from, &to) }, `SELECT from_day, to_day FROM tax_balance_builds WHERE chain = 'mainnet'`); err != nil {
		return err
	}
	a := &archive{rpc: strings.TrimRight(rpc, "/"), xcheck: strings.TrimRight(xcheck, "/"), client: &http.Client{Timeout: 60 * time.Second}, gap: time.Duration(float64(time.Second) / rate)}
	sum := sha256.Sum256([]byte(addr))
	enc := json.NewEncoder(os.Stdout)
	counts := map[string]int{}
	start := time.Now()
	for _, dayText := range strings.Split(days, ",") {
		day, err := time.Parse("2006-01-02", strings.TrimSpace(dayText))
		if err != nil {
			return err
		}
		v := verdict{Day: day.Format("2006-01-02")}
		calls := a.requests
		v.Close, err = func() (int64, error) {
			h, t, err := d.closing(ctx, day)
			if err != nil {
				return 0, err
			}
			b, err := a.block(ctx, a.rpc, h)
			if err != nil {
				return h, err
			}
			x, err := a.block(ctx, a.xcheck, h)
			if err != nil {
				return h, err
			}
			switch {
			case b.Height != strconv.FormatInt(h, 10) || x.Height != b.Height:
				v.IdentityNote = "archive block at another height"
			case b.ChainID != "cosmoshub-4" || x.ChainID != b.ChainID:
				v.IdentityNote = "chain id"
			case !b.Time.UTC().Truncate(time.Microsecond).Equal(t.UTC()):
				v.IdentityNote = "block time differs from the index"
			case b.Hash == "" || b.Hash != x.Hash:
				v.IdentityNote = "block hash differs between archives"
			default:
				v.Identity = true
			}
			if !v.Identity {
				return h, nil
			}
			chain, err := a.state(ctx, addr, h, b.Time)
			if err != nil {
				return h, err
			}
			v.ChainKeys = [3]int{len(chain.Liquid), len(chain.Delegations), len(chain.Unbonding)}
			var rowDay time.Time
			var status, text string
			found := false
			if err := d.query(ctx, func(r pgx.Rows) error { found = true; return r.Scan(&rowDay, &status, &text) },
				`SELECT day, coalesce(status, ''), holdings::text FROM tax_balance_days WHERE chain = 'mainnet' AND address = $1 AND day BETWEEN $2::date AND $3::date ORDER BY day DESC LIMIT 1`,
				addr, from, day); err != nil {
				return h, err
			}
			if !found {
				v.Note = "no stored row in force"
				return h, nil
			}
			v.StoredRowDay, v.StoredStatus = rowDay.UTC().Format("2006-01-02"), status
			var st holdings
			if err := json.Unmarshal([]byte(text), &st); err != nil {
				return h, errors.New("stored holdings unreadable")
			}
			v.Liquid = compare(chain.Liquid, st.Liquid, nil)
			v.Delegations = compare(chain.Delegations, st.Delegations, st.DelegationError)
			v.Unbonding = compare(chain.Unbonding, st.Unbonding, st.UnbondingError)
			v.Bounds = len(st.DelegationError) + len(st.UnbondingError)
			return h, nil
		}()
		v.ArchiveCalls = a.requests - calls
		if err != nil {
			v.Note = "error: " + err.Error()
		}
		switch {
		case v.Note != "" || !v.Identity:
			counts["not compared"]++
		case v.Liquid == "equal" && v.Delegations == "equal" && v.Unbonding == "equal":
			counts["equal"]++
		case strings.HasPrefix(v.Liquid, "differs") || strings.HasPrefix(v.Delegations, "differs") || strings.HasPrefix(v.Unbonding, "differs"):
			counts["differs"]++
		default:
			counts["within stored bounds"]++
		}
		if err := enc.Encode(v); err != nil {
			return err
		}
		if counts["differs"] > 0 || counts["not compared"] > 0 {
			break
		}
	}
	return enc.Encode(map[string]any{"AddressHash": hex.EncodeToString(sum[:8]), "Counts": counts, "ArchiveCalls": a.requests,
		"DBStatements": d.stmts, "Elapsed": time.Since(start).Round(time.Millisecond).String(), "BuiltTo": to.UTC().Format("2006-01-02")})
}
