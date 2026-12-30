package taxapi

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
)

// This reads the real protobuf query boundary through a loopback archive.
// All shares have left the destination delegation but remain unbonding;
// the old scan silently reported exact with no redelegation loss.
func TestSlashDestinationUnbondingReadRefusesFalseExact(t *testing.T) {
	const src, dst = "source", "destination"
	destinationReads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		path := strings.Trim(q.Get("path"), `"`)
		require.Equal(t, "999", q.Get(rpcHeightParam))
		data, err := hex.DecodeString(strings.TrimPrefix(q.Get("data"), "0x"))
		require.NoError(t, err)
		var msg proto.Message
		switch path {
		case "/cosmos.slashing.v1beta1.Query/Params":
			msg = &slashingtypes.QueryParamsResponse{Params: slashingtypes.Params{SlashFractionDowntime: sdk.MustNewDecFromStr("0.0001"), SlashFractionDoubleSign: sdk.MustNewDecFromStr("0.05")}}
		case "/cosmos.staking.v1beta1.Query/Validator":
			var req stakingtypes.QueryValidatorRequest
			require.NoError(t, proto.Unmarshal(data, &req))
			msg = &stakingtypes.QueryValidatorResponse{Validator: stakingtypes.Validator{OperatorAddress: req.ValidatorAddr, Tokens: sdk.NewInt(1_000_000_000_000), DelegatorShares: sdk.NewDec(1_000_000_000_000)}}
		case "/cosmos.staking.v1beta1.Query/ValidatorDelegations":
			msg = &stakingtypes.QueryValidatorDelegationsResponse{DelegationResponses: stakingtypes.DelegationResponses{{Delegation: stakingtypes.Delegation{DelegatorAddress: "rest", ValidatorAddress: src, Shares: sdk.NewDec(1_000_000_000_000)}}}}
		case "/cosmos.staking.v1beta1.Query/ValidatorUnbondingDelegations":
			var req stakingtypes.QueryValidatorUnbondingDelegationsRequest
			require.NoError(t, proto.Unmarshal(data, &req))
			resp := &stakingtypes.QueryValidatorUnbondingDelegationsResponse{}
			if req.ValidatorAddr == dst {
				destinationReads++
				resp.UnbondingResponses = []stakingtypes.UnbondingDelegation{{DelegatorAddress: "r", ValidatorAddress: dst,
					Entries: []stakingtypes.UnbondingDelegationEntry{{CreationHeight: 999, CompletionTime: slashTestBlock.Add(time.Hour), InitialBalance: sdk.NewInt(20_000_000), Balance: sdk.NewInt(20_000_000)}}}}
			}
			msg = resp
		case "/cosmos.staking.v1beta1.Query/Redelegations":
			msg = &stakingtypes.QueryRedelegationsResponse{RedelegationResponses: []stakingtypes.RedelegationResponse{{
				Redelegation: stakingtypes.Redelegation{DelegatorAddress: "r", ValidatorSrcAddress: src, ValidatorDstAddress: dst},
				Entries:      []stakingtypes.RedelegationEntryResponse{{RedelegationEntry: stakingtypes.RedelegationEntry{CreationHeight: 999, CompletionTime: slashTestBlock.Add(time.Hour), InitialBalance: sdk.NewInt(20_000_000), SharesDst: sdk.NewDec(20_000_000)}}},
			}}}
		case "/cosmos.staking.v1beta1.Query/Delegation":
			msg = &stakingtypes.QueryDelegationResponse{DelegationResponse: &stakingtypes.DelegationResponse{Delegation: stakingtypes.Delegation{Shares: sdk.ZeroDec()}, Balance: sdk.NewCoin(apiUatom, sdk.ZeroInt())}}
		default:
			t.Errorf("unexpected local RPC query: %s", path)
			http.Error(w, "unexpected", 500)
			return
		}
		bz, err := proto.Marshal(msg)
		require.NoError(t, err)
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"response": map[string]any{"code": 0, "height": "999", "value": base64.StdEncoding.EncodeToString(bz)}}})
	}))
	defer srv.Close()
	t.Setenv("SLASH_SCAN_ARCHIVE_RPS", "10")
	node, err := NewSlashScanNode("", "", srv.URL)
	require.NoError(t, err)
	sl := indexedSlash{Height: 1000, Time: slashTestBlock, Reason: "missing_signature", Power: "1000000", Burned: strconv.Itoa(100_000_000-2000) + "uatom", hasBurned: true}
	scan, losses, err := (&Server{}).scanSlash(apiMainnet, node, sl, src, 0, nil)
	require.NoError(t, err)
	require.Equal(t, slashIncomplete, scan.Status, "destination unbonding cannot be silently skipped")
	require.Contains(t, scan.Detail, "destination unbonding")
	require.Positive(t, destinationReads)
	for _, loss := range losses {
		require.Equal(t, slashIncomplete, loss.Status)
		require.Equal(t, "0", loss.Bonded)
		require.Equal(t, "0", loss.Unbonding)
		require.Equal(t, "0", loss.Redelegation)
	}
}
