// Package slashsdk exercises the real cached SDK keeper, not a mock endpoint.
package slashsdk

import (
	"bytes"
	"flag"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	keeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	types "github.com/cosmos/cosmos-sdk/x/distribution/types"
)

var candidate = flag.Bool("sdk-height-candidate", false, "expect the source-overlay candidate height filter")

type accountKeeper struct{ types.AccountKeeper }

func (accountKeeper) GetModuleAddress(string) sdk.AccAddress {
	return sdk.AccAddress(bytes.Repeat([]byte{7}, 20))
}

func fixture() (sdk.Context, keeper.Keeper, storetypes.StoreKey, sdk.ValAddress) {
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("transient"))
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	k := keeper.NewKeeper(cdc, key, accountKeeper{}, nil, nil, "fees", "authority")
	val := sdk.ValAddress(bytes.Repeat([]byte{9}, 20))
	return ctx, k, key, val
}

func TestActualSDKHeightVersusPeriod(t *testing.T) {
	ctx, k, _, val := fixture()
	const h = uint64(19649101)
	// All synthetic, with period/height deliberately independent. Two events
	// at one height also exercise loss of records in old bisection logic.
	for _, pair := range [][2]uint64{{h - 1, 41}, {h, 42}, {h, 43}, {h + 1, h}, {h + 2, 45}} {
		k.SetValidatorSlashEvent(ctx, val, pair[0], pair[1], types.NewValidatorSlashEvent(pair[1], sdk.MustNewDecFromStr("0.0001")))
	}
	for _, tc := range []struct {
		lo, hi        uint64
		legacy, fixed []uint64
	}{
		{h, h, []uint64{h}, []uint64{42, 43}},
		{42, 43, []uint64{42, 43}, nil},
		{h - 1, h + 1, []uint64{h}, []uint64{41, 42, 43, h}},
		{h + 2, h + 2, nil, []uint64{45}},
		{0, 0, nil, nil},
	} {
		want := tc.legacy
		if *candidate {
			want = tc.fixed
		}
		var got []uint64
		var pageKey []byte
		for pages := 0; ; pages++ {
			if pages >= 8 {
				t.Fatal("pagination did not terminate")
			}
			res, err := (keeper.Querier{Keeper: k}).ValidatorSlashes(sdk.WrapSDKContext(ctx), &types.QueryValidatorSlashesRequest{
				ValidatorAddress: val.String(), StartingHeight: tc.lo, EndingHeight: tc.hi,
				Pagination: &query.PageRequest{Key: pageKey, Limit: 1},
			})
			if err != nil {
				t.Fatal("synthetic SDK query failed")
			}
			for _, ev := range res.Slashes {
				got = append(got, ev.ValidatorPeriod)
			}
			if res.Pagination == nil || len(res.Pagination.NextKey) == 0 {
				break
			}
			pageKey = res.Pagination.NextKey
		}
		if len(got) != len(want) {
			t.Fatal("unexpected aggregate record count")
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatal("wrong synthetic record selected")
			}
		}
	}
}

func TestActualSDKExactHeightFalseNegative(t *testing.T) {
	ctx, k, _, val := fixture()
	const h = uint64(19649101)
	k.SetValidatorSlashEvent(ctx, val, h, 42, types.NewValidatorSlashEvent(42, sdk.MustNewDecFromStr("0.0001")))
	// This exact store lookup succeeds while the unpatched height query is empty.
	if _, found := k.GetValidatorSlashEvent(ctx, val, h, 42); !found {
		t.Fatal("synthetic record missing")
	}
	res, err := (keeper.Querier{Keeper: k}).ValidatorSlashes(sdk.WrapSDKContext(ctx), &types.QueryValidatorSlashesRequest{
		ValidatorAddress: val.String(), StartingHeight: h, EndingHeight: h,
	})
	want := 0
	if *candidate {
		want = 1
	}
	if err != nil || len(res.Slashes) != want {
		t.Fatal("exact height contract mismatch")
	}
}

func TestCandidateRejectsMalformedOrInconsistentKey(t *testing.T) {
	if !*candidate {
		t.Skip("candidate-only storage integrity refusal")
	}
	for _, corrupt := range []bool{false, true} {
		ctx, k, key, val := fixture()
		period := uint64(42)
		if corrupt {
			period = 43
		}
		k.SetValidatorSlashEvent(ctx, val, 100, 42, types.NewValidatorSlashEvent(period, sdk.MustNewDecFromStr("0.0001")))
		if !corrupt {
			fullKey := types.GetValidatorSlashEventKey(val, 100, 42)
			bz := ctx.KVStore(key).Get(fullKey)
			ctx.KVStore(key).Delete(fullKey)
			ctx.KVStore(key).Set(fullKey[:len(fullKey)-1], bz)
		}
		_, err := (keeper.Querier{Keeper: k}).ValidatorSlashes(sdk.WrapSDKContext(ctx), &types.QueryValidatorSlashesRequest{
			ValidatorAddress: val.String(), StartingHeight: 0, EndingHeight: 200,
		})
		if err == nil {
			t.Fatal("candidate accepted corrupt synthetic storage")
		}
	}
}
