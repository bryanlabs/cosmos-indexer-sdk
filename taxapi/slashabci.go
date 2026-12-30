package taxapi

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/cosmos/cosmos-sdk/types/query"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/shopspring/decimal"
)

// The slash scan's reads over abci_query, for an archive node that serves
// only RPC (the Hub archives we hold keys for have no REST API). Each read
// answers what its REST counterpart does, from the same store at the same
// height.

// abciPacer spaces a node's abci queries at least gap apart, and repeats one
// the archive turned away or could not be reached for (its allowance is
// shared with other readers) for up to patience.
type abciPacer struct {
	gap      time.Duration
	patience time.Duration
	pause    func(time.Duration)
	mu       sync.Mutex
	last     time.Time
}

func (p *abciPacer) wait() {
	if p == nil || p.gap <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if d := time.Until(p.last.Add(p.gap)); d > 0 {
		time.Sleep(d)
	}
	p.last = time.Now()
}

// slashArchivePatience is how long one archive read is repeated before the
// scan stops. Slashes already stored are not read again by the next run.
const slashArchivePatience = 10 * time.Minute

// read runs one paced query, repeating it while the archive is unavailable.
// An archive's own answer, such as a height it does not hold, is returned at
// once.
func (p *abciPacer) read(query func() error) error {
	if p == nil {
		return query()
	}
	pause := p.pause
	if pause == nil {
		pause = time.Sleep
	}
	waited := time.Duration(0)
	for wait := 2 * time.Second; ; wait = min(2*wait, time.Minute) {
		p.wait()
		err := query()
		if !nodeOutage(err) || waited >= p.patience {
			return err
		}
		pause(wait)
		waited += wait
	}
}

// slashArchiveGap is the spacing of a slash scan's archive calls from
// SLASH_SCAN_ARCHIVE_RPS, calls a second (default 2.5, a quarter of the
// Solva archive budget the other archive readers share).
func slashArchiveGap(v string) (time.Duration, error) {
	rps := 2.5
	if v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 || f > 10 {
			return 0, fmt.Errorf("SLASH_SCAN_ARCHIVE_RPS must be a number of calls a second above 0 and at most 10")
		}
		rps = f
	}
	return time.Duration(float64(time.Second) / rps), nil
}

// rpcOnly is a node with an RPC origin and no REST API.
func (n *ledgerNode) rpcOnly() bool { return n.rest == nil && n.rpc != nil }

// abciPages runs a paged gRPC query until the listing ends.
func abciPages(each func(key []byte) (*query.PageResponse, error)) error {
	var key []byte
	for i := 0; i < 1000; i++ {
		page, err := each(key)
		if err != nil {
			return err
		}
		if page == nil || len(page.NextKey) == 0 {
			return nil
		}
		key = page.NextKey
	}
	return fmt.Errorf("the listing did not finish paging")
}

func (n *ledgerNode) consensusOperatorsABCI(height int64) (map[string]string, error) {
	out := map[string]string{}
	err := abciPages(func(key []byte) (*query.PageResponse, error) {
		var resp stakingtypes.QueryValidatorsResponse
		req := &stakingtypes.QueryValidatorsRequest{Pagination: &query.PageRequest{Key: key, Limit: 1000}}
		if err := n.abciQuery("/cosmos.staking.v1beta1.Query/Validators", req, &resp, height); err != nil {
			return nil, err
		}
		for _, v := range resp.Validators {
			if v.ConsensusPubkey == nil || !strings.HasSuffix(v.ConsensusPubkey.TypeUrl, "ed25519.PubKey") {
				continue
			}
			var pk ed25519.PubKey
			if err := pk.Unmarshal(v.ConsensusPubkey.Value); err != nil {
				continue
			}
			sum := sha256.Sum256(pk.Key)
			hrp := strings.Replace(strings.SplitN(v.OperatorAddress, "1", 2)[0], apiValoper, "valcons", 1)
			if cons, err := bech32.ConvertAndEncode(hrp, sum[:20]); err == nil {
				out[cons] = v.OperatorAddress
			}
		}
		return resp.Pagination, nil
	})
	return out, err
}

func (n *ledgerNode) slashFractionsABCI(height int64) (downtime, doubleSign decimal.Decimal, err error) {
	var resp slashingtypes.QueryParamsResponse
	if err = n.abciQuery("/cosmos.slashing.v1beta1.Query/Params", &slashingtypes.QueryParamsRequest{}, &resp, height); err != nil {
		return
	}
	if downtime, err = decimal.NewFromString(resp.Params.SlashFractionDowntime.String()); err != nil {
		return
	}
	doubleSign, err = decimal.NewFromString(resp.Params.SlashFractionDoubleSign.String())
	return
}

func (n *ledgerNode) rateAtABCI(v string, height int64) (validatorRate, error) {
	var resp stakingtypes.QueryValidatorResponse
	if err := n.abciQuery("/cosmos.staking.v1beta1.Query/Validator", &stakingtypes.QueryValidatorRequest{ValidatorAddr: v}, &resp, height); err != nil {
		return validatorRate{}, err
	}
	if resp.Validator.OperatorAddress != v {
		return validatorRate{}, fmt.Errorf("the node answered for validator %q", resp.Validator.OperatorAddress)
	}
	shares, err := decimal.NewFromString(resp.Validator.DelegatorShares.String())
	if err != nil {
		return validatorRate{}, err
	}
	return validatorRate{Tokens: resp.Validator.Tokens.BigInt(), Shares: shares}, nil
}

func (n *ledgerNode) validatorDelegationsABCI(v string, height int64) ([]stakerShares, error) {
	var out []stakerShares
	err := abciPages(func(key []byte) (*query.PageResponse, error) {
		var resp stakingtypes.QueryValidatorDelegationsResponse
		req := &stakingtypes.QueryValidatorDelegationsRequest{ValidatorAddr: v, Pagination: &query.PageRequest{Key: key, Limit: 1000}}
		if err := n.abciQuery("/cosmos.staking.v1beta1.Query/ValidatorDelegations", req, &resp, height); err != nil {
			return nil, err
		}
		for _, d := range resp.DelegationResponses {
			sh, err := decimal.NewFromString(d.Delegation.Shares.String())
			out = append(out, stakerShares{addr: d.Delegation.DelegatorAddress, shares: sh, known: err == nil})
		}
		return resp.Pagination, nil
	})
	if err != nil {
		return nil, fmt.Errorf("delegations: %w", err)
	}
	return out, nil
}

func (n *ledgerNode) unbondingEntriesABCI(v string, height int64) ([]slashUnbondingEntry, error) {
	var out []slashUnbondingEntry
	err := abciPages(func(key []byte) (*query.PageResponse, error) {
		var resp stakingtypes.QueryValidatorUnbondingDelegationsResponse
		req := &stakingtypes.QueryValidatorUnbondingDelegationsRequest{ValidatorAddr: v, Pagination: &query.PageRequest{Key: key, Limit: 1000}}
		if err := n.abciQuery("/cosmos.staking.v1beta1.Query/ValidatorUnbondingDelegations", req, &resp, height); err != nil {
			return nil, err
		}
		for _, u := range resp.UnbondingResponses {
			for _, e := range u.Entries {
				out = append(out, slashUnbondingEntry{
					Address: u.DelegatorAddress, CreationHeight: e.CreationHeight, CompletionTime: e.CompletionTime.UTC(),
					InitialBalance: new(big.Int).Set(e.InitialBalance.BigInt()), Balance: new(big.Int).Set(e.Balance.BigInt()),
					OnHold: e.UnbondingOnHoldRefCount > 0,
				})
			}
		}
		return resp.Pagination, nil
	})
	if err != nil {
		return nil, fmt.Errorf("unbonding entries: %w", err)
	}
	return out, nil
}
