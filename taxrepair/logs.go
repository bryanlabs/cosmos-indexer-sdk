package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/DefiantLabs/cosmos-indexer/config"
	txlog "github.com/DefiantLabs/cosmos-indexer/cosmos/modules/tx"
	"github.com/DefiantLabs/cosmos-indexer/tax"
	sdk "github.com/cosmos/cosmos-sdk/types"
	dist "github.com/cosmos/cosmos-sdk/x/distribution/types"
)

func attributes(e txlog.LogMessageEvent) map[string]string {
	out := map[string]string{}
	for _, a := range e.Attributes {
		out[a.Key] = a.Value
	}
	return out
}

func parse(msg sdk.Msg, log *txlog.LogMessage) ([]tax.TaxableEvent, error) {
	data, err := (&tax.Parser{ID: "taxrepair"}).ParseMessage(msg, log, config.IndexConfig{})
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, fmt.Errorf("parser returned nil")
	}
	return (*data).([]tax.TaxableEvent), nil
}

// Production disabled storage of message_bytes. Standard staking messages can
// still be reconstructed from their authoritative message action/sender events:
// only the delegator is used by the reward classifier, not principal amounts.
// No reconstructed message is signed, submitted, or broadcast anywhere.
func fromStoredLog(typ string, log *txlog.LogMessage, old []tax.TaxableEvent) ([]tax.TaxableEvent, error) {
	sender := ""
	for _, e := range log.Events {
		a := attributes(e)
		if e.Type == "message" && a["action"] == typ {
			if sender != "" && sender != a["sender"] {
				return nil, fmt.Errorf("ambiguous message sender")
			}
			sender = a["sender"]
		}
	}
	if typ == "/cosmos.authz.v1beta1.MsgExec" {
		return authzFromStoredLog(log, old)
	}
	if typ == "/cosmos.distribution.v1beta1.MsgWithdrawValidatorCommission" {
		if sender == "" {
			return nil, fmt.Errorf("stored message has no action/sender event")
		}
		validator := ""
		for _, e := range log.Events {
			if e.Type == "withdraw_commission" {
				a := attributes(e)
				if a["validator"] != "" {
					validator = a["validator"]
				}
			}
		}
		if validator == "" && strings.HasPrefix(sender, "cosmosvaloper1") {
			validator = sender
		}
		// Do not change commission amounts in a delegator-reward repair. Retain the
		// existing record, adding a verified operator address only when available.
		out := append([]tax.TaxableEvent(nil), old...)
		for i := range out {
			out[i].ID = 0
			if out[i].Category == "commission" {
				out[i].ValidatorAddress = validator
				out[i].RewardTrigger = "commission"
			}
		}
		return out, nil
	}
	// Everything else is rebuilt from events and run through the production
	// parser exactly as the live indexer runs it.
	msg, err := tax.ReconstructMsg(typ, log)
	if err != nil {
		return nil, err
	}
	return parse(msg, log)
}

// For authz without body bytes, preserve non-reward classifications verbatim,
// except contract swap legs, which are rebuilt from the log (replayAuthzSwapLegs).
// Each on-chain withdrawal is passed individually through the same production
// classifier, retaining its delegator and validator. Event grouping identifies
// staking auto-withdrawals; unknown inner actions are labelled authz, not guessed.
// LSM uses module-account hops, so refuse mixed LSM logs rather than misattribute.
func authzFromStoredLog(log *txlog.LogMessage, old []tax.TaxableEvent) ([]tax.TaxableEvent, error) {
	triggers := map[string]string{}
	for _, e := range log.Events {
		if strings.Contains(e.Type, "tokeniz") || strings.Contains(e.Type, "redeem") {
			return nil, fmt.Errorf("authz LSM log needs original transaction body")
		}
		a := attributes(e)
		key := a["authz_msg_index"]
		switch e.Type {
		case triggerDelegate:
			triggers[key] = triggerDelegate
		case "unbond":
			triggers[key] = "undelegate"
		case triggerRedelegate:
			triggers[key] = triggerRedelegate
		}
	}
	// Rows this function recomputes (rewards and staking principal records)
	// are dropped from the old set so a second replay is a no-op; anything
	// else the original indexing produced is preserved verbatim.
	recomputed := map[string]bool{categoryReward: true, string(tax.CategoryDelegate): true, string(tax.CategoryUndelegate): true, string(tax.CategoryRedelegate): true, string(tax.CategoryCancelUnbonding): true}
	legs, rebuild, err := replayAuthzSwapLegs(log, old)
	if err != nil {
		return nil, err
	}
	out := []tax.TaxableEvent{}
	placed := false
	for _, e := range old {
		if recomputed[e.Category] {
			continue
		}
		if rebuild && tax.DEXSwapLeg(e) {
			if !placed {
				out = append(out, legs...)
				placed = true
			}
			continue
		}
		e.ID = 0
		out = append(out, e)
	}
	if rebuild && !placed {
		out = append(out, legs...)
	}
	// The delegator of each inner message, from its reward withdrawal when
	// the staking event itself does not name one.
	delegatorByIndex := map[string]string{}
	for _, event := range log.Events {
		if event.Type == "withdraw_rewards" {
			a := attributes(event)
			if a["delegator"] != "" {
				delegatorByIndex[a["authz_msg_index"]] = a["delegator"]
			}
		}
	}
	var principal []tax.TaxableEvent
	for _, event := range log.Events {
		switch event.Type {
		case triggerDelegate, "unbond", triggerRedelegate, "cancel_unbonding_delegation":
		default:
			continue
		}
		a := attributes(event)
		who := a["delegator"]
		if who == "" {
			who = delegatorByIndex[a["authz_msg_index"]]
		}
		if who == "" {
			return nil, fmt.Errorf("authz staking event names no delegator; needs original transaction body")
		}
		principal = append(principal, tax.StakingPrincipalFromLog(&txlog.LogMessage{Events: []txlog.LogMessageEvent{event}}, who)...)
	}
	for _, event := range log.Events {
		if event.Type != "withdraw_rewards" {
			continue
		}
		a := attributes(event)
		if a["delegator"] == "" {
			return nil, fmt.Errorf("legacy authz withdrawal needs original transaction body")
		}
		rows, err := parse(&dist.MsgWithdrawDelegatorReward{DelegatorAddress: a["delegator"], ValidatorAddress: a["validator"]}, &txlog.LogMessage{Events: []txlog.LogMessageEvent{event}})
		if err != nil {
			return nil, err
		}
		trigger := triggers[a["authz_msg_index"]]
		if trigger == "" {
			trigger = "authz"
		}
		for i := range rows {
			rows[i].RewardTrigger = trigger
		}
		out = append(out, rows...)
	}
	out = append(out, principal...)
	return withAuthzWasmSupplement(out, log), nil
}

// errAuthzSwapRowsNotInLog is the class of a MsgExec whose stored swap legs
// its log holds no swap for.
var errAuthzSwapRowsNotInLog = errors.New("stored authz swap rows are not in the log; needs original transaction body")

// storedRowsRefusal refuses a message whose stored rows its log cannot give
// back. Those rows exist, so the empty replacement the planner takes for a
// trivial log would delete them: a refusal of this kind is never overridden.
type storedRowsRefusal struct{ error }

func (r storedRowsRefusal) Unwrap() error { return r.error }

// replayAuthzSwapLegs is the swap legs a replay writes for a MsgExec in place of
// its stored ones, and whether it replaces them. The supplement works out
// which coins are booked from the legs the current classifier gives, so the
// stored legs of an older classifier are rebuilt from the log the same way:
// kept beside that supplement they would leave a wallet's payment booked by
// neither. A message an indexer with the supplement wrote keeps its rows, as
// withAuthzWasmSupplement keeps them. A log that cannot give the legs back
// refuses the message.
func replayAuthzSwapLegs(log *txlog.LogMessage, old []tax.TaxableEvent) ([]tax.TaxableEvent, bool, error) {
	stored := false
	for _, e := range old {
		if supplement, fallback := tax.SupplementRow(e); supplement && !fallback {
			return nil, false, nil
		}
		stored = stored || tax.DEXSwapLeg(e)
	}
	legs, err := tax.AuthzSwapLegsForLog(log)
	if err != nil {
		return nil, false, storedRowsRefusal{err}
	}
	if stored && len(legs) == 0 {
		return nil, false, storedRowsRefusal{errAuthzSwapRowsNotInLog}
	}
	return legs, true, nil
}

// withAuthzWasmSupplement appends the wasm supplement rows of each contract
// message inside a MsgExec, in inner message order, after every other row,
// as the indexer writes them for the top-level message. The indexer runs
// only the rules that need no signer on contract messages inside a MsgExec,
// so the stored log gives the same rows. A message whose stored rows already
// hold a supplement row other than a bank fallback was written by an indexer
// that has the supplement and is left as it is. Bank fallback rows of an
// earlier repair are dropped by their marker and written again, so a second
// replay is a no-op and a replay after a rule change does not keep the old
// fallback next to a new row for the same coins.
func withAuthzWasmSupplement(rows []tax.TaxableEvent, log *txlog.LogMessage) []tax.TaxableEvent {
	out := make([]tax.TaxableEvent, 0, len(rows))
	for _, e := range rows {
		supplement, fallback := tax.SupplementRow(e)
		if supplement && !fallback {
			return rows
		}
		if !fallback {
			out = append(out, e)
		}
	}
	return append(out, tax.AuthzWasmSupplementForLog(log)...)
}

func rowKey(e tax.TaxableEvent) string {
	return strings.Join([]string{e.Category, e.Amount, e.Denom, e.Asset, e.FromAddr, e.ToAddr, e.ValidatorAddress, e.RewardTrigger, e.Detail}, "|")
}
