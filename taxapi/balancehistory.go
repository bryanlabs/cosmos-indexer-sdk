package taxapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
)

// FailedTxFee records what the ante handler charged a failed transaction. The
// index keeps a failed transaction's declared fee but not whether the ante
// handler passed: it charges the fee when it passes (the message then fails)
// and nothing when it rejects the transaction. Rows come from the chain's own
// block results, never from the declared fee.
type FailedTxFee struct {
	TxID uint `gorm:"primaryKey;autoIncrement:false"`
	// Charged is the coins the fee deduction moved, empty when nothing was charged.
	Charged string
}

func (FailedTxFee) TableName() string { return "tax_failed_tx_fees" }

// staleReportTime is the computed_through a fee outcome writer gives a ready
// report it changes: older than reportMaxAge, so the next view builds again.
var staleReportTime = time.Unix(0, 0).UTC()

// recordFailedTxFees inserts the fee outcomes not yet recorded and, in the
// caller's transaction, marks stale every ready report of a wallet that paid
// or granted one of the fees it inserted. Report fingerprints hash the outcomes,
// but the evidence journal does not see this table, so a ready report would
// otherwise keep serving the fee as it was before.
func recordFailedTxFees(db *gorm.DB, fees []FailedTxFee, batch int) error {
	if len(fees) == 0 {
		return nil
	}
	for len(fees) > 0 {
		n := min(batch, len(fees))
		part := fees[:n]
		fees = fees[n:]
		values := make([]string, len(part))
		args := make([]any, 0, 2*len(part))
		for i, f := range part {
			values[i] = "(?, ?)"
			args = append(args, f.TxID, f.Charged)
		}
		var added []uint
		if err := db.Raw("INSERT INTO tax_failed_tx_fees (tx_id, charged) VALUES "+strings.Join(values, ", ")+
			" ON CONFLICT DO NOTHING RETURNING tx_id", args...).Scan(&added).Error; err != nil {
			return err
		}
		if len(added) == 0 {
			continue
		}
		if err := markFeeReportsStale(db, added); err != nil {
			return err
		}
	}
	return nil
}

// markFeeReportsStale marks stale the ready reports of every wallet stored,
// moved or granted as the payer of these transactions' fees.
func markFeeReportsStale(db *gorm.DB, txs []uint) error {
	movesTable, err := feeMovesTablePresent(db)
	if err != nil {
		return err
	}
	movedPayers := ""
	if movesTable {
		movedPayers = "\n UNION SELECT a.address FROM tax_fee_payer_moves mv JOIN addresses a ON a.id = mv.payer_id WHERE mv.tx_id IN @added"
	}
	return db.Model(&ReportJob{}).
		Where("status = ? AND computed_through > ?", ReportJobReady, staleReportTime).
		Where(`string_to_array(addresses, ',') && ARRAY(
 SELECT a.address FROM fees f JOIN addresses a ON a.id = f.payer_address_id WHERE f.tx_id IN @added`+movedPayers+`
 UNION SELECT g.granter FROM tax_fee_grants g WHERE g.tx_id IN @added)`, map[string]any{"added": txs}).
		Update("computed_through", staleReportTime).Error
}

// FeeGrantUse records a transaction whose fee a fee grant paid. The ante
// handler then deducts the granter's balance, but blocks indexed before the
// indexer read the granter stored the signer as the payer, so these rows,
// taken from the chain's use_feegrant events, override the fee payer.
type FeeGrantUse struct {
	TxID    uint   `gorm:"primaryKey;autoIncrement:false"`
	Granter string `gorm:"index"`
}

func (FeeGrantUse) TableName() string { return "tax_fee_grants" }

// LedgerScan is the height span whose blocks were scanned for fee grant use
// and for transactions missing from the index, or indexed without their
// messages. Blocks above it were indexed with the granter as the payer; the
// sweeper extends FeeGrantsTo block by block, and balances are rebuilt only
// up to it.
type LedgerScan struct {
	Chain         string `gorm:"primaryKey"`
	FeeGrantsFrom int64
	FeeGrantsTo   int64
}

func (LedgerScan) TableName() string { return "tax_ledger_scans" }

// ValidatorConsensus maps a validator's consensus address to its operator, so
// a slash of a validator that has since been removed can still be attributed.
type ValidatorConsensus struct {
	ConsAddress string `gorm:"primaryKey"`
	Operator    string
}

func (ValidatorConsensus) TableName() string { return "tax_validator_consensus" }

// IndexHole is a block marked indexed that is missing a transaction that moved
// coins, or holds a successful transaction indexed without its messages (and
// so without the coin events they emitted). A copy of a transaction the chain
// included twice is not one: the later copy fails before moving anything and
// shares its hash with the copy the index keeps. A balance whose window covers
// a hole cannot be rebuilt exactly. When AddressesKnown is set, IndexHoleAddress lists every account
// the missing transactions name (in their bytes or any of their events), and
// only those wallets are affected; otherwise every wallet is. Only an explicit
// source-verified RecheckIndexHoles may remove the row, since counts cannot
// establish that the expected transactions are indexed at this height.
type IndexHole struct {
	Chain          string `gorm:"primaryKey"`
	Height         int64  `gorm:"primaryKey;autoIncrement:false"`
	ChainTxs       int
	AddressesKnown bool `gorm:"not null;default:false"`
}

func (IndexHole) TableName() string { return "tax_index_holes" }

// IndexHoleAddress is an account a hole's missing transactions name.
type IndexHoleAddress struct {
	Chain   string `gorm:"primaryKey"`
	Height  int64  `gorm:"primaryKey;autoIncrement:false"`
	Address string `gorm:"primaryKey"`
}

func (IndexHoleAddress) TableName() string { return "tax_index_hole_addresses" }

// ValidatorRateSample is a validator's bonded tokens and delegator shares at
// the last block of a UTC day, read from chain state. A past delegation is
// shown at the rate of its date, and the samples around a movement bound the
// rate it was made at.
type ValidatorRateSample struct {
	Chain    string `gorm:"primaryKey"`
	Operator string `gorm:"primaryKey"`
	Height   int64  `gorm:"primaryKey;autoIncrement:false"`
	Tokens   string `gorm:"type:numeric;not null"`
	Shares   string `gorm:"type:numeric;not null"`
}

func (ValidatorRateSample) TableName() string { return "tax_validator_rates" }

// BalanceHistoryMigrate creates the tables the balance ledger reads.
// The index scan and explicit hole recheck read a block's source transactions
// to verify membership, which a stored transaction count cannot establish.
func BalanceHistoryMigrate(db *gorm.DB) error {
	if err := db.AutoMigrate(&FailedTxFee{}, &FeeGrantUse{}, &FeePayerMove{}, &LedgerScan{}, &ValidatorConsensus{}, &IndexHole{}, &IndexHoleAddress{}, &ValidatorRateSample{}, &BalanceDay{}, &BalanceBuild{}, &BalanceDeferred{}, &BalanceAppended{}, &BalanceSupplyDay{}, &BalanceSupplyFence{}, &BalanceBackBuild{}, &BalanceBackBuilt{}, &BalanceBackTail{}, &BalanceStale{}, &BalanceStaleCursor{}, &BalanceHold{}); err != nil {
		return err
	}
	if err := inclusionsMigrate(db); err != nil {
		return err
	}
	if err := db.Exec("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_txes_block_id ON txes (block_id)").Error; err != nil {
		return err
	}
	// The daily append rebuilds every wallet whose last stored day could not
	// be rebuilt.
	return db.Exec("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_tax_balance_days_status ON tax_balance_days (chain, day) WHERE status <> ''").Error
}

const heightHeader = "x-cosmos-block-height"

var errNoIndexedTip = errors.New("no indexed block the node can answer for")

// ledgerNode reads state at a height from the chain's REST API and block
// results from its RPC.
type ledgerNode struct {
	rest *servicehttp.Endpoint
	rpc  *servicehttp.Endpoint
	// cache, when set, is a block cache directory that RPC reads come from
	// instead of the node.
	cache string
	// archive, when set, answers balance history's delegation and rate reads
	// below the lowest height the node holds.
	archive *ledgerArchive
	// transient, set only on one rebuild walk's copy, counts the walk's
	// reads that failed in transport.
	transient *atomic.Int64
	// pace, when set, spaces this node's abci queries (a shared archive).
	pace *abciPacer
	// ctx, set only on that copy too, ends its reads.
	ctx context.Context
}

// until is a copy of the node for one walk, whose reads end with ctx.
func (n *ledgerNode) until(ctx context.Context) *ledgerNode {
	c := *n
	c.ctx, c.transient = ctx, new(atomic.Int64)
	if c.rest != nil {
		c.rest = c.rest.WithContext(ctx)
	}
	if c.rpc != nil {
		c.rpc = c.rpc.WithContext(ctx)
	}
	return &c
}

func newLedgerNode() (*ledgerNode, error) {
	restOrigin := os.Getenv("NODE_REST_API")
	if restOrigin == "" {
		return nil, errors.New("NODE_REST_API is not configured")
	}
	rpcOrigin := os.Getenv("NODE_RPC_API")
	if rpcOrigin == "" {
		u, err := url.Parse(restOrigin)
		if err != nil {
			return nil, err
		}
		u.Host = u.Hostname() + ":26657"
		rpcOrigin = u.String()
	}
	client := &http.Client{Timeout: 30 * time.Second}
	rest, err := servicehttp.New(client, restOrigin)
	if err != nil {
		return nil, err
	}
	rpc, err := servicehttp.New(client, rpcOrigin)
	if err != nil {
		return nil, err
	}
	if r := ledgerNodeRetry.Load(); r != nil {
		rest, rpc = rest.WithRetry(*r), rpc.WithRetry(*r)
	}
	return &ledgerNode{rest: rest, rpc: rpc, archive: servingArchive.Load()}, nil
}

var ledgerNodeRetry atomic.Pointer[servicehttp.Retry]

// SetLedgerNodeRetry makes every ledger node opened after it retry a read our
// own node refused, reset, timed out on or answered with a 5xx, with backoff, for d before
// failing it, logging each retry. It never reads another source. A long
// collection run uses it so a node restart does not end hours of work; the
// API's live reads do not.
func SetLedgerNodeRetry(d time.Duration, logf func(string, ...any)) {
	if d <= 0 {
		ledgerNodeRetry.Store(nil)
		return
	}
	// A historical delegation the node cannot price answers 500 "invalid
	// denom" every time (it is read from the staking store instead), and a
	// height the node has pruned answers 500 "failed to load state" every
	// time. Both are returned at once rather than waited out as an outage.
	answer := func(se *servicehttp.StatusError) bool { return ledgerNodeAnswer(se) }
	ledgerNodeRetry.Store(&servicehttp.Retry{For: d, Max: 30 * time.Second, Timeouts: true, Answer: answer, Logf: logf})
}

func (n *ledgerNode) at(path string, q url.Values, height int64, out any) error {
	return n.note(n.rest.GetJSONWithHeaders(path, q, map[string]string{heightHeader: strconv.FormatInt(height, 10)}, out))
}

// note counts a read that failed in transport on a rebuild walk's node, so
// the walk is repeated even when it went on without that read. A read ended
// with the walk says nothing about the node.
func (n *ledgerNode) note(err error) error {
	if err != nil && n.transient != nil && (n.ctx == nil || n.ctx.Err() == nil) && rebuildTransient(err) {
		n.transient.Add(1)
	}
	return err
}

func (n *ledgerNode) latestHeight() (int64, error) {
	var body struct {
		Block struct {
			Header struct {
				Height string `json:"height"`
			} `json:"header"`
		} `json:"block"`
	}
	if err := n.note(n.rest.GetJSON("/cosmos/base/tendermint/v1beta1/blocks/latest", nil, &body)); err != nil {
		return 0, err
	}
	return strconv.ParseInt(body.Block.Header.Height, 10, 64)
}

type pageResp struct {
	NextKey string `json:"next_key"`
}

// paged follows next_key until the listing ends.
func (n *ledgerNode) paged(path string, height int64, each func(raw func(out any) error) (pageResp, error)) error {
	key := ""
	for i := 0; i < 1000; i++ {
		q := url.Values{apiPaginationLimit: {"1000"}}
		if key != "" {
			q.Set("pagination.key", key)
		}
		page, err := each(func(out any) error { return n.at(path, q, height, out) })
		if err != nil {
			return err
		}
		if page.NextKey == "" {
			return nil
		}
		key = page.NextKey
	}
	return fmt.Errorf("%s did not finish paging", path)
}

func parseInt(v string) (*big.Int, error) {
	n, ok := new(big.Int).SetString(strings.TrimSpace(v), 10)
	if !ok {
		return nil, fmt.Errorf("bad integer %q", v)
	}
	return n, nil
}

// anchor reads the wallet's bank balances, delegations and unbonding entries
// at height.
func (n *ledgerNode) anchor(addr string, height int64) (ledgerAnchor, error) {
	a := ledgerAnchor{Height: height, Bank: map[string]*big.Int{}, Delegations: map[string]*big.Int{}, Shares: map[string]decimal.Decimal{}}
	err := n.paged("/cosmos/bank/v1beta1/balances/"+addr, height, func(get func(any) error) (pageResp, error) {
		var body struct {
			Balances   []balCoin `json:"balances"`
			Pagination pageResp  `json:"pagination"`
		}
		if err := get(&body); err != nil {
			return pageResp{}, err
		}
		for _, c := range body.Balances {
			v, err := parseInt(c.Amount)
			if err != nil {
				return pageResp{}, err
			}
			addInt(a.Bank, c.Denom, v)
		}
		return body.Pagination, nil
	})
	if err != nil {
		return a, fmt.Errorf("bank balances: %w", err)
	}
	if a.Delegations, a.Shares, err = n.delegations(addr, height); err != nil {
		return a, err
	}
	err = n.paged("/cosmos/staking/v1beta1/delegators/"+addr+"/unbonding_delegations", height, func(get func(any) error) (pageResp, error) {
		var body struct {
			UnbondingResponses []struct {
				ValidatorAddress string `json:"validator_address"`
				Entries          []struct {
					CreationHeight string `json:"creation_height"`
					Balance        string `json:"balance"`
				} `json:"entries"`
			} `json:"unbonding_responses"`
			Pagination pageResp `json:"pagination"`
		}
		if err := get(&body); err != nil {
			return pageResp{}, err
		}
		for _, u := range body.UnbondingResponses {
			for _, e := range u.Entries {
				ch, err := strconv.ParseInt(e.CreationHeight, 10, 64)
				if err != nil {
					return pageResp{}, err
				}
				v, err := parseInt(e.Balance)
				if err != nil {
					return pageResp{}, err
				}
				a.Unbonding = append(a.Unbonding, unbondingEntry{Validator: u.ValidatorAddress, CreationHeight: ch, Balance: v})
			}
		}
		return body.Pagination, nil
	})
	if err != nil {
		return a, fmt.Errorf("unbonding delegations: %w", err)
	}
	return a, nil
}

// delegations reads addr's delegations at height, in tokens as the chain
// shows them and in delegator shares.
func (n *ledgerNode) delegations(addr string, height int64) (map[string]*big.Int, map[string]decimal.Decimal, error) {
	amounts, shares := map[string]*big.Int{}, map[string]decimal.Decimal{}
	err := n.paged("/cosmos/staking/v1beta1/delegations/"+addr, height, func(get func(any) error) (pageResp, error) {
		var body struct {
			DelegationResponses []struct {
				Delegation struct {
					ValidatorAddress string `json:"validator_address"`
					Shares           string `json:"shares"`
				} `json:"delegation"`
				Balance balCoin `json:"balance"`
			} `json:"delegation_responses"`
			Pagination pageResp `json:"pagination"`
		}
		if err := get(&body); err != nil {
			return pageResp{}, err
		}
		for _, d := range body.DelegationResponses {
			v, err := parseInt(d.Balance.Amount)
			if err != nil {
				return pageResp{}, err
			}
			sh, err := decimal.NewFromString(d.Delegation.Shares)
			if err != nil {
				return pageResp{}, fmt.Errorf("delegation shares %q: %w", d.Delegation.Shares, err)
			}
			addInt(amounts, d.Delegation.ValidatorAddress, v)
			shares[d.Delegation.ValidatorAddress] = shares[d.Delegation.ValidatorAddress].Add(sh)
		}
		return body.Pagination, nil
	})
	if lostBondDenom(err) {
		amounts, shares, err = n.storeDelegations(addr, height)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("delegations: %w", err)
	}
	return amounts, shares, nil
}

// validatorRates reads every validator's bonded tokens and delegator shares.
func (n *ledgerNode) validatorRates(height int64) (map[string]validatorRate, error) {
	out := map[string]validatorRate{}
	err := n.paged("/cosmos/staking/v1beta1/validators", height, func(get func(any) error) (pageResp, error) {
		var body struct {
			Validators []struct {
				OperatorAddress string `json:"operator_address"`
				Tokens          string `json:"tokens"`
				DelegatorShares string `json:"delegator_shares"`
			} `json:"validators"`
			Pagination pageResp `json:"pagination"`
		}
		if err := get(&body); err != nil {
			return pageResp{}, err
		}
		for _, v := range body.Validators {
			tokens, err := parseInt(v.Tokens)
			if err != nil {
				return pageResp{}, err
			}
			shares, err := decimal.NewFromString(v.DelegatorShares)
			if err != nil {
				return pageResp{}, err
			}
			out[v.OperatorAddress] = validatorRate{Tokens: tokens, Shares: shares}
		}
		return body.Pagination, nil
	})
	return out, err
}

// rateAt reads one validator's bonded tokens and delegator shares at
// the end of block height.
func (n *ledgerNode) rateAt(v string, height int64) (validatorRate, error) {
	if n.rpcOnly() {
		return n.rateAtABCI(v, height)
	}
	var body struct {
		Validator struct {
			OperatorAddress string `json:"operator_address"`
			Tokens          string `json:"tokens"`
			DelegatorShares string `json:"delegator_shares"`
		} `json:"validator"`
	}
	if err := n.at("/cosmos/staking/v1beta1/validators/"+v, nil, height, &body); err != nil {
		return validatorRate{}, err
	}
	if body.Validator.OperatorAddress != v {
		return validatorRate{}, fmt.Errorf("the node answered for validator %q", body.Validator.OperatorAddress)
	}
	tokens, err := parseInt(body.Validator.Tokens)
	if err != nil {
		return validatorRate{}, err
	}
	shares, err := decimal.NewFromString(body.Validator.DelegatorShares)
	if err != nil {
		return validatorRate{}, err
	}
	return validatorRate{Tokens: tokens, Shares: shares}, nil
}

// heldRateAt is v's tokens and shares at the end of block height as the node
// holds them; it never reads an archive.
func (n *ledgerNode) heldRateAt(v string, height int64) (validatorRate, error) {
	if a := n.archive; a != nil && a.below(height) {
		return validatorRate{}, errors.New("below the lowest height the node holds")
	}
	return n.rateAt(v, height)
}

// consensusOperators maps every validator's consensus address to its operator.
func (n *ledgerNode) consensusOperators(height int64) (map[string]string, error) {
	if n.rpcOnly() {
		return n.consensusOperatorsABCI(height)
	}
	out := map[string]string{}
	err := n.paged("/cosmos/staking/v1beta1/validators", height, func(get func(any) error) (pageResp, error) {
		var body struct {
			Validators []struct {
				OperatorAddress string `json:"operator_address"`
				ConsensusPubkey struct {
					Type string `json:"@type"`
					Key  string `json:"key"`
				} `json:"consensus_pubkey"`
			} `json:"validators"`
			Pagination pageResp `json:"pagination"`
		}
		if err := get(&body); err != nil {
			return pageResp{}, err
		}
		for _, v := range body.Validators {
			key, err := base64.StdEncoding.DecodeString(v.ConsensusPubkey.Key)
			if err != nil || !strings.HasSuffix(v.ConsensusPubkey.Type, "ed25519.PubKey") {
				continue
			}
			sum := sha256.Sum256(key)
			hrp := strings.Replace(strings.SplitN(v.OperatorAddress, "1", 2)[0], apiValoper, "valcons", 1)
			cons, err := bech32.ConvertAndEncode(hrp, sum[:20])
			if err == nil {
				out[cons] = v.OperatorAddress
			}
		}
		return body.Pagination, nil
	})
	return out, err
}

func (n *ledgerNode) slashFractions(height int64) (downtime, doubleSign decimal.Decimal, err error) {
	if n.rpcOnly() {
		return n.slashFractionsABCI(height)
	}
	var body struct {
		Params struct {
			Downtime   string `json:"slash_fraction_downtime"`
			DoubleSign string `json:"slash_fraction_double_sign"`
		} `json:"params"`
	}
	if err = n.at("/cosmos/slashing/v1beta1/params", nil, height, &body); err != nil {
		return
	}
	if downtime, err = decimal.NewFromString(body.Params.Downtime); err != nil {
		return
	}
	doubleSign, err = decimal.NewFromString(body.Params.DoubleSign)
	return
}

type rpcAttr struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// decoded undoes the base64 attribute encoding of older CometBFT releases.
func (a rpcAttr) decoded() (string, string) {
	if a.Key == "amount" || a.Key == "spender" || a.Key == "granter" || a.Key == "fee" || a.Key == "msg_index" {
		return a.Key, a.Value
	}
	k, err1 := base64.StdEncoding.DecodeString(a.Key)
	v, err2 := base64.StdEncoding.DecodeString(a.Value)
	if err1 == nil && err2 == nil && (string(k) == "amount" || string(k) == "spender" || string(k) == "granter" || string(k) == "fee") {
		return string(k), string(v)
	}
	return a.Key, a.Value
}

// failedTxCharges reads one block's failed transactions from the node and
// returns, by hash, the coins each one's fee deduction moved. A transaction
// whose block results do not settle it is left out. preEvents is set for a
// mainnet block before Gaia v7, whose failed transactions carry no events
// whether or not they paid: settlePreEventBlock decides them from their
// results, as every other reader of those blocks does.
func (n *ledgerNode) failedTxCharges(height int64, preEvents bool) (map[string]string, error) {
	b, err := n.blockScan(height, preEvents)
	if err != nil {
		return nil, err
	}
	if preEvents {
		settlePreEventBlock(height, b)
	}
	out := map[string]string{}
	for _, t := range b.txs {
		if t.Code != 0 && t.ChargeKnown {
			out[t.Hash] = t.Charged
		}
	}
	return out, nil
}

// --- index reads ------------------------------------------------------------

func (s *Server) chainRowIDs(chain string) ([]int64, error) {
	var ids []int64
	err := s.db.Table("chains").Where("chain_id IN ?", chainIDs(chain)).Pluck("id", &ids).Error
	if err == nil && len(ids) == 0 {
		err = fmt.Errorf("chain %s is not indexed", chain)
	}
	return ids, err
}

type heightTime struct {
	Height    int64
	TimeStamp time.Time
}

// dayEndBlock finds the last block before the end of day (UTC). It needs the
// first block of the next day and the block row before it, so the boundary is
// known rather than guessed across a gap. The day's last block itself need not
// be indexed: the balance undoes only the blocks after it.
func (s *Server) dayEndBlock(ids []int64, day time.Time) (heightTime, error) {
	cutoff := day.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	var tip heightTime
	if err := s.db.Table("blocks").Select("height, time_stamp").Where("chain_id IN ?", ids).Order("height DESC").Limit(1).Scan(&tip).Error; err != nil {
		return heightTime{}, err
	}
	if tip.TimeStamp.Before(cutoff) {
		return heightTime{}, errBalanceNotReached
	}
	lo, _, err := s.blockFrom(ids, 0)
	if err != nil {
		return heightTime{}, err
	}
	if !lo.TimeStamp.Before(cutoff) {
		return heightTime{}, errBalanceBeforeIndex
	}
	next, ok, err := s.firstBlockAt(ids, cutoff, lo.Height, tip.Height)
	if err != nil {
		return heightTime{}, fmt.Errorf("day boundary lookup: %w", err)
	}
	if !ok {
		return heightTime{}, fmt.Errorf("day boundary lookup: %v", err)
	}
	var h heightTime
	res := s.db.Table("blocks").Select("height, time_stamp").
		Where("chain_id IN ? AND height = ? AND time_stamp IS NOT NULL", ids, next.Height-1).Limit(1).Scan(&h)
	if res.Error != nil {
		return heightTime{}, res.Error
	}
	if res.RowsAffected == 0 || !h.TimeStamp.Before(cutoff) {
		return heightTime{}, balanceIncomplete{fmt.Sprintf("the last block of %s is not in the index yet: index coverage resumes at block %d", day.Format(apiDateLayout), next.Height)}
	}
	return h, nil
}

// blockFrom is the first indexed block at or above height from.
func (s *Server) blockFrom(ids []int64, from int64) (heightTime, bool, error) {
	var r heightTime
	res := s.db.Table("blocks").Select("height, time_stamp").
		Where("chain_id IN ? AND height >= ?", ids, from).Order("height").Limit(1).Scan(&r)
	return r, res.RowsAffected > 0, res.Error
}

// firstBlockAt is the first indexed block at or after cutoff from height l
// on, looking no further than r; it is not found when the index ends before.
func (s *Server) firstBlockAt(ids []int64, cutoff time.Time, l, r int64) (heightTime, bool, error) {
	for l < r {
		mid := l + (r-l)/2
		b, ok, err := s.blockFrom(ids, mid)
		if err != nil {
			return heightTime{}, false, err
		}
		if !ok || !b.TimeStamp.Before(cutoff) {
			r = mid
		} else {
			l = mid + 1
		}
	}
	return s.blockFrom(ids, l)
}

var (
	errBalanceNotReached  = errors.New("that day has not ended on chain yet")
	errBalanceBeforeIndex = errors.New("that day is before the first indexed block")
)

// balanceIncomplete means the index cannot rebuild the date exactly.
type balanceIncomplete struct{ reason string }

func (e balanceIncomplete) Error() string { return e.reason }

// ledgerTip is the newest block with transactions and block events indexed
// that the node can still answer state queries for.
func (s *Server) ledgerTip(ids []int64, node *ledgerNode, scannedTo int64) (heightTime, error) {
	latest, err := node.latestHeight()
	if err != nil {
		return heightTime{}, fmt.Errorf("node latest height: %w", err)
	}
	if s.pinnedTip != nil {
		if latest < s.pinnedTip.Height || (scannedTo > 0 && scannedTo < s.pinnedTip.Height) {
			return heightTime{}, fmt.Errorf("the node answers to height %d and the scan to %d, below the pinned tip %d", latest, scannedTo, s.pinnedTip.Height)
		}
		return *s.pinnedTip, nil
	}
	if scannedTo > 0 && scannedTo < latest {
		latest = scannedTo
	}
	var t heightTime
	res := s.db.Table("blocks").Select("height, time_stamp").
		Where("chain_id IN ? AND height <= ? AND tx_indexed AND block_events_indexed", ids, latest).
		Order("height DESC").Limit(1).Scan(&t)
	if res.Error != nil {
		return heightTime{}, res.Error
	}
	if res.RowsAffected == 0 {
		return heightTime{}, errNoIndexedTip
	}
	return t, nil
}

type ledgerCoverage struct {
	mu       sync.Mutex
	verified map[coverKey]coveredSpan
}

// coverKey names a window's start and the chain rows it was counted over.
type coverKey struct {
	ids string
	lo  int64
}

// coveredSpan is a window (lo, hi] found fully indexed, and when the count
// that found it had finished.
type coveredSpan struct {
	hi int64
	at time.Time
}

// ledgerCoverageMemory is the verified-window memory this reader shares with the Server
// it was made from, so the per-read facades the commission trace builds do
// not each count the whole window again.
func (s *Server) ledgerCoverageMemory() *ledgerCoverage {
	if s.ledgerCovShared != nil {
		return s.ledgerCovShared
	}
	return &s.ledgerCov
}

// windowIndexed reports whether every block in (lo, hi] has its transactions
// and block events indexed. Verified spans are remembered per lo. Blocks stay
// indexed once they are, so a remembered span still holds; a read snapshot
// uses one only if it was verified before the snapshot began, since a block
// indexed later (a retried failed block) is not visible to it. Over one chain
// row, whose heights are unique, any remembered span that starts at or below
// lo and reaches past it proves the blocks it covers, so only the rest is
// counted and that span is extended; across several rows a duplicate height
// could hide a hole, so only a span remembered for this exact lo is used.
func (s *Server) windowIndexed(ids []int64, lo, hi int64) (int64, error) {
	cov := s.ledgerCoverageMemory()
	cov.mu.Lock()
	if cov.verified == nil {
		cov.verified = map[coverKey]coveredSpan{}
	}
	key := coverKey{ids: fmt.Sprint(ids), lo: lo}
	usable := func(v coveredSpan) bool { return s.ledgerCovSince.IsZero() || v.at.Before(s.ledgerCovSince) }
	from := lo
	if len(ids) == 1 {
		for k, v := range cov.verified {
			if k.ids == key.ids && k.lo <= lo && v.hi > from && usable(v) {
				from, key = v.hi, k
			}
		}
	} else if v, ok := cov.verified[key]; ok && usable(v) {
		if v.hi == hi {
			from = hi
		} else if v.hi < hi {
			from = v.hi
		}
	}
	if from >= hi {
		cov.mu.Unlock()
		return 0, nil
	}
	cov.mu.Unlock()
	var n int64
	q := s.db.Table("blocks").Where("chain_id IN ? AND height > ? AND height <= ? AND tx_indexed AND block_events_indexed", ids, from, hi)
	if len(ids) > 1 {
		// Several chain rows can each hold a height; count each height once.
		q = q.Distinct("height")
	}
	if err := q.Count(&n).Error; err != nil {
		return 0, err
	}
	missing := (hi - from) - n
	if missing == 0 {
		at := time.Now()
		cov.mu.Lock()
		if v, ok := cov.verified[key]; !ok || v.hi <= hi {
			cov.verified[key] = coveredSpan{hi: hi, at: at}
		}
		cov.mu.Unlock()
	}
	return missing, nil
}

// indexHoles counts the recorded index holes in (lo, hi] that may touch addr
// and returns the lowest.
func (s *Server) indexHoles(chain, addr string, lo, hi int64) (int64, int64, error) {
	heights, err := s.holeHeights(chain, addr, lo, hi)
	if err != nil || len(heights) == 0 {
		return 0, 0, err
	}
	return int64(len(heights)), heights[0], nil
}

// holeHeights lists, ascending, the recorded index holes in (lo, hi] that may
// touch addr, leaving out holes whose block was proven complete once its
// repeated inclusions were placed.
func (s *Server) holeHeights(chain, addr string, lo, hi int64) ([]int64, error) {
	var heights []int64
	cleared, cp := s.clearedHoleCond("h")
	err := s.db.Raw(`
SELECT h.height FROM tax_index_holes h
WHERE h.chain = @chain AND h.height > @lo AND h.height <= @hi
AND (NOT h.addresses_known OR EXISTS (SELECT 1 FROM tax_index_hole_addresses a
     WHERE a.chain = h.chain AND a.height = h.height AND a.address = @addr))
AND `+cleared+`
ORDER BY h.height`,
		withParams(cp, map[string]any{apiChain: chain, qpAddr: addr, "lo": lo, "hi": hi})).Scan(&heights).Error
	return heights, err
}

// clearIndexHoles deliberately retains recorded holes during ordinary sweeps.
// Counts and message presence cannot prove source transaction membership: a
// successful source hash may still be indexed at another height. Only an
// explicit source-verified RecheckIndexHoles may clear these protections.
func (s *Server) clearIndexHoles(chain string, ids []int64) (int64, error) {
	return 0, nil
}

// ledgerScan is the span whose fee grant use and index holes are recorded,
// zero when no scan has run for the chain.
func (s *Server) ledgerScan(chain string) (LedgerScan, error) {
	if s.pinnedScan != nil {
		return *s.pinnedScan, nil
	}
	var scan LedgerScan
	if err := s.db.Where("chain = ?", chain).Limit(1).Find(&scan).Error; err != nil {
		return scan, fmt.Errorf("ledger scan span: %w", err)
	}
	return scan, nil
}

type ledgerAttrRow struct {
	EventID   uint64
	MessageID uint64
	Height    int64
	TimeStamp time.Time
	Phase     int
	Type      string
	Key       string
	Value     string
}

var (
	ledgerMessageTypes = []string{"coin_received", "coin_spent", "delegate", "unbond", "redelegate", "cancel_unbonding_delegation", "tokenize_shares", "redeem_shares", ledgerShareReward}
	ledgerBlockTypes   = []string{"coin_received", "coin_spent", "complete_unbonding"}
)

func groupLedgerRows(rows []ledgerAttrRow) []ledgerEvent {
	var out []ledgerEvent
	for _, r := range rows {
		if len(out) == 0 || out[len(out)-1].ID != r.EventID || out[len(out)-1].Phase != r.Phase {
			out = append(out, ledgerEvent{ID: r.EventID, Msg: r.MessageID, Height: r.Height, Time: r.TimeStamp, Phase: r.Phase, Type: r.Type})
		}
		e := &out[len(out)-1]
		e.Attrs = append(e.Attrs, ledgerAttr{Key: r.Key, Value: r.Value})
	}
	return out
}

// ledgerEvents loads every message and block event in (lo, hi] that names
// addr (and the wallet's own create_validator), with all their attributes,
// plus the wallet's redelegations, and the highest height of a redelegation
// that cannot be attributed.
func (s *Server) ledgerEvents(ids []int64, addr, operator string, lo, hi int64) ([]ledgerEvent, int64, error) {
	events, unmatched, err := s.ledgerStakeEvents(ids, addr, operator, lo, hi)
	return events, lastHeight(unmatched), err
}

// ledgerStakeEvents is ledgerEvents with each staking record that may be the
// wallet's but cannot be attributed returned as its own event, as
// attributeStakes gives it.
func (s *Server) ledgerStakeEvents(ids []int64, addr, operator string, lo, hi int64) ([]ledgerEvent, []ledgerEvent, error) {
	// A transaction's events are dated at its effective inclusion.
	rel, rp := s.effectiveRel()
	params := withParams(rp, map[string]any{qpAddr: addr, "op": operator, "types": ledgerMessageTypes, qpIDs: ids, "lo": lo, "hi": hi})
	msgQuery, blockQuery, redelQuery := s.ledgerQueries(rel)
	var msgRows []ledgerAttrRow
	if err := s.db.Raw(msgQuery, params).Scan(&msgRows).Error; err != nil {
		return nil, nil, fmt.Errorf("message events: %w", err)
	}
	var blockRows []ledgerAttrRow
	if err := s.db.Raw(blockQuery, withParams(params, map[string]any{"types": ledgerBlockTypes})).Scan(&blockRows).Error; err != nil {
		return nil, nil, fmt.Errorf("block events: %w", err)
	}
	var redelMsgs []uint64
	if err := s.db.Raw(redelQuery, params).Scan(&redelMsgs).Error; err != nil {
		return nil, nil, fmt.Errorf("redelegation messages: %w", err)
	}
	redelegations, unmatched, err := s.attributeStakeRows(redelMsgs, rel, rp, addr)
	if err != nil {
		return nil, nil, err
	}
	events, err := messageLedgerEvents(s.db, msgRows, addr, s.native.Denom)
	if err != nil {
		return nil, nil, err
	}
	blocks, err := delayedUnbonds(s.db, ids, groupLedgerRows(blockRows))
	if err != nil {
		return nil, nil, err
	}
	events = append(events, blocks...)
	events, err = s.withSettlement(ids, addr, operator, hi, events)
	if err != nil {
		return nil, nil, err
	}
	records, err := s.shareRecordEventsFor(rel, rp, ids, addr, lo, hi)
	if err != nil {
		return nil, nil, err
	}
	events = append(events, records...)
	return append(events, redelegations...), unmatched, nil
}

// shareRecordEventsFor reads, when addr is a 32-byte account, the
// tokenize_shares and redeem_shares events in (lo, hi] of the messages that
// name it, and gives it those of its own share record (shareRecordEvents).
func (s *Server) shareRecordEventsFor(rel string, rp map[string]any, ids []int64, addr string, lo, hi int64) ([]ledgerEvent, error) {
	if _, ok := moduleLength(addr); !ok {
		return nil, nil
	}
	if s.blockReads {
		got, err := windowShareRecordEvents(s.db, rel, rp, ids, []string{addr}, lo, hi)
		return got[addr], err
	}
	var rows []ledgerAttrRow
	if err := s.db.Raw(shareRecordQuery(rel), withParams(rp, map[string]any{qpAddr: addr, "types": lsmEventTypes, qpIDs: ids, "lo": lo, "hi": hi})).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("share record events: %w", err)
	}
	events := groupLedgerRows(rows)
	named := map[uint64]bool{}
	for _, ev := range events {
		named[ev.Msg] = true
	}
	return shareRecordEvents(addr, events, named), nil
}

// shareRecordQuery is shareRecordEventsFor's read: every tokenize_shares
// and redeem_shares event, dated at its transaction's effective inclusion in
// (@lo, @hi], of a message one of whose events names @addr.
func shareRecordQuery(rel string) string {
	// The messages that name the account come first, materialized, so the
	// planner starts from the attribute index and never scans every
	// tokenize_shares and redeem_shares event for the window.
	return `WITH named AS MATERIALIZED (
  SELECT DISTINCT me0.message_id FROM message_event_attributes a0
  JOIN message_events me0 ON me0.id = a0.message_event_id
  WHERE left(a0.value, 100) = left(@addr, 100) AND a0.value = @addr)
SELECT * FROM (` + datedBranches(`
SELECT me.id AS event_id, me.message_id, b.height, b.time_stamp, 1 AS phase, t.type, k.key, a.value, a.index AS attr_index
FROM named n
JOIN messages m ON m.id = n.message_id
JOIN message_events me ON me.message_id = m.id
JOIN message_event_types t ON t.id = me.message_event_type_id
JOIN txes x ON x.id = m.tx_id
{{BLOCK}}
JOIN message_event_attributes a ON a.message_event_id = me.id
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id
WHERE t.type IN @types
AND b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi {{OWN}}`, rel) + `) u
ORDER BY height, event_id, attr_index`
}

// ledgerQueries are ledgerStakeEvents' reads of a wallet's message events,
// block events and candidate unattributed staking messages in (@lo, @hi].
// The wallet's own create_validator is found from the messages that name the
// wallet (the account that creates a validator signs and sends the message),
// never from every attribute that names the operator, which for a large
// validator is millions of rows and ran past the statement limit. Those
// messages are read only when some event names the operator at all: every
// event of every message naming a busy account that runs no validator took
// over an hour. Each message is read once however often it names the wallet:
// a batched payout names its sender in a thousand events, and pairing every
// mention with every event is a million rows for one message.
func (s *Server) ledgerQueries(rel string) (msgQuery, blockQuery, redelQuery string) {
	ownBranch, _, _ := strings.Cut(datedBranches(`
SELECT me.id AS event_id, me.message_id, b.height, b.time_stamp, 1 AS phase, t.type, k.key, a.value, a.index AS attr_index
FROM message_events me
JOIN message_event_types t ON t.id = me.message_event_type_id
JOIN messages m ON m.id = me.message_id
JOIN txes x ON x.id = m.tx_id
{{BLOCK}}
JOIN message_event_attributes a ON a.message_event_id = me.id
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id
WHERE {{HIT}}
AND (t.type IN @types OR t.type = 'create_validator')
AND b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi {{OWN}}`, rel, `me.id IN (
  SELECT a0.message_event_id FROM message_event_attributes a0
  WHERE left(a0.value, 100) = left(@addr, 100) AND a0.value = @addr
  UNION
  SELECT me1.id FROM (SELECT DISTINCT me0.message_id FROM message_event_attributes a1
    JOIN message_events me0 ON me0.id = a1.message_event_id
    WHERE left(a1.value, 100) = left(@addr, 100) AND a1.value = @addr) named
  JOIN message_events me1 ON me1.message_id = named.message_id
  JOIN message_event_types t1 ON t1.id = me1.message_event_type_id
  WHERE t1.type = 'create_validator'
  AND EXISTS (SELECT 1 FROM message_event_attributes a2 WHERE a2.message_event_id = me1.id AND a2.value = @op)
  AND EXISTS (SELECT 1 FROM message_event_attributes a3 WHERE left(a3.value, 100) = left(@op, 100) AND a3.value = @op))`, ``), datedBranchSeparator)
	msgQuery = `SELECT * FROM (` + ownBranch + datedBranchSeparator + placedMessageEvents(rel) + `) u
ORDER BY height, event_id, attr_index`
	blockQuery = `
SELECT be.id AS event_id, b.height, b.time_stamp, CASE WHEN be.lifecycle_position = 0 THEN 0 ELSE 2 END AS phase, t.type, k.key, a.value
FROM block_events be
JOIN block_event_types t ON t.id = be.block_event_type_id
JOIN blocks b ON b.id = be.block_id
JOIN block_event_attributes a ON a.block_event_id = be.id
JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id
WHERE be.id IN (
  SELECT a0.block_event_id FROM block_event_attributes a0
  WHERE left(a0.value, 100) = left(@addr, 100) AND a0.value = @addr)
AND t.type IN @types
AND b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi
ORDER BY b.height, be.id, a.index`
	// Only messages with a staking event that does not name its delegator,
	// whose delegators include the wallet or are not named at all, are read:
	// attributeRedelegations adds nothing and refuses nothing for any other.
	redelQuery = `WITH cand AS MATERIALIZED (SELECT DISTINCT message_id FROM (` + datedBranches(`
SELECT me0.message_id FROM message_events me0
JOIN message_event_types t0 ON t0.id = me0.message_event_type_id
JOIN messages m ON m.id = me0.message_id
JOIN txes x ON x.id = m.tx_id
{{BLOCK}}
WHERE {{HIT}} AND t0.type IN ('withdraw_rewards', 'message')
AND b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi
AND EXISTS (`+unnamedStakingEvent("me0.message_id")+`) {{OWN}}`, rel,
		`me0.id IN (SELECT a0.message_event_id FROM message_event_attributes a0 WHERE left(a0.value, 100) = left(@addr, 100) AND a0.value = @addr)`,
		`EXISTS (SELECT 1 FROM message_event_attributes a0 WHERE a0.message_event_id = me0.id AND a0.value = @addr)`) + `) u)
SELECT message_id FROM cand c WHERE ` + walletStakeMessage("c")
	if s.blockReads {
		msgQuery, blockQuery, redelQuery = blockReadQueries(rel)
	}
	return msgQuery, blockQuery, redelQuery
}

// placedMessageEvents is ledgerQueries' message event read for the few
// transactions an effective inclusion dates at another block. It starts from
// those transactions and reads down to their events' attributes by id, one
// at a time: left to choose, the planner scans the whole attribute table
// under a commission run's work_mem, over 15 minutes for one wallet.
func placedMessageEvents(rel string) string {
	return `
SELECT me.id AS event_id, me.message_id, v.height, v.time_stamp, 1 AS phase, t.type, k.key, a.value, a.index AS attr_index
FROM (WITH moved AS MATERIALIZED (
    SELECT p.tx_id, b.height, b.time_stamp FROM ` + rel + ` p
    JOIN LATERAL (SELECT x.block_id FROM txes x WHERE x.id = p.tx_id OFFSET 0) x ON p.block_id <> x.block_id
    JOIN LATERAL (SELECT b.chain_id, b.height, b.time_stamp FROM blocks b WHERE b.id = p.block_id OFFSET 0) b ON true
    WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi
  ) SELECT * FROM moved) v
JOIN LATERAL (SELECT m.id FROM messages m WHERE m.tx_id = v.tx_id OFFSET 0) m ON true
JOIN LATERAL (SELECT me.id, me.message_id, me.message_event_type_id FROM message_events me WHERE me.message_id = m.id OFFSET 0) me ON true
JOIN message_event_types t ON t.id = me.message_event_type_id AND (t.type IN @types OR t.type = 'create_validator')
JOIN LATERAL (SELECT bool_or(h.value = @addr) AS named, bool_or(h.value = @op) AS operated
    FROM message_event_attributes h WHERE h.message_event_id = me.id) hit
  ON hit.named OR (t.type = 'create_validator' AND hit.operated)
JOIN LATERAL (SELECT a.value, a.index, a.message_event_attribute_key_id FROM message_event_attributes a WHERE a.message_event_id = me.id OFFSET 0) a ON true
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id`
}

// unnamedStakingEvent is a subquery on the message msg's redelegate,
// delegate and unbond events that carry no delegator attribute: the only
// events attributeRedelegations attributes or refuses on. A record without a
// delegator never shares an event with one that has it, since one SDK wrote
// the message.
func unnamedStakingEvent(msg string) string {
	return `SELECT 1 FROM message_events r JOIN message_event_types rt ON rt.id = r.message_event_type_id
            WHERE r.message_id = ` + msg + ` AND rt.type IN ('redelegate', 'delegate', 'unbond')
            AND NOT EXISTS (SELECT 1 FROM message_event_attributes ra
              JOIN message_event_attribute_keys rk ON rk.id = ra.message_event_attribute_key_id
              WHERE ra.message_event_id = r.id AND rk.key = 'delegator')`
}

// walletStakeMessage is a condition on the message of ev: its delegators, as
// attributeRedelegations reads them, include @addr, or it names none. The
// delegators are the withdraw_rewards delegators and the sender right after
// module=staking in a message event (the next attribute by index, as
// stakingMessageSenders reads it). A message whose delegators are all others
// (an authz exec a wallet sends for its granters) gives @addr no event and no
// refusal, so it is not read. It is one scalar subquery on the message's own
// events, applied to the materialized candidate messages, so it runs once per
// candidate on the message and attribute indexes.
func walletStakeMessage(ev string) string {
	return `(SELECT coalesce(bool_or(d.delegator = @addr), false) OR NOT coalesce(bool_or(d.delegator <> ''), false) FROM (
    SELECT CASE
      WHEN wt.type = 'withdraw_rewards' AND wk.key = 'delegator' THEN wa.value
      WHEN wt.type = 'message' AND wk.key = 'module' AND wa.value = 'staking'
        AND lead(wk.key) OVER w = 'sender' THEN lead(wa.value) OVER w
    END AS delegator
    FROM message_events we
    JOIN message_event_types wt ON wt.id = we.message_event_type_id
    JOIN message_event_attributes wa ON wa.message_event_id = we.id
    JOIN message_event_attribute_keys wk ON wk.id = wa.message_event_attribute_key_id
    WHERE we.message_id = ` + ev + `.message_id AND wt.type IN ('withdraw_rewards', 'message')
    WINDOW w AS (PARTITION BY we.id ORDER BY wa.index)) d)`
}

// redelegationRowsQuery is redelegationRows' read of one chunk @msgs. The
// messages are dated first, then each one's events and each event's
// attributes are read by id. The materialized steps and lateral reads keep
// the planner from hashing the attribute table.
func redelegationRowsQuery(rel string) string {
	return `
WITH dated AS MATERIALIZED (` + datedBranches(`
SELECT m.id AS message_id, b.height, b.time_stamp
FROM messages m
JOIN txes x ON x.id = m.tx_id
{{BLOCK}}
WHERE m.id IN @msgs {{OWN}}`, rel) + `
), ev AS MATERIALIZED (
  SELECT e.id, d.message_id, d.height, d.time_stamp, e.index, e.type FROM dated d
  CROSS JOIN LATERAL (
    SELECT me.id, me.index, t.type FROM message_events me
    JOIN message_event_types t ON t.id = me.message_event_type_id
    WHERE me.message_id = d.message_id AND t.type IN ('redelegate', 'delegate', 'unbond', 'withdraw_rewards', 'message', 'transfer')
    OFFSET 0
  ) e
)
SELECT ev.id AS event_id, ev.message_id, ev.height, ev.time_stamp, 1 AS phase, ev.type, k.key, a.value, ev.index AS event_index, a.index AS attr_index
FROM ev
CROSS JOIN LATERAL (
  SELECT a.index, a.message_event_attribute_key_id, a.value FROM message_event_attributes a
  WHERE a.message_event_id = ev.id
  OFFSET 0
) a
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id`
}

// stakeAttrRow is one row of redelegationRowsQuery with the event and
// attribute indexes it is ordered by.
type stakeAttrRow struct {
	EventID    uint64
	MessageID  uint64
	Height     int64
	TimeStamp  time.Time
	Phase      int
	Type       string
	Key        string
	Value      string
	EventIndex int64
	AttrIndex  int64
}

// readStakeRows runs redelegationRowsQuery for msgs and returns its rows in
// height, message, event and attribute order. The query leaves the order to
// this sort: a chunk of a large staking wallet is tens of megabytes, which
// Postgres would sort on disk.
func (s *Server) readStakeRows(msgs []uint64, rel string, rp map[string]any) ([]ledgerAttrRow, error) {
	var part []stakeAttrRow
	if err := s.db.Raw(redelegationRowsQuery(rel),
		withParams(rp, map[string]any{"msgs": msgs})).
		Scan(&part).Error; err != nil {
		return nil, err
	}
	sort.Slice(part, func(i, j int) bool {
		a, b := &part[i], &part[j]
		switch {
		case a.Height != b.Height:
			return a.Height < b.Height
		case a.MessageID != b.MessageID:
			return a.MessageID < b.MessageID
		case a.EventIndex != b.EventIndex:
			return a.EventIndex < b.EventIndex
		case a.EventID != b.EventID:
			return a.EventID < b.EventID
		}
		return a.AttrIndex < b.AttrIndex
	})
	rows := make([]ledgerAttrRow, len(part))
	for i := range part {
		r := &part[i]
		rows[i] = ledgerAttrRow{EventID: r.EventID, MessageID: r.MessageID, Height: r.Height, TimeStamp: r.TimeStamp, Phase: r.Phase, Type: r.Type, Key: r.Key, Value: r.Value}
	}
	return rows, nil
}

// redelegationRows reads the redelegate, delegate, unbond, withdraw_rewards,
// message and transfer events of the messages msgs, in height, message, event and attribute order. The
// messages are read in chunks, since a wallet can name more than one
// statement may bind. Each message's rows come whole from one chunk, so a
// stable sort by height and message restores the order of a single read.
func (s *Server) redelegationRows(msgs []uint64, rel string, rp map[string]any) ([]ledgerAttrRow, error) {
	var rows []ledgerAttrRow
	if err := inChunks(msgs, func(chunk []uint64) error {
		part, err := s.readStakeRows(chunk, rel, rp)
		if err != nil {
			return fmt.Errorf("redelegation events: %w", err)
		}
		rows = append(rows, part...)
		return nil
	}); err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Height != rows[j].Height {
			return rows[i].Height < rows[j].Height
		}
		return rows[i].MessageID < rows[j].MessageID
	})
	return rows, nil
}

// stakeRowsChunk is how many candidate messages attributeStakeRows reads at
// a time: an authz exec before Gaia v15 can carry hundreds of rows.
const stakeRowsChunk = 500

// stakeRun is one message's rows at one height in the single read's order.
type stakeRun struct {
	height int64
	msg    uint64
}

// attributeStakeRows is attributeStakes over redelegationRows(msgs), read
// chunk by chunk so that only one chunk's rows are held at a time. In the
// single read, attributeStakes takes each run of one message's rows as a
// group. A message dated once is a group of its own there, so its rows are
// attributed with their chunk. Whether the datings of a message dated more
// than once form one group depends on the rows of other chunks between
// them, so its rows are kept until every chunk is read and then grouped as
// the single read's order groups them. What each group gives is then put in
// that order, by height and message, as the single read returns it.
func (s *Server) attributeStakeRows(msgs []uint64, rel string, rp map[string]any, addr string) ([]ledgerEvent, []ledgerEvent, error) {
	size := stakeRowsChunk
	if s.stakeChunk > 0 {
		size = s.stakeChunk
	}
	var out, unmatched, got, left []ledgerEvent
	var runs []stakeRun
	var held []ledgerAttrRow
	for start := 0; start < len(msgs); start += size {
		part, err := s.readStakeRows(msgs[start:min(start+size, len(msgs))], rel, rp)
		if err != nil {
			return nil, nil, fmt.Errorf("redelegation events: %w", err)
		}
		at, multi := map[uint64]int64{}, map[uint64]bool{}
		for i, r := range part {
			if i == 0 || r.Height != part[i-1].Height || r.MessageID != part[i-1].MessageID {
				runs = append(runs, stakeRun{r.Height, r.MessageID})
			}
			if h, ok := at[r.MessageID]; ok && h != r.Height {
				multi[r.MessageID] = true
			}
			at[r.MessageID] = r.Height
		}
		once := part[:0:0]
		for _, r := range part {
			if multi[r.MessageID] {
				held = append(held, r)
			} else {
				once = append(once, r)
			}
		}
		got, left = attributeStakes(once, addr)
		out, unmatched = append(out, got...), append(unmatched, left...)
	}
	if len(held) > 0 {
		byRun := func(rs []stakeRun) {
			sort.SliceStable(rs, func(i, j int) bool {
				if rs[i].height != rs[j].height {
					return rs[i].height < rs[j].height
				}
				return rs[i].msg < rs[j].msg
			})
		}
		byRun(runs)
		// A run joins the group before it when the single read puts it
		// right after a run of the same message.
		group := make(map[stakeRun]int, len(runs))
		for i, r := range runs {
			if i > 0 && runs[i-1].msg == r.msg {
				group[r] = group[runs[i-1]]
			} else {
				group[r] = i
			}
		}
		sort.SliceStable(held, func(i, j int) bool {
			if held[i].Height != held[j].Height {
				return held[i].Height < held[j].Height
			}
			return held[i].MessageID < held[j].MessageID
		})
		for start := 0; start < len(held); {
			g := group[stakeRun{held[start].Height, held[start].MessageID}]
			end := start + 1
			for end < len(held) && group[stakeRun{held[end].Height, held[end].MessageID}] == g {
				end++
			}
			got, left = attributeStakes(held[start:end], addr)
			out, unmatched = append(out, got...), append(unmatched, left...)
			start = end
		}
	}
	return singleReadOrder(out), singleReadOrder(unmatched), nil
}

// singleReadOrder sorts what attributeStakes gave, group by group, into the
// order of the single read: by height, then message, each run's events
// keeping their order.
func singleReadOrder(evs []ledgerEvent) []ledgerEvent {
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].Height != evs[j].Height {
			return evs[i].Height < evs[j].Height
		}
		return evs[i].Msg < evs[j].Msg
	})
	return evs
}

// attributeRedelegations gives the wallet the staking events that do not name
// their delegator: every redelegate event, and the delegate and unbond events
// of SDKs before Gaia v15. The delegator is read from the same message: the
// delegators its withdraw_rewards events name, or the sender of its staking
// message event on SDKs that leave the delegator off those too. A message
// with one such delegator is that delegator's. In one with several (an authz
// exec for many granters), an event is matched to the reward withdrawal from
// its (source) validator that precedes it. The highest height of an event
// that may be the wallet's but cannot be matched is returned, so dates before
// it are refused. Events that name their delegator are read with the
// wallet's other events and skipped here.
func attributeRedelegations(rows []ledgerAttrRow, addr string) ([]ledgerEvent, int64) {
	out, unnamed := attributeStakes(rows, addr)
	return out, lastHeight(unnamed)
}

// lastHeight is the highest height of events, 0 for none.
func lastHeight(events []ledgerEvent) int64 {
	var h int64
	for _, ev := range events {
		h = max(h, ev.Height)
	}
	return h
}

// attributeStakes is attributeRedelegations with each record that may be the
// wallet's but cannot be matched returned as its own event, in the form it
// would take as the wallet's, for settleUnnamedStakes to settle from chain
// state.
func attributeStakes(rows []ledgerAttrRow, addr string) ([]ledgerEvent, []ledgerEvent) {
	var out, unmatched []ledgerEvent
	for start := 0; start < len(rows); {
		end := start
		for end < len(rows) && rows[end].MessageID == rows[start].MessageID {
			end++
		}
		events := groupLedgerRows(rows[start:end])
		start = end
		delegators := map[string]bool{}
		paid := unbondPaid(events)
		var unnamed []ledgerEvent
		for _, ev := range events {
			switch ev.Type {
			case "withdraw_rewards":
				for _, rec := range ev.records() {
					if rec["delegator"] != "" {
						delegators[rec["delegator"]] = true
					}
				}
			case "message":
				for _, d := range stakingMessageSenders(ev.Attrs) {
					delegators[d] = true
				}
			case "redelegate", "delegate", "unbond":
				for _, rec := range ev.records() {
					if rec["delegator"] == "" {
						unnamed = append(unnamed, ownedEvent(ev, rec, paid, addr))
					}
				}
			}
		}
		if len(delegators) == 0 {
			// The message names the wallet, but nothing in it says whose
			// stake moved: refuse rather than guess either way.
			unmatched = append(unmatched, unnamed...)
			continue
		}
		if !delegators[addr] {
			continue
		}
		withdrawn := map[string]map[string]bool{}
		for _, ev := range events {
			switch ev.Type {
			case "withdraw_rewards":
				for _, rec := range ev.records() {
					if rec["delegator"] != "" {
						if withdrawn[rec["validator"]] == nil {
							withdrawn[rec["validator"]] = map[string]bool{}
						}
						withdrawn[rec["validator"]][rec["delegator"]] = true
					}
				}
			case "redelegate", "delegate", "unbond":
				var attrs []ledgerAttr
				for _, rec := range ev.records() {
					if rec["delegator"] != "" {
						continue
					}
					validator := rec["validator"]
					if ev.Type == "redelegate" {
						validator = rec["source_validator"]
					}
					owner := ""
					if len(delegators) == 1 {
						owner = addr
					} else if w := withdrawn[validator]; len(w) == 1 {
						for d := range w {
							owner = d
						}
					}
					if owner == "" {
						unmatched = append(unmatched, ownedEvent(ev, rec, paid, addr))
						continue
					}
					withdrawn = map[string]map[string]bool{}
					if owner != addr {
						continue
					}
					attrs = append(attrs, ownedEvent(ev, rec, paid, addr).Attrs...)
				}
				if len(attrs) > 0 {
					out = append(out, ledgerEvent{ID: ev.ID, Msg: ev.Msg, Height: ev.Height, Time: ev.Time, Phase: ev.Phase, Type: ev.Type, Attrs: attrs})
				}
			}
		}
	}
	return out, unmatched
}

// ownedEvent is the record rec of the staking event ev as the wallet's own:
// its attributes with the wallet as delegator. paid is the message's
// unbondPaid.
func ownedEvent(ev ledgerEvent, rec map[string]string, paid, addr string) ledgerEvent {
	own := map[string]string{}
	for k, v := range rec {
		own[k] = v
	}
	if ev.Type == "unbond" {
		// The event names the tokens asked for, which fix the shares taken;
		// the paid amount is what the unbonding entry holds.
		own["requested"] = own["amount"]
		if paid != "" {
			own["amount"] = paid
		}
	}
	var attrs []ledgerAttr
	for _, k := range []string{"validator", "source_validator", "destination_validator", "amount", "requested", "new_shares", "completion_time"} {
		if v, ok := own[k]; ok {
			attrs = append(attrs, ledgerAttr{Key: k, Value: v})
		}
	}
	attrs = append(attrs, ledgerAttr{Key: "delegator", Value: addr})
	return ledgerEvent{ID: ev.ID, Msg: ev.Msg, Height: ev.Height, Time: ev.Time, Phase: ev.Phase, Type: ev.Type, Attrs: attrs}
}

// unbondPaid is the tokens a message's one undelegation moved into the
// unbonding pool, or "" when that is not certain. Before Gaia v15 the unbond
// event names the amount the delegator asked for; the unbonding entry holds
// the tokens its shares were worth, rounded down, which can be less. The
// bonded pool's transfer to the not-bonded pool in the same message carries
// that amount, when the validator is bonded and the message holds one
// undelegation and one such transfer. Gaia v15 and later name the paid amount
// on the event itself.
func unbondPaid(events []ledgerEvent) string {
	bonded, notBonded := moduleAccount(stakingtypes.BondedPoolName), moduleAccount(stakingtypes.NotBondedPoolName)
	unbonds, transfers := 0, []string{}
	for _, ev := range events {
		for _, rec := range ev.records() {
			switch {
			case ev.Type == "unbond":
				unbonds++
			case ev.Type == "transfer" && rec["sender"] == bonded && rec["recipient"] == notBonded && rec["amount"] != "":
				transfers = append(transfers, rec["amount"])
			}
		}
	}
	if unbonds != 1 || len(transfers) != 1 || bonded == "" || notBonded == "" {
		return ""
	}
	return transfers[0]
}

// moduleAccount is a module's account address, or "" when it cannot be formed.
func moduleAccount(name string) string {
	a, err := sdk.Bech32ifyAddressBytes(sdk.GetConfig().GetBech32AccountAddrPrefix(), authtypes.NewModuleAddress(name))
	if err != nil {
		return ""
	}
	return a
}

// stakingMessageSenders is the delegators a staking message event names. The
// staking module emits module=staking followed by sender=<delegator>; SDK
// 0.42 to 0.45 merge every message event of a message into one, so other
// modules' senders (the distribution module paying out rewards, for one) sit
// in the same event and only the sender right after module=staking is the
// delegator's.
func stakingMessageSenders(attrs []ledgerAttr) []string {
	var out []string
	for i := 0; i+1 < len(attrs); i++ {
		if attrs[i].Key == "module" && attrs[i].Value == "staking" && attrs[i+1].Key == "sender" && attrs[i+1].Value != "" {
			out = append(out, attrs[i+1].Value)
		}
	}
	return out
}

type ledgerFeeRow struct {
	TxID     uint
	Hash     string
	Height   int64
	Code     int64
	Denom    string
	Amount   string
	Resolved bool
	Charged  string
}

// ledgerFees loads the fees addr paid in (lo, hi]: the fees of its own
// transactions that no fee grant covered, and those of transactions its fee
// grants paid for. A fee in tax_fee_payer_moves is its true payer's, not the
// stored payer's. A successful transaction paid its declared fee. A failed
// one paid what its block results show; ones not yet recorded are read from
// the node, and the count still unknown is returned.
func (s *Server) ledgerFees(chain string, ids []int64, addr string, lo, hi int64, node *ledgerNode) ([]ledgerFee, int, error) {
	var rows []ledgerFeeRow
	// A row with an effective inclusion pays as that inclusion did: at its
	// block, with its outcome and through its fee grant.
	rel, rp := s.effectiveRel()
	moves, mp := s.feeMovesRel()
	prefix, payer, granted, moved := "", `fees f
  JOIN addresses ad ON ad.id = f.payer_address_id
  WHERE ad.address = @addr`, `tax_fee_grants g
  JOIN fees f ON f.tx_id = g.tx_id
  WHERE g.granter = @addr`, moves+` mv
  JOIN addresses ad ON ad.id = mv.payer_id
  JOIN fees f ON f.tx_id = mv.tx_id AND f.payer_address_id = mv.indexed_payer_id
  WHERE ad.address = @addr`
	if s.blockReads {
		// A repair checks one block at a time, and some wallets it names have
		// paid over a million fees, so the fees are read from the window's
		// transactions instead of from the payer.
		prefix = `WITH w AS MATERIALIZED (SELECT tx_id FROM ` + windowTxs(rel) + ` wt),
payer AS MATERIALIZED (SELECT id FROM addresses WHERE address = @addr)
`
		payer = `w
  JOIN fees f ON f.tx_id = w.tx_id
  WHERE f.payer_address_id IN (SELECT id FROM payer)`
		granted = `w
  JOIN tax_fee_grants g ON g.tx_id = w.tx_id
  JOIN fees f ON f.tx_id = g.tx_id
  WHERE g.granter = @addr`
		moved = `w
  JOIN ` + moves + ` mv ON mv.tx_id = w.tx_id
  JOIN fees f ON f.tx_id = mv.tx_id AND f.payer_address_id = mv.indexed_payer_id
  WHERE mv.payer_id IN (SELECT id FROM payer)`
	}
	// A moved fee leaves its stored payer for its true payer; a fee grant
	// still decides before either.
	unmoved := ` AND NOT EXISTS (SELECT 1 FROM ` + moves + ` mx WHERE mx.tx_id = f.tx_id AND mx.indexed_payer_id = f.payer_address_id)`
	ungranted := ` AND NOT EXISTS (SELECT 1 FROM tax_fee_grants g WHERE g.tx_id = f.tx_id)
  AND NOT EXISTS (SELECT 1 FROM ` + rel + ` pg WHERE pg.tx_id = f.tx_id AND pg.granter <> '')`
	if err := s.db.Raw(prefix+`SELECT * FROM (`+datedBranches(`
SELECT x.id AS tx_id, x.hash, b.height, COALESCE(p.code, x.code) AS code, d.base AS denom, f.amount::text AS amount,
       (p.tx_id IS NOT NULL OR o.tx_id IS NOT NULL) AS resolved,
       CASE WHEN p.tx_id IS NOT NULL THEN p.charged ELSE COALESCE(o.charged, '') END AS charged
FROM (
  SELECT f.tx_id, f.denomination_id, f.amount FROM `+payer+ungranted+unmoved+`
  UNION ALL
  SELECT f.tx_id, f.denomination_id, f.amount FROM `+moved+ungranted+`
  UNION ALL
  SELECT f.tx_id, f.denomination_id, f.amount FROM `+granted+`
  UNION ALL
  SELECT f.tx_id, f.denomination_id, f.amount FROM `+rel+` pg
  JOIN fees f ON f.tx_id = pg.tx_id
  WHERE pg.granter = @addr AND NOT EXISTS (SELECT 1 FROM tax_fee_grants g WHERE g.tx_id = pg.tx_id)
) f
JOIN txes x ON x.id = f.tx_id
{{BLOCK}}
{{P}}
JOIN denoms d ON d.id = f.denomination_id
LEFT JOIN tax_failed_tx_fees o ON o.tx_id = x.id
WHERE b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi {{OWN}}`, rel)+`) u
ORDER BY height, tx_id`,
		withParams(rp, mp, map[string]any{qpAddr: addr, qpIDs: ids, "lo": lo, "hi": hi})).
		Scan(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("fees: %w", err)
	}
	var out []ledgerFee
	failed := map[uint]ledgerFeeRow{}
	for _, r := range rows {
		if r.Code == 0 {
			amt, err := parseInt(r.Amount)
			if err != nil {
				return nil, 0, err
			}
			out = append(out, ledgerFee{Height: r.Height, Coins: sdk.NewCoins(sdk.NewCoin(r.Denom, sdk.NewIntFromBigInt(amt)))})
			continue
		}
		failed[r.TxID] = r
	}
	var pending []ledgerFeeRow
	for _, r := range failed {
		if !r.Resolved {
			pending = append(pending, r)
		}
	}
	// A repair run's preview never records fee outcomes.
	if len(pending) > 0 && node != nil && s.preview == nil {
		resolved, outage, err := s.resolveFailedFees(chain, pending, node)
		if err != nil {
			return nil, 0, err
		}
		if len(resolved) < len(pending) && outage != nil {
			// A fee outcome left unknown only because the node could not
			// answer is an outage, never an unknown fee.
			return nil, 0, fmt.Errorf("failed transaction fee outcomes: %w", outage)
		}
		for id, charged := range resolved {
			r := failed[id]
			r.Resolved, r.Charged = true, charged
			failed[id] = r
		}
	}
	unknown := 0
	for _, r := range failed {
		if !r.Resolved {
			unknown++
			continue
		}
		if r.Charged == "" {
			continue
		}
		coins, err := ledgerCoins(r.Charged, s.native.Denom)
		if err != nil {
			return nil, 0, fmt.Errorf("charged fee of tx %d: %w", r.TxID, err)
		}
		out = append(out, ledgerFee{Height: r.Height, Coins: coins})
	}
	return out, unknown, nil
}

// resolveFailedFees reads failed transactions' fee outcomes from the node's
// block results and records them. A block it cannot read leaves its outcomes
// unknown, except on a balance rebuild's reader, where a read that failed in
// transport is returned as err so the walk is repeated. outage is the first
// read that failed because the node could not answer, if any; a block the
// node has pruned is its lasting answer, not an outage, so those outcomes
// stay unknown and the wallet's days before them are stored incomplete.
func (s *Server) resolveFailedFees(chain string, rows []ledgerFeeRow, node *ledgerNode) (out map[uint]string, outage error, err error) {
	byHeight := map[int64][]ledgerFeeRow{}
	for _, r := range rows {
		byHeight[r.Height] = append(byHeight[r.Height], r)
	}
	out = map[uint]string{}
	for h, rs := range byHeight {
		charges, err := node.failedTxCharges(h, chainParam(chain) == apiMainnet && h < hubFailedTxEventsFrom)
		if err != nil {
			if s.rebuildStrict != nil && rebuildTransient(err) {
				return nil, nil, fmt.Errorf("failed transaction fees at height %d: %w", h, err)
			}
			if outage == nil && nodeOutage(err) && !nodeBlockNotHeld(err) {
				outage = err
			}
			continue
		}
		for _, r := range rs {
			charged, ok := charges[strings.ToUpper(r.Hash)]
			if !ok {
				continue
			}
			if !s.readOnlyLedger {
				if err := s.db.Transaction(func(tx *gorm.DB) error {
					return recordFailedTxFees(tx, []FailedTxFee{{TxID: r.TxID, Charged: charged}}, 1)
				}); err != nil {
					continue
				}
			}
			out[r.TxID] = charged
		}
	}
	return out, outage, nil
}

// SweepFailedTxFees records fee outcomes for failed transactions in the
// newest blocks while the node still keeps their block results.
func (s *Server) SweepFailedTxFees(chain string, depth int64, logf func(string, ...any)) {
	node, err := newLedgerNode()
	if err != nil {
		return
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return
	}
	latest, err := node.latestHeight()
	if err != nil {
		logf("failed-fee sweep: node height: %v", err)
		return
	}
	var rows []ledgerFeeRow
	if err := s.db.Raw(`
SELECT DISTINCT x.id AS tx_id, x.hash, b.height
FROM txes x
JOIN blocks b ON b.id = x.block_id
JOIN fees f ON f.tx_id = x.id
LEFT JOIN tax_failed_tx_fees o ON o.tx_id = x.id
WHERE b.chain_id IN @ids AND b.height > @lo AND x.code <> 0 AND o.tx_id IS NULL`,
		map[string]any{qpIDs: ids, "lo": latest - depth}).Scan(&rows).Error; err != nil {
		logf("failed-fee sweep: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	done, _, _ := s.resolveFailedFees(chain, rows, node)
	logf("failed-fee sweep: recorded %d of %d failed transactions", len(done), len(rows))
}

// StartBalanceLedgerSweeper keeps the failed-transaction fee table, the index
// holes and the recorded validator set current.
func (s *Server) StartBalanceLedgerSweeper(chain string, every time.Duration, logf func(string, ...any)) {
	go func() {
		for {
			s.SweepFailedTxFees(chain, 50000, logf)
			if ids, err := s.chainRowIDs(chain); err == nil {
				s.SweepIndexScan(chain, ids, 2000, logf)
				if node, err := newLedgerNode(); err == nil {
					s.SweepValidatorRates(chain, ids, node, 3, logf)
				}
				if n, err := s.clearIndexHoles(chain, ids); err != nil {
					logf("index hole sweep: %v", err)
				} else if n > 0 {
					logf("index hole sweep: %d blocks now fully indexed", n)
				}
			}
			if node, err := newLedgerNode(); err == nil {
				if h, err := node.latestHeight(); err == nil {
					if err := s.recordValidators(node, h); err != nil {
						logf("validator record: %v", err)
					}
				}
			}
			time.Sleep(every)
		}
	}()
}

// consensusOperators maps consensus addresses to operators from the validator
// set at height, plus validators recorded earlier that have since been removed.
func (s *Server) consensusOperators(node *ledgerNode, height int64) (map[string]string, error) {
	cons, err := node.consensusOperators(height)
	if err != nil {
		return nil, fmt.Errorf("validator set: %w", err)
	}
	var known []ValidatorConsensus
	if err := s.db.Find(&known).Error; err != nil {
		return nil, fmt.Errorf("recorded validators: %w", err)
	}
	for _, k := range known {
		if _, ok := cons[k.ConsAddress]; !ok {
			cons[k.ConsAddress] = k.Operator
		}
	}
	return cons, nil
}

// recordValidators keeps the consensus addresses of the validator set at
// height, so slashes stay attributable after a validator is removed.
func (s *Server) recordValidators(node *ledgerNode, height int64) error {
	cons, err := node.consensusOperators(height)
	if err != nil {
		return err
	}
	rows := make([]ValidatorConsensus, 0, len(cons))
	for c, op := range cons {
		rows = append(rows, ValidatorConsensus{ConsAddress: c, Operator: op})
	}
	if len(rows) == 0 {
		return nil
	}
	return s.db.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 500).Error
}

// ledgerSlashes loads validator slashes in (lo, hi], refusing the window
// when a slash there cannot be matched to an operator and might be one of the
// validators touched.
func (s *Server) ledgerSlashes(ids []int64, lo, hi int64, node *ledgerNode, anchor int64, touched map[string]bool) ([]ledgerSlash, error) {
	ws, err := s.windowSlashes(ids, lo, hi, node, anchor)
	if err != nil {
		return nil, err
	}
	if reason := ws.refusal(lo, touched); reason != "" {
		return nil, balanceIncomplete{reason}
	}
	return ws.above(lo), nil
}

// unmappedSlash is a slash whose consensus address no known operator has.
type unmappedSlash struct {
	Height  int64
	Address string
}

// slashWindow is every slash in a window, in event order: those matched to
// an operator and those that could not be, with the operators that are
// matched.
type slashWindow struct {
	slashes  []ledgerSlash
	unmapped []unmappedSlash
	mapped   map[string]bool
}

// windowSlashes loads validator slashes in (lo, hi]. Slash events are found
// by their reason attribute, which the attribute value index covers.
func (s *Server) windowSlashes(ids []int64, lo, hi int64, node *ledgerNode, anchor int64) (slashWindow, error) {
	reasons := []string{"missing_signature", "double_sign"}
	var rows []ledgerAttrRow
	if err := s.db.Raw(`
SELECT be.id AS event_id, b.height, b.time_stamp, 0 AS phase, t.type, k.key, a.value
FROM block_events be
JOIN block_event_types t ON t.id = be.block_event_type_id
JOIN blocks b ON b.id = be.block_id
JOIN block_event_attributes a ON a.block_event_id = be.id
JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id
WHERE be.id IN (
  SELECT a0.block_event_id FROM block_event_attributes a0
  WHERE left(a0.value, 100) IN @reasons AND a0.value IN @reasons)
AND t.type = 'slash' AND b.chain_id IN @ids AND b.height > @lo AND b.height <= @hi
ORDER BY b.height, be.id, a.index`,
		map[string]any{"reasons": reasons, qpIDs: ids, "lo": lo, "hi": hi}).Scan(&rows).Error; err != nil {
		return slashWindow{}, fmt.Errorf("slashes: %w", err)
	}
	if len(rows) == 0 {
		return slashWindow{}, nil
	}
	cons, err := s.consensusOperators(node, anchor)
	if err != nil {
		return slashWindow{}, err
	}
	out := slashWindow{mapped: map[string]bool{}}
	for _, op := range cons {
		out.mapped[op] = true
	}
	downtime, doubleSign, err := node.slashFractions(anchor)
	if err != nil {
		return slashWindow{}, fmt.Errorf("slashing params: %w", err)
	}
	for _, ev := range groupLedgerRows(rows) {
		for _, rec := range ev.records() {
			op, ok := cons[rec["address"]]
			if !ok {
				out.unmapped = append(out.unmapped, unmappedSlash{Height: ev.Height, Address: rec["address"]})
				continue
			}
			sl := ledgerSlash{Height: ev.Height, Validator: op, Fraction: downtime}
			if rec["reason"] == "double_sign" {
				sl.Fraction, sl.DoubleSign = doubleSign, true
			}
			out.slashes = append(out.slashes, sl)
		}
	}
	return out, nil
}

// above is the matched slashes above lo.
func (w slashWindow) above(lo int64) []ledgerSlash {
	var out []ledgerSlash
	for _, sl := range w.slashes {
		if sl.Height > lo {
			out = append(out, sl)
		}
	}
	return out
}

// refusal is why a walk down to lo cannot use the window's slashes, or "".
// Consensus addresses map one to one onto operators, so an unknown one cannot
// be a validator the wallet touched when every validator it touched is
// mapped. A nil touched stands for every validator.
func (w slashWindow) refusal(lo int64, touched map[string]bool) string {
	for _, u := range w.unmapped {
		if u.Height <= lo {
			continue
		}
		reason := fmt.Sprintf("slashed validator %s at height %d cannot be matched to an operator", u.Address, u.Height)
		if touched == nil {
			return reason
		}
		for v := range touched {
			if !w.mapped[v] {
				return reason
			}
		}
		return ""
	}
	return ""
}

// --- the rebuilt balance ----------------------------------------------------

// BalanceLine is one holding on a date: a denom in the bank, or ATOM bonded
// to or unbonding from one validator.
type BalanceLine struct {
	Bucket          string           `json:"bucket"`
	Validator       string           `json:"validator,omitempty"`
	Denom           string           `json:"denom"`
	Symbol          string           `json:"symbol"`
	AmountBase      string           `json:"amount_base"`
	Quantity        decimal.Decimal  `json:"quantity"`
	PriceUSD        *decimal.Decimal `json:"price_usd"`
	ValueUSD        *decimal.Decimal `json:"value_usd"`
	valueExact      *decimal.Decimal
	PriceMissing    bool `json:"price_missing"`
	DecimalsAssumed bool `json:"decimals_assumed,omitempty"`
	Approximate     bool `json:"approximate,omitempty"`
	// MaxErrorBase bounds, in base units, how far an approximate amount can
	// be from the chain's.
	MaxErrorBase string `json:"max_error_base,omitempty"`
}

// HistoricalBalance is a wallet's holdings at the end of one UTC day.
type HistoricalBalance struct {
	Address string `json:"address"`
	Date    string `json:"date"`
	Label   string `json:"label,omitempty"`
	// Status is exact, approximate (a staked figure is known only to within
	// a few base units, given per line as max_error_base),
	// incomplete (the index cannot rebuild this date) or not_reached.
	Status       string        `json:"status"`
	Reason       string        `json:"reason,omitempty"`
	Height       int64         `json:"height,omitempty"`
	BlockTime    *time.Time    `json:"block_time,omitempty"`
	AnchorHeight int64         `json:"anchor_height,omitempty"`
	Lines        []BalanceLine `json:"holdings"`
	// Native totals in display units of the chain's own asset.
	Liquid    decimal.Decimal `json:"liquid"`
	Staked    decimal.Decimal `json:"staked"`
	Unbonding decimal.Decimal `json:"unbonding"`
	TotalUSD  decimal.Decimal `json:"total_usd"`
	// UnpricedLines counts holdings with no USD price on that date; they are
	// not in total_usd.
	UnpricedLines int `json:"unpriced_lines"`
	// ChainID is the Hub chain whose state the date shows. It is set only
	// while an earlier Hub chain is in reports.
	ChainID string `json:"chain_id,omitempty"`
}

const (
	balanceExact       = "exact"
	balanceApproximate = "approximate"
	balanceIncompleteS = "incomplete"
	balanceNotReached  = "not_reached"
)

// balanceMaxError is the most an approximate line may be off by, in base
// units. A wider bound refuses the date rather than show the figure.
var balanceMaxError = big.NewInt(100)

// rewardsNote explains why unclaimed rewards are not in a rebuilt balance.
const rewardsNote = "Unclaimed staking rewards are not included in a past-date balance. The chain does not emit an event when rewards accrue, only when they are withdrawn, so the amount owed on a past date cannot be rebuilt exactly from indexed events; it is omitted rather than estimated. Rewards count once withdrawn, in liquid."

// HistoricalBalances rebuilds addr at the end of each day. One anchor and one
// event read serve every day.
func (s *Server) HistoricalBalances(chain, addr string, days []time.Time) ([]HistoricalBalance, error) {
	return s.historicalBalances(chain, addr, days, false)
}

// historicalBalances is HistoricalBalances; with amountsOnly it leaves every
// line's symbol, quantity, price and value unset and asks the price service
// nothing, for a caller that reads only base amounts, buckets, validators,
// the approximate marks, the status and the height. Those are the same
// either way.
func (s *Server) historicalBalances(chain, addr string, days []time.Time, amountsOnly bool) ([]HistoricalBalance, error) {
	out := make([]HistoricalBalance, len(days))
	for i, d := range days {
		out[i] = HistoricalBalance{Address: addr, Date: d.UTC().Format(apiDateLayout), Lines: []BalanceLine{}}
	}
	// Days on an earlier Hub chain in reports are read from its stored
	// daily holdings; every other day is rebuilt from cosmoshub-4 below.
	legacyDone := make([]bool, len(days))
	remaining := len(days)
	if eras := s.legacyEras(chain); eras.active() {
		meta := s.oracle.Denoms(chain)
		for i, d := range days {
			out[i].ChainID = apiHubChainID
			if e, ok := eras.eraAtDayEnd(d); ok && eras.inReports(e.ChainID) {
				if err := s.legacyBalanceDay(chain, meta, eras, e, addr, d, &out[i]); err != nil {
					return nil, err
				}
				legacyDone[i] = true
				remaining--
			}
		}
	}
	if remaining == 0 {
		return out, nil
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return nil, err
	}
	node, err := newLedgerNode()
	if err != nil {
		return nil, err
	}
	build, err := s.balanceBuild(chain)
	if err != nil {
		return nil, err
	}
	var meta map[string]DenomMeta
	if !amountsOnly {
		meta = s.oracle.Denoms(chain)
	}
	consensus, err := s.consensusAccount(chain, addr)
	if err != nil {
		return nil, err
	}
	var idx []int
	var targets []heightTime
	for i, d := range days {
		if legacyDone[i] {
			continue
		}
		row, ok, err := s.storedBalanceDay(build, addr, d)
		if err != nil {
			return nil, err
		}
		if ok && row.Status == balanceReindexPending {
			out[i].Status, out[i].Reason = balanceIncompleteS, balanceReindexReason
			continue
		}
		if ok && spanFenced(row) {
			out[i].Status, out[i].Reason = balanceIncompleteS, row.Reason
			continue
		}
		ht, err := s.dayEndBlock(ids, d)
		if err != nil {
			out[i].Status, out[i].Reason = balanceStatusFor(err)
			if out[i].Status == "" {
				return nil, err
			}
			continue
		}
		// A day the stored build rebuilt is served from it; any other day,
		// or one the build could not rebuild, is walked back live.
		if ok && storedDayServed(chain, addr, row, consensus) {
			if err := s.fillStoredBalance(chain, meta, &out[i], row, ht, d, amountsOnly); err != nil {
				return nil, err
			}
			continue
		}
		idx, targets = append(idx, i), append(targets, ht)
	}
	if len(targets) == 0 {
		return out, nil
	}
	rebuilt, anchor, err := s.rebuildHoldings(chain, ids, node, addr, targets)
	if err != nil {
		return nil, err
	}
	for j, r := range rebuilt {
		hb := &out[idx[j]]
		if r.Status != "" {
			hb.Status, hb.Reason = r.Status, r.Reason
			continue
		}
		bt := targets[j].TimeStamp.UTC()
		hb.Height, hb.BlockTime, hb.AnchorHeight = targets[j].Height, &bt, anchor
		s.fillBalanceLinesWith(chain, meta, hb, r.Holdings, days[idx[j]], amountsOnly)
	}
	return out, nil
}

// fillStoredBalance fills hb with a served stored row, as of ht, the last
// block of day.
func (s *Server) fillStoredBalance(chain string, meta map[string]DenomMeta, hb *HistoricalBalance, row BalanceDay, ht heightTime, day time.Time, amountsOnly bool) error {
	h, err := decodeHoldings(ht.Height, row.Holdings)
	if err != nil {
		return fmt.Errorf("stored balance of %s: %w", row.Day.Format(apiDateLayout), err)
	}
	bt := ht.TimeStamp.UTC()
	hb.Height, hb.BlockTime, hb.AnchorHeight = ht.Height, &bt, row.AnchorHeight
	s.fillBalanceLinesWith(chain, meta, hb, h, day, amountsOnly)
	return nil
}

// walletDay is a wallet's rebuilt holdings at the end of one target block, or
// the status and reason it cannot be rebuilt.
type walletDay struct {
	Status, Reason string
	Holdings       ledgerHoldings
}

// rebuildHoldings walks addr back from the ledger tip to each target block,
// with one anchor and one event read for all of them. It returns one entry
// per target, in order, and the anchor height.
func (s *Server) rebuildHoldings(chain string, ids []int64, node *ledgerNode, addr string, targets []heightTime) ([]walletDay, int64, error) {
	operator, _ := AccountOperator(addr)
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return nil, 0, err
	}
	tip, err := s.ledgerTip(ids, node, scan.FeeGrantsTo)
	if err != nil {
		// A rebuild's node that answers below every indexed block has
		// restarted from older state; the span's end proves it served more.
		if g := s.rebuildStrict; g != nil && errors.Is(err, errNoIndexedTip) && g.tipFloor.Load() > 0 {
			return nil, 0, nodeBehind{floor: g.tipFloor.Load()}
		}
		return nil, 0, err
	}
	if s.rebuildStrict != nil {
		if err := s.rebuildStrict.holdTip(tip.Height); err != nil {
			return nil, 0, err
		}
	}
	out, usable, lowest, err := s.ledgerTargets(chain, ids, addr, targets, scan, tip)
	if err != nil {
		return nil, 0, err
	}
	mainnet := chainParam(chain) == apiMainnet
	transfers := mainnet && s.earlyHub.transfers
	attribute := mainnet && s.earlyHub.unnamedStaking
	recordsNamedFrom := shareRecordsNamedFrom(chain)
	if len(usable) == 0 {
		return out, tip.Height, nil
	}
	refuse := func(reason string) ([]walletDay, int64, error) {
		for _, i := range usable {
			out[i].Status, out[i].Reason = balanceIncompleteS, reason
		}
		return out, tip.Height, nil
	}

	anchor, err := node.anchor(addr, tip.Height)
	if err != nil {
		return nil, 0, fmt.Errorf("anchor state at height %d: %w", tip.Height, err)
	}
	anchor.Time = tip.TimeStamp
	// When every date is below the height the walk would stop at, on a staking
	// record no delegator is named for, the dates are refused as the walk
	// refuses them, without reading the rest of the wallet's history.
	// With the staking rows attributing the records before v15, the walk can
	// only stop on one from v15 on.
	stopFloor := maxTargetHeight(targets, usable)
	if attribute {
		stopFloor = max(stopFloor, int64(hubStakingDelegatorFrom-1))
	}
	if stop, err := s.unnamedStopAbove(ids, addr, operator, stopFloor, tip.Height, earlyDelegationsAt(node, addr)); err != nil {
		return nil, 0, err
	} else if stop > 0 {
		for _, i := range usable {
			out[i].Status, out[i].Reason = balanceIncompleteS, unattributedReason(stop)
		}
		return out, tip.Height, nil
	}
	events, unmatched, err := s.ledgerStakeEvents(ids, addr, operator, lowest, tip.Height)
	if err != nil {
		return nil, 0, err
	}
	if attribute && lowest+1 < hubStakingDelegatorFrom {
		// Before v15 the staking rows attribute every staking event that
		// names no delegator, so what the reward withdrawals gave the wallet
		// there, and the records they could not give, are replaced by the
		// rows' reading; chain-state settlement is kept from v15 on.
		kept := events[:0]
		for _, e := range events {
			if e.Height >= hubStakingDelegatorFrom || (e.Type != "redelegate" && e.Type != "delegate" && e.Type != "unbond") {
				kept = append(kept, e)
			}
		}
		events = kept
		keptUnmatched := unmatched[:0]
		for _, e := range unmatched {
			if e.Height >= hubStakingDelegatorFrom {
				keptUnmatched = append(keptUnmatched, e)
			}
		}
		unmatched = keptUnmatched
	}
	// A staking record no delegator is named for is settled from the
	// wallet's delegations either side of its block, where the node or the
	// archive still holds them; otherwise the dates before it are refused.
	var delegationsAt func(int64) (map[string]*big.Int, error)
	var rateAt, stateAt func(string, int64) (validatorRate, error)
	var onAbsent func(string, int64, shareSpan, bool)
	if node != nil {
		budget := newArchiveBudget()
		delegationsAt = func(h int64) (map[string]*big.Int, error) { return node.delegationsAt(addr, h, budget) }
		rateAt = func(v string, h int64) (validatorRate, error) { return node.rateAtHeight(v, h, budget) }
		stateAt = node.heldRateAt
		if node.archive != nil {
			onAbsent = node.archive.noteAbsent
		}
	}
	owned, unattributed := settleUnnamedStakes(delegationsAt, addr, operator, s.native.Denom, events, unmatched)
	events = append(events, owned...)
	if attribute && lowest+1 < hubStakingDelegatorFrom {
		staking, rowsUnmatched, err := s.unnamedStakingEvents(ids, addr, lowest, tip.Height)
		if err != nil {
			return nil, 0, err
		}
		events = append(events, staking...)
		unattributed = max(unattributed, rowsUnmatched)
	}
	var transfersBelow int64
	if transfers && lowest+1 < hubCoinEventsFrom {
		transfersBelow = hubCoinEventsFrom
		moved, unknown, err := s.prev6Events(ids, addr, lowest, tip.Height)
		if err != nil {
			return nil, 0, err
		}
		events = append(events, moved...)
		if unknown > 0 {
			kept := usable[:0]
			for _, i := range usable {
				if targets[i].Height < unknown {
					out[i].Status = balanceIncompleteS
					out[i].Reason = fmt.Sprintf("a transfer at height %d after this date moved coins from this wallet together with other senders, and the events do not say how much was the wallet's", unknown)
					continue
				}
				kept = append(kept, i)
			}
			if usable = kept; len(usable) == 0 {
				return out, tip.Height, nil
			}
		}
	}
	if unattributed > 0 {
		kept := usable[:0]
		for _, i := range usable {
			if targets[i].Height < unattributed {
				out[i].Status = balanceIncompleteS
				out[i].Reason = unattributedReason(unattributed)
				if attribute && unattributed < hubStakingDelegatorFrom {
					out[i].Reason = fmt.Sprintf("a staking movement at height %d after this date does not match the staking rows written from its message, so it cannot be attributed to one delegator", unattributed)
				}
				continue
			}
			kept = append(kept, i)
		}
		if usable = kept; len(usable) == 0 {
			return out, tip.Height, nil
		}
	}
	fees, unknownFees, err := s.ledgerFees(chain, ids, addr, lowest, tip.Height, node)
	if err != nil {
		return nil, 0, err
	}
	if unknownFees > 0 {
		return refuse(fmt.Sprintf("%d failed transactions this wallet paid for after this date have no recorded fee outcome yet", unknownFees))
	}
	var slashes []ledgerSlash
	if needsSlashes(anchor, events) {
		if anchor.Rates, err = node.validatorRates(tip.Height); err != nil {
			return nil, 0, fmt.Errorf("validator rates at height %d: %w", tip.Height, err)
		}
		if slashes, err = s.ledgerSlashes(ids, lowest, tip.Height, node, tip.Height, touchedValidators(anchor, events)); err != nil {
			var inc balanceIncomplete
			if errors.As(err, &inc) {
				return refuse(inc.reason)
			}
			return nil, 0, err
		}
	}
	samples, err := s.rateSamples(chain, sampledValidators(anchor, events, slashes), lowest, tip.Height)
	if err != nil {
		return nil, 0, err
	}
	heights := make([]int64, 0, len(usable))
	for _, i := range usable {
		heights = append(heights, targets[i].Height)
	}
	held, err := walkBack(ledgerInput{Address: addr, Operator: operator, BondDenom: s.native.Denom, Anchor: anchor, Events: events, Fees: fees, Slashes: slashes, Samples: samples, RateAt: rateAt, StateAt: stateAt, OnAbsent: onAbsent, Absent: s.ledgerAbsent, TransfersBelow: transfersBelow, CoinEventsFrom: coinEventsFrom(chain), HoldsFrom: unbondHoldsFrom(chain), RecordsNamedFrom: recordsNamedFrom}, heights)
	if err != nil {
		var inc ledgerInconsistent
		if errors.As(err, &inc) {
			return refuse("the indexed history does not reconcile with chain state: " + inc.msg)
		}
		var unk ledgerUnknown
		if !errors.As(err, &unk) {
			return nil, 0, err
		}
		// The days walked before the rebuild stopped are served; only
		// the days at or below where it stopped are refused.
		for _, i := range usable {
			if h, ok := held[targets[i].Height]; ok {
				out[i].Holdings = h
			} else {
				out[i].Status, out[i].Reason = balanceIncompleteS, unk.msg
			}
		}
		return out, tip.Height, nil
	}
	for _, i := range usable {
		out[i].Holdings = held[targets[i].Height]
	}
	return out, tip.Height, nil
}

// How the reason of a day refused for a gap in the index ends: unlike every
// other reason it goes away by itself once the blocks are indexed.
const (
	gapNotIndexed  = " are not indexed yet, so the balance cannot be rebuilt exactly"
	gapMissingTxes = " are missing transactions in the index, so the balance cannot be rebuilt exactly"
)

// indexGap reports a day that is only refused until the index is complete.
func indexGap(d BalanceDay) bool {
	return d.Status == balanceNotReached || d.Status == balanceIncompleteS &&
		(strings.HasSuffix(d.Reason, gapNotIndexed) || strings.HasSuffix(d.Reason, gapMissingTxes))
}

// ledgerTargets gives each target the status the index alone decides (not
// reached, fee grants unscanned, blocks or transactions missing, before coin
// events) and lists the rest, which a walk from tip can answer, with the
// lowest of them.
func (s *Server) ledgerTargets(chain string, ids []int64, addr string, targets []heightTime, scan LedgerScan, tip heightTime) ([]walletDay, []int, int64, error) {
	out := make([]walletDay, len(targets))
	if name := filteredModuleAccount(chain, addr); name != "" {
		for i, t := range targets {
			if t.Height > tip.Height {
				out[i].Status, out[i].Reason = balanceNotReached, "the index has not reached the end of this day yet"
				continue
			}
			out[i].Status, out[i].Reason = balanceIncompleteS, filteredModuleReason(name)
		}
		return out, nil, tip.Height, nil
	}
	consensus, err := s.consensusAccount(chain, addr)
	if err != nil {
		return nil, nil, 0, err
	}
	if consensus {
		for i, t := range targets {
			if t.Height > tip.Height {
				out[i].Status, out[i].Reason = balanceNotReached, "the index has not reached the end of this day yet"
				continue
			}
			out[i].Status, out[i].Reason = balanceIncompleteS, consensusAccountReason
		}
		return out, nil, tip.Height, nil
	}
	grantsFrom := scan.FeeGrantsFrom
	lowest := tip.Height
	for _, t := range targets {
		lowest = min(lowest, t.Height)
	}
	// Coverage up to the tip is monotone, so when the lowest target's window
	// is complete every target's is.
	allIndexed := false
	if lowest < tip.Height {
		missing, err := s.windowIndexed(ids, lowest, tip.Height)
		if err != nil {
			return nil, nil, 0, err
		}
		allIndexed = missing == 0
	}
	holes, err := s.holeHeights(chain, addr, lowest, tip.Height)
	if err != nil {
		return nil, nil, 0, err
	}
	transfers := chainParam(chain) == apiMainnet && s.earlyHub.transfers
	lowest = tip.Height
	var usable []int
	for i, t := range targets {
		if t.Height > tip.Height {
			out[i].Status, out[i].Reason = balanceNotReached, "the index has not reached the end of this day yet"
			continue
		}
		if grantsFrom == 0 || t.Height+1 < grantsFrom {
			out[i].Status = balanceIncompleteS
			out[i].Reason = fmt.Sprintf("fee grant use before height %d has not been scanned yet, so fees paid through grants after this date cannot be attributed", grantsFrom)
			continue
		}
		if !allIndexed {
			missing, err := s.windowIndexed(ids, t.Height, tip.Height)
			if err != nil {
				return nil, nil, 0, err
			}
			if missing > 0 {
				out[i].Status = balanceIncompleteS
				out[i].Reason = fmt.Sprintf("%d blocks between this date (height %d) and the index tip (height %d)"+gapNotIndexed, missing, t.Height, tip.Height)
				continue
			}
		}
		// holes is ascending, so the first above the target is the lowest.
		if k := sort.Search(len(holes), func(k int) bool { return holes[k] > t.Height }); k < len(holes) {
			out[i].Status = balanceIncompleteS
			out[i].Reason = fmt.Sprintf("%d blocks between this date and the index tip, the first at height %d,"+gapMissingTxes, len(holes)-k, holes[k])
			continue
		}
		if reason := preCoinEventsReason(chain, t.Height); reason != "" && !transfers {
			out[i].Status, out[i].Reason = balanceIncompleteS, reason
			continue
		}
		usable = append(usable, i)
		lowest = min(lowest, t.Height)
	}
	return out, usable, lowest, nil
}

// touchedValidators is every operator the wallet held stake with at the
// anchor or moved stake with in its events.
func touchedValidators(anchor ledgerAnchor, events []ledgerEvent) map[string]bool {
	out := map[string]bool{}
	for v := range anchor.Delegations {
		out[v] = true
	}
	for _, u := range anchor.Unbonding {
		out[u.Validator] = true
	}
	for _, e := range events {
		for _, a := range e.Attrs {
			if isOperatorValue(a.Value) {
				out[a.Value] = true
			}
		}
	}
	return out
}

// isOperatorValue says whether an event attribute's value has the form of a
// validator's operator address as a whole: a letters-only prefix ending in
// valoper, a 1, then bech32 characters only. A share token amount such as
// 400cosmosvaloper1.../42 also has valoper before its first 1, but is not
// one.
func isOperatorValue(v string) bool {
	hrp, data, ok := strings.Cut(v, "1")
	if !ok || data == "" || !strings.HasSuffix(hrp, apiValoper) {
		return false
	}
	for _, c := range hrp {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return strings.Trim(data, bech32Charset) == ""
}

// bech32Charset is the characters a bech32 address's data part is written in.
const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// sampledValidators is every validator the wallet touched whose rate is not
// known to be one throughout the window.
func sampledValidators(anchor ledgerAnchor, events []ledgerEvent, slashes []ledgerSlash) []string {
	if anchor.Rates == nil {
		return nil
	}
	slashed := map[string]bool{}
	for _, sl := range slashes {
		slashed[sl.Validator] = true
	}
	var out []string
	for v := range touchedValidators(anchor, events) {
		if r, ok := anchor.Rates[v]; !ok || !r.unit() || slashed[v] {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// rateSamples loads the recorded rates of validators from each one's last
// record at or before lo up to the anchor hi.
func (s *Server) rateSamples(chain string, validators []string, lo, hi int64) (map[string][]rateSample, error) {
	if len(validators) == 0 {
		return nil, nil
	}
	var rows []ValidatorRateSample
	if err := s.db.Raw(`
SELECT r.chain, r.operator, r.height, r.tokens::text AS tokens, r.shares::text AS shares
FROM tax_validator_rates r
WHERE r.chain = @chain AND r.operator IN @ops AND r.height < @hi
AND r.height >= COALESCE((SELECT max(p.height) FROM tax_validator_rates p
  WHERE p.chain = @chain AND p.operator = r.operator AND p.height <= @lo), @lo)
ORDER BY r.operator, r.height`, map[string]any{apiChain: chain, "ops": validators, "lo": lo, "hi": hi}).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("validator rates: %w", err)
	}
	out := map[string][]rateSample{}
	for _, r := range rows {
		tokens, err := parseInt(r.Tokens)
		if err != nil {
			return nil, fmt.Errorf("validator rate tokens %q: %w", r.Tokens, err)
		}
		shares, err := decimal.NewFromString(r.Shares)
		if err != nil {
			return nil, fmt.Errorf("validator rate shares %q: %w", r.Shares, err)
		}
		out[r.Operator] = append(out[r.Operator], rateSample{Height: r.Height, Rate: validatorRate{Tokens: tokens, Shares: shares}})
	}
	return out, nil
}

// SweepValidatorRates records every validator's tokens and shares at the end
// of each finished UTC day after the newest recorded one, from the first day
// the ledger scan covers, while the node still holds that state. A day the
// node can no longer serve is skipped once it is a week old.
func (s *Server) SweepValidatorRates(chain string, ids []int64, node *ledgerNode, maxDays int, logf func(string, ...any)) {
	var last struct{ Height int64 }
	if err := s.db.Raw(`SELECT COALESCE(max(height), 0) AS height FROM tax_validator_rates WHERE chain = ?`, chain).Scan(&last).Error; err != nil {
		logf("validator rates: %v", err)
		return
	}
	from := last.Height
	if from == 0 {
		scan, err := s.ledgerScan(chain)
		if err != nil || scan.FeeGrantsFrom == 0 {
			return
		}
		from = scan.FeeGrantsFrom
	}
	var b heightTime
	if err := s.db.Table("blocks").Select("height, time_stamp").Where("chain_id IN ? AND height >= ?", ids, from).Order("height").Limit(1).Scan(&b).Error; err != nil || b.Height == 0 {
		return
	}
	day := b.TimeStamp.UTC().Truncate(24 * time.Hour)
	if last.Height != 0 {
		day = day.AddDate(0, 0, 1)
	}
	for n := 0; n < maxDays; n, day = n+1, day.AddDate(0, 0, 1) {
		ht, err := s.dayEndBlock(ids, day)
		if errors.Is(err, errBalanceNotReached) {
			return
		}
		if err != nil {
			logf("validator rates for %s: %v", day.Format(apiDateLayout), err)
			continue
		}
		heights, err := s.slashBlocksOn(ids, day, ht.Height)
		if err != nil {
			logf("validator rates for %s: %v", day.Format(apiDateLayout), err)
			return
		}
		for _, h := range append(heights, ht.Height) {
			if err := s.recordValidatorRates(chain, node, h); err != nil {
				if nowUTC().Sub(day) > 7*24*time.Hour {
					logf("validator rates at height %d skipped: %v", h, err)
					continue
				}
				logf("validator rates at height %d: %v", h, err)
				return
			}
		}
	}
}

// slashBlocksOn lists, for each block of day that slashed a validator, the
// block before it and the block itself, so the rate on either side of every
// slash is recorded. A slash burns a share of the validator's power at the
// infraction, rounded to whole tokens of power and net of entries it also
// slashed, so its effect on the rate is known only from these records.
func (s *Server) slashBlocksOn(ids []int64, day time.Time, end int64) ([]int64, error) {
	lo := end - 20000
	if prev, err := s.dayEndBlock(ids, day.AddDate(0, 0, -1)); err == nil {
		lo = prev.Height
	}
	var slashed []int64
	if err := s.db.Raw(`
SELECT DISTINCT b.height FROM block_events be
JOIN block_event_types t ON t.id = be.block_event_type_id
JOIN blocks b ON b.id = be.block_id
WHERE t.type = 'slash' AND b.chain_id IN ? AND b.height > ? AND b.height <= ?
ORDER BY b.height`, ids, lo, end).Scan(&slashed).Error; err != nil {
		return nil, err
	}
	var out []int64
	for _, h := range slashed {
		out = append(out, h-1, h)
	}
	return out, nil
}

// recordValidatorRates stores every validator's tokens and shares at the end
// of block h.
func (s *Server) recordValidatorRates(chain string, node *ledgerNode, h int64) error {
	rates, err := node.validatorRates(h)
	if err != nil {
		return err
	}
	rows := make([]ValidatorRateSample, 0, len(rates))
	for op, r := range rates {
		rows = append(rows, ValidatorRateSample{Chain: chain, Operator: op, Height: h, Tokens: r.Tokens.String(), Shares: r.Shares.String()})
	}
	return s.db.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 500).Error
}

func needsSlashes(anchor ledgerAnchor, events []ledgerEvent) bool {
	if len(anchor.Delegations) > 0 || len(anchor.Unbonding) > 0 {
		return true
	}
	for _, e := range events {
		switch e.Type {
		case "delegate", "unbond", "redelegate", "cancel_unbonding_delegation", "tokenize_shares", "redeem_shares", "create_validator", ledgerRecordTokenize, ledgerRecordRedeem:
			return true
		}
	}
	return false
}

func balanceStatusFor(err error) (string, string) {
	var inc balanceIncomplete
	switch {
	case errors.Is(err, errBalanceNotReached):
		return balanceNotReached, err.Error()
	case errors.Is(err, errBalanceBeforeIndex):
		return balanceIncompleteS, err.Error()
	case errors.As(err, &inc):
		return balanceIncompleteS, inc.reason
	}
	return "", ""
}

// fillBalanceLines prices each holding at the day's close and totals them.
func (s *Server) fillBalanceLines(chain string, meta map[string]DenomMeta, hb *HistoricalBalance, h ledgerHoldings, day time.Time) {
	s.fillBalanceLinesWith(chain, meta, hb, h, day, false)
}

func (s *Server) fillBalanceLinesWith(chain string, meta map[string]DenomMeta, hb *HistoricalBalance, h ledgerHoldings, day time.Time, amountsOnly bool) {
	for _, m := range []map[string]*big.Int{h.DelegationError, h.UnbondingError} {
		for _, v := range sortedKeys(m) {
			if m[v].Cmp(balanceMaxError) > 0 {
				hb.Status = balanceIncompleteS
				hb.Reason = fmt.Sprintf("the stake with %s can be rebuilt only to within %s base units, more than the %s a balance may be off by", v, m[v], balanceMaxError)
				return
			}
		}
	}
	hb.Status = balanceExact
	liquidDenoms := sortedKeys(h.Liquid)
	var labels *balanceLabels
	if !amountsOnly {
		denoms := liquidDenoms
		if (len(h.Delegations) > 0 || len(h.Unbonding) > 0) && h.Liquid[s.native.Denom] == nil {
			denoms = append(append([]string(nil), denoms...), s.native.Denom)
		}
		if len(denoms) > 1 {
			labels = s.prewarmBalancePrices(chain, meta, denoms, day)
		}
	}
	if len(hb.Lines) == 0 {
		hb.Lines = make([]BalanceLine, 0, len(h.Liquid)+len(h.Delegations)+len(h.Unbonding))
	}
	add := func(bucket, validator, denom string, amt, bound *big.Int) {
		approx := bound != nil && bound.Sign() > 0
		amountBase := amt.String()
		if amountsOnly {
			line := BalanceLine{Bucket: bucket, Validator: validator, Denom: denom, AmountBase: amountBase, Approximate: approx}
			if approx {
				line.MaxErrorBase = bound.String()
				hb.Status = balanceApproximate
			}
			hb.Lines = append(hb.Lines, line)
			return
		}
		var row Row
		if l, ok := labels.get(denom); ok {
			row = s.buildLabelledRow(chain, meta, l, day, "", "balance", "", denom, amountBase, "", "")
		} else {
			row = s.buildRow(chain, meta, day, "", "balance", "", denom, amountBase, "", "")
		}
		line := BalanceLine{
			Bucket: bucket, Validator: validator, Denom: denom, Symbol: row.exportSymbol(),
			AmountBase: amountBase, Quantity: row.Amount, PriceMissing: row.PriceMissing,
			DecimalsAssumed: row.DecimalsAssumed, Approximate: approx,
		}
		if approx {
			line.MaxErrorBase = bound.String()
		}
		if !row.PriceMissing {
			p, v := row.PriceUSD, row.ValueUSD.Round(2)
			line.PriceUSD, line.ValueUSD = &p, &v
			exact := row.ValueUSD
			line.valueExact = &exact
			hb.TotalUSD = hb.TotalUSD.Add(v)
		} else {
			hb.UnpricedLines++
		}
		if approx {
			hb.Status = balanceApproximate
		}
		if denom == s.native.Denom {
			q := decimal.NewFromBigInt(amt, int32(-s.native.Decimals))
			switch bucket {
			case "liquid":
				hb.Liquid = hb.Liquid.Add(q)
			case "staked":
				hb.Staked = hb.Staked.Add(q)
			case "unbonding":
				hb.Unbonding = hb.Unbonding.Add(q)
			}
		}
		hb.Lines = append(hb.Lines, line)
	}
	for _, d := range liquidDenoms {
		add("liquid", "", d, h.Liquid[d], nil)
	}
	for _, v := range sortedKeys(h.Delegations) {
		add("staked", v, s.native.Denom, h.Delegations[v], h.DelegationError[v])
	}
	for _, v := range sortedKeys(h.Unbonding) {
		add("unbonding", v, s.native.Denom, h.Unbonding[v], h.UnbondingError[v])
	}
}

func sortedKeys(m map[string]*big.Int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
