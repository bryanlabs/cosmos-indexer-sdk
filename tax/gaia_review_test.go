package tax

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
)

type reviewRow struct {
	Category  string `json:"category"`
	From      string `json:"from"`
	To        string `json:"to"`
	Amount    string `json:"amount"`
	Denom     string `json:"denom"`
	Trigger   string `json:"trigger"`
	Asset     string `json:"asset"`
	Validator string `json:"validator"`
	Detail    string `json:"detail"`
}

type reviewFixture struct {
	MessageType  string                  `json:"message_type"`
	Height       int64                   `json:"height"`
	Code         int                     `json:"code"`
	MessageBytes []byte                  `json:"message_bytes"`
	Events       []txlog.LogMessageEvent `json:"events"`
	Rows         []reviewRow             `json:"rows"`
	Want         []reviewRow             `json:"want,omitempty"`
	Modules      []string                `json:"modules"`
}

type accountCoin struct{ account, denom string }

func addAccountCoin(t *testing.T, net map[accountCoin]sdkmath.Int, account, amount, denom string, sign int64) {
	t.Helper()
	n, ok := sdkmath.NewIntFromString(amount)
	require.True(t, ok, "amount %q", amount)
	k := accountCoin{account, denom}
	if _, ok := net[k]; !ok {
		net[k] = sdkmath.ZeroInt()
	}
	net[k] = net[k].Add(n.MulRaw(sign))
}

func dropSettled(net map[accountCoin]sdkmath.Int, modules []string) map[accountCoin]string {
	skip := map[string]bool{}
	for _, m := range modules {
		skip[m] = true
	}
	out := map[accountCoin]string{}
	for k, v := range net {
		if !v.IsZero() && !skip[k.account] {
			out[k] = v.String()
		}
	}
	return out
}

// bankMovement is what the bank module says each account gained and lost.
func bankMovement(t *testing.T, fx reviewFixture) map[accountCoin]string {
	t.Helper()
	net := map[accountCoin]sdkmath.Int{}
	for _, ev := range fx.Events {
		who, sign := attributeReceiver, int64(1)
		switch ev.Type {
		case eventCoinSpent:
			who, sign = attributeSpender, -1
		case eventCoinReceived:
		default:
			continue
		}
		for _, r := range attrRecords(ev, who, attributeAmount) {
			coins, err := sdk.ParseCoinsNormalized(r[attributeAmount])
			require.NoError(t, err)
			for _, c := range coins {
				addAccountCoin(t, net, r[who], c.Amount.String(), c.Denom, sign)
			}
		}
	}
	return dropSettled(net, fx.Modules)
}

// storedDenom is the denom a wallet holds for a row's denom. The rows of a
// routed send keep the voucher's full path, as the chain's event names it.
func storedDenom(denom string) string {
	if strings.HasPrefix(denom, "transfer/") {
		return ibcLocalCandidates(denom)[1]
	}
	return denom
}

// rowMovement is what the tax rows say each account gained and lost. Staking
// records without a bank movement of their own are left out. A refund a
// callback passed on is one row to the final account, so the contract in
// between gained and lost nothing.
func rowMovement(t *testing.T, fx reviewFixture, rows []TaxableEvent) map[accountCoin]string {
	t.Helper()
	net := map[accountCoin]sdkmath.Int{}
	for _, r := range rows {
		switch Category(r.Category) {
		case CategoryUndelegate, CategoryRedelegate, CategoryCancelUnbonding, CategoryShareRecord:
			continue
		case CategoryTokenizeShares:
			addAccountCoin(t, net, r.ToAddr, r.Amount, r.Denom, 1)
			continue
		case CategoryRedeemShares:
			addAccountCoin(t, net, r.FromAddr, r.Amount, r.Denom, -1)
			continue
		}
		if strings.HasPrefix(r.FromAddr, "cosmos1") && !strings.Contains(r.Detail, detailRefundPassedThrough) {
			addAccountCoin(t, net, r.FromAddr, r.Amount, storedDenom(r.Denom), -1)
		}
		if strings.HasPrefix(r.ToAddr, "cosmos1") {
			addAccountCoin(t, net, r.ToAddr, r.Amount, storedDenom(r.Denom), 1)
		}
	}
	return dropSettled(net, fx.Modules)
}

// parseReviewFixture classifies one stored message with the current parser.
func parseReviewFixture(t *testing.T, path string) (reviewFixture, []reviewRow, []TaxableEvent) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var fx reviewFixture
	require.NoError(t, json.Unmarshal(data, &fx))
	require.Zero(t, fx.Code)
	msg, err := unpackAuthzInner(&codectypes.Any{TypeUrl: fx.MessageType, Value: fx.MessageBytes})
	require.NoError(t, err)
	out, err := (&Parser{ID: legacyParserID}).ParseMessage(msg, &txlog.LogMessage{Events: fx.Events}, cfgForTests())
	require.NoError(t, err)
	rows, _ := (*out).([]TaxableEvent)
	got := make([]reviewRow, 0, len(rows))
	for _, r := range rows {
		got = append(got, reviewRow{r.Category, r.FromAddr, r.ToAddr, r.Amount, r.Denom, r.RewardTrigger, r.Asset, r.ValidatorAddress, r.Detail})
	}
	return fx, got, rows
}

func reviewFixtures(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", dir, "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	return paths
}

// Real cosmoshub-4 messages from the Gaia v21, v22, v23 and v24 height ranges,
// at least one per change those releases made to a coin-moving message or its
// events. Each must decode, give exactly the rows production holds, and
// account for every coin the bank module moved for a wallet.
func TestGaiaReviewMainnetMessages(t *testing.T) {
	for _, path := range reviewFixtures(t, "gaia-review") {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json"), func(t *testing.T) {
			fx, got, rows := parseReviewFixture(t, path)
			require.Equal(t, fx.Rows, got)
			require.Equal(t, bankMovement(t, fx), rowMovement(t, fx, rows))
		})
	}
}

// Messages whose stored rows do not follow the coins, found by the same
// review. rows is what production held on 2026-12-31 and want is what it should
// hold, which has to account for every coin the bank module moved:
//   - a tokenization that names another account as record owner: the chain
//     mints the shares to the delegator, the row sent them to the owner;
//   - a redemption by a wallet with its own withdraw address: the chain pays
//     the wallet's delegation reward there, and no row moved it;
//   - a received packet whose callback has the Skip router forward the coins
//     (possible since Gaia v23): the router pays a relay fee to a wallet, and
//     no row credits it. Those fixtures list the router and its transfer
//     adapter under modules, because the coins pass between the two contracts
//     and the rows leave that hop out.
//
// The parser has to give one or the other, never a third result. A fixture
// whose want it gives is closed and can move to gaia-review.
func TestGaiaReviewKnownGaps(t *testing.T) {
	for _, path := range reviewFixtures(t, "gaia-review-gaps") {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json"), func(t *testing.T) {
			fx, got, rows := parseReviewFixture(t, path)
			require.NotEmpty(t, fx.Want)
			want := make([]TaxableEvent, 0, len(fx.Want))
			for _, r := range fx.Want {
				want = append(want, TaxableEvent{Category: r.Category, FromAddr: r.From, ToAddr: r.To, Amount: r.Amount, Denom: r.Denom, Detail: r.Detail})
			}
			require.Equal(t, bankMovement(t, fx), rowMovement(t, fx, want))
			if reflect.DeepEqual(fx.Want, got) {
				t.Log("closed: the parser gives the corrected rows")
				return
			}
			require.Equal(t, fx.Rows, got)
			require.NotEqual(t, bankMovement(t, fx), rowMovement(t, fx, rows))
			t.Log("open: the parser gives the rows production held")
		})
	}
}
