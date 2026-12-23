package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	dbm "github.com/cometbft/cometbft-db"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/libs/log"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/store/rootmulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"
)

// fixtureRPC serves recorded cosmoshub-4 archive answers (Citizen Web3,
// 2026-12-22): the headers after heights 7,000,000 (SDK 0.42 state) and
// 8,700,000 (after Gaia v6), the staking store's last total power at each
// (present) and the historical-info key for height "0" (absent). None of
// them names an account. mutate edits a header before it is served.
func fixtureRPC(t *testing.T, mutate func(h int64, hd map[string]any)) *httptest.Server {
	t.Helper()
	read := func(name string) map[string]any {
		b, err := os.ReadFile("testdata/" + name)
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(b, &m))
		return m
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		h, _ := strconv.ParseInt(q.Get("height"), 10, 64)
		var out map[string]any
		switch r.URL.Path {
		case "/commit":
			out = read(fmt.Sprintf("commit-%d.json", h))
			if mutate != nil {
				mutate(h, out["result"].(map[string]any)["signed_header"].(map[string]any)["header"].(map[string]any))
			}
		case "/abci_query":
			// 0x13 gets the answer recorded for 0x12: a proof of another key.
			name, ok := map[string]string{"0x12": "power", "0x13": "power", "0x5030": "absent"}[q.Get("data")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			out = read(fmt.Sprintf("abci-staking-%s-%d.json", name, h))
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
}

func TestRecordedArchiveProofs(t *testing.T) {
	srv := fixtureRPC(t, nil)
	defer srv.Close()
	for _, h := range []int64{7_000_000, 8_700_000} {
		n := newRPCNode(srv.URL, srv.Client(), nil)
		n.retries = 0
		v, err := n.storeKey("staking", []byte{0x12}, h)
		require.NoError(t, err, h)
		var power sdk.IntProto
		require.NoError(t, power.Unmarshal(v))
		require.True(t, power.Int.IsPositive())
		v, err = n.storeKey("staking", []byte{0x50, 0x30}, h)
		require.NoError(t, err, h)
		require.Nil(t, v)
		require.Equal(t, 2, n.proofs)
		require.Equal(t, 1, n.absent)

		// The value proven at one height does not prove another key.
		_, err = n.storeKey("staking", []byte{0x13}, h)
		require.ErrorContains(t, err, "another key")
	}
}

func TestRecordedProofsRefuseAnotherRoot(t *testing.T) {
	cases := map[string]func(h int64, hd map[string]any){
		"app hash": func(_ int64, hd map[string]any) { hd["app_hash"] = strings.Repeat("AB", 32) },
		"chain id": func(_ int64, hd map[string]any) { hd["chain_id"] = "cosmoshub-3" },
		"height":   func(h int64, hd map[string]any) { hd["height"] = strconv.FormatInt(h+5, 10) },
	}
	for name, mutate := range cases {
		srv := fixtureRPC(t, mutate)
		n := newRPCNode(srv.URL, srv.Client(), nil)
		n.retries = 0
		_, err := n.storeKey("staking", []byte{0x12}, 7_000_000)
		require.Error(t, err, name)
		srv.Close()
	}
}

// chain is a synthetic cosmoshub-4 state at one height: real IAVL stores, so
// its proofs are real, served through archive-shaped RPC and REST fakes.
type chain struct {
	h        int64
	ms       *rootmulti.Store
	bank     *storetypes.KVStoreKey
	staking  *storetypes.KVStoreKey
	appHash  []byte
	restVals []string
	// rest answers for the wallet's lists after Gaia v6.
	restBalances  []coin
	restDelVals   []string
	restUnbonding map[string]string
	restBroken    bool
	valsBroken    bool
}

func newChain(t *testing.T, h int64) *chain {
	t.Helper()
	c := &chain{h: h, ms: rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger()), bank: storetypes.NewKVStoreKey("bank"), staking: storetypes.NewKVStoreKey("staking")}
	c.ms.MountStoreWithDB(c.bank, storetypes.StoreTypeIAVL, nil)
	c.ms.MountStoreWithDB(c.staking, storetypes.StoreTypeIAVL, nil)
	require.NoError(t, c.ms.LoadLatestVersion())
	require.NoError(t, c.ms.SetInitialVersion(h))
	return c
}

func (c *chain) commit(t *testing.T) {
	id := c.ms.Commit()
	require.Equal(t, c.h, id.Version)
	c.appHash = id.Hash
}

func (c *chain) set(key *storetypes.KVStoreKey, k []byte, v interface{ Marshal() ([]byte, error) }) {
	bz, err := v.Marshal()
	if err != nil {
		panic(err)
	}
	c.ms.GetKVStore(key).Set(k, bz)
}

func (c *chain) rpc() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		h, _ := strconv.ParseInt(q.Get("height"), 10, 64)
		switch r.URL.Path {
		case "/commit":
			if h != c.h+1 {
				http.Error(w, "no header", http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(w, `{"result":{"signed_header":{"header":{"chain_id":"cosmoshub-4","height":"%d","app_hash":"%X"},"commit":{"height":"%d","block_id":{"hash":"AA"}}}}}`, h, c.appHash, h)
		case "/abci_query":
			key, err := hex.DecodeString(strings.TrimPrefix(q.Get("data"), "0x"))
			if err != nil {
				http.Error(w, "data", http.StatusBadRequest)
				return
			}
			path := strings.TrimPrefix(strings.Trim(q.Get("path"), `"`), "/store")
			resp := c.ms.Query(abci.RequestQuery{Path: path, Data: key, Height: h, Prove: q.Get("prove") == "true"})
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"response": map[string]any{
				"code": resp.Code, "key": resp.Key, "value": resp.Value, "proofOps": resp.ProofOps, "height": strconv.FormatInt(resp.Height, 10),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
}

func (c *chain) rest() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		p := r.URL.Path
		page := map[string]any{"pagination": map[string]any{"next_key": nil}}
		ops := func(list []string) []map[string]string {
			out := []map[string]string{}
			for _, v := range list {
				out = append(out, map[string]string{"operator_address": v})
			}
			return out
		}
		switch {
		case p == "/cosmos/staking/v1beta1/validators" && c.valsBroken:
			http.Error(w, `{"code":2,"message":"invalid denom"}`, http.StatusInternalServerError)
			return
		case p == "/cosmos/staking/v1beta1/validators":
			page["validators"] = ops(c.restVals)
		case c.restBroken:
			http.Error(w, `{"code":2,"message":"invalid denom"}`, http.StatusInternalServerError)
			return
		case strings.HasPrefix(p, "/cosmos/bank/v1beta1/balances/"):
			page["balances"] = c.restBalances
		case strings.HasSuffix(p, "/validators"):
			page["validators"] = ops(c.restDelVals)
		case strings.HasSuffix(p, "/unbonding_delegations"):
			list := []map[string]any{}
			for v, b := range c.restUnbonding {
				list = append(list, map[string]any{"validator_address": v, "entries": []map[string]string{{"balance": b}}})
			}
			page["unbonding_responses"] = list
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
}

func (c *chain) reader(t *testing.T) (*rawReader, func()) {
	rpcSrv, restSrv := c.rpc(), c.rest()
	node := newRPCNode(rpcSrv.URL, rpcSrv.Client(), nil)
	node.retries = 0
	return newRawReader(node, &archive{origin: restSrv.URL, client: restSrv.Client()}), func() { rpcSrv.Close(); restSrv.Close() }
}

func testAddr(b byte) ([]byte, string, string) {
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = b
	}
	return raw, sdk.AccAddress(raw).String(), sdk.ValAddress(raw).String()
}

func validatorRecord(op string, tokens int64, shares string) *stakingtypes.Validator {
	return &stakingtypes.Validator{OperatorAddress: op, Tokens: sdkmath.NewInt(tokens), DelegatorShares: sdk.MustNewDecFromStr(shares), Commission: stakingtypes.NewCommission(sdk.ZeroDec(), sdk.ZeroDec(), sdk.ZeroDec())}
}

// Before Gaia v6: bank balances under "balances" with bare addresses, denoms
// from the one supply record, staking keys with bare addresses, and every
// validator read because the REST wallet lists come back empty there.
func TestRawHoldingsBeforeV6(t *testing.T) {
	c := newChain(t, 7_000_000)
	del, delAddr, _ := testAddr(0x01)
	other, otherAddr, _ := testAddr(0x02)
	v1, _, v1op := testAddr(0x11)
	v2, _, v2op := testAddr(0x12)
	_, _, v3op := testAddr(0x13)
	c.restVals = []string{v1op, v2op, v3op}

	supply := &banktypes.Supply{Total: sdk.NewCoins(sdk.NewInt64Coin("uatom", 1_000_000), sdk.NewInt64Coin("ibc/AB", 50))}
	sbz, err := supply.Marshal()
	require.NoError(t, err)
	c.set(c.bank, supplyKeyV042, &codectypes.Any{TypeUrl: "/cosmos.bank.v1beta1.Supply", Value: sbz})
	for _, coinRec := range []sdk.Coin{sdk.NewInt64Coin("uatom", 1234), sdk.NewInt64Coin("ibc/AB", 7)} {
		cr := coinRec
		c.set(c.bank, balanceKey(del, cr.Denom, c.h), &cr)
	}
	otherCoin := sdk.NewInt64Coin("uatom", 99)
	c.set(c.bank, balanceKey(other, "uatom", c.h), &otherCoin)
	// The SDK 0.43 layout holds nothing at this height.
	require.Nil(t, c.ms.GetKVStore(c.bank).Get(joinKey(balancesPrefix, addrPart(del, gaiaV6Height), []byte("uatom"))))

	c.set(c.staking, validatorKey(v1, c.h), validatorRecord(v1op, 999, "1000"))
	c.set(c.staking, validatorKey(v2, c.h), validatorRecord(v2op, 3, "3"))
	c.set(c.staking, delegationKey(del, v1, c.h), &stakingtypes.Delegation{DelegatorAddress: delAddr, ValidatorAddress: v1op, Shares: sdk.MustNewDecFromStr("500")})
	c.set(c.staking, delegationKey(other, v2, c.h), &stakingtypes.Delegation{DelegatorAddress: otherAddr, ValidatorAddress: v2op, Shares: sdk.MustNewDecFromStr("3")})
	c.set(c.staking, unbondingKey(del, v2, c.h), &stakingtypes.UnbondingDelegation{DelegatorAddress: delAddr, ValidatorAddress: v2op, Entries: []stakingtypes.UnbondingDelegationEntry{{Balance: sdkmath.NewInt(3)}, {Balance: sdkmath.NewInt(4)}}})
	c.commit(t)

	r, done := c.reader(t)
	defer done()
	got, src, err := r.holdings(delAddr, c.h)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"uatom": "1234", "ibc/AB": "7"}, got.Liquid)
	// 500 shares at 999 tokens per 1000 shares is 499.5, truncated.
	require.Equal(t, map[string]string{v1op: "499"}, got.Delegations)
	require.Equal(t, map[string]string{v2op: "7"}, got.Unbonding)
	require.Contains(t, src["liquid"], "2 denoms")
	require.Contains(t, src["delegations"], "3 validators")
	// Two supply denoms, three validators with a delegation and an
	// unbonding key each, two validator records read once.
	require.Equal(t, 1+2+6+1, r.rpc.reads)
	require.Equal(t, r.rpc.reads, r.rpc.proofs)

	// A wallet with nothing is all absence proofs.
	_, emptyAddr, _ := testAddr(0x03)
	got, _, err = r.holdings(emptyAddr, c.h)
	require.NoError(t, err)
	require.Empty(t, got.Liquid)
	require.Empty(t, got.Delegations)
	require.Empty(t, got.Unbonding)
}

// When the REST validator list fails, the store's own listing of the
// validator prefix names the set, and each record is still read by key with
// a proof.
func TestValidatorSetFromStoreListing(t *testing.T) {
	c := newChain(t, 7_000_000)
	del, delAddr, _ := testAddr(0x01)
	v1, _, v1op := testAddr(0x11)
	v2, _, v2op := testAddr(0x12)
	c.valsBroken = true
	supply := &banktypes.Supply{Total: sdk.NewCoins(sdk.NewInt64Coin("uatom", 1_000_000))}
	sbz, err := supply.Marshal()
	require.NoError(t, err)
	c.set(c.bank, supplyKeyV042, &codectypes.Any{TypeUrl: "/cosmos.bank.v1beta1.Supply", Value: sbz})
	c.set(c.staking, validatorKey(v1, c.h), validatorRecord(v1op, 10, "10"))
	c.set(c.staking, validatorKey(v2, c.h), validatorRecord(v2op, 999, "1000"))
	c.set(c.staking, delegationKey(del, v2, c.h), &stakingtypes.Delegation{DelegatorAddress: delAddr, ValidatorAddress: v2op, Shares: sdk.MustNewDecFromStr("500")})
	// A key past the validator prefix stays out of the listing.
	c.ms.GetKVStore(c.staking).Set([]byte{0x22, 0x01}, []byte{0x01})
	c.commit(t)

	r, done := c.reader(t)
	defer done()
	set, err := r.validatorSet(c.h)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{v1op, v2op}, set)
	require.Equal(t, 1, r.rpc.listings)
	got, _, err := r.holdings(delAddr, c.h)
	require.NoError(t, err)
	require.Equal(t, map[string]string{v2op: "499"}, got.Delegations)
	require.Equal(t, r.rpc.reads, r.rpc.proofs)
}

// After Gaia v6: length-prefixed keys, REST lists name the validators and
// denoms and are checked against the proven values; when REST fails the
// whole validator set is read.
func TestRawHoldingsAfterV6(t *testing.T) {
	c := newChain(t, 8_700_000)
	del, delAddr, _ := testAddr(0x01)
	v1, _, v1op := testAddr(0x11)
	v2, _, v2op := testAddr(0x12)
	c.restVals = []string{v1op, v2op}
	uatom := sdk.NewInt64Coin("uatom", 5000)
	c.set(c.bank, balanceKey(del, "uatom", c.h), &uatom)
	c.set(c.staking, validatorKey(v1, c.h), validatorRecord(v1op, 2_000_001, "2000000.5"))
	c.set(c.staking, validatorKey(v2, c.h), validatorRecord(v2op, 10, "10"))
	c.set(c.staking, delegationKey(del, v1, c.h), &stakingtypes.Delegation{DelegatorAddress: delAddr, ValidatorAddress: v1op, Shares: sdk.MustNewDecFromStr("1000.25")})
	c.set(c.staking, unbondingKey(del, v2, c.h), &stakingtypes.UnbondingDelegation{DelegatorAddress: delAddr, ValidatorAddress: v2op, Entries: []stakingtypes.UnbondingDelegationEntry{{Balance: sdkmath.NewInt(6)}}})
	c.commit(t)

	want := map[string]string{v1op: validatorRecord(v1op, 2_000_001, "2000000.5").TokensFromShares(sdk.MustNewDecFromStr("1000.25")).TruncateInt().String()}
	c.restBalances = []coin{{Denom: "uatom", Amount: "5000"}}
	c.restDelVals = []string{v1op}
	c.restUnbonding = map[string]string{v2op: "6"}
	r, done := c.reader(t)
	got, src, err := r.holdings(delAddr, c.h)
	done()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"uatom": "5000"}, got.Liquid)
	require.Equal(t, want, got.Delegations)
	require.Equal(t, map[string]string{v2op: "6"}, got.Unbonding)
	require.Contains(t, src["delegations"], "REST delegator lists")

	// REST that disagrees with the store is an error, not a silent pick.
	c.restUnbonding = map[string]string{v2op: "5"}
	r, done = c.reader(t)
	_, _, err = r.holdings(delAddr, c.h)
	done()
	require.ErrorContains(t, err, "disagree on an unbonding")
	c.restUnbonding = map[string]string{v2op: "6"}
	c.restBalances = []coin{{Denom: "uatom", Amount: "5001"}}
	r, done = c.reader(t)
	_, _, err = r.holdings(delAddr, c.h)
	done()
	require.ErrorContains(t, err, "disagree on a balance")
	c.restBalances = []coin{{Denom: "uatom", Amount: "5000"}}

	// REST staking lists failing ("invalid denom") fall back to the set.
	c.restBroken = true
	c.restBalances = nil
	r, done = c.reader(t)
	defer done()
	_, _, err = r.holdings(delAddr, c.h)
	require.Error(t, err, "the liquid list has no fallback after v6")
	c.restBroken = false
	r2, done2 := c.reader(t)
	defer done2()
	r2.allValidators = true
	c.restBalances = []coin{{Denom: "uatom", Amount: "5000"}}
	got, src, err = r2.holdings(delAddr, c.h)
	require.NoError(t, err)
	require.Equal(t, want, got.Delegations)
	require.Equal(t, map[string]string{v2op: "6"}, got.Unbonding)
	require.Contains(t, src["delegations"], "2 validators")
}

// A proof made for another key or a value swapped in transit fails.
func TestRawReadRefusesTamperedValue(t *testing.T) {
	c := newChain(t, 7_000_000)
	del, _, _ := testAddr(0x01)
	uatom := sdk.NewInt64Coin("uatom", 10)
	c.set(c.bank, balanceKey(del, "uatom", c.h), &uatom)
	c.commit(t)
	inner := c.rpc()
	defer inner.Close()
	tamper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := inner.Client().Get(inner.URL + r.URL.RequestURI())
		require.NoError(t, err)
		defer resp.Body.Close()
		var m map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&m))
		if r.URL.Path == "/abci_query" {
			other := sdk.NewInt64Coin("uatom", 11)
			bz, _ := other.Marshal()
			m["result"].(map[string]any)["response"].(map[string]any)["value"] = bz
		}
		_ = json.NewEncoder(w).Encode(m)
	}))
	defer tamper.Close()
	n := newRPCNode(tamper.URL, tamper.Client(), nil)
	n.retries = 0
	_, err := n.storeKey("bank", balanceKey(del, "uatom", c.h), c.h)
	require.ErrorContains(t, err, "does not verify")
}

func TestKeyLayouts(t *testing.T) {
	a := []byte{1, 2}
	v := []byte{9}
	require.Equal(t, append([]byte("balances"), 1, 2, 'u'), balanceKey(a, "u", gaiaV6Height-1))
	require.Equal(t, []byte{0x02, 2, 1, 2, 'u'}, balanceKey(a, "u", gaiaV6Height))
	require.Equal(t, []byte{0x31, 1, 2, 9}, delegationKey(a, v, gaiaV6Height-1))
	require.Equal(t, []byte{0x31, 2, 1, 2, 1, 9}, delegationKey(a, v, gaiaV6Height))
	require.Equal(t, []byte{0x32, 2, 1, 2, 1, 9}, unbondingKey(a, v, gaiaV6Height))
	require.Equal(t, []byte{0x21, 1, 9}, validatorKey(v, gaiaV6Height))
	require.Equal(t, []byte{0x21, 9}, validatorKey(v, gaiaV6Height-1))
}
