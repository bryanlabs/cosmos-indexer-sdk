package tax

import (
	"encoding/json"
	"strconv"

	sdkmath "cosmossdk.io/math"
	indexerTxTypes "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// TriggerWithdrawAddress marks the transfer from a delegator to the withdraw
// address the distribution module paid its reward to.
const TriggerWithdrawAddress = "withdraw_address"

const detailRewardTrigger = "reward_trigger"

// Reasons the parser books no withdraw-address transfer for a delegator's
// rewards, because the message's payments do not show where they went.
const (
	// WithdrawRefusedPaidDelegator: the module paid the delegator itself and
	// another account in the same message, so the other payment may be
	// someone else's reward.
	WithdrawRefusedPaidDelegator = "paid_delegator"
	// WithdrawRefusedManyRecipients: the module paid more than one other
	// account, so which one holds this delegator's reward is a guess.
	WithdrawRefusedManyRecipients = "many_recipients"
)

// withdrawAddressPaid returns rewards unchanged and queues, in state, the
// movement of those coins to the delegator's withdraw address. The reward
// rows name the delegator, whose income it is (INF-213), but the chain paid
// the coins elsewhere. Without a transfer the delegator's lots hold coins it
// never had and the withdraw address receives coins from nowhere. The move
// is booked only when the distribution module paid exactly one account in
// the message and that account is not the delegator; it carries the booked
// reward per denom, at most what that account was paid. Anything else is a
// refusal kept in state. The rows wait until the top-level message is done,
// so they follow every existing row, and an authz inner message keeps its
// own delegator.
//
// Each move and the reward rows it moves share one withdrawal number, so the
// top-level message can record on the move the row it follows
// (anchorWithdrawalMoves). The number is taken from the chain's own events:
// the reward rows of this withdrawal are the ones this message's log paid.
func withdrawAddressPaid(state *classificationState, log *indexerTxTypes.LogMessage, delegator, trigger string, rewards []TaxableEvent) []TaxableEvent {
	moves, refused := withdrawAddressEvents(log, delegator, trigger, rewards)
	if len(moves) != 0 {
		tagWithdrawal(state, delegator, rewards, moves)
	}
	state.paid = append(state.paid, moves...)
	if refused != "" {
		state.refused = append(state.refused, refused)
	}
	return rewards
}

// tagWithdrawal gives moves and the delegator's reward rows among rows a new
// withdrawal number.
func tagWithdrawal(state *classificationState, delegator string, rows, moves []TaxableEvent) {
	state.withdrawals++
	for i := range rows {
		if rows[i].Category == string(CategoryReward) && rows[i].ToAddr == delegator {
			rows[i].withdrawal = state.withdrawals
		}
	}
	for i := range moves {
		moves[i].withdrawal = state.withdrawals
	}
}

// detailRewardSub, on a withdraw-address move, is the sub index of the last
// reward row of the withdrawal it moves. The coins exist from that row on,
// so a replay places the move right after it, before the message's later
// rows spend them.
const detailRewardSub = "reward_sub"

// anchorWithdrawalMoves records detailRewardSub on each move of the
// top-level message's rows, numbered as IndexMessage numbers them, and
// clears the withdrawal numbers. A move whose rewards are not among the rows
// gets no anchor.
func anchorWithdrawalMoves(events []TaxableEvent) {
	last := map[int]int{}
	for i, e := range events {
		if e.withdrawal != 0 && e.Category == string(CategoryReward) {
			last[e.withdrawal] = i
		}
	}
	for i := range events {
		w := events[i].withdrawal
		events[i].withdrawal = 0
		if w == 0 || events[i].RewardTrigger != TriggerWithdrawAddress || events[i].Category != string(CategoryTransfer) {
			continue
		}
		sub, ok := last[w]
		if !ok {
			continue
		}
		detail := map[string]string{}
		if events[i].Detail != "" {
			if err := json.Unmarshal([]byte(events[i].Detail), &detail); err != nil {
				continue
			}
		}
		detail[detailRewardSub] = strconv.Itoa(sub)
		events[i].Detail = detailJSON(detail)
	}
}

// redeemRewardsPaid is withdrawAddressPaid for a tokenize-share redeem, which
// pays out two rewards. The redeemer's own comes from the distribution module
// like any other; that module also pays the redeemed record's account, which
// is no withdraw address and is left out of the pairing. The record's reward
// is then paid by that account, to the one address its events name, and moves
// there when the redeemer is booked for it and the address is another account.
func redeemRewardsPaid(state *classificationState, log *indexerTxTypes.LogMessage, delegator string, rawShares []byte, own, record []TaxableEvent) []TaxableEvent {
	const trigger = "redeem"
	skip := ""
	if _, id := shareDenomRecord(rawShares); id != "" {
		skip = lsmRecordAccount(id)
	}
	moves, refused := withdrawAddressEventsExcept(log, delegator, trigger, own, skip)
	if refused != "" {
		state.refused = append(state.refused, refused)
	}
	if payee := recordRewardPayee(log); payee != "" && payee != delegator {
		for _, e := range record {
			if e.ToAddr == delegator {
				moves = addMove(moves, withdrawMove(delegator, payee, trigger, e.Amount, e.Denom))
			}
		}
	}
	rows := append(append([]TaxableEvent{}, own...), record...)
	if len(moves) != 0 {
		tagWithdrawal(state, delegator, rows, moves)
	}
	state.paid = append(state.paid, moves...)
	return rows
}

// recordRewardPayee is the one address the log's tokenize-share rewards were
// paid to, or "" when they name none or several.
func recordRewardPayee(log *indexerTxTypes.LogMessage) string {
	payee := ""
	for _, ev := range log.Events {
		if ev.Type != eventWithdrawTokenizeShareReward {
			continue
		}
		for _, a := range ev.Attributes {
			if a.Key != attributeWithdrawAddress {
				continue
			}
			if payee != "" && payee != a.Value {
				return ""
			}
			payee = a.Value
		}
	}
	return payee
}

func withdrawMove(delegator, recipient, trigger, amount, denom string) TaxableEvent {
	return TaxableEvent{
		Category: string(CategoryTransfer), FromAddr: delegator, ToAddr: recipient,
		Amount: amount, Denom: denom, RewardTrigger: TriggerWithdrawAddress,
		Detail: detailJSON(map[string]string{detailProtocol: moduleDistribution, detailRewardTrigger: trigger}),
	}
}

// addMove adds m to the move of the same coin to the same address, or as a
// new one.
func addMove(moves []TaxableEvent, m TaxableEvent) []TaxableEvent {
	for i := range moves {
		if moves[i].ToAddr != m.ToAddr || moves[i].Denom != m.Denom {
			continue
		}
		a, okA := sdkmath.NewIntFromString(moves[i].Amount)
		b, okB := sdkmath.NewIntFromString(m.Amount)
		if okA && okB {
			moves[i].Amount = a.Add(b).String()
			return moves
		}
	}
	return append(moves, m)
}

func withdrawAddressEvents(log *indexerTxTypes.LogMessage, delegator, trigger string, rewards []TaxableEvent) ([]TaxableEvent, string) {
	return withdrawAddressEventsExcept(log, delegator, trigger, rewards, "")
}

// withdrawAddressEventsExcept pairs as withdrawAddressPaid describes, without
// the module's payments to skip.
func withdrawAddressEventsExcept(log *indexerTxTypes.LogMessage, delegator, trigger string, rewards []TaxableEvent, skip string) ([]TaxableEvent, string) {
	if log == nil || delegator == "" {
		return nil, ""
	}
	booked := map[string]sdkmath.Int{}
	var denoms []string
	for _, r := range rewards {
		if r.Category != string(CategoryReward) || r.ToAddr != delegator {
			continue
		}
		amount, ok := sdkmath.NewIntFromString(r.Amount)
		if !ok || !amount.IsPositive() {
			continue
		}
		if cur, seen := booked[r.Denom]; seen {
			booked[r.Denom] = cur.Add(amount)
		} else {
			booked[r.Denom] = amount
			denoms = append(denoms, r.Denom)
		}
	}
	if len(booked) == 0 {
		return nil, ""
	}
	paidSelf := false
	recipient := ""
	paid := map[string]sdkmath.Int{}
	for _, p := range transferRuns(log, distributionModuleAddress) {
		if !p.coins.IsAllPositive() || skip != "" && p.recipient == skip {
			continue
		}
		if p.recipient == delegator {
			paidSelf = true
			continue
		}
		if recipient != "" && recipient != p.recipient {
			return nil, WithdrawRefusedManyRecipients
		}
		recipient = p.recipient
		for _, c := range p.coins {
			if cur, seen := paid[c.Denom]; seen {
				paid[c.Denom] = cur.Add(c.Amount)
			} else {
				paid[c.Denom] = c.Amount
			}
		}
	}
	switch {
	case recipient == "":
		return nil, ""
	case paidSelf:
		return nil, WithdrawRefusedPaidDelegator
	}
	out := make([]TaxableEvent, 0, len(denoms))
	for _, denom := range denoms {
		got, ok := paid[denom]
		if !ok || !got.IsPositive() {
			continue
		}
		out = append(out, withdrawMove(delegator, recipient, trigger, sdkmath.MinInt(got, booked[denom]).String(), denom))
	}
	return out, ""
}

// WithdrawAddressRefusals classifies a message as the parser does and counts,
// per reason, the delegators whose rewards got no withdraw-address transfer.
func WithdrawAddressRefusals(cosmosMsg sdk.Msg, log *indexerTxTypes.LogMessage) map[string]int {
	state := &classificationState{}
	classifyWithState(cosmosMsg, log, state, 0, "")
	out := map[string]int{}
	for _, r := range state.refused {
		out[r]++
	}
	return out
}

// MoveRewardSub is the sub index a withdraw-address move names as the last
// reward row it moves (detailRewardSub), and whether it names one.
func MoveRewardSub(e TaxableEvent) (int, bool) {
	if e.RewardTrigger != TriggerWithdrawAddress || e.Category != string(CategoryTransfer) || e.Detail == "" {
		return 0, false
	}
	var d map[string]string
	if err := json.Unmarshal([]byte(e.Detail), &d); err != nil {
		return 0, false
	}
	v, present := d[detailRewardSub]
	if !present {
		return 0, false
	}
	sub, err := strconv.Atoi(v)
	if err != nil || sub < 0 || strconv.Itoa(sub) != v {
		return 0, false
	}
	return sub, true
}

// WithMoveRewardSub is e with its detailRewardSub set to sub, or removed
// when ok is false. Rows that are not withdraw-address moves come back
// unchanged.
func WithMoveRewardSub(e TaxableEvent, sub int, ok bool) TaxableEvent {
	if e.RewardTrigger != TriggerWithdrawAddress || e.Category != string(CategoryTransfer) {
		return e
	}
	d := map[string]string{}
	if e.Detail != "" {
		if err := json.Unmarshal([]byte(e.Detail), &d); err != nil {
			return e
		}
	}
	delete(d, detailRewardSub)
	if ok {
		d[detailRewardSub] = strconv.Itoa(sub)
	}
	e.Detail = detailJSON(d)
	return e
}
