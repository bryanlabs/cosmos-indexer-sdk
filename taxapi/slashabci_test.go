package taxapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/cosmos/cosmos-sdk/types/query"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
)

// An archive that serves only RPC answers the slash scan over abci_query,
// paged listings included, and the scan settles the slash exactly as it
// does from a REST API.
func TestSlashScanOverABCI(t *testing.T) {
	op, err := bech32.ConvertAndEncode("cosmosvaloper", make([]byte, 20))
	require.NoError(t, err)
	pk := &ed25519.PubKey{Key: make([]byte, 32)}
	pk.Key[0] = 7
	anyPK, err := codectypes.NewAnyWithValue(pk)
	require.NoError(t, err)
	sum := sha256.Sum256(pk.Key)
	cons, err := bech32.ConvertAndEncode("cosmosvalcons", sum[:20])
	require.NoError(t, err)

	const before = int64(999)
	completion := slashTestBlock.Add(21 * 24 * time.Hour)
	validator := stakingtypes.Validator{OperatorAddress: op, ConsensusPubkey: anyPK, Tokens: sdk.NewInt(1_000_000_000_000), DelegatorShares: sdk.MustNewDecFromStr("1000000000000")}
	staleIndex := false
	answer := func(path string, data []byte) (proto.Message, bool) {
		switch path {
		case "/cosmos.staking.v1beta1.Query/Validators":
			return &stakingtypes.QueryValidatorsResponse{Validators: []stakingtypes.Validator{validator}}, true
		case "/cosmos.slashing.v1beta1.Query/Params":
			return &slashingtypes.QueryParamsResponse{Params: slashingtypes.Params{SlashFractionDowntime: sdk.MustNewDecFromStr("0.0001"), SlashFractionDoubleSign: sdk.MustNewDecFromStr("0.05")}}, true
		case "/cosmos.staking.v1beta1.Query/Validator":
			return &stakingtypes.QueryValidatorResponse{Validator: validator}, true
		case "/cosmos.staking.v1beta1.Query/ValidatorDelegations":
			var req stakingtypes.QueryValidatorDelegationsRequest
			require.NoError(t, proto.Unmarshal(data, &req))
			if staleIndex {
				// What a current node answers at a height whose state
				// predates the delegations-by-validator index.
				return &stakingtypes.QueryValidatorDelegationsResponse{}, true
			}
			// Two pages, to follow next_key.
			if req.Pagination == nil || len(req.Pagination.Key) == 0 {
				return &stakingtypes.QueryValidatorDelegationsResponse{
					DelegationResponses: stakingtypes.DelegationResponses{{Delegation: stakingtypes.Delegation{DelegatorAddress: "a", ValidatorAddress: op, Shares: sdk.MustNewDecFromStr("123456789")}}},
					Pagination:          &query.PageResponse{NextKey: []byte("next")},
				}, true
			}
			return &stakingtypes.QueryValidatorDelegationsResponse{
				DelegationResponses: stakingtypes.DelegationResponses{{Delegation: stakingtypes.Delegation{DelegatorAddress: "rest", ValidatorAddress: op, Shares: sdk.MustNewDecFromStr("999876543211")}}},
			}, true
		case "/cosmos.staking.v1beta1.Query/ValidatorUnbondingDelegations":
			return &stakingtypes.QueryValidatorUnbondingDelegationsResponse{UnbondingResponses: []stakingtypes.UnbondingDelegation{{
				DelegatorAddress: "u", ValidatorAddress: op,
				Entries: []stakingtypes.UnbondingDelegationEntry{{CreationHeight: 999, CompletionTime: completion, InitialBalance: sdk.NewInt(50_000_000), Balance: sdk.NewInt(50_000_000)}},
			}}}, true
		case "/cosmos.staking.v1beta1.Query/Redelegations":
			return &stakingtypes.QueryRedelegationsResponse{}, true
		}
		return nil, false
	}
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/abci_query", r.URL.Path)
		q := r.URL.Query()
		path := strings.Trim(q.Get("path"), `"`)
		paths = append(paths, path)
		require.Equal(t, strconv.FormatInt(before, 10), q.Get(rpcHeightParam))
		data, err := hex.DecodeString(strings.TrimPrefix(q.Get("data"), "0x"))
		require.NoError(t, err)
		msg, ok := answer(path, data)
		if !ok {
			t.Errorf("unexpected query %s", path)
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		bz, err := proto.Marshal(msg)
		require.NoError(t, err)
		var body struct {
			Result struct {
				Response struct {
					Code   uint32 `json:"code"`
					Value  string `json:"value"`
					Height string `json:"height"`
				} `json:"response"`
			} `json:"result"`
		}
		body.Result.Response.Value = base64.StdEncoding.EncodeToString(bz)
		body.Result.Response.Height = strconv.FormatInt(before, 10)
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()

	t.Setenv("SLASH_SCAN_ARCHIVE_RPS", "10")
	node, err := NewSlashScanNode("", "", srv.URL)
	require.NoError(t, err)
	require.True(t, node.rpcOnly())

	set, err := node.consensusOperators(before)
	require.NoError(t, err)
	require.Equal(t, map[string]string{cons: op}, set)

	sl := indexedSlash{Height: 1000, Time: slashTestBlock, ConsAddr: cons, Reason: "missing_signature", Power: "1000000", Burned: strconv.Itoa(100_000_000-5_000) + "uatom", hasBurned: true}
	c, why, err := (&Server{}).readSlashCase(node, sl, op)
	require.NoError(t, err)
	require.Empty(t, why)
	require.Len(t, c.Delegations, 2, "both pages of delegations")
	require.Len(t, c.Unbonding, 1)
	out := c.compute()
	require.Equal(t, slashExact, out.Status, out.Reason)
	require.Equal(t, "5000", slashLossFor(t, out, "u").Unbonding.String())
	require.Equal(t, "12346", slashLossFor(t, out, "a").Bonded.String())
	total := new(big.Int)
	for _, l := range out.Losses {
		total.Add(total, l.Bonded).Add(total, l.Unbonding).Add(total, l.Redelegation)
	}
	require.True(t, total.Sign() > 0)
	for _, p := range paths {
		require.True(t, strings.HasPrefix(p, "/cosmos."), p)
	}

	// A listing that does not add up to the validator's shares leaves the
	// slash unsettled rather than settled with no losses.
	staleIndex = true
	_, why, err = (&Server{}).readSlashCase(node, sl, op)
	require.NoError(t, err)
	require.Contains(t, why, "do not add up to the validator's delegator shares")
}

func TestSlashArchiveGap(t *testing.T) {
	g, err := slashArchiveGap("")
	require.NoError(t, err)
	require.Equal(t, 400*time.Millisecond, g)
	g, err = slashArchiveGap("4")
	require.NoError(t, err)
	require.Equal(t, 250*time.Millisecond, g)
	for _, bad := range []string{"0", "-1", "11", "fast"} {
		_, err := slashArchiveGap(bad)
		require.Error(t, err, bad)
	}
}

// An archive that turns a read away, as it does when its shared allowance is
// in use, is asked again, and an answer that it does not hold the height is
// not. A read that keeps failing ends the scan once the patience is spent.
func TestSlashArchiveReadWaitsOutARefusal(t *testing.T) {
	var waits []time.Duration
	p := &abciPacer{patience: 20 * time.Second, pause: func(d time.Duration) { waits = append(waits, d) }}
	busy := &servicehttp.StatusError{Code: http.StatusTooManyRequests}
	calls := 0
	require.NoError(t, p.read(func() error {
		if calls++; calls < 3 {
			return busy
		}
		return nil
	}))
	require.Equal(t, 3, calls)
	require.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, waits)

	calls = 0
	require.ErrorIs(t, p.read(func() error { calls++; return busy }), busy)
	require.Equal(t, 5, calls)

	calls = 0
	require.ErrorIs(t, p.read(func() error { calls++; return errStateNotHeld }), errStateNotHeld)
	require.Equal(t, 1, calls)
}
