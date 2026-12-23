package main

// Raw store reads with proofs. The Hub archives serve every height from one
// current binary, and that binary's REST and gRPC handlers misread state
// written by older SDK versions: before Gaia v6 the bank and staking keys had
// another layout (bank balances under "balances" with bare 20-byte
// addresses, staking keys with bare addresses), and until about block 20M
// the staking params read back empty, so REST delegations fail with "invalid
// denom". abci_query on a store key with prove=true reads the IAVL tree at
// the height itself, so this file reads the keys directly, in the layout the
// chain used at that height, and checks each answer's proof against the app
// hash in the next block's header, whose chain id and height are checked
// too (and, with a second archive, its block hash and app hash).

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cometbft/cometbft/crypto/merkle"
	cmtcrypto "github.com/cometbft/cometbft/proto/tendermint/crypto"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/store/rootmulti"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/cosmos/cosmos-sdk/types/kv"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/DefiantLabs/cosmos-indexer/taxapi"
)

const (
	hubChainID = "cosmoshub-4"
	// gaiaV6Height is the Gaia v6 upgrade block. Its BeginBlock ran the SDK
	// 0.43 store migrations, so the state after it and every later block has
	// length-prefixed addresses, a one-byte bank balances prefix and supply
	// by denom; the state after any earlier block has the SDK 0.42 layout.
	gaiaV6Height = 8_695_000
)

var (
	balancesPrefixV042 = []byte("balances")
	balancesPrefix     = []byte{0x02}
	supplyKeyV042      = []byte{0x00}
	validatorPrefix    = []byte{0x21}
	delegationPrefix   = []byte{0x31}
	unbondingPrefix    = []byte{0x32}
)

func newLayout(h int64) bool { return h >= gaiaV6Height }

func addrPart(b []byte, h int64) []byte {
	if newLayout(h) {
		return append([]byte{byte(len(b))}, b...)
	}
	return b
}

func joinKey(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func balanceKey(addr []byte, denom string, h int64) []byte {
	if newLayout(h) {
		return joinKey(balancesPrefix, addrPart(addr, h), []byte(denom))
	}
	return joinKey(balancesPrefixV042, addr, []byte(denom))
}

func validatorKey(val []byte, h int64) []byte {
	return joinKey(validatorPrefix, addrPart(val, h))
}

func delegationKey(del, val []byte, h int64) []byte {
	return joinKey(delegationPrefix, addrPart(del, h), addrPart(val, h))
}

func unbondingKey(del, val []byte, h int64) []byte {
	return joinKey(unbondingPrefix, addrPart(del, h), addrPart(val, h))
}

// pacer spaces requests at least gap apart; the archive REST and RPC hosts
// share one.
type pacer struct {
	mu   sync.Mutex
	gap  time.Duration
	next time.Time
}

// wait takes the next request slot, so callers on several goroutines
// together stay at one request per gap.
func (p *pacer) wait() {
	if p == nil {
		return
	}
	p.mu.Lock()
	now := time.Now()
	if p.next.Before(now) {
		p.next = now
	}
	slot := p.next
	p.next = p.next.Add(p.gap)
	p.mu.Unlock()
	time.Sleep(time.Until(slot))
}

type header struct {
	chainID   string
	height    int64
	appHash   []byte
	blockHash string
}

// rpcNode is an archive's Tendermint RPC. Its origin can hold a credential
// and its queries a wallet's key bytes, so no error names either.
type rpcNode struct {
	origin  string
	client  *http.Client
	pace    *pacer
	retries int
	// confirm, when set, is a second archive: every header must agree with
	// it, and a store read the first archive fails is asked of it once.
	confirm *rpcNode
	roots   map[int64][]byte
	prt     *merkle.ProofRuntime
	// workers is how many store reads run at once (paced together).
	workers int
	mu      sync.Mutex

	reads, proofs, absent, fallbacks, confirmed, listings int
}

func newRPCNode(origin string, client *http.Client, pace *pacer) *rpcNode {
	return &rpcNode{origin: strings.TrimRight(origin, "/"), client: client, pace: pace, retries: 3, roots: map[int64][]byte{}, prt: rootmulti.DefaultProofRuntime(), workers: 1}
}

// call GETs one RPC route and decodes its result, retrying a busy or failed
// gateway with backoff.
func (n *rpcNode) call(route string, q url.Values, out any) error {
	var last error
	for try := 0; try <= n.retries; try++ {
		if try > 0 {
			time.Sleep(time.Duration(1<<try) * time.Second)
		}
		n.pace.wait()
		resp, err := n.client.Get(n.origin + route + "?" + q.Encode())
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			last = fmt.Errorf("rpc %s: %v", route, redact(err.Error(), n.origin))
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		_ = resp.Body.Close()
		if err != nil {
			last = fmt.Errorf("rpc %s: read: %v", route, redact(err.Error(), n.origin))
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			last = fmt.Errorf("rpc %s: HTTP %d", route, resp.StatusCode)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("rpc %s: HTTP %d", route, resp.StatusCode)
		}
		var env struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			return fmt.Errorf("rpc %s: %v", route, err)
		}
		if env.Error != nil {
			return fmt.Errorf("rpc %s: error code %d", route, env.Error.Code)
		}
		return json.Unmarshal(env.Result, out)
	}
	return last
}

func redact(s, origin string) string {
	if origin != "" {
		s = strings.ReplaceAll(s, origin, "<archive>")
	}
	return s
}

func (n *rpcNode) header(h int64) (header, error) {
	var r struct {
		SignedHeader struct {
			Header struct {
				ChainID string `json:"chain_id"`
				Height  string `json:"height"`
				AppHash string `json:"app_hash"`
			} `json:"header"`
			Commit struct {
				Height  string `json:"height"`
				BlockID struct {
					Hash string `json:"hash"`
				} `json:"block_id"`
			} `json:"commit"`
		} `json:"signed_header"`
	}
	if err := n.call("/commit", url.Values{"height": {strconv.FormatInt(h, 10)}}, &r); err != nil {
		return header{}, err
	}
	hh := r.SignedHeader.Header
	height, err := strconv.ParseInt(hh.Height, 10, 64)
	if err != nil {
		return header{}, fmt.Errorf("header height %q", hh.Height)
	}
	app, err := hex.DecodeString(hh.AppHash)
	if err != nil || len(app) == 0 {
		return header{}, fmt.Errorf("header %d app hash unreadable", h)
	}
	return header{chainID: hh.ChainID, height: height, appHash: app, blockHash: strings.ToUpper(r.SignedHeader.Commit.BlockID.Hash)}, nil
}

// root is the app hash that commits the state after block h: the one in
// block h+1's header, on cosmoshub-4, the same on the confirming archive.
func (n *rpcNode) root(h int64) ([]byte, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if r, ok := n.roots[h]; ok {
		return r, nil
	}
	hd, err := n.header(h + 1)
	if err != nil {
		return nil, err
	}
	if hd.chainID != hubChainID {
		return nil, fmt.Errorf("header %d is on chain %q, not %s", h+1, hd.chainID, hubChainID)
	}
	if hd.height != h+1 {
		return nil, fmt.Errorf("asked for header %d, got %d", h+1, hd.height)
	}
	if n.confirm != nil {
		c, err := n.confirm.header(h + 1)
		if err != nil {
			return nil, fmt.Errorf("confirming archive: %w", err)
		}
		if c.chainID != hd.chainID || c.height != hd.height || c.blockHash == "" || c.blockHash != hd.blockHash || !bytes.Equal(c.appHash, hd.appHash) {
			return nil, fmt.Errorf("the two archives disagree on header %d", h+1)
		}
		n.confirmed++
	}
	n.roots[h] = hd.appHash
	return hd.appHash, nil
}

type abciResponse struct {
	Response struct {
		Code     uint32 `json:"code"`
		Key      []byte `json:"key"`
		Value    []byte `json:"value"`
		ProofOps *struct {
			Ops []struct {
				Type string `json:"type"`
				Key  []byte `json:"key"`
				Data []byte `json:"data"`
			} `json:"ops"`
		} `json:"proofOps"`
		Height string `json:"height"`
	} `json:"response"`
}

func (n *rpcNode) query(store string, key []byte, h int64) (abciResponse, error) {
	q := url.Values{
		"path":   {`"/store/` + store + `/key"`},
		"data":   {"0x" + hex.EncodeToString(key)},
		"height": {strconv.FormatInt(h, 10)},
		"prove":  {"true"},
	}
	var r abciResponse
	err := n.call("/abci_query", q, &r)
	return r, err
}

// validatorPrefix lists the operator addresses of every validator record in
// the staking store through a subspace query. The IAVL store answers a
// subspace query from its latest version, not h (measured: the same 658 keys
// at 7,000,000 and 20,000,000). It carries no proof; the records it names are
// read again by key with proofs at h.
func (n *rpcNode) validatorPrefix(h int64) ([]string, error) {
	prefix := []byte{0x21}
	q := url.Values{
		"path":   {`"/store/staking/subspace"`},
		"data":   {"0x" + hex.EncodeToString(prefix)},
		"height": {strconv.FormatInt(h, 10)},
	}
	var r abciResponse
	if err := n.call("/abci_query", q, &r); err != nil {
		return nil, err
	}
	if r.Response.Code != 0 {
		return nil, fmt.Errorf("subspace query at %d answered code %d", h, r.Response.Code)
	}
	if r.Response.Height != strconv.FormatInt(h, 10) {
		return nil, fmt.Errorf("subspace query for %d answered height %s", h, r.Response.Height)
	}
	var pairs kv.Pairs
	if err := pairs.Unmarshal(r.Response.Value); err != nil {
		return nil, fmt.Errorf("subspace listing at %d: %v", h, err)
	}
	var out []string
	for _, p := range pairs.Pairs {
		if !bytes.HasPrefix(p.Key, prefix) {
			return nil, fmt.Errorf("subspace listing at %d holds a key outside the validator prefix", h)
		}
		var v stakingtypes.Validator
		if err := v.Unmarshal(p.Value); err != nil {
			return nil, fmt.Errorf("validator record in the listing at %d: %v", h, err)
		}
		out = append(out, v.OperatorAddress)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the store lists no validators at %d", h)
	}
	return out, nil
}

// storeKey reads one key of a module store as of the state after block h
// and checks the answer: code 0, the height and key asked for, and a proof
// of the value (or of its absence) to the app hash of block h+1. It returns
// nil for an absent key.
func (n *rpcNode) storeKey(store string, key []byte, h int64) ([]byte, error) {
	root, err := n.root(h)
	if err != nil {
		return nil, err
	}
	n.count(func() {
		n.reads++
		if n.reads%100 == 0 {
			fmt.Fprintf(os.Stderr, "%s raw reads %d, proofs %d, retried on the second archive %d\n", time.Now().UTC().Format("15:04:05"), n.reads, n.proofs, n.fallbacks)
		}
	})
	r, err := n.query(store, key, h)
	if err != nil && n.confirm != nil {
		n.count(func() { n.fallbacks++ })
		r, err = n.confirm.query(store, key, h)
	}
	if err != nil {
		return nil, err
	}
	resp := r.Response
	if resp.Code != 0 {
		return nil, fmt.Errorf("%s store read at %d: code %d", store, h, resp.Code)
	}
	if resp.Height != strconv.FormatInt(h, 10) {
		return nil, fmt.Errorf("%s store read at %d answered for height %q", store, h, resp.Height)
	}
	if len(resp.Key) > 0 && !bytes.Equal(resp.Key, key) {
		return nil, fmt.Errorf("%s store read at %d answered for another key", store, h)
	}
	if resp.ProofOps == nil || len(resp.ProofOps.Ops) == 0 {
		return nil, fmt.Errorf("%s store read at %d came without a proof", store, h)
	}
	ops := &cmtcrypto.ProofOps{}
	for _, o := range resp.ProofOps.Ops {
		ops.Ops = append(ops.Ops, cmtcrypto.ProofOp{Type: o.Type, Key: o.Key, Data: o.Data})
	}
	kp := merkle.KeyPath{}.AppendKey([]byte(store), merkle.KeyEncodingURL).AppendKey(key, merkle.KeyEncodingURL).String()
	if len(resp.Value) == 0 {
		if err := n.prt.VerifyAbsence(ops, root, kp); err != nil {
			return nil, fmt.Errorf("%s store absence proof at %d does not verify", store, h)
		}
		n.count(func() { n.proofs++; n.absent++ })
		return nil, nil
	}
	if err := n.prt.VerifyValue(ops, root, kp, resp.Value); err != nil {
		return nil, fmt.Errorf("%s store proof at %d does not verify", store, h)
	}
	n.count(func() { n.proofs++ })
	return resp.Value, nil
}

func (n *rpcNode) count(f func()) {
	n.mu.Lock()
	f()
	n.mu.Unlock()
}

// storeKeys reads several keys of one store at h with up to n.workers
// reads at once; values come back in the order of keys.
func (n *rpcNode) storeKeys(store string, keys [][]byte, h int64) ([][]byte, error) {
	if _, err := n.root(h); err != nil {
		return nil, err
	}
	out := make([][]byte, len(keys))
	errs := make([]error, len(keys))
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < max(1, n.workers); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				out[i], errs[i] = n.storeKey(store, keys[i], h)
			}
		}()
	}
	for i := range keys {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// rawReader builds a wallet's holdings from proven store keys. Lists the
// proofs cannot give (which validators, which denoms) come from REST at the
// same height, or, before Gaia v6 where the REST lists read the wrong
// layout, from the proven total supply and the validator set.
type rawReader struct {
	rpc  *rpcNode
	rest *archive
	// allValidators reads every validator at the height, not only the
	// wallet's REST lists; it is always so before Gaia v6.
	allValidators bool
	// liquidDenoms, when set, are the only denoms read for the liquid
	// balance from Gaia v6 on, by key with proofs, instead of REST's list.
	// Any other denom the wallet holds is not seen.
	liquidDenoms []string
	// extraValidators are read at every height besides the lists (the
	// genesis export's validators, when one is given).
	extraValidators []string

	supply     map[int64][]string
	validators map[int64][]string
	records    map[string]stakingtypes.Validator
}

func newRawReader(rpc *rpcNode, rest *archive) *rawReader {
	return &rawReader{rpc: rpc, rest: rest, supply: map[int64][]string{}, validators: map[int64][]string{}, records: map[string]stakingtypes.Validator{}}
}

// supplyDenoms lists every denom in the proven total supply before Gaia v6,
// when supply was one record. Every balance is in a supplied denom.
func (r *rawReader) supplyDenoms(h int64) ([]string, error) {
	if d, ok := r.supply[h]; ok {
		return d, nil
	}
	v, err := r.rpc.storeKey("bank", supplyKeyV042, h)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, fmt.Errorf("no total supply record at %d", h)
	}
	var a codectypes.Any
	if err := a.Unmarshal(v); err != nil {
		return nil, fmt.Errorf("total supply at %d: %v", h, err)
	}
	if a.TypeUrl != "/cosmos.bank.v1beta1.Supply" {
		return nil, fmt.Errorf("total supply at %d is a %q", h, a.TypeUrl)
	}
	var s banktypes.Supply
	if err := s.Unmarshal(a.Value); err != nil {
		return nil, fmt.Errorf("total supply at %d: %v", h, err)
	}
	var out []string
	for _, c := range s.Total {
		out = append(out, c.Denom)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("total supply at %d is empty", h)
	}
	r.supply[h] = out
	return out, nil
}

// decodeBalance reads a bank balance value: a Coin through SDK 0.45, the
// bare amount from 0.46.
func decodeBalance(v []byte, denom string) (sdkmath.Int, error) {
	var c sdk.Coin
	if err := c.Unmarshal(v); err == nil && c.Denom == denom && !c.Amount.IsNil() {
		return c.Amount, nil
	}
	var n sdkmath.Int
	if err := n.Unmarshal(v); err != nil {
		return sdkmath.Int{}, fmt.Errorf("balance value unreadable")
	}
	return n, nil
}

func (r *rawReader) validatorSet(h int64) ([]string, error) {
	if v, ok := r.validators[h]; ok {
		return v, nil
	}
	var out []string
	if err := r.rest.get("/cosmos/staking/v1beta1/validators", h, "validators", func(m json.RawMessage) error {
		var v struct {
			OperatorAddress string `json:"operator_address"`
		}
		if err := json.Unmarshal(m, &v); err != nil {
			return err
		}
		out = append(out, v.OperatorAddress)
		return nil
	}); err != nil {
		// The REST list is only a list of names: each validator's record
		// is read again by key with a proof. When REST is down the store's
		// listing of the validator prefix stands in, but the archive
		// answers that listing from its latest state whatever height is
		// asked, so a validator removed since h is missing from it. Run
		// with -extra-validators-file naming every validator ever created
		// to cover those.
		listed, lerr := r.rpc.validatorPrefix(h)
		if lerr != nil {
			return nil, fmt.Errorf("validator list: REST: %v; store listing: %v", err, lerr)
		}
		out = listed
		r.rpc.count(func() { r.rpc.listings++ })
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the validator list at %d is empty", h)
	}
	r.validators[h] = out
	return out, nil
}

func (r *rawReader) validator(op string, opBytes []byte, h int64) (stakingtypes.Validator, error) {
	k := fmt.Sprintf("%s@%d", op, h)
	if v, ok := r.records[k]; ok {
		return v, nil
	}
	bz, err := r.rpc.storeKey("staking", validatorKey(opBytes, h), h)
	if err != nil {
		return stakingtypes.Validator{}, err
	}
	if bz == nil {
		return stakingtypes.Validator{}, fmt.Errorf("a delegation names a validator with no record at %d", h)
	}
	var v stakingtypes.Validator
	if err := v.Unmarshal(bz); err != nil {
		return v, fmt.Errorf("validator record at %d: %v", h, err)
	}
	if v.OperatorAddress != op {
		return v, fmt.Errorf("validator record at %d is for another operator", h)
	}
	if v.DelegatorShares.IsNil() || v.DelegatorShares.IsZero() || v.Tokens.IsNil() {
		return v, fmt.Errorf("validator record at %d has no shares", h)
	}
	r.records[k] = v
	return v, nil
}

// delegationTokens is what the chain reports for a delegation: its shares at
// the validator's tokens per share, Dec arithmetic, then truncated.
func delegationTokens(v stakingtypes.Validator, shares sdk.Dec) sdkmath.Int {
	return v.TokensFromShares(shares).TruncateInt()
}

func addrBytes(a string) ([]byte, error) {
	_, bz, err := bech32.DecodeAndConvert(a)
	if err != nil {
		return nil, fmt.Errorf("address unreadable")
	}
	return bz, nil
}

func addInt(m map[string]string, k string, v sdkmath.Int) {
	if v.IsZero() {
		return
	}
	if prev, ok := sdkmath.NewIntFromString(m[k]); ok {
		v = v.Add(prev)
	}
	m[k] = v.String()
}

// holdings reads addr's liquid coins, delegations and unbonding after block
// h from proven keys. sources says where each section's list came from.
func (r *rawReader) holdings(addr string, h int64) (taxapi.HeightHoldings, map[string]string, error) {
	out := taxapi.HeightHoldings{Address: addr, Height: h, Liquid: map[string]string{}, Delegations: map[string]string{}, Unbonding: map[string]string{}}
	src := map[string]string{}
	del, err := addrBytes(addr)
	if err != nil {
		return out, nil, err
	}
	if !newLayout(h) && len(del) != 20 {
		return out, nil, fmt.Errorf("a %d-byte address has no key in the SDK 0.42 layout", len(del))
	}

	// Liquid.
	if newLayout(h) && len(r.liquidDenoms) > 0 {
		for _, denom := range r.liquidDenoms {
			v, err := r.rpc.storeKey("bank", balanceKey(del, denom, h), h)
			if err != nil {
				return out, nil, err
			}
			if v == nil {
				continue
			}
			n, err := decodeBalance(v, denom)
			if err != nil {
				return out, nil, err
			}
			addInt(out.Liquid, denom, n)
		}
		src["liquid"] = "bank store keys with proofs for " + strings.Join(r.liquidDenoms, ",") + " only"
	} else if newLayout(h) {
		listed := map[string]sdkmath.Int{}
		if err := r.rest.get("/cosmos/bank/v1beta1/balances/"+addr, h, "balances", func(m json.RawMessage) error {
			var c coin
			if err := json.Unmarshal(m, &c); err != nil {
				return err
			}
			n, ok := sdkmath.NewIntFromString(c.Amount)
			if !ok {
				return fmt.Errorf("REST balance amount unreadable")
			}
			listed[c.Denom] = n
			return nil
		}); err != nil {
			return out, nil, err
		}
		for _, denom := range sortedKeys(listed) {
			v, err := r.rpc.storeKey("bank", balanceKey(del, denom, h), h)
			if err != nil {
				return out, nil, err
			}
			if v == nil {
				return out, nil, fmt.Errorf("REST lists a balance at %d the bank store does not hold", h)
			}
			n, err := decodeBalance(v, denom)
			if err != nil {
				return out, nil, err
			}
			if !n.Equal(listed[denom]) {
				return out, nil, fmt.Errorf("REST and the bank store disagree on a balance at %d", h)
			}
			addInt(out.Liquid, denom, n)
		}
		src["liquid"] = "REST balance list at the height, each amount proven by its bank store key"
	} else {
		denoms, err := r.supplyDenoms(h)
		if err != nil {
			return out, nil, err
		}
		keys := make([][]byte, len(denoms))
		for i, denom := range denoms {
			keys[i] = balanceKey(del, denom, h)
		}
		vals, err := r.rpc.storeKeys("bank", keys, h)
		if err != nil {
			return out, nil, err
		}
		for i, denom := range denoms {
			v := vals[i]
			if v == nil {
				continue
			}
			n, err := decodeBalance(v, denom)
			if err != nil {
				return out, nil, err
			}
			addInt(out.Liquid, denom, n)
		}
		src["liquid"] = fmt.Sprintf("bank store keys (SDK 0.42 layout) with proofs for each of the %d denoms in the proven total supply", len(denoms))
	}

	// Which validators to read.
	set := map[string]bool{}
	if !newLayout(h) || r.allValidators {
		for _, v := range r.extraValidators {
			set[v] = true
		}
	}
	restUnbonding := map[string]sdkmath.Int{}
	listed, unbondingListed := map[string]bool{}, false
	if !r.allValidators && newLayout(h) {
		var lerr error
		if lerr = r.rest.get("/cosmos/staking/v1beta1/delegators/"+addr+"/validators", h, "validators", func(m json.RawMessage) error {
			var v struct {
				OperatorAddress string `json:"operator_address"`
			}
			if err := json.Unmarshal(m, &v); err != nil {
				return err
			}
			listed[v.OperatorAddress] = true
			return nil
		}); lerr == nil {
			lerr = r.rest.get("/cosmos/staking/v1beta1/delegators/"+addr+"/unbonding_delegations", h, "unbonding_responses", func(m json.RawMessage) error {
				var u struct {
					ValidatorAddress string `json:"validator_address"`
					Entries          []struct {
						Balance string `json:"balance"`
					} `json:"entries"`
				}
				if err := json.Unmarshal(m, &u); err != nil {
					return err
				}
				sum := sdkmath.ZeroInt()
				for _, e := range u.Entries {
					b, ok := sdkmath.NewIntFromString(e.Balance)
					if !ok {
						return fmt.Errorf("REST unbonding balance unreadable")
					}
					sum = sum.Add(b)
				}
				restUnbonding[u.ValidatorAddress] = sum
				listed[u.ValidatorAddress] = true
				return nil
			})
			unbondingListed = lerr == nil
		}
		if lerr == nil {
			for v := range listed {
				set[v] = true
			}
			src["delegations"] = "staking store keys with proofs for the validators in the REST delegator lists at the height"
			src["unbonding"] = "staking store keys with proofs for the validators in the REST delegator lists at the height, amounts checked against the REST unbonding list"
		} else {
			restUnbonding, unbondingListed = map[string]sdkmath.Int{}, false
		}
	}
	if src["delegations"] == "" {
		vals, err := r.validatorSet(h)
		if err != nil {
			return out, nil, err
		}
		for _, v := range vals {
			set[v] = true
		}
		src["delegations"] = fmt.Sprintf("staking store keys with proofs for each of the %d validators listed at the height", len(vals))
		if len(r.extraValidators) > 0 {
			src["delegations"] += fmt.Sprintf(" and %d validators from genesis and -extra-validators-file", len(r.extraValidators))
		}
		src["unbonding"] = src["delegations"]
	}

	ops := sortedKeys(set)
	keys := make([][]byte, 0, 2*len(ops))
	vals := make([][]byte, len(ops))
	for i, op := range ops {
		val, err := addrBytes(op)
		if err != nil {
			return out, nil, err
		}
		vals[i] = val
		keys = append(keys, delegationKey(del, val, h), unbondingKey(del, val, h))
	}
	read, err := r.rpc.storeKeys("staking", keys, h)
	if err != nil {
		return out, nil, err
	}
	for i, op := range ops {
		val := vals[i]
		bz := read[2*i]
		if bz != nil {
			var d stakingtypes.Delegation
			if err := d.Unmarshal(bz); err != nil {
				return out, nil, fmt.Errorf("delegation record at %d: %v", h, err)
			}
			if d.DelegatorAddress != addr || d.ValidatorAddress != op || d.Shares.IsNil() {
				return out, nil, fmt.Errorf("delegation record at %d names another wallet or validator", h)
			}
			v, err := r.validator(op, val, h)
			if err != nil {
				return out, nil, err
			}
			addInt(out.Delegations, op, delegationTokens(v, d.Shares))
		}
		bz = read[2*i+1]
		sum := sdkmath.ZeroInt()
		if bz != nil {
			var u stakingtypes.UnbondingDelegation
			if err := u.Unmarshal(bz); err != nil {
				return out, nil, fmt.Errorf("unbonding record at %d: %v", h, err)
			}
			if u.DelegatorAddress != addr || u.ValidatorAddress != op {
				return out, nil, fmt.Errorf("unbonding record at %d names another wallet or validator", h)
			}
			for _, e := range u.Entries {
				sum = sum.Add(e.Balance)
			}
			addInt(out.Unbonding, op, sum)
		}
		if want := restUnbonding[op]; unbondingListed && !want.IsNil() && !want.Equal(sum) || unbondingListed && want.IsNil() && !sum.IsZero() {
			return out, nil, fmt.Errorf("REST and the staking store disagree on an unbonding at %d", h)
		}
	}
	return out, src, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
