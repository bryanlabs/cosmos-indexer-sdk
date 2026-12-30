package taxapi

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cosmos/cosmos-sdk/types/query"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SlashScan is one indexed slash and how its losses were settled: exact,
// when every delegator's loss was computed from the chain state before the
// slash block, or incomplete with the reason. Validator is the operator, or
// "valcons:<address>" when no recorded operator has the consensus address.
type SlashScan struct {
	Chain      string    `gorm:"primaryKey"`
	Height     int64     `gorm:"primaryKey"`
	Validator  string    `gorm:"primaryKey"`
	BlockTime  time.Time `gorm:"index"`
	Reason     string
	Infraction int64
	Burned     string
	Status     string
	Detail     string
	// Revision prevents a result from an older attribution algorithm from
	// being reused as exact after the scanner's safety rules change.
	Revision int
	// Records counts the LSM share record accounts among the delegators;
	// the holders of their share tokens are not listed by the scan.
	Records   int
	Losses    int
	ScannedAt time.Time
}

func (SlashScan) TableName() string { return "tax_slash_scans" }

const slashScanRevision = 1

const slashStateNotHeldNote = "the node no longer holds the state before the slash; scan it from an archive node"

// SlashLoss is one wallet's loss from one slash in base units of the bond
// denom, by where the tokens were: bonded to the validator, unbonding from
// it, or redelegated from it to another validator. An incomplete loss has no
// amount.
type SlashLoss struct {
	Chain        string    `gorm:"primaryKey"`
	Height       int64     `gorm:"primaryKey"`
	Validator    string    `gorm:"primaryKey"`
	Address      string    `gorm:"primaryKey;index:idx_tax_slash_losses_address,priority:1"`
	BlockTime    time.Time `gorm:"index:idx_tax_slash_losses_address,priority:2"`
	Bonded       string
	Unbonding    string
	Redelegation string
	Status       string
	Reason       string
}

func (SlashLoss) TableName() string { return "tax_slash_losses" }

// SlashLossesMigrate creates the slash tables.
func SlashLossesMigrate(db *gorm.DB) error {
	return db.AutoMigrate(&SlashScan{}, &SlashLoss{})
}

// indexedSlash is one slash event as the index holds it.
type indexedSlash struct {
	Height    int64
	Time      time.Time
	ConsAddr  string
	Reason    string
	Power     string
	Burned    string
	hasBurned bool
}

// indexedSlashes reads the slash events in (lo, hi].
func (s *Server) indexedSlashes(ids []int64, lo, hi int64) ([]indexedSlash, error) {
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
		return nil, fmt.Errorf("slashes: %w", err)
	}
	var out []indexedSlash
	for _, ev := range groupLedgerRows(rows) {
		for _, rec := range ev.records() {
			sl := indexedSlash{Height: ev.Height, Time: ev.Time, ConsAddr: rec["address"], Reason: rec["reason"], Power: rec["power"]}
			sl.Burned, sl.hasBurned = rec["burned_coins"]
			out = append(out, sl)
		}
	}
	return out, nil
}

// ScanSlashes settles the losses of every indexed slash in (lo, hi] not yet
// settled exactly, from the state node holds before each slash block. A
// slash whose earlier state node no longer holds is stored incomplete, to be
// scanned again from a node that holds it (an archive). It returns how many
// slashes it settled exactly.
func (s *Server) ScanSlashes(chain string, node *ledgerNode, lo, hi int64, logf func(string, ...any)) (int, error) {
	chain = chainParam(chain)
	if err := SlashLossesMigrate(s.db); err != nil {
		return 0, err
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return 0, err
	}
	slashes, err := s.indexedSlashes(ids, lo, hi)
	if err != nil || len(slashes) == 0 {
		return 0, err
	}
	var done []SlashScan
	if err := s.db.Where("chain = ? AND height > ? AND height <= ?", chain, lo, hi).Find(&done).Error; err != nil {
		return 0, err
	}
	settled := map[[2]string]bool{}
	recorded := map[[2]string]bool{}
	exactAt := map[int64]int{}
	aliases := map[[2]string]bool{}
	aliasesAt := map[int64]bool{}
	for _, d := range done {
		key := [2]string{strconv.FormatInt(d.Height, 10), d.Validator}
		if strings.HasPrefix(d.Validator, "valcons:") {
			aliases[key], aliasesAt[d.Height] = true, true
		} else {
			recorded[key] = true
			if d.Status == slashExact && d.Revision == slashScanRevision {
				settled[key] = true
				exactAt[d.Height]++
			}
		}
	}
	slashesAt := map[int64]int{}
	for _, sl := range slashes {
		slashesAt[sl.Height]++
	}
	floor, err := node.earliestHeight()
	if err != nil {
		floor = 0
	}
	exact := 0
	// A height whose every slash is settled needs no validator set read, so
	// a rerun over settled slashes reads nothing from the node.
	ops := make([]string, len(slashes))
	setAt := map[int64]map[string]string{}
	for i, sl := range slashes {
		if exactAt[sl.Height] >= slashesAt[sl.Height] && !aliasesAt[sl.Height] {
			continue
		}
		cons, ok := setAt[sl.Height]
		if !ok && floor > 0 && sl.Height-1 < floor {
			// The node cannot answer below its floor: every such slash maps
			// through the set at the floor plus the recorded validators.
			cons, ok = setAt[floor]
			if !ok {
				if cons, err = s.consensusOperators(node, floor); err != nil {
					return exact, err
				}
				setAt[floor], ok = cons, true
			}
		}
		if !ok {
			if cons, err = s.consensusOperators(node, sl.Height-1); err != nil {
				return exact, err
			}
			setAt[sl.Height] = cons
		}
		op, ok := cons[sl.ConsAddr]
		if !ok {
			op = "valcons:" + sl.ConsAddr
		}
		ops[i] = op
	}
	for i, sl := range slashes {
		if exactAt[sl.Height] >= slashesAt[sl.Height] && !aliasesAt[sl.Height] {
			continue
		}
		op := ops[i]
		var others []string
		for j, o := range slashes {
			if j != i && o.Height == sl.Height {
				others = append(others, ops[j])
			}
		}
		alias := "valcons:" + sl.ConsAddr
		key := [2]string{strconv.FormatInt(sl.Height, 10), op}
		retireAlias := func() error {
			if !aliases[[2]string{key[0], alias}] {
				return nil
			}
			return s.db.Transaction(func(tx *gorm.DB) error {
				return retireSlashAlias(tx, chain, sl.Height, op, alias)
			})
		}
		// A pruned reader cannot improve previously stored archive evidence,
		// including obsolete exact results (reports already mark those
		// incomplete) and explicit per-wallet incomplete records.
		if settled[key] || (recorded[key] && floor > 0 && sl.Height-1 < floor) {
			if err := retireAlias(); err != nil {
				return exact, err
			}
			continue
		}
		scan, losses, err := s.scanSlash(chain, node, sl, op, floor, others)
		if err != nil {
			return exact, fmt.Errorf("slash at height %d: %w", sl.Height, err)
		}
		if recorded[key] && scan.Detail == slashStateNotHeldNote {
			if err := retireAlias(); err != nil {
				return exact, err
			}
			continue
		}
		if err := s.storeSlash(scan, losses, alias); err != nil {
			return exact, err
		}
		if scan.Status == slashExact {
			exact++
		}
		if logf != nil {
			logf("slash at height %d (%s): %s, %d losses", sl.Height, sl.Reason, scan.Status, len(losses))
		}
	}
	return exact, nil
}

// ScanRecentSlashes settles indexed slashes the node can still answer and
// records older unsettled ones as incomplete. Selection starts at genesis,
// not the moving node floor: a missed append must never erase a slash from
// reports. Exact scans are durable checkpoints and need no state reread.
func (s *Server) ScanRecentSlashes(chain string, node *ledgerNode, logf func(string, ...any)) (int, error) {
	return s.ScanSlashes(chain, node, 0, math.MaxInt64, logf)
}

// NewSlashScanNode is the node a slash scan reads: an archive node when
// archiveRPC is set (with its REST API when archiveREST is set, else every
// read over abci_query), else the ledger node.
func NewSlashScanNode(cache, archiveREST, archiveRPC string) (*ledgerNode, error) {
	if archiveREST == "" && archiveRPC == "" {
		return newLedgerNode()
	}
	if archiveRPC == "" {
		return nil, errors.New("a slash scan from an archive node needs its RPC origin too")
	}
	if archiveREST == "" {
		rpc, err := servicehttp.New(&http.Client{Timeout: 60 * time.Second}, archiveRPC)
		if err != nil {
			return nil, errors.New("archive: the RPC origin is not usable")
		}
		gap, err := slashArchiveGap(os.Getenv("SLASH_SCAN_ARCHIVE_RPS"))
		if err != nil {
			return nil, err
		}
		return &ledgerNode{rpc: rpc, pace: &abciPacer{gap: gap, patience: slashArchivePatience}}, nil
	}
	node, err := NewArchiveLedgerNode(cache, archiveREST)
	if err != nil {
		return nil, err
	}
	return node, node.UseArchiveRPC(archiveRPC)
}

// scanSlash settles one slash. It returns an error only for a read that
// could succeed later; what the state cannot settle is an incomplete scan.
func (s *Server) scanSlash(chain string, node *ledgerNode, sl indexedSlash, op string, floor int64, others []string) (SlashScan, []SlashLoss, error) {
	scan := SlashScan{Chain: chain, Height: sl.Height, Validator: op, BlockTime: sl.Time.UTC(), Reason: sl.Reason, Burned: sl.Burned, Status: slashIncomplete, Revision: slashScanRevision, ScannedAt: time.Now().UTC()}
	if strings.HasPrefix(op, "valcons:") {
		scan.Detail = "no recorded validator has the slashed consensus address"
		return scan, nil, nil
	}
	if floor > 0 && sl.Height-1 < floor {
		scan.Detail = slashStateNotHeldNote
		return scan, nil, nil
	}
	c, why, err := s.readSlashCase(node, sl, op)
	if err != nil {
		if nodeStateNotHeld(err) || errors.Is(err, errStateNotHeld) {
			scan.Detail = slashStateNotHeldNote
			return scan, nil, nil
		}
		return scan, nil, err
	}
	if why == "" {
		why, err = sameBlockOverlap(node, c, others)
		if err != nil {
			return scan, nil, err
		}
	}
	if why != "" {
		scan.Detail = why
		return scan, nil, nil
	}
	out := c.compute()
	scan.Status, scan.Detail, scan.Infraction, scan.Records = out.Status, out.Reason, out.Infraction, out.Records
	losses := make([]SlashLoss, 0, len(out.Losses))
	for _, l := range out.Losses {
		losses = append(losses, SlashLoss{
			Chain: chain, Height: sl.Height, Validator: op, Address: l.Address, BlockTime: scan.BlockTime,
			Bonded: l.Bonded.String(), Unbonding: l.Unbonding.String(), Redelegation: l.Redelegation.String(),
			Status: l.Status, Reason: l.Reason,
		})
	}
	scan.Losses = len(losses)
	return scan, losses, nil
}

// sameBlockOverlap is why a slash cannot be settled alone: another
// validator slashed in the same block is the destination of a redelegation
// this slash can reach, or this validator is the destination of one that
// slash can reach. Either way the order the chain ran the two slashes in
// changes what each delegator lost, and the scan does not model it.
func sameBlockOverlap(node *ledgerNode, c slashCase, others []string) (string, error) {
	if len(others) == 0 {
		return "", nil
	}
	const why = "another validator slashed in the same block is a destination of redelegations either slash reaches"
	reach := func(e slashRedelegationEntry) bool {
		return slashedEntry(e.CreationHeight, c.Infraction, e.CompletionTime, c.BlockTime, e.OnHold)
	}
	set := map[string]bool{}
	for _, o := range others {
		set[o] = true
	}
	for _, e := range c.Redelegations {
		if set[e.Dst] && reach(e) {
			return why, nil
		}
	}
	for _, o := range others {
		if strings.HasPrefix(o, "valcons:") {
			continue
		}
		es, err := node.redelegationsFrom(o, c.Height-1)
		if err != nil {
			return "", err
		}
		for _, e := range es {
			if e.Dst == c.Validator && reach(e) {
				return why, nil
			}
		}
	}
	return "", nil
}

// storeSlash replaces the slash's scan and losses in one transaction.
func (s *Server) storeSlash(scan SlashScan, losses []SlashLoss, aliases ...string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		for _, alias := range aliases {
			if err := retireSlashAlias(tx, scan.Chain, scan.Height, scan.Validator, alias); err != nil {
				return err
			}
		}
		if err := tx.Where("chain = ? AND height = ? AND validator = ?", scan.Chain, scan.Height, scan.Validator).Delete(&SlashLoss{}).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&scan).Error; err != nil {
			return err
		}
		if len(losses) == 0 {
			return nil
		}
		return tx.CreateInBatches(losses, 1000).Error
	})
}

// retireSlashAlias records the consensus-to-operator mapping learned at h-1
// before removing only this slash's resolved alias. The mapping survives
// removal from the current validator set, so a pruned reader cannot recreate
// the alias. All writes share the scan transaction.
func retireSlashAlias(tx *gorm.DB, chain string, height int64, operator, alias string) error {
	if strings.HasPrefix(operator, "valcons:") || !strings.HasPrefix(alias, "valcons:") || operator == alias {
		return nil
	}
	cons := strings.TrimPrefix(alias, "valcons:")
	if cons == "" {
		return nil
	}
	if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&ValidatorConsensus{ConsAddress: cons, Operator: operator}).Error; err != nil {
		return err
	}
	if err := tx.Where("chain = ? AND height = ? AND validator = ?", chain, height, alias).Delete(&SlashLoss{}).Error; err != nil {
		return err
	}
	return tx.Where("chain = ? AND height = ? AND validator = ?", chain, height, alias).Delete(&SlashScan{}).Error
}

// readSlashCase reads the slash's inputs at h-1. why is set when the slash
// cannot be settled from them.
func (s *Server) readSlashCase(node *ledgerNode, sl indexedSlash, op string) (slashCase, string, error) {
	before := sl.Height - 1
	c := slashCase{Height: sl.Height, Validator: op, BlockTime: sl.Time.UTC(), RecordAccount: isShareRecordAccount}
	power, ok := new(big.Int).SetString(sl.Power, 10)
	if !ok || power.Sign() < 0 {
		return c, "the slash event names no consensus power", nil
	}
	c.Power = power
	downtime, doubleSign, err := node.slashFractions(before)
	if err != nil {
		return c, "", err
	}
	frac := downtime
	switch sl.Reason {
	case "missing_signature":
		// x/slashing slashes a downtime at the distribution height, two
		// blocks back (ValidatorUpdateDelay plus one).
		c.Infraction = sl.Height - 2
	case "double_sign":
		frac = doubleSign
	default:
		return c, "the slash reason is not known", nil
	}
	if c.Fraction, err = parseLegacyDec(frac.StringFixed(18)); err != nil {
		return c, "", err
	}
	if sl.hasBurned {
		amt := strings.TrimSuffix(sl.Burned, node.bondDenomSuffix())
		b, ok := new(big.Int).SetString(amt, 10)
		if !ok {
			return c, "the slash event's burned amount is not readable", nil
		}
		c.Burned = b
	} else if c.Infraction == 0 {
		return c, "the slash event names no burned amount and the infraction height is not indexed", nil
	}
	rate, err := node.rateAt(op, before)
	if err != nil {
		return c, "", err
	}
	c.Tokens = rate.Tokens
	if c.Shares, err = parseLegacyDec(rate.Shares.StringFixed(18)); err != nil {
		return c, "", err
	}
	var dels []stakerShares
	read := new(big.Int)
	if node.rpcOnly() {
		dels, err = node.validatorDelegationsABCI(op, before)
	} else {
		dels, _, err = node.stakers(op, before)
	}
	if err != nil {
		return c, "", err
	}
	for _, d := range dels {
		if !d.known {
			return c, "a delegator's shares were not readable", nil
		}
		sh, err := parseLegacyDec(d.shares.StringFixed(18))
		if err != nil {
			return c, "", err
		}
		c.Delegations = append(c.Delegations, slashDelegation{Address: d.addr, Shares: sh})
		read.Add(read, sh)
	}
	// The chain keeps the validator's delegator shares equal to the sum of
	// its delegations' shares. A node that answers from a store layout older
	// than its own code (the Hub's delegations-by-validator index before
	// mid-2024) lists fewer or none, which would read as no losses.
	if read.Cmp(c.Shares) != 0 {
		return c, "the delegations read before the slash do not add up to the validator's delegator shares", nil
	}
	if c.Unbonding, err = node.unbondingEntries(op, before); err != nil {
		return c, "", err
	}
	// Every redelegation from the validator, in the order the chain's
	// source index keeps them, which is the order the slash walks them.
	redels, err := node.redelegationsFrom(op, before)
	if err != nil {
		return c, "", err
	}
	c.Dst = map[string]*slashDst{}
	for _, e := range redels {
		if _, ok := c.Dst[e.Dst]; !ok {
			r, err := node.rateAt(e.Dst, before)
			if err != nil {
				return c, "", err
			}
			ds, err := parseLegacyDec(r.Shares.StringFixed(18))
			if err != nil {
				return c, "", err
			}
			unbondings, err := node.unbondingEntries(e.Dst, before)
			if err != nil {
				return c, "", err
			}
			c.Dst[e.Dst] = &slashDst{Tokens: r.Tokens, Shares: ds, Holders: map[string]*big.Int{}, Unbonding: unbondings}
		}
		if _, ok := c.Dst[e.Dst].Holders[e.Address]; !ok {
			sh, err := node.delegationShares(e.Address, e.Dst, before)
			if err != nil {
				return c, "", err
			}
			c.Dst[e.Dst].Holders[e.Address] = sh
		}
	}
	c.Redelegations = redels
	return c, "", nil
}

// bondDenomSuffix is the denom burned_coins carries after its amount.
func (n *ledgerNode) bondDenomSuffix() string { return apiUatom }

// unbondingEntries reads every unbonding entry from validator v at height.
func (n *ledgerNode) unbondingEntries(v string, height int64) ([]slashUnbondingEntry, error) {
	if n.rpcOnly() {
		return n.unbondingEntriesABCI(v, height)
	}
	var out []slashUnbondingEntry
	err := n.paged("/cosmos/staking/v1beta1/validators/"+v+"/unbonding_delegations", height, func(get func(any) error) (pageResp, error) {
		var body struct {
			UnbondingResponses []struct {
				DelegatorAddress string      `json:"delegator_address"`
				Entries          []entryJSON `json:"entries"`
			} `json:"unbonding_responses"`
			Pagination pageResp `json:"pagination"`
		}
		if err := get(&body); err != nil {
			return pageResp{}, err
		}
		for _, u := range body.UnbondingResponses {
			for _, e := range u.Entries {
				ent, err := e.parse()
				if err != nil {
					return pageResp{}, err
				}
				bal, err := parseInt(e.Balance)
				if err != nil {
					return pageResp{}, err
				}
				out = append(out, slashUnbondingEntry{Address: u.DelegatorAddress, CreationHeight: ent.creation, CompletionTime: ent.completion, InitialBalance: ent.initial, Balance: bal, OnHold: ent.onHold})
			}
		}
		return body.Pagination, nil
	})
	if err != nil {
		return nil, fmt.Errorf("unbonding entries: %w", err)
	}
	return out, nil
}

type entryJSON struct {
	CreationHeight string `json:"creation_height"`
	CompletionTime string `json:"completion_time"`
	InitialBalance string `json:"initial_balance"`
	Balance        string `json:"balance"`
	SharesDst      string `json:"shares_dst"`
	OnHold         string `json:"unbonding_on_hold_ref_count"`
}

type parsedEntry struct {
	creation   int64
	completion time.Time
	initial    *big.Int
	onHold     bool
}

func (e entryJSON) parse() (parsedEntry, error) {
	var p parsedEntry
	var err error
	if p.creation, err = strconv.ParseInt(e.CreationHeight, 10, 64); err != nil {
		return p, fmt.Errorf("creation height %q: %w", e.CreationHeight, err)
	}
	if p.completion, err = time.Parse(time.RFC3339Nano, e.CompletionTime); err != nil {
		return p, fmt.Errorf("completion time %q: %w", e.CompletionTime, err)
	}
	if p.initial, err = parseInt(e.InitialBalance); err != nil {
		return p, err
	}
	if e.OnHold != "" && e.OnHold != "0" {
		p.onHold = true
	}
	return p, nil
}

// delegationShares reads d's delegator shares on v at height, zero when it
// has none.
func (n *ledgerNode) delegationShares(d, v string, height int64) (*big.Int, error) {
	var resp stakingtypes.QueryDelegationResponse
	err := n.abciQuery("/cosmos.staking.v1beta1.Query/Delegation", &stakingtypes.QueryDelegationRequest{DelegatorAddr: d, ValidatorAddr: v}, &resp, height)
	var nf abciNotFound
	if errors.As(err, &nf) {
		return new(big.Int), nil
	}
	if err != nil {
		return nil, fmt.Errorf("delegation: %w", err)
	}
	if resp.DelegationResponse == nil {
		return new(big.Int), nil
	}
	return parseLegacyDec(resp.DelegationResponse.Delegation.Shares.String())
}

// redelegationsFrom reads every redelegation entry from validator src at
// height through the staking query's source-validator branch, which walks
// the chain's source index: the order the slash walks the entries in.
func (n *ledgerNode) redelegationsFrom(src string, height int64) ([]slashRedelegationEntry, error) {
	var out []slashRedelegationEntry
	var key []byte
	for i := 0; i < 1000; i++ {
		req := &stakingtypes.QueryRedelegationsRequest{SrcValidatorAddr: src, Pagination: &query.PageRequest{Key: key, Limit: 1000}}
		var resp stakingtypes.QueryRedelegationsResponse
		if err := n.abciQuery("/cosmos.staking.v1beta1.Query/Redelegations", req, &resp, height); err != nil {
			return nil, fmt.Errorf("redelegations: %w", err)
		}
		for _, r := range resp.RedelegationResponses {
			if r.Redelegation.ValidatorSrcAddress != src {
				return nil, fmt.Errorf("redelegations: a record from another validator was returned")
			}
			for _, e := range r.Entries {
				en := e.RedelegationEntry
				sh, err := parseLegacyDec(en.SharesDst.String())
				if err != nil {
					return nil, err
				}
				out = append(out, slashRedelegationEntry{
					Address: r.Redelegation.DelegatorAddress, Dst: r.Redelegation.ValidatorDstAddress,
					CreationHeight: en.CreationHeight, CompletionTime: en.CompletionTime.UTC(),
					InitialBalance: en.InitialBalance.BigInt(), SharesDst: sh, OnHold: en.UnbondingOnHoldRefCount > 0,
				})
			}
		}
		if resp.Pagination == nil || len(resp.Pagination.NextKey) == 0 {
			return out, nil
		}
		key = resp.Pagination.NextKey
	}
	return nil, fmt.Errorf("redelegations: too many pages")
}

// abciQuery runs one gRPC query over abci_query at height, refusing an
// answer at another height.
func (n *ledgerNode) abciQuery(method string, req, resp proto.Message, height int64) error {
	bz, err := proto.Marshal(req)
	if err != nil {
		return err
	}
	var body struct {
		Result struct {
			Response struct {
				Code   uint32 `json:"code"`
				Log    string `json:"log"`
				Value  string `json:"value"`
				Height string `json:"height"`
			} `json:"response"`
		} `json:"result"`
	}
	q := url.Values{"path": {`"` + method + `"`}, "data": {"0x" + hex.EncodeToString(bz)}, rpcHeightParam: {strconv.FormatInt(height, 10)}}
	if err := n.pace.read(func() error { return n.note(n.rpc.GetJSON("/abci_query", q, &body)) }); err != nil {
		return err
	}
	r := body.Result.Response
	if r.Code != 0 {
		if strings.Contains(r.Log, "version does not exist") || strings.Contains(r.Log, "no commit info found") {
			return errStateNotHeld
		}
		if strings.Contains(r.Log, "not found") {
			return abciNotFound{r.Log}
		}
		return fmt.Errorf("code %d: %s", r.Code, r.Log)
	}
	if r.Height != strconv.FormatInt(height, 10) {
		return fmt.Errorf("answered at height %q, not %d", r.Height, height)
	}
	v, err := base64.StdEncoding.DecodeString(r.Value)
	if err != nil {
		return err
	}
	return proto.Unmarshal(v, resp)
}

// errStateNotHeld is a node's answer that it no longer holds the height.
var errStateNotHeld = errors.New("the node no longer holds that height")

// abciNotFound is a query's answer that the record does not exist.
type abciNotFound struct{ log string }

func (e abciNotFound) Error() string { return e.log }
