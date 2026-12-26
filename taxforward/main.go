// taxforward recomputes a wallet's end-of-day holdings forward, from a
// node's state at the previous day's closing block plus the indexed events
// of the day, and compares them with the stored tax_balance_days row in
// force. It is a test tool for OPS-809 and shares nothing with the API's
// walk-back: it reads the index tables and the node directly and does its
// own arithmetic with the chain's staking rules.
//
// Liquid: bank balances at the previous close, plus coin_received, minus
// coin_spent (message events of successful transactions and block events),
// minus fees the wallet paid (the fees table, failed transactions included).
// Delegations: shares at the previous close, plus delegate new_shares,
// minus the shares an undelegation or redelegation removes (from the
// validator's rate at the block before), valued at the closing block's rate
// and truncated as the chain truncates. Unbonding: entries at the previous
// close, less those whose completion time has passed by the closing block,
// plus new undelegations.
//
// The database connection comes from the libpq environment; every statement
// runs read only with a 60 second timeout. Output is per-wallet hashes,
// component verdicts and gap digit counts; no addresses or amounts.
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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cosmossdk.io/math"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/jackc/pgx/v5"
)

type tool struct {
	conn     *pgx.Conn
	rest     string
	client   *http.Client
	chainID  int64
	requests int
	stmts    int
}

func quiet() {
	for {
		if m := time.Now().UTC().Minute(); m < 20 || m >= 40 {
			return
		}
		time.Sleep(30 * time.Second)
	}
}

func (t *tool) query(ctx context.Context, scan func(pgx.Rows) error, sql string, args ...any) error {
	quiet()
	t.stmts++
	tx, err := t.conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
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

func (t *tool) get(ctx context.Context, path string, height int64, out any) error {
	quiet()
	t.requests++
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.rest+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("x-cosmos-block-height", strconv.FormatInt(height, 10))
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
		}
		resp, err := t.client.Do(req)
		if err != nil {
			last = err
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		switch {
		case err != nil:
			last = err
		case resp.StatusCode != http.StatusOK:
			last = fmt.Errorf("status %d", resp.StatusCode)
		case resp.Header.Get("x-cosmos-block-height") != strconv.FormatInt(height, 10):
			return errors.New("node answered at another height")
		default:
			return json.Unmarshal(body, out)
		}
	}
	return fmt.Errorf("node request failed: %w", last)
}

type block struct {
	height int64
	time   time.Time
}

// dayClose is the last indexed block before the UTC midnight that ends day,
// requiring the block after it to be indexed too.
func (t *tool) dayClose(ctx context.Context, day time.Time) (block, block, error) {
	cutoff := day.AddDate(0, 0, 1)
	first := func(from int64) (block, bool, error) {
		var b block
		ok := false
		err := t.query(ctx, func(r pgx.Rows) error { ok = true; return r.Scan(&b.height, &b.time) },
			`SELECT height, time_stamp FROM blocks WHERE chain_id = $1 AND height >= $2 ORDER BY height LIMIT 1`, t.chainID, from)
		return b, ok, err
	}
	var tip block
	if err := t.query(ctx, func(r pgx.Rows) error { return r.Scan(&tip.height, &tip.time) },
		`SELECT height, time_stamp FROM blocks WHERE chain_id = $1 ORDER BY height DESC LIMIT 1`, t.chainID); err != nil {
		return block{}, block{}, err
	}
	l, r := int64(1), tip.height
	for l < r {
		mid := l + (r-l)/2
		b, ok, err := first(mid)
		if err != nil {
			return block{}, block{}, err
		}
		if ok && !b.time.Before(cutoff) {
			r = mid
		} else {
			l = mid + 1
		}
	}
	next, ok, err := first(l)
	if err != nil || !ok {
		return block{}, block{}, fmt.Errorf("day boundary: %v", err)
	}
	var c block
	found := false
	if err := t.query(ctx, func(r pgx.Rows) error { found = true; return r.Scan(&c.height, &c.time) },
		`SELECT height, time_stamp FROM blocks WHERE chain_id = $1 AND height = $2`, t.chainID, next.height-1); err != nil || !found || !c.time.Before(cutoff) {
		return block{}, block{}, fmt.Errorf("closing block not indexed: %v", err)
	}
	return c, next, nil
}

type coin struct {
	Denom  string `json:"denom"`
	Amount string `json:"amount"`
}

type validator struct {
	Tokens          string `json:"tokens"`
	DelegatorShares string `json:"delegator_shares"`
}

func (t *tool) validator(ctx context.Context, cache map[string]stakingtypes.Validator, op string, h int64) (stakingtypes.Validator, error) {
	key := op + "@" + strconv.FormatInt(h, 10)
	if v, ok := cache[key]; ok {
		return v, nil
	}
	var r struct {
		Validator validator `json:"validator"`
	}
	if err := t.get(ctx, "/cosmos/staking/v1beta1/validators/"+op, h, &r); err != nil {
		return stakingtypes.Validator{}, err
	}
	tokens, ok := math.NewIntFromString(r.Validator.Tokens)
	if !ok {
		return stakingtypes.Validator{}, errors.New("validator tokens unreadable")
	}
	shares, err := math.LegacyNewDecFromStr(r.Validator.DelegatorShares)
	if err != nil {
		return stakingtypes.Validator{}, err
	}
	v := stakingtypes.Validator{Tokens: tokens, DelegatorShares: shares}
	cache[key] = v
	return v, nil
}

// state is one wallet's holdings as the forward pass carries them.
type state struct {
	liquid    map[string]*big.Int
	shares    map[string]math.LegacyDec
	unbonding map[string][]entry
}

type entry struct {
	balance    *big.Int
	completion time.Time
}

func (t *tool) start(ctx context.Context, addr string, h int64) (state, error) {
	s := state{liquid: map[string]*big.Int{}, shares: map[string]math.LegacyDec{}, unbonding: map[string][]entry{}}
	key := ""
	for {
		var r struct {
			Balances   []coin `json:"balances"`
			Pagination struct {
				NextKey string `json:"next_key"`
			} `json:"pagination"`
		}
		p := "/cosmos/bank/v1beta1/balances/" + addr + "?pagination.limit=1000"
		if key != "" {
			p += "&pagination.key=" + url.QueryEscape(key)
		}
		if err := t.get(ctx, p, h, &r); err != nil {
			return s, err
		}
		for _, c := range r.Balances {
			n, ok := new(big.Int).SetString(c.Amount, 10)
			if !ok {
				return s, errors.New("balance unreadable")
			}
			s.liquid[c.Denom] = n
		}
		if key = r.Pagination.NextKey; key == "" {
			break
		}
	}
	var d struct {
		Responses []struct {
			Delegation struct {
				Validator string `json:"validator_address"`
				Shares    string `json:"shares"`
			} `json:"delegation"`
		} `json:"delegation_responses"`
		Pagination struct {
			NextKey string `json:"next_key"`
		} `json:"pagination"`
	}
	if err := t.get(ctx, "/cosmos/staking/v1beta1/delegations/"+addr+"?pagination.limit=1000", h, &d); err != nil {
		return s, err
	}
	if d.Pagination.NextKey != "" {
		return s, errors.New("more than 1000 delegations")
	}
	for _, r := range d.Responses {
		sh, err := math.LegacyNewDecFromStr(r.Delegation.Shares)
		if err != nil {
			return s, err
		}
		s.shares[r.Delegation.Validator] = sh
	}
	var u struct {
		Responses []struct {
			Validator string `json:"validator_address"`
			Entries   []struct {
				Completion time.Time `json:"completion_time"`
				Balance    string    `json:"balance"`
			} `json:"entries"`
		} `json:"unbonding_responses"`
		Pagination struct {
			NextKey string `json:"next_key"`
		} `json:"pagination"`
	}
	if err := t.get(ctx, "/cosmos/staking/v1beta1/delegators/"+addr+"/unbonding_delegations?pagination.limit=1000", h, &u); err != nil {
		return s, err
	}
	for _, r := range u.Responses {
		for _, e := range r.Entries {
			n, ok := new(big.Int).SetString(e.Balance, 10)
			if !ok {
				return s, errors.New("unbonding unreadable")
			}
			s.unbonding[r.Validator] = append(s.unbonding[r.Validator], entry{n, e.Completion})
		}
	}
	return s, nil
}

type event struct {
	height int64
	block  bool
	order  [3]int64
	typ    string
	attrs  map[string]string
}

var coinRe = regexp.MustCompile(`^([0-9]+)([a-zA-Z][a-zA-Z0-9/:._-]*)$`)

func coins(s string) (map[string]*big.Int, error) {
	out := map[string]*big.Int{}
	if s == "" {
		return out, nil
	}
	for _, part := range strings.Split(s, ",") {
		m := coinRe.FindStringSubmatch(strings.TrimSpace(part))
		if m == nil {
			return nil, errors.New("coin text unreadable")
		}
		n, _ := new(big.Int).SetString(m[1], 10)
		if out[m[2]] == nil {
			out[m[2]] = new(big.Int)
		}
		out[m[2]].Add(out[m[2]], n)
	}
	return out, nil
}

// events lists the events of (lo, hi] that name addr in any attribute, with
// all their attributes, in chain order.
func (t *tool) events(ctx context.Context, addr string, lo, hi int64) ([]event, error) {
	var out []event
	for _, src := range []struct {
		block bool
		find  string
		attrs string
	}{
		{false, `SELECT DISTINCT e.id, et.type, b.height, t.id, m.message_index, e.index FROM message_event_attributes a
JOIN message_events e ON e.id = a.message_event_id
JOIN message_event_types et ON et.id = e.message_event_type_id
JOIN messages m ON m.id = e.message_id JOIN txes t ON t.id = m.tx_id JOIN blocks b ON b.id = t.block_id
WHERE left(a.value, 100) = left($1, 100) AND a.value = $1 AND b.chain_id = $2 AND b.height > $3 AND b.height <= $4 AND t.code = 0`,
			`SELECT a.message_event_id, k.key, a.value FROM message_event_attributes a
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id WHERE a.message_event_id = ANY($1)`},
		{true, `SELECT DISTINCT e.id, et.type, b.height, e.lifecycle_position, e.index, 0 FROM block_event_attributes a
JOIN block_events e ON e.id = a.block_event_id
JOIN block_event_types et ON et.id = e.block_event_type_id
JOIN blocks b ON b.id = e.block_id
WHERE left(a.value, 100) = left($1, 100) AND a.value = $1 AND b.chain_id = $2 AND b.height > $3 AND b.height <= $4`,
			`SELECT a.block_event_id, k.key, a.value FROM block_event_attributes a
JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id WHERE a.block_event_id = ANY($1)`},
	} {
		byID := map[int64]*event{}
		var ids []int64
		err := t.query(ctx, func(r pgx.Rows) error {
			var id, h, a, b, c int64
			var typ string
			if err := r.Scan(&id, &typ, &h, &a, &b, &c); err != nil {
				return err
			}
			byID[id] = &event{height: h, block: src.block, order: [3]int64{a, b, c}, typ: typ, attrs: map[string]string{}}
			ids = append(ids, id)
			return nil
		}, src.find, addr, t.chainID, lo, hi)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			continue
		}
		err = t.query(ctx, func(r pgx.Rows) error {
			var id int64
			var k, v string
			if err := r.Scan(&id, &k, &v); err != nil {
				return err
			}
			if _, dup := byID[id].attrs[k]; dup {
				return errors.New("repeated attribute key in one event")
			}
			byID[id].attrs[k] = v
			return nil
		}, src.attrs, ids)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			out = append(out, *byID[id])
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.height != b.height {
			return a.height < b.height
		}
		// Within a block: transactions, then end-block events. Begin-block
		// events do not move a wallet's coins in a way that depends on order.
		if a.block != b.block {
			return !a.block
		}
		for k := 0; k < 3; k++ {
			if a.order[k] != b.order[k] {
				return a.order[k] < b.order[k]
			}
		}
		return false
	})
	return out, nil
}

// feesSQL reads the fees the account $1 paid. A fee grant charges the granter,
// though the index may store the signer as the payer. A failed transaction
// recorded as charged nothing paid no fee, unless its decoded messages show
// that the same bytes ran in another block (taxapi's feeChargedCondition).
const feesSQL = `SELECT f.amount::text, d.base FROM (
 SELECT tx_id, amount, denomination_id FROM fees
 WHERE payer_address_id = (SELECT id FROM addresses WHERE address = $1)
 AND NOT EXISTS (SELECT 1 FROM tax_fee_grants g WHERE g.tx_id = fees.tx_id)
 UNION ALL SELECT fees.tx_id, fees.amount, fees.denomination_id FROM tax_fee_grants g JOIN fees ON fees.tx_id = g.tx_id
 WHERE g.granter = $1) f JOIN txes t ON t.id = f.tx_id JOIN blocks b ON b.id = t.block_id
JOIN denoms d ON d.id = f.denomination_id
WHERE b.chain_id = $2 AND b.height > $3 AND b.height <= $4
AND (t.code = 0 OR NOT EXISTS (SELECT 1 FROM tax_failed_tx_fees u WHERE u.tx_id = f.tx_id AND u.charged = '')
 OR EXISTS (SELECT 1 FROM messages ran WHERE ran.tx_id = f.tx_id AND NOT ran.opaque))`

func (t *tool) fees(ctx context.Context, addr string, lo, hi int64) (map[string]*big.Int, int, error) {
	out := map[string]*big.Int{}
	n := 0
	err := t.query(ctx, func(r pgx.Rows) error {
		var amt, denom string
		if err := r.Scan(&amt, &denom); err != nil {
			return err
		}
		v, ok := new(big.Int).SetString(amt, 10)
		if !ok {
			return errors.New("fee unreadable")
		}
		if out[denom] == nil {
			out[denom] = new(big.Int)
		}
		out[denom].Add(out[denom], v)
		n++
		return nil
	}, feesSQL,
		addr, t.chainID, lo, hi)
	return out, n, err
}

type holdings struct {
	Liquid          map[string]string `json:"liquid,omitempty"`
	Delegations     map[string]string `json:"delegations,omitempty"`
	Unbonding       map[string]string `json:"unbonding,omitempty"`
	DelegationError map[string]string `json:"delegation_error,omitempty"`
	UnbondingError  map[string]string `json:"unbonding_error,omitempty"`
}

func strs(m map[string]*big.Int) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if v.Sign() != 0 {
			out[k] = v.String()
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// verdict is one wallet's comparison, without its address or amounts.
type verdict struct {
	AddressHash      string
	StoredRowDay     string
	StoredStatus     string
	StoredOnDay      bool
	Events           int
	Fees             int
	EventTypes       map[string]int
	Liquid           string
	Delegations      string
	Unbonding        string
	DelegationBounds int
	Bytes            bool
	Note             string `json:",omitempty"`
}

// compare says "equal", or how the maps differ by key count and the
// largest gap's digits, within bound where the stored row gives one.
func compare(forward, stored map[string]string, bound map[string]string) string {
	keys := map[string]bool{}
	for k := range forward {
		keys[k] = true
	}
	for k := range stored {
		keys[k] = true
	}
	differ, within, maxDigits := 0, 0, 0
	for k := range keys {
		f, _ := new(big.Int).SetString(orZero(forward[k]), 10)
		s, _ := new(big.Int).SetString(orZero(stored[k]), 10)
		gap := new(big.Int).Abs(new(big.Int).Sub(f, s))
		if gap.Sign() == 0 {
			continue
		}
		if b, ok := new(big.Int).SetString(orZero(bound[k]), 10); ok && gap.Cmp(b) <= 0 && b.Sign() > 0 {
			within++
			continue
		}
		differ++
		if d := len(gap.String()); d > maxDigits {
			maxDigits = d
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

func (t *tool) wallet(ctx context.Context, addr string, d0, d1 block, day, from string, vals map[string]stakingtypes.Validator) (verdict, error) {
	sum := sha256.Sum256([]byte(addr))
	v := verdict{AddressHash: hex.EncodeToString(sum[:8]), EventTypes: map[string]int{}}
	s, err := t.start(ctx, addr, d0.height)
	if err != nil {
		return v, fmt.Errorf("start state: %w", err)
	}
	evs, err := t.events(ctx, addr, d0.height, d1.height)
	if err != nil {
		return v, fmt.Errorf("events: %w", err)
	}
	fees, nf, err := t.fees(ctx, addr, d0.height, d1.height)
	if err != nil {
		return v, fmt.Errorf("fees: %w", err)
	}
	v.Events, v.Fees = len(evs), nf
	add := func(m map[string]*big.Int, sign int) {
		for d, n := range m {
			if s.liquid[d] == nil {
				s.liquid[d] = new(big.Int)
			}
			if sign > 0 {
				s.liquid[d].Add(s.liquid[d], n)
			} else {
				s.liquid[d].Sub(s.liquid[d], n)
			}
		}
	}
	add(fees, -1)
	for _, e := range evs {
		v.EventTypes[e.typ]++
		switch e.typ {
		case "coin_received", "coin_spent":
			who := e.attrs["receiver"]
			if e.typ == "coin_spent" {
				who = e.attrs["spender"]
			}
			if who != addr {
				continue
			}
			c, err := coins(e.attrs["amount"])
			if err != nil {
				return v, err
			}
			if e.typ == "coin_received" {
				add(c, 1)
			} else {
				add(c, -1)
			}
		case "delegate":
			if e.attrs["delegator"] != addr {
				continue
			}
			sh, err := math.LegacyNewDecFromStr(e.attrs["new_shares"])
			if err != nil {
				return v, errors.New("delegate shares unreadable")
			}
			op := e.attrs["validator"]
			cur, ok := s.shares[op]
			if !ok {
				cur = math.LegacyZeroDec()
			}
			s.shares[op] = cur.Add(sh)
		case "unbond", "redelegate":
			if e.attrs["delegator"] != addr {
				continue
			}
			op := e.attrs["validator"]
			if e.typ == "redelegate" {
				op = e.attrs["source_validator"]
			}
			c, err := coins(e.attrs["amount"])
			if err != nil || len(c) != 1 {
				return v, errors.New("staking amount unreadable")
			}
			var amt *big.Int
			for _, n := range c {
				amt = n
			}
			val, err := t.validator(ctx, vals, op, e.height-1)
			if err != nil {
				return v, err
			}
			removed, err := val.SharesFromTokens(math.NewIntFromBigInt(amt))
			if err != nil {
				return v, err
			}
			if cur := s.shares[op]; removed.GT(cur) {
				removed = cur
			}
			s.shares[op] = s.shares[op].Sub(removed)
			if s.shares[op].IsZero() {
				delete(s.shares, op)
			}
			returned := val.TokensFromShares(removed).TruncateInt().BigInt()
			if e.typ == "unbond" {
				// The unbond event's amount is the tokens the entry holds.
				returned = amt
				done, err := time.Parse(time.RFC3339Nano, e.attrs["completion_time"])
				if err != nil {
					return v, errors.New("completion time unreadable")
				}
				s.unbonding[op] = append(s.unbonding[op], entry{returned, done})
			} else {
				dst := e.attrs["destination_validator"]
				dv, err := t.validator(ctx, vals, dst, e.height-1)
				if err != nil {
					return v, err
				}
				added, err := dv.SharesFromTokens(math.NewIntFromBigInt(returned))
				if err != nil {
					return v, err
				}
				cur, ok := s.shares[dst]
				if !ok {
					cur = math.LegacyZeroDec()
				}
				s.shares[dst] = cur.Add(added)
			}
		}
	}

	fwd := holdings{Liquid: strs(s.liquid)}
	del := map[string]*big.Int{}
	for op, sh := range s.shares {
		val, err := t.validator(ctx, vals, op, d1.height)
		if err != nil {
			return v, err
		}
		del[op] = val.TokensFromShares(sh).TruncateInt().BigInt()
	}
	fwd.Delegations = strs(del)
	unb := map[string]*big.Int{}
	for op, es := range s.unbonding {
		for _, e := range es {
			if e.completion.After(d1.time) {
				if unb[op] == nil {
					unb[op] = new(big.Int)
				}
				unb[op].Add(unb[op], e.balance)
			}
		}
	}
	fwd.Unbonding = strs(unb)

	var rowDay time.Time
	var status, text string
	found := false
	if err := t.query(ctx, func(r pgx.Rows) error { found = true; return r.Scan(&rowDay, &status, &text) },
		`SELECT day, coalesce(status, ''), holdings::text FROM tax_balance_days WHERE chain = 'mainnet' AND address = $1 AND day BETWEEN $2::date AND $3::date ORDER BY day DESC LIMIT 1`,
		addr, from, day); err != nil {
		return v, err
	}
	if !found {
		v.Note = "no stored row in the built span"
		return v, nil
	}
	v.StoredRowDay, v.StoredStatus = rowDay.UTC().Format("2006-01-02"), status
	v.StoredOnDay = v.StoredRowDay == day
	var st holdings
	if err := json.Unmarshal([]byte(text), &st); err != nil {
		return v, errors.New("stored holdings unreadable")
	}
	v.Liquid = compare(fwd.Liquid, st.Liquid, nil)
	v.Delegations = compare(fwd.Delegations, st.Delegations, st.DelegationError)
	v.Unbonding = compare(fwd.Unbonding, st.Unbonding, st.UnbondingError)
	v.DelegationBounds = len(st.DelegationError) + len(st.UnbondingError)
	// Byte-level: the forward holdings encoded as the build encodes them
	// against the stored holdings re-encoded the same way.
	a, _ := json.Marshal(fwd)
	b, _ := json.Marshal(st)
	v.Bytes = string(a) == string(b)
	return v, nil
}

func main() {
	day := flag.String("day", "", "UTC day to recompute, YYYY-MM-DD")
	rest := flag.String("rest", "", "node REST base URL holding state at the previous day's close")
	wallets := flag.String("wallets", "", "file of wallet addresses, one per line (private, never printed)")
	pick := flag.Int("pick", 0, "write this many light wallets active on -day to -wallets instead")
	flag.Parse()
	if err := run(*day, *rest, *wallets, *pick); err != nil {
		fmt.Fprintln(os.Stderr, "taxforward:", err)
		os.Exit(1)
	}
}

func run(dayText, rest, wallets string, pick int) error {
	ctx := context.Background()
	d, err := time.Parse("2006-01-02", dayText)
	if err != nil || rest == "" || wallets == "" {
		return errors.New("need -day, -rest and -wallets")
	}
	conn, err := pgx.Connect(ctx, "")
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(ctx)
	t := &tool{conn: conn, rest: strings.TrimRight(rest, "/"), client: &http.Client{Timeout: 60 * time.Second}}
	if err := t.query(ctx, func(r pgx.Rows) error { return r.Scan(&t.chainID) }, `SELECT id FROM chains WHERE chain_id = 'cosmoshub-4'`); err != nil || t.chainID == 0 {
		return fmt.Errorf("chain row: %v", err)
	}
	d0, _, err := t.dayClose(ctx, d.AddDate(0, 0, -1))
	if err != nil {
		return err
	}
	d1, _, err := t.dayClose(ctx, d)
	if err != nil {
		return err
	}
	var from time.Time
	if err := t.query(ctx, func(r pgx.Rows) error { return r.Scan(&from) }, `SELECT from_day FROM tax_balance_builds WHERE chain = 'mainnet'`); err != nil {
		return err
	}
	fromText := from.UTC().Format("2006-01-02")
	if pick > 0 {
		return t.pick(ctx, d1, pick, wallets)
	}
	f, err := os.Open(wallets)
	if err != nil {
		return err
	}
	defer f.Close()
	var addrs []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if a := strings.TrimSpace(sc.Text()); a != "" {
			addrs = append(addrs, a)
		}
	}
	vals := map[string]stakingtypes.Validator{}
	enc := json.NewEncoder(os.Stdout)
	start := time.Now()
	counts := map[string]int{}
	for _, a := range addrs {
		v, err := t.wallet(ctx, a, d0, d1, dayText, fromText, vals)
		if err != nil {
			sum := sha256.Sum256([]byte(a))
			v = verdict{AddressHash: hex.EncodeToString(sum[:8]), Note: "error: " + err.Error()}
		}
		switch {
		case v.Note != "":
			counts["not compared"]++
		case v.Bytes:
			counts["byte equal"]++
		default:
			counts["differs"]++
		}
		if err := enc.Encode(v); err != nil {
			return err
		}
	}
	return enc.Encode(map[string]any{"Day": dayText, "PreviousClose": d0.height, "Close": d1.height, "Wallets": len(addrs), "Counts": counts,
		"NodeRequests": t.requests, "DBStatements": t.stmts, "Elapsed": time.Since(start).Round(time.Millisecond).String()})
}

// pick writes n light wallets: plain-key signers of successful transactions
// in the day's last 2,000 blocks, each named by at most 3,000 indexed
// attribute rows in all, with an exact stored row on the day.
func (t *tool) pick(ctx context.Context, d1 block, n int, out string) error {
	var cands []string
	if err := t.query(ctx, func(r pgx.Rows) error { var a string; cands = append(cands, a); return r.Scan(&cands[len(cands)-1]) },
		`SELECT DISTINCT ad.address FROM blocks b JOIN txes t ON t.block_id = b.id JOIN tx_signer_addresses s ON s.tx_id = t.id
JOIN addresses ad ON ad.id = s.address_id
WHERE b.chain_id = $1 AND b.height > $2 AND b.height <= $3 AND t.code = 0 AND length(ad.address) = 45 ORDER BY 1 LIMIT 600`,
		t.chainID, d1.height-2000, d1.height); err != nil {
		return err
	}
	var chosen []string
	for _, a := range cands {
		if len(chosen) >= n {
			break
		}
		total := 0
		for _, table := range []string{"message_event_attributes", "block_event_attributes"} {
			var c int
			if err := t.query(ctx, func(r pgx.Rows) error { return r.Scan(&c) },
				`SELECT count(*) FROM (SELECT 1 FROM `+table+` WHERE left(value, 100) = left($1, 100) AND value = $1 LIMIT 3001) x`, a); err != nil {
				return err
			}
			total += c
		}
		if total > 3000 {
			continue
		}
		exact := false
		if err := t.query(ctx, func(r pgx.Rows) error { exact = true; return nil },
			`SELECT 1 FROM tax_balance_days WHERE chain = 'mainnet' AND address = $1 AND day = $2::date AND coalesce(status, '') = ''`,
			a, d1.time.UTC().Format("2006-01-02")); err != nil {
			return err
		}
		if exact {
			chosen = append(chosen, a)
		}
	}
	if err := os.WriteFile(out, []byte(strings.Join(chosen, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Printf("picked %d of %d candidates\n", len(chosen), len(cands))
	return nil
}
