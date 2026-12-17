package taxapi

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/shopspring/decimal"
)

func (l *dbFlowLoader) slashes(start, end time.Time) ([]flowEvent, error) {
	key := [2]time.Time{start, end}
	l.mu.Lock()
	if v, ok := l.slashed[key]; ok {
		l.mu.Unlock()
		return v, nil
	}
	l.mu.Unlock()
	out, err := flowRead(func() ([]flowEvent, error) { return l.s.flowSlashes(l.chain, l.node, start, end) })
	if err != nil {
		return nil, err
	}
	if l.archive != nil && l.chain == apiMainnet {
		var receipts []FlowArchiveReceipt
		err := l.archive.infractions(out, &receipts)
		l.mu.Lock()
		l.slashReceipts = append(l.slashReceipts, receipts...)
		l.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	l.mu.Lock()
	if l.slashed == nil {
		l.slashed = map[[2]time.Time][]flowEvent{}
	}
	l.slashed[key] = out
	l.mu.Unlock()
	return out, nil
}

// archiveEvidence is the archive receipts a trace keeps: the reads for the
// wallets it attempted, and this loader's own double-sign evidence reads.
// The receipts are kept in the order the reads finished, which concurrent
// opening reads make differ from run to run; the evidence lists them in one
// order so two runs that read the same blocks keep the same document.
func (l *dbFlowLoader) archiveEvidence(attempted map[string]bool) []FlowArchiveReceipt {
	out := l.archive.evidence(attempted)
	l.mu.Lock()
	out = append(out, l.slashReceipts...)
	l.mu.Unlock()
	canonicalReuse(out)
	sortArchiveReceipts(out)
	return out
}

// canonicalReuse names which receipts of one block read were fetched and
// which reused the cached header by order, not by which wallet's read
// happened to reach the endpoint first: the first as many receipts of each
// read as were fetched are the fetched ones.
func canonicalReuse(rs []FlowArchiveReceipt) {
	type read struct {
		height                            int64
		method, path, data, sha, response string
	}
	key := func(r FlowArchiveReceipt) read {
		return read{r.Height, r.Method, r.QueryPath, r.RequestData, r.SHA256, r.Response}
	}
	fetched := map[read]int{}
	for _, r := range rs {
		if !r.Reused {
			fetched[key(r)]++
		}
	}
	order := make([]int, len(rs))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return rs[order[i]].Address < rs[order[j]].Address })
	for _, i := range order {
		k := key(rs[i])
		rs[i].Reused = fetched[k] == 0
		if fetched[k] > 0 {
			fetched[k]--
		}
	}
}

func sortArchiveReceipts(rs []FlowArchiveReceipt) {
	sort.SliceStable(rs, func(i, j int) bool {
		a, b := rs[i], rs[j]
		switch {
		case a.Address != b.Address:
			return a.Address < b.Address
		case a.Height != b.Height:
			return a.Height < b.Height
		case a.Method != b.Method:
			return a.Method < b.Method
		case a.QueryPath != b.QueryPath:
			return a.QueryPath < b.QueryPath
		case a.RequestData != b.RequestData:
			return a.RequestData < b.RequestData
		case a.SHA256 != b.SHA256:
			return a.SHA256 < b.SHA256
		case a.Response != b.Response:
			return a.Response < b.Response
		}
		return !a.Reused && b.Reused
	})
}

// flowSlashes loads validator slashes in [start, end) as flow events. Slash
// events are found by their reason attribute, which the attribute value
// index covers, as ledgerSlashes does. The fraction a slash took from every
// delegation is the tokens it burned from the validator over the validator's
// tokens at the infraction, which the event gives as power. Events from
// before the chain emitted burned_coins take the slashing parameters.
func (s *Server) flowSlashes(chain string, node *ledgerNode, start, end time.Time) ([]flowEvent, error) {
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return nil, err
	}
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
AND t.type = 'slash' AND b.chain_id IN @ids AND b.time_stamp >= @start AND b.time_stamp < @end
ORDER BY b.height, be.id, a.index`,
		map[string]any{"reasons": reasons, "ids": ids, "start": start, "end": end}).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("slashes: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var known []ValidatorConsensus
	if err := s.db.Find(&known).Error; err != nil {
		return nil, fmt.Errorf("recorded validators: %w", err)
	}
	cons := map[string]string{}
	for _, k := range known {
		cons[k.ConsAddress] = k.Operator
	}
	var params *[2]decimal.Decimal
	var out []flowEvent
	for _, ev := range groupLedgerRows(rows) {
		for _, rec := range ev.records() {
			op, ok := cons[rec["address"]]
			if !ok && node != nil {
				h, err := node.latestHeight()
				if err == nil {
					var live map[string]string
					if live, err = s.consensusOperators(node, h); err == nil {
						cons = live
						op, ok = cons[rec["address"]]
					}
				}
				if err != nil {
					return nil, fmt.Errorf("slashed validator operators: %w", err)
				}
			}
			if !ok {
				return nil, fmt.Errorf("slashed validator at height %d cannot be matched to an operator", ev.Height)
			}
			doubleSign := rec["reason"] == "double_sign"
			power, err := decimal.NewFromString(rec["power"])
			if err != nil || !power.IsPositive() {
				return nil, fmt.Errorf("slash at height %d has no power", ev.Height)
			}
			tokens := power.Mul(decimal.NewFromBigInt(sdk.DefaultPowerReduction.BigInt(), 0))
			var burned, fraction decimal.Decimal
			if v, has := rec["burned_coins"]; has {
				if burned, err = decimal.NewFromString(strings.TrimSuffix(v, s.native.Denom)); err != nil {
					return nil, fmt.Errorf("slash at height %d: burned coins: %w", ev.Height, err)
				}
				fraction = burned.DivRound(tokens, flowProRataPrecision*2)
			} else {
				if params == nil {
					if node == nil {
						return nil, fmt.Errorf("slash at height %d names no burned coins and no node gives the slashing parameters", ev.Height)
					}
					h, err := node.latestHeight()
					if err != nil {
						return nil, fmt.Errorf("slashing params: %w", err)
					}
					downtime, double, err := node.slashFractions(h)
					if err != nil {
						return nil, fmt.Errorf("slashing params: %w", err)
					}
					params = &[2]decimal.Decimal{downtime, double}
				}
				fraction = params[0]
				if doubleSign {
					fraction = params[1]
				}
				burned = tokens.Mul(fraction).Floor()
			}
			if !fraction.IsPositive() || !burned.IsPositive() {
				continue
			}
			if fraction.GreaterThan(decimal.NewFromInt(1)) {
				return nil, fmt.Errorf("slash at height %d burned more than the validator's power", ev.Height)
			}
			out = append(out, flowEvent{
				Key:      flowKey{Time: ev.Time.UTC(), Height: ev.Height, Sub: flowSlashSub},
				Category: flowCatSlash, Dir: apiOut, Amount: burned, Validator: op,
				Fraction: fraction, DoubleSign: doubleSign, Consensus: rec["address"],
			})
		}
	}
	return out, nil
}

// flowSlashReceiptAddress names the archive reads of double-sign evidence,
// which belong to no traced wallet. Each loader keeps its own (slashReceipts).
const flowSlashReceiptAddress = "double-sign-evidence"

// infractions sets Infraction on every double sign from the evidence in its
// slash block. The evidence module slashes at the evidence height less the
// validator update delay, and the staking module reaches only the entries
// begun at or after that height. A block without evidence for the validator
// leaves the slash reaching back one unbonding period.
func (a *flowArchive) infractions(slashes []flowEvent, receipts *[]FlowArchiveReceipt) error {
	for i := range slashes {
		e := &slashes[i]
		if !e.DoubleSign {
			continue
		}
		_, bz, err := bech32.DecodeAndConvert(e.Consensus)
		if err != nil {
			return fmt.Errorf("double sign at height %d: consensus address: %w", e.Key.Height, err)
		}
		q := url.Values{"height": {strconv.FormatInt(e.Key.Height, 10)}}
		var body flowEvidenceBlock
		if err := a.response(flowSlashReceiptAddress, e.Key.Height, "block", q, &body, receipts); err != nil {
			return err
		}
		h, err := body.infraction(e.Key.Height, strings.ToUpper(hex.EncodeToString(bz)))
		if err != nil {
			return err
		}
		if h > 0 {
			e.Infraction = h - flowValidatorUpdateDelay
		}
	}
	return nil
}

// flowValidatorUpdateDelay is sdk.ValidatorUpdateDelay.
const flowValidatorUpdateDelay = 1

type flowEvidenceBlock struct {
	Result struct {
		Block struct {
			Header struct {
				ChainID string `json:"chain_id"`
				Height  string `json:"height"`
			} `json:"header"`
			Evidence struct {
				Evidence []struct {
					Type  string `json:"type"`
					Value struct {
						VoteA struct {
							Height           string `json:"height"`
							ValidatorAddress string `json:"validator_address"`
						} `json:"vote_a"`
						CommonHeight        string `json:"common_height"`
						ByzantineValidators []struct {
							Address string `json:"address"`
						} `json:"byzantine_validators"`
					} `json:"value"`
				} `json:"evidence"`
			} `json:"evidence"`
		} `json:"block"`
	} `json:"result"`
}

// infraction is the height of the first evidence in the block at height that
// names the validator with hex consensus address cons, or 0 when none does.
// The evidence module handles a block's evidence in order and tombstones the
// validator on the first, so later evidence for it slashes nothing. A
// duplicate vote names its vote height, a light client attack its common
// height with the validator among the byzantine ones.
func (b flowEvidenceBlock) infraction(height int64, cons string) (int64, error) {
	if b.Result.Block.Header.ChainID != "cosmoshub-4" || b.Result.Block.Header.Height != strconv.FormatInt(height, 10) {
		return 0, fmt.Errorf("commission archive chain or header height mismatch")
	}
	for _, ev := range b.Result.Block.Evidence.Evidence {
		at := ""
		switch ev.Type {
		case "tendermint/DuplicateVoteEvidence":
			if strings.EqualFold(ev.Value.VoteA.ValidatorAddress, cons) {
				at = ev.Value.VoteA.Height
			}
		case "tendermint/LightClientAttackEvidence":
			for _, v := range ev.Value.ByzantineValidators {
				if strings.EqualFold(v.Address, cons) {
					at = ev.Value.CommonHeight
				}
			}
		}
		if at == "" {
			continue
		}
		h, err := strconv.ParseInt(at, 10, 64)
		if err != nil || h <= 0 || h > height {
			return 0, fmt.Errorf("double sign at height %d: invalid evidence height", height)
		}
		return h, nil
	}
	return 0, nil
}
