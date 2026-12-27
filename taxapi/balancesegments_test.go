package taxapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const segChain = "testnet"

type segFxEvent struct {
	typ string
	kv  []string
}

func fxe(typ string, kv ...string) segFxEvent { return segFxEvent{typ, kv} }

type segFxValidator struct {
	op     string
	key    []byte
	tokens string
	shares string
}

func (v segFxValidator) cons(t *testing.T) string {
	sum := sha256.Sum256(v.key)
	c, err := bech32.ConvertAndEncode("cosmosvalcons", sum[:20])
	require.NoError(t, err)
	return c
}

// segFxShare is one change to a wallet's shares, at the height of the
// event written before it.
type segFxShare struct {
	height  int64
	addr, v string
	n       decimal.Decimal
}

type segFxUnbonding struct {
	validator string
	creation  int64
	balance   int64
}

// segFixture writes a small indexed chain and keeps every wallet's state as
// the history moves forward, so the node can answer the tip with the state
// the history leads to.
type segFixture struct {
	t          *testing.T
	db         *gorm.DB
	next       int64
	types      map[string]int64
	keys       map[string]int64
	btypes     map[string]int64
	bkeys      map[string]int64
	addrIDs    map[string]int64
	bank       map[string]map[string]*big.Int
	shares     map[string]map[string]decimal.Decimal
	unbonding  map[string][]segFxUnbonding
	validators []segFxValidator
	rates      map[string]decimal.Decimal
	latest     int64
	// cur is the height of the latest event written; history is every
	// share change, so the node answers delegations at any height at or
	// above pruned.
	cur     int64
	history []segFxShare
	pruned  int64
	// before, when set, sees each read first and may answer it.
	before func(http.ResponseWriter, *http.Request) bool
}

func (f *segFixture) id() int64 { f.next++; return f.next }

func (f *segFixture) typeID(m map[string]int64, table, name string) int64 {
	if id, ok := m[name]; ok {
		return id
	}
	id := int64(len(m) + 1)
	m[name] = id
	require.NoError(f.t, f.db.Exec(fmt.Sprintf("INSERT INTO %s VALUES (?, ?)", table), id, name).Error)
	return id
}

func (f *segFixture) addrID(addr string) int64 {
	if id, ok := f.addrIDs[addr]; ok {
		return id
	}
	id := int64(len(f.addrIDs) + 1)
	f.addrIDs[addr] = id
	require.NoError(f.t, f.db.Exec("INSERT INTO addresses VALUES (?, ?)", id, addr).Error)
	return id
}

// msg writes one transaction at height h with one message carrying events.
func (f *segFixture) msg(h int64, events ...segFxEvent) {
	f.cur = h
	tx, m := f.id(), f.id()
	require.NoError(f.t, f.db.Exec("INSERT INTO txes VALUES (?, ?, ?, 0)", tx, h, fmt.Sprintf("HASH%d", tx)).Error)
	require.NoError(f.t, f.db.Exec("INSERT INTO messages VALUES (?, ?)", m, tx).Error)
	f.events(m, events...)
}

// events writes the events of message m.
func (f *segFixture) events(m int64, events ...segFxEvent) {
	for i, e := range events {
		me := f.id()
		require.NoError(f.t, f.db.Exec("INSERT INTO message_events VALUES (?, ?, ?, ?)", me, m, i, f.typeID(f.types, "message_event_types", e.typ)).Error)
		for j := 0; j < len(e.kv); j += 2 {
			require.NoError(f.t, f.db.Exec("INSERT INTO message_event_attributes (message_event_id, value, message_event_attribute_key_id, index) VALUES (?, ?, ?, ?)",
				me, e.kv[j+1], f.typeID(f.keys, "message_event_attribute_keys", e.kv[j]), j/2).Error)
		}
	}
}

// block writes block events at height h; pos 0 is the begin block.
func (f *segFixture) block(h int64, pos int, events ...segFxEvent) {
	f.cur = h
	for _, e := range events {
		be := f.id()
		require.NoError(f.t, f.db.Exec("INSERT INTO block_events VALUES (?, ?, ?, ?)", be, h, f.typeID(f.btypes, "block_event_types", e.typ), pos).Error)
		for j := 0; j < len(e.kv); j += 2 {
			require.NoError(f.t, f.db.Exec("INSERT INTO block_event_attributes (block_event_id, block_event_attribute_key_id, value, index) VALUES (?, ?, ?, ?)",
				be, f.typeID(f.bkeys, "block_event_attribute_keys", e.kv[j]), e.kv[j+1], j/2).Error)
		}
	}
}

// fee writes a transaction at h whose fee payer paid amt uatom; a failed one
// carries its recorded charge.
func (f *segFixture) fee(h int64, payer string, amt int64, failed bool) {
	tx := f.id()
	code := 0
	if failed {
		code = 5
	}
	require.NoError(f.t, f.db.Exec("INSERT INTO txes VALUES (?, ?, ?, ?)", tx, h, fmt.Sprintf("HASH%d", tx), code).Error)
	require.NoError(f.t, f.db.Exec("INSERT INTO fees VALUES (?, 1, ?, ?)", tx, amt, f.addrID(payer)).Error)
	if failed {
		require.NoError(f.t, f.db.Exec("INSERT INTO tax_failed_tx_fees VALUES (?, ?)", tx, fmt.Sprintf("%duatom", amt)).Error)
	}
	f.move(payer, "uatom", -amt)
}

func (f *segFixture) move(addr, denom string, amt int64) {
	if f.bank[addr] == nil {
		f.bank[addr] = map[string]*big.Int{}
	}
	if f.bank[addr][denom] == nil {
		f.bank[addr][denom] = new(big.Int)
	}
	f.bank[addr][denom].Add(f.bank[addr][denom], big.NewInt(amt))
}

func (f *segFixture) share(addr, v string, n decimal.Decimal) {
	if f.shares[addr] == nil {
		f.shares[addr] = map[string]decimal.Decimal{}
	}
	f.shares[addr][v] = f.shares[addr][v].Add(n)
	f.history = append(f.history, segFxShare{f.cur, addr, v, n})
}

// transfer moves amt of denom from one wallet to another in one message.
func (f *segFixture) transfer(h int64, from, to string, amt int64, denom string) {
	coin := fmt.Sprintf("%d%s", amt, denom)
	f.msg(h, fxe("coin_spent", "spender", from, "amount", coin), fxe("coin_received", "receiver", to, "amount", coin))
	f.move(from, denom, -amt)
	f.move(to, denom, amt)
}

func (f *segFixture) serve() *ledgerNode {
	t := f.t
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.before != nil && f.before(w, r) {
			return
		}
		p := r.URL.Path
		var body any
		switch {
		case p == "/cosmos/base/tendermint/v1beta1/blocks/latest":
			body = map[string]any{"block": map[string]any{"header": map[string]any{"height": fmt.Sprint(f.latest)}}}
		case p == "/cosmos/slashing/v1beta1/params":
			body = map[string]any{"params": map[string]any{"slash_fraction_downtime": "0.0001", "slash_fraction_double_sign": "0.05"}}
		case p == "/cosmos/staking/v1beta1/validators":
			var vs []any
			for _, v := range f.validators {
				vs = append(vs, map[string]any{
					"operator_address": v.op, "tokens": v.tokens, "delegator_shares": v.shares,
					"consensus_pubkey": map[string]any{"@type": "/cosmos.crypto.ed25519.PubKey", "key": base64.StdEncoding.EncodeToString(v.key)},
				})
			}
			body = map[string]any{"validators": vs, "pagination": map[string]any{}}
		case strings.HasPrefix(p, "/cosmos/bank/v1beta1/balances/"):
			addr := strings.TrimPrefix(p, "/cosmos/bank/v1beta1/balances/")
			var denoms []string
			for d := range f.bank[addr] {
				denoms = append(denoms, d)
			}
			sort.Strings(denoms)
			var bs []any
			for _, d := range denoms {
				if f.bank[addr][d].Sign() > 0 {
					bs = append(bs, map[string]any{"denom": d, "amount": f.bank[addr][d].String()})
				}
			}
			body = map[string]any{"balances": bs, "pagination": map[string]any{}}
		case strings.HasPrefix(p, "/cosmos/staking/v1beta1/delegations/"):
			addr := strings.TrimPrefix(p, "/cosmos/staking/v1beta1/delegations/")
			at := f.latest
			if hv := r.Header.Get(heightHeader); hv != "" {
				_, err := fmt.Sscan(hv, &at)
				require.NoError(t, err)
			}
			if at < f.pruned {
				http.Error(w, "pruned", http.StatusBadRequest)
				return
			}
			shares := map[string]decimal.Decimal{}
			for _, c := range f.history {
				if c.addr == addr && c.height <= at {
					shares[c.v] = shares[c.v].Add(c.n)
				}
			}
			var ds []any
			for v, sh := range shares {
				if sh.Sign() <= 0 {
					continue
				}
				tokens := sh.Mul(f.rates[v]).Floor()
				ds = append(ds, map[string]any{
					"delegation": map[string]any{"validator_address": v, "shares": sh.StringFixed(18)},
					"balance":    map[string]any{"denom": "uatom", "amount": tokens.String()},
				})
			}
			body = map[string]any{"delegation_responses": ds, "pagination": map[string]any{}}
		case strings.HasSuffix(p, "/unbonding_delegations"):
			addr := strings.Split(p, "/")[5]
			byVal := map[string][]any{}
			for _, u := range f.unbonding[addr] {
				byVal[u.validator] = append(byVal[u.validator], map[string]any{"creation_height": fmt.Sprint(u.creation), "balance": fmt.Sprint(u.balance)})
			}
			var us []any
			for v, es := range byVal {
				us = append(us, map[string]any{"validator_address": v, "entries": es})
			}
			body = map[string]any{"unbonding_responses": us, "pagination": map[string]any{}}
		default:
			http.NotFound(w, r)
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(body))
	}))
	t.Cleanup(srv.Close)
	rest, err := servicehttp.New(http.DefaultClient, srv.URL)
	require.NoError(t, err)
	return &ledgerNode{rest: rest}
}

type segScenario struct {
	f       *segFixture
	s       *Server
	node    *ledgerNode
	wallets []string
	ids     []int64
}

// newSegScenario writes a history with transfers, a multi-wallet send and
// reward, delegations to unit and non-unit validators, an unbonding that
// completes, a redelegation read from its message, an authz redelegation no
// delegator can be matched to, a validator's own create_validator, fees
// (one failed), an index hole naming one wallet, a mapped slash and one of
// a validator the node no longer lists.
func newSegScenario(t *testing.T) *segScenario {
	database := appendTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	database = database.WithContext(ctx)
	for _, sql := range []string{
		// The fixture tables carry no statistics or indexes, so plan costs
		// pass the JIT threshold and each segment read spent about a second
		// compiling. The deferred rebuild runs with JIT off as well.
		"SET jit = off",
		"DROP TABLE txes", "DROP TABLE message_events", "DROP TABLE block_events", "DROP TABLE fees",
		"DELETE FROM block_event_types", "DELETE FROM block_event_attribute_keys", "DELETE FROM blocks", "DELETE FROM messages",
		"CREATE TEMP TABLE txes (id bigint, block_id bigint, hash text, code bigint)",
		"CREATE TEMP TABLE message_events (id bigint, message_id bigint, index bigint, message_event_type_id bigint)",
		"CREATE TEMP TABLE message_event_types (id bigint, type text)",
		"CREATE TEMP TABLE message_event_attribute_keys (id bigint, key text)",
		"ALTER TABLE message_event_attributes ADD COLUMN message_event_attribute_key_id bigint, ADD COLUMN index bigint",
		"CREATE TEMP TABLE block_events (id bigint, block_id bigint, block_event_type_id bigint, lifecycle_position bigint, index bigint NOT NULL DEFAULT 0)",
		"CREATE TEMP TABLE fees (tx_id bigint, denomination_id bigint, amount numeric, payer_address_id bigint)",
		"CREATE TEMP TABLE denoms (id bigint, base text)",
		"CREATE TEMP TABLE tax_failed_tx_fees (tx_id bigint, charged text)",
		"CREATE TEMP TABLE tax_ledger_scans (chain text PRIMARY KEY, fee_grants_from bigint, fee_grants_to bigint)",
		"CREATE TEMP TABLE chains (id bigint, chain_id text)",
		"INSERT INTO chains VALUES (1, 'provider-1')",
		"INSERT INTO denoms VALUES (1, 'uatom')",
		"INSERT INTO tax_ledger_scans VALUES ('testnet', 50, 100000)",
		// Hourly blocks from 00:30 UTC on 2025-03-01, so each day ends at
		// its 23:30 block.
		"INSERT INTO blocks SELECT h, 1, h, timestamptz '2025-03-01 00:30:00+00' + (h - 100) * interval '1 hour', true, true FROM generate_series(100, 250) h",
		"CREATE INDEX ON message_event_attributes (message_event_id)",
		"CREATE INDEX ON block_event_attributes (block_event_id)",
	} {
		require.NoError(t, database.Exec(sql).Error, sql)
	}
	f := &segFixture{t: t, db: database, next: 10000, types: map[string]int64{}, keys: map[string]int64{}, btypes: map[string]int64{}, bkeys: map[string]int64{},
		addrIDs: map[string]int64{}, bank: map[string]map[string]*big.Int{}, shares: map[string]map[string]decimal.Decimal{}, unbonding: map[string][]segFxUnbonding{},
		rates: map[string]decimal.Decimal{}, latest: 250}
	w := []string{testAddress(t, 11), testAddress(t, 12), testAddress(t, 13), testAddress(t, 14), testAddress(t, 15), testAddress(t, 16)}
	other, pool := testAddress(t, 40), testAddress(t, 41)
	v1, v2, v3, v9 := testValoper(t, 21), testValoper(t, 22), testValoper(t, 23), testValoper(t, 29)
	v5, err := AccountOperator(w[4])
	require.NoError(t, err)
	key := func(n byte) []byte { k := make([]byte, 32); k[0] = n; return k }
	f.validators = []segFxValidator{
		{v1, key(1), "1000000000000", "1000000000000.000000000000000000"},
		{v2, key(2), "950000000", "1000000000.000000000000000000"},
		{v3, key(3), "999900000000", "1000000000000.000000000000000000"},
		{v5, key(5), "1000000000000", "1000000000000.000000000000000000"},
	}
	f.rates[v1], f.rates[v2], f.rates[v3], f.rates[v5] = decimal.NewFromInt(1), decimal.RequireFromString("0.95"), decimal.RequireFromString("0.9999"), decimal.NewFromInt(1)
	cons3 := f.validators[2].cons(t)
	cons9 := segFxValidator{op: v9, key: key(9)}.cons(t)
	for h := int64(90); h < 250; h += 10 {
		require.NoError(t, database.Exec("INSERT INTO tax_validator_rates VALUES (?, ?, ?, 950000000, 1000000000)", segChain, v2, h).Error)
		v3tokens := "1000000000000"
		if h >= 200 {
			v3tokens = "999900000000"
		}
		require.NoError(t, database.Exec("INSERT INTO tax_validator_rates VALUES (?, ?, ?, ?, 1000000000000)", segChain, v3, h, v3tokens).Error)
	}
	for _, a := range w {
		f.move(a, "uatom", 1000000)
	}
	f.move(w[0], "ibc/AAA", 500)
	after := func(h int64) string {
		return time.Date(2025, 3, 1, 0, 30, 0, 0, time.UTC).Add(time.Duration(h-100) * time.Hour).Format(time.RFC3339Nano)
	}

	f.transfer(105, w[0], w[1], 1000, "uatom")
	f.fee(105, w[0], 50, false)
	f.msg(108, fxe("coin_spent", "spender", w[2], "amount", "1000uatom"), fxe("coin_received", "receiver", pool, "amount", "1000uatom"),
		fxe("delegate", "validator", v1, "delegator", w[2], "amount", "1000uatom", "new_shares", "1000.000000000000000000"))
	f.move(w[2], "uatom", -1000)
	f.share(w[2], v1, decimal.NewFromInt(1000))
	f.block(110, 0, fxe("coin_received", "receiver", w[0], "amount", "300uatom", "receiver", w[1], "amount", "200uatom"))
	f.move(w[0], "uatom", 300)
	f.move(w[1], "uatom", 200)
	f.msg(112, fxe("coin_spent", "spender", w[0], "amount", "10000uatom"), fxe("coin_received", "receiver", pool, "amount", "10000uatom"),
		fxe("delegate", "validator", v1, "delegator", w[0], "amount", "10000uatom", "new_shares", "10000.000000000000000000"))
	f.move(w[0], "uatom", -10000)
	f.share(w[0], v1, decimal.NewFromInt(10000))
	f.transfer(115, other, w[2], 70, "uatom")
	f.msg(120, fxe("coin_spent", "spender", w[3], "amount", "19000uatom"), fxe("coin_received", "receiver", pool, "amount", "19000uatom"),
		fxe("delegate", "validator", v2, "delegator", w[3], "amount", "19000uatom", "new_shares", "20000.000000000000000000"))
	f.move(w[3], "uatom", -19000)
	f.share(w[3], v2, decimal.NewFromInt(20000))
	// A redelegation the message's one reward withdrawal names.
	f.msg(125, fxe("withdraw_rewards", "amount", "12uatom", "validator", v1, "delegator", w[0]), fxe("coin_received", "receiver", w[0], "amount", "12uatom"),
		fxe("redelegate", "source_validator", v1, "destination_validator", v3, "amount", "4000uatom", "completion_time", after(400)))
	f.move(w[0], "uatom", 12)
	f.share(w[0], v1, decimal.NewFromInt(-4000))
	f.share(w[0], v3, decimal.NewFromInt(4000))
	f.msg(130, fxe("coin_spent", "spender", w[4], "amount", "50000uatom"), fxe("create_validator", "validator", v5, "amount", "50000uatom"))
	f.move(w[4], "uatom", -50000)
	f.share(w[4], v5, decimal.NewFromInt(50000))
	// An unbonding that completes before the tip, and one still pending.
	f.msg(140, fxe("unbond", "validator", v1, "delegator", w[0], "amount", "2000uatom", "completion_time", after(200)))
	f.share(w[0], v1, decimal.NewFromInt(-2000))
	f.msg(145, fxe("unbond", "validator", v2, "delegator", w[3], "amount", "950uatom", "completion_time", after(400)))
	f.share(w[3], v2, decimal.NewFromInt(-1000))
	f.unbonding[w[3]] = append(f.unbonding[w[3]], segFxUnbonding{v2, 145, 950})
	require.NoError(t, database.Exec("INSERT INTO tax_index_holes VALUES (?, 150, 1, true)", segChain).Error)
	require.NoError(t, database.Exec("INSERT INTO tax_index_hole_addresses VALUES (?, 150, ?)", segChain, w[1]).Error)
	// An authz redelegation for two granters withdrawing from the same
	// validator: no delegator can be matched to it.
	f.msg(160, fxe("withdraw_rewards", "amount", "1uatom", "validator", v1, "delegator", w[2]), fxe("withdraw_rewards", "amount", "1uatom", "validator", v1, "delegator", other),
		fxe("coin_received", "receiver", w[2], "amount", "1uatom", "receiver", other, "amount", "1uatom"),
		fxe("redelegate", "source_validator", v1, "destination_validator", v3, "amount", "100uatom", "completion_time", after(400)))
	f.move(w[2], "uatom", 1)
	f.share(w[2], v1, decimal.NewFromInt(-100))
	f.share(w[2], v3, decimal.NewFromInt(100))
	f.msg(165, fxe("coin_spent", "spender", w[5], "amount", "3000uatom"), fxe("coin_received", "receiver", pool, "amount", "3000uatom"),
		fxe("delegate", "validator", v1, "delegator", w[5], "amount", "3000uatom", "new_shares", "3000.000000000000000000"))
	f.move(w[5], "uatom", -3000)
	f.share(w[5], v1, decimal.NewFromInt(3000))
	f.msg(166, fxe("coin_received", "receiver", w[5], "amount", "500uatom", "validator", v9))
	f.move(w[5], "uatom", 500)
	f.transfer(170, other, w[2], 5, "uatom")
	f.block(175, 0, fxe("slash", "address", cons9, "power", "10", "reason", "missing_signature"))
	f.block(200, 0, fxe("slash", "address", cons3, "power", "10", "reason", "missing_signature"))
	f.block(200, 2, fxe("coin_spent", "spender", moduleAccount(stakingtypes.NotBondedPoolName), "amount", "2000uatom"), fxe("coin_received", "receiver", w[0], "amount", "2000uatom"), fxe("complete_unbonding", "amount", "2000uatom", "validator", v1, "delegator", w[0]))
	require.NoError(t, f.db.Exec(`WITH positions AS (SELECT id,row_number() OVER (ORDER BY id)-1 AS i FROM block_events WHERE block_id=200 AND lifecycle_position=2) UPDATE block_events b SET index=p.i FROM positions p WHERE b.id=p.id`).Error)
	f.move(w[0], "uatom", 2000)
	f.transfer(210, w[1], w[0], 777, "uatom")
	f.transfer(210, w[0], other, 33, "ibc/AAA")
	f.fee(220, w[1], 10, false)
	f.fee(220, w[0], 20, false)
	f.msg(230, fxe("coin_spent", "spender", w[0], "amount", "300uatom"), fxe("coin_received", "receiver", w[1], "amount", "100uatom", "receiver", w[3], "amount", "200uatom"))
	f.move(w[0], "uatom", -300)
	f.move(w[1], "uatom", 100)
	f.move(w[3], "uatom", 200)
	f.fee(235, w[3], 15, true)

	// Two liquid staking share records, whose module accounts are wallets
	// too: each tokenize and redemption names the wallet that made it, and
	// the record's account only in its coin moves and its reward
	// withdrawal. Record 7 on v2 is still open at the tip, record 8 on v1
	// was redeemed whole before it.
	rec7, err := shareRecordAccount("cosmos", "7")
	require.NoError(t, err)
	rec8, err := shareRecordAccount("cosmos", "8")
	require.NoError(t, err)
	tok7, tok8 := v2+"/7", v1+"/8"
	f.msg(180, fxe("coin_received", "receiver", w[3], "amount", "950uatom"), fxe("coin_received", "receiver", w[3], "amount", "1000"+tok7),
		fxe("coin_spent", "spender", w[3], "amount", "950uatom"), fxe("coin_received", "receiver", rec7, "amount", "950uatom"),
		fxe("coin_spent", "spender", rec7, "amount", "950uatom"),
		fxe("tokenize_shares", "delegator", w[3], "validator", v2, "share_owner", w[3], "share_record_id", "7", "amount", "950uatom", "tokenized_shares", "1000"+tok7))
	f.move(w[3], tok7, 1000)
	f.share(w[3], v2, decimal.NewFromInt(-1000))
	f.share(rec7, v2, decimal.NewFromInt(1000))
	f.msg(185, fxe("coin_received", "receiver", w[5], "amount", "1000uatom"), fxe("coin_received", "receiver", w[5], "amount", "1000"+tok8),
		fxe("coin_spent", "spender", w[5], "amount", "1000uatom"), fxe("coin_received", "receiver", rec8, "amount", "1000uatom"),
		fxe("coin_spent", "spender", rec8, "amount", "1000uatom"),
		fxe("tokenize_shares", "delegator", w[5], "validator", v1, "share_owner", w[5], "share_record_id", "8", "amount", "1000uatom", "tokenized_shares", "1000"+tok8))
	f.move(w[5], tok8, 1000)
	f.share(w[5], v1, decimal.NewFromInt(-1000))
	f.share(rec8, v1, decimal.NewFromInt(1000))
	// Redemptions with no rewards to withdraw name the record only in the
	// zero withdrawal.
	f.msg(205, fxe("withdraw_rewards", "amount", "", "validator", v2, "delegator", rec7),
		fxe("coin_spent", "spender", w[3], "amount", "300"+tok7), fxe("coin_received", "receiver", w[3], "amount", "285uatom"),
		fxe("coin_spent", "spender", w[3], "amount", "285uatom"),
		fxe("redeem_shares", "delegator", w[3], "validator", v2, "amount", "300"+tok7))
	f.move(w[3], tok7, -300)
	f.share(w[3], v2, decimal.NewFromInt(300))
	f.share(rec7, v2, decimal.NewFromInt(-300))
	f.msg(215, fxe("withdraw_rewards", "amount", "", "validator", v1, "delegator", rec8),
		fxe("coin_spent", "spender", w[5], "amount", "1000"+tok8), fxe("coin_received", "receiver", w[5], "amount", "1000uatom"),
		fxe("coin_spent", "spender", w[5], "amount", "1000uatom"),
		fxe("redeem_shares", "delegator", w[5], "validator", v1, "amount", "1000"+tok8))
	f.move(w[5], tok8, -1000)
	f.share(w[5], v1, decimal.NewFromInt(1000))
	f.share(rec8, v1, decimal.NewFromInt(-1000))
	w = append(w, rec7, rec8)

	s := &Server{db: database, native: DefaultNativeAsset, readOnlyLedger: true}
	// This synthetic chain uses exact headers and variable whole-hour
	// staking periods, not the Hub's 21 days and truncated SQL headers.
	s.settlementClock = &stakingClock{resolution: time.Nanosecond, knownPeriod: func(d time.Duration) bool { return d%time.Hour == 0 }}
	return &segScenario{f: f, s: s, node: f.serve(), wallets: w, ids: []int64{1}}
}

func segKey(d walletDay) string {
	text, _ := encodeHoldings(d.Holdings)
	return fmt.Sprintf("%s|%s|%s|%d|%d", d.Status, d.Reason, text, len(d.Holdings.UnbondingError), len(d.Holdings.DelegationError))
}

func TestSegmentedHoldingsMatchesWalkBackPostgres(t *testing.T) {
	sc := newSegScenario(t)
	var targets []heightTime
	for h := int64(100); h <= 250; h += 5 {
		targets = append(targets, heightTime{Height: h})
	}
	for _, h := range []int64{124, 125, 126, 140, 159, 160, 161, 174, 175, 199, 200, 201, 230, 234, 235, 236} {
		targets = append(targets, heightTime{Height: h})
	}
	// With the node holding every height the authz redelegation is settled
	// from the delegations either side of it; with the heights before 200
	// pruned it cannot be, and the dates before it are refused.
	// Each segment costs a few reads per wallet, so the segment sizes swept
	// are few: one segment, and segments shorter than the gaps between
	// targets.
	sweeps := map[int64][]int64{0: {1000, 7, 2}, 200: {1000, 3}}
	for _, pruned := range []int64{0, 200} {
		sc.f.pruned = pruned
		want := map[string][]walletDay{}
		statuses := map[string]int{}
		for _, a := range sc.wallets {
			got, anchor, err := sc.s.rebuildHoldings(segChain, sc.ids, sc.node, a, targets)
			require.NoError(t, err)
			require.Equal(t, int64(250), anchor)
			want[a] = got
			for _, d := range got {
				r := d.Reason
				if len(r) > 25 {
					r = r[:25]
				}
				statuses[d.Status+":"+r]++
			}
		}
		t.Logf("pruned below %d, walk-back outcomes: %v", pruned, statuses)
		// The history must exercise the walk, not only refusals.
		require.Greater(t, statuses[":"], len(targets)*3)
		parts := []string{"slashed validator", "blocks between"}
		if pruned > 0 {
			parts = append(parts, "a staking event at heigh")
		} else {
			require.Zero(t, statuses[balanceIncompleteS+":a staking event at heigh"], "the redelegation is settled")
		}
		for _, part := range parts {
			found := false
			for k := range statuses {
				found = found || strings.Contains(k, part)
			}
			require.True(t, found, "no target refused with %q", part)
		}
		for _, segment := range sweeps[pruned] {
			got, anchor, failed, err := sc.s.segmentedHoldings(segChain, sc.ids, sc.node, sc.wallets, targets, segment, nil)
			require.NoError(t, err)
			require.Empty(t, failed)
			require.Equal(t, int64(250), anchor)
			for wi, a := range sc.wallets {
				require.Len(t, got[a], len(targets))
				for i := range targets {
					require.Equal(t, segKey(want[a][i]), segKey(got[a][i]), "pruned %d segment %d wallet %d target %d", pruned, segment, wi, targets[i].Height)
				}
			}
		}
		// Segments read several at a time, ahead of the walk, give the same.
		// The test database has one connection, so the reads queue for it.
		for _, readers := range []int{2, 5} {
			sc.s.SetSegmentReaders(readers)
			for _, segment := range sweeps[pruned] {
				got, anchor, failed, err := sc.s.segmentedHoldings(segChain, sc.ids, sc.node, sc.wallets, targets, segment, nil)
				require.NoError(t, err)
				require.Empty(t, failed)
				require.Equal(t, int64(250), anchor)
				for wi, a := range sc.wallets {
					require.Len(t, got[a], len(targets))
					for i := range targets {
						require.Equal(t, segKey(want[a][i]), segKey(got[a][i]), "pruned %d segment %d readers %d wallet %d target %d", pruned, segment, readers, wi, targets[i].Height)
					}
				}
			}
		}
		sc.s.SetSegmentReaders(0)
		// One wallet alone gives the same as all of them together.
		if pruned > 0 {
			continue
		}
		for wi, a := range sc.wallets {
			got, _, failed, err := sc.s.segmentedHoldings(segChain, sc.ids, sc.node, []string{a}, targets, 5, nil)
			require.NoError(t, err)
			require.Empty(t, failed)
			for i := range targets {
				require.Equal(t, segKey(want[a][i]), segKey(got[a][i]), "pruned %d wallet %d alone target %d", pruned, wi, targets[i].Height)
			}
		}
	}
}

func TestShareRecordAccountsRebuiltPostgres(t *testing.T) {
	sc := newSegScenario(t)
	rec7, rec8 := sc.wallets[6], sc.wallets[7]
	v1, v2 := testValoper(t, 21), testValoper(t, 22)
	var targets []heightTime
	// Days before the unmatched slash at 175 are refused for every staker.
	for _, h := range []int64{176, 179, 180, 184, 185, 200, 204, 205, 214, 215, 250} {
		targets = append(targets, heightTime{Height: h})
	}
	want := map[string]map[int64]map[string]int64{
		// 1000 shares on v2 at 0.95 tokens a share, 700 after the
		// redemption of 300.
		rec7: {176: {}, 179: {}, 180: {v2: 950}, 184: {v2: 950}, 200: {v2: 950}, 204: {v2: 950}, 205: {v2: 665}, 250: {v2: 665}},
		rec8: {176: {}, 184: {}, 185: {v1: 1000}, 214: {v1: 1000}, 215: {}, 250: {}},
	}
	for _, a := range []string{rec7, rec8} {
		days, _, err := sc.s.rebuildHoldings(segChain, sc.ids, sc.node, a, targets)
		require.NoError(t, err)
		for i, tg := range targets {
			exp, ok := want[a][tg.Height]
			if !ok {
				continue
			}
			require.Empty(t, days[i].Status, "height %d: %s", tg.Height, days[i].Reason)
			got := map[string]int64{}
			for v, n := range days[i].Holdings.Delegations {
				got[v] = n.Int64()
			}
			require.Equal(t, exp, got, "record %s height %d", a == rec7, tg.Height)
		}
	}
}

func TestSegWalletArchiveRefusalIsFatal(t *testing.T) {
	w := &segWallet{}
	w.noteArchive(errArchiveAbsent)
	w.noteArchive(nil)
	require.NoError(t, w.fatal)
	require.True(t, w.walking())
	w.noteArchive(fmt.Errorf("delegations: %w", errArchiveCeiling))
	require.ErrorIs(t, w.fatal, errArchiveCeiling)
	require.False(t, w.walking())
	w = &segWallet{}
	w.noteArchive(errArchiveLimited)
	require.ErrorIs(t, w.fatal, errArchiveLimited)
}

func storedDays(t *testing.T, db *gorm.DB, addr string) []string {
	var rows []BalanceDay
	require.NoError(t, db.Where("chain = ? AND address = ?", segChain, addr).Order("day").Find(&rows).Error)
	var out []string
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%s|%d|%d|%s|%s|%v", r.Day.Format(apiDateLayout), r.Height, r.AnchorHeight, r.Status, r.Reason, sameJSON(r.Holdings, r.Holdings)))
		var h storedHoldings
		require.NoError(t, json.Unmarshal([]byte(r.Holdings), &h))
		b, _ := json.Marshal(h)
		out[len(out)-1] += "|" + string(b)
	}
	return out
}

func TestBuildDeferredBalanceDaysPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	from, to := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 6, 0, 0, 0, 0, time.UTC)
	require.NoError(t, db.Exec("INSERT INTO tax_balance_builds (chain, from_day, to_day) VALUES (?, ?, ?)", segChain, from, to).Error)
	var days []time.Time
	var ends []heightTime
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		ht, err := sc.s.dayEndBlock(sc.ids, d)
		require.NoError(t, err)
		days, ends = append(days, d), append(ends, ht)
	}
	// What the ordinary walk-back stores for each wallet.
	want := map[string][]string{}
	for _, a := range sc.wallets {
		_, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, a, days, ends, nil)
		require.NoError(t, err)
		want[a] = storedDays(t, db, a)
		require.NotEmpty(t, want[a])
	}
	require.NoError(t, db.Exec("DELETE FROM tax_balance_days").Error)
	for _, a := range sc.wallets[:5] {
		require.NoError(t, db.Create(&BalanceDeferred{Chain: segChain, Address: a, Rows: ledgerHeavyRows + 1}).Error)
	}
	require.NoError(t, sc.s.BuildDeferredBalanceDays(segChain, sc.node, 4, sc.wallets[1:2], t.Logf))
	var left int64
	require.NoError(t, db.Model(&BalanceDeferred{}).Count(&left).Error)
	require.Equal(t, int64(4), left, "only the wallet asked for is built")
	require.NoError(t, sc.s.BuildDeferredBalanceDays(segChain, sc.node, 4, nil, t.Logf))
	require.NoError(t, db.Model(&BalanceDeferred{}).Count(&left).Error)
	require.Zero(t, left, "every built wallet's deferral is cleared")
	for i, a := range sc.wallets[:5] {
		require.Equal(t, want[a], storedDays(t, db, a), "wallet %d", i)
	}
	require.Empty(t, storedDays(t, db, sc.wallets[5]), "a wallet never deferred is not built here")

	// An unfinished append holds the write.
	require.NoError(t, db.Exec("UPDATE tax_balance_builds SET appending_to = ?", to.AddDate(0, 0, 1)).Error)
	require.NoError(t, db.Create(&BalanceDeferred{Chain: segChain, Address: sc.wallets[5], Rows: ledgerHeavyRows + 1}).Error)
	done := make(chan error, 1)
	go func() { done <- sc.s.BuildDeferredBalanceDays(segChain, sc.node, 4, nil, func(string, ...any) {}) }()
	select {
	case err := <-done:
		t.Fatalf("the build wrote during an append: %v", err)
	case <-time.After(2 * time.Second):
	}
	_ = done

	// Past its write wait it gives up and writes nothing.
	impatient := &Server{db: db, native: DefaultNativeAsset, readOnlyLedger: true}
	impatient.SetDeferredWriteWait(time.Nanosecond)
	err := impatient.BuildDeferredBalanceDays(segChain, sc.node, 4, nil, func(string, ...any) {})
	require.ErrorContains(t, err, "stayed busy with appends")
	require.Empty(t, storedDays(t, db, sc.wallets[5]), "nothing is written past the wait")
}

func TestHeavyWalletBuiltSegmentedPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db := sc.s.db
	heavy := sc.wallets[0]
	// Attribute rows outside any event make the wallet heavy without
	// changing its history.
	require.NoError(t, db.Exec("INSERT INTO message_event_attributes (value) SELECT ? FROM generate_series(1, ?)", heavy, ledgerHeavyRows+1).Error)
	from, to := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 6, 0, 0, 0, 0, time.UTC)
	var days []time.Time
	var ends []heightTime
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		ht, err := sc.s.dayEndBlock(sc.ids, d)
		require.NoError(t, err)
		days, ends = append(days, d), append(ends, ht)
	}
	n, err := sc.s.buildWalletDays(segChain, sc.ids, sc.node, heavy, days, ends, nil)
	require.NoError(t, err)
	require.Zero(t, n, "a heavy wallet with no stored rows is deferred")
	var deferred int64
	require.NoError(t, db.Model(&BalanceDeferred{}).Count(&deferred).Error)
	require.Equal(t, int64(1), deferred)

	// Once built, later days extend its rows a segment at a time.
	require.NoError(t, db.Exec("DELETE FROM tax_balance_deferred").Error)
	require.NoError(t, db.Create(&BalanceDay{Chain: segChain, Address: heavy, Day: from.AddDate(0, 0, -1), Status: balanceIncompleteS, Reason: "before", Holdings: "{}"}).Error)
	n, err = sc.s.buildWalletDays(segChain, sc.ids, sc.node, heavy, days, ends, nil)
	require.NoError(t, err)
	require.Positive(t, n)
	got := storedDays(t, db, heavy)
	rebuilt, anchor, err := sc.s.rebuildHoldings(segChain, sc.ids, sc.node, heavy, ends)
	require.NoError(t, err)
	require.NoError(t, db.Exec("DELETE FROM tax_balance_days WHERE day >= ?", from).Error)
	anchors := make([]int64, len(days))
	for i := range anchors {
		anchors[i] = anchor
	}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		rows, err := dayRows(tx, segChain, heavy, days, ends, anchors, rebuilt)
		if err != nil {
			return err
		}
		return replaceWalletDays(tx, segChain, heavy, days, rows)
	}))
	require.Equal(t, storedDays(t, db, heavy), got)
	require.NoError(t, db.Model(&BalanceDeferred{}).Count(&deferred).Error)
	require.Zero(t, deferred)
}

func TestSegmentedHoldingsRefusesEarlyHubWindowPostgres(t *testing.T) {
	sc := newSegScenario(t)
	require.NoError(t, sc.s.db.Exec("INSERT INTO tax_ledger_scans VALUES (?, 50, 100000)", apiMainnet).Error)
	targets := []heightTime{{Height: 120}, {Height: 240}}
	sc.s.SetEarlyHubLedger(true, true)
	_, _, _, err := sc.s.segmentedHoldings(apiMainnet, sc.ids, sc.node, sc.wallets[:1], targets, 10, nil)
	require.ErrorContains(t, err, "before Gaia v6")
	// Without the transfer reading these dates are refused before any walk,
	// as the eager walk-back refuses them.
	sc.s.SetEarlyHubLedger(false, true)
	got, _, failed, err := sc.s.segmentedHoldings(apiMainnet, sc.ids, sc.node, sc.wallets[:1], targets, 10, nil)
	require.NoError(t, err)
	require.Empty(t, failed)
	want, _, err := sc.s.rebuildHoldings(apiMainnet, sc.ids, sc.node, sc.wallets[0], targets)
	require.NoError(t, err)
	for i := range targets {
		require.Equal(t, balanceIncompleteS, got[sc.wallets[0]][i].Status)
		require.Equal(t, segKey(want[i]), segKey(got[sc.wallets[0]][i]))
	}
}

func TestSegmentSpans(t *testing.T) {
	// Each span is at most segment blocks, they tile (lowest, tip] from the
	// top, and no target height falls strictly inside one.
	heights := []int64{95, 90, 61, 60, 33, 12}
	spans := segmentSpans(100, 10, heights, 7)
	require.Equal(t, int64(100), spans[0].hi)
	require.Equal(t, int64(10), spans[len(spans)-1].lo)
	for i, sp := range spans {
		require.Less(t, sp.lo, sp.hi)
		require.LessOrEqual(t, sp.hi-sp.lo, int64(7))
		if i > 0 {
			require.Equal(t, spans[i-1].lo, sp.hi)
		}
		for _, h := range heights {
			require.False(t, h > sp.lo && h < sp.hi, "target %d inside (%d, %d]", h, sp.lo, sp.hi)
		}
	}
	require.Empty(t, segmentSpans(10, 10, heights, 7))
}

func TestReadSegmentsStopWaitsForReads(t *testing.T) {
	// A walk that returns early leaves no read running: stop waits for the
	// reads under way, and none starts after it.
	spans := segmentSpans(1000, 0, nil, 10)
	var reads atomic.Int64
	entered, release := make(chan struct{}, 100), make(chan struct{})
	next, stop := readSegments(3, spans, func(segSpan) segRead {
		reads.Add(1)
		entered <- struct{}{}
		<-release
		return segRead{}
	})
	_ = next
	<-entered
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("stop returned while a read was under way")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	after := reads.Load()
	require.LessOrEqual(t, after, int64(6))
	time.Sleep(20 * time.Millisecond)
	require.Equal(t, after, reads.Load())
	stop()
}

func TestWalkSegmentsStopsReadingWhenNoWalletIsLeft(t *testing.T) {
	// The only wallet turns fatal at the first segment: the walk visits
	// every span but reads only those already read ahead.
	w := &segWallet{addr: "a", lowest: 0}
	spans := segmentSpans(100, 0, nil, 1)
	var reads atomic.Int64
	visits := 0
	err := walkSegments(1, spans, []*segWallet{w}, func(_ segSpan, ws []*segWallet) segRead {
		reads.Add(1)
		return segRead{wallets: ws}
	}, func(i int, _ segSpan, got segRead) {
		visits++
		if i == 0 {
			require.Equal(t, []*segWallet{w}, got.wallets)
			w.fatal = errors.New("archive refused")
		} else {
			require.Empty(t, got.wallets)
		}
	})
	require.NoError(t, err)
	require.Equal(t, len(spans), visits)
	require.LessOrEqual(t, reads.Load(), int64(3))
}

func TestWalkSegmentsRereadsForLiveWallets(t *testing.T) {
	// A read ahead that covered a fatal wallet and failed is made again
	// for the live wallets only; a failure there fails the walk.
	a := &segWallet{addr: "a", lowest: 0}
	b := &segWallet{addr: "b", lowest: 0, fatal: errors.New("x")}
	spans := segmentSpans(50, 0, nil, 5)
	read := func(_ segSpan, ws []*segWallet) segRead {
		if len(ws) > 1 {
			return segRead{err: errors.New("busy")}
		}
		return segRead{wallets: ws}
	}
	visits := 0
	require.NoError(t, walkSegments(2, spans, []*segWallet{a, b}, read, func(_ int, _ segSpan, got segRead) {
		visits++
		require.Equal(t, []*segWallet{a}, got.wallets)
	}))
	require.Equal(t, len(spans), visits)
	b.fatal = nil
	err := walkSegments(2, spans, []*segWallet{a, b}, read, func(int, segSpan, segRead) {})
	require.EqualError(t, err, "busy")
}

func TestLiveBelow(t *testing.T) {
	a := &segWallet{addr: "a", lowest: 5}
	b := &segWallet{addr: "b", lowest: 20, fatal: errors.New("x")}
	c := &segWallet{addr: "c", lowest: 30}
	ws := []*segWallet{a, b, c}
	require.Equal(t, []*segWallet{a, b}, liveBelow(ws, 25, false))
	require.Equal(t, []*segWallet{a}, liveBelow(ws, 25, true))
	require.Empty(t, liveBelow(ws, 5, false))
}
