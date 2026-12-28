package slashsdk

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	keeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	types "github.com/cosmos/cosmos-sdk/x/distribution/types"
)

func TestActualSDKInvalidRequestRefusals(t *testing.T) {
	ctx, k, _, val := fixture()
	for _, req := range []*types.QueryValidatorSlashesRequest{
		nil,
		{},
		{ValidatorAddress: val.String(), StartingHeight: 2, EndingHeight: 1},
		{ValidatorAddress: "invalid", StartingHeight: 0, EndingHeight: 1},
	} {
		res, err := (keeper.Querier{Keeper: k}).ValidatorSlashes(sdk.WrapSDKContext(ctx), req)
		if err == nil || res != nil {
			t.Fatal("invalid synthetic request accepted")
		}
	}
}
