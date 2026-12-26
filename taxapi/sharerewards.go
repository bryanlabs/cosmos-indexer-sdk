package taxapi

import sdk "github.com/cosmos/cosmos-sdk/types"

// Withdrawing the rewards of every liquid staking share record an account
// owns (MsgWithdrawAllTokenizeShareRecordReward) runs each record's reward
// withdrawal and its payment to the owner in a cached context. Before SDK
// 0.47 (Gaia v15, cosmoshub-4 block 19639600) that context's events were
// dropped when it was written, so the payment left no coin_received,
// coin_spent or transfer event: only withdraw_tokenize_share_reward, with the
// total paid, names the owner. From SDK 0.47 on the same message emits both.
// The single-record withdrawal and a redemption's payout always emitted their
// receipts.
const (
	ledgerShareReward = "withdraw_tokenize_share_reward"
	// ledgerRewardOnly is a share record reward whose message records no
	// receipt of it: a credit to receiver of amount.
	ledgerRewardOnly = "share_reward_without_receipt"
)

// messageLedgerEvents groups addr's message event rows into the events the
// ledger walks.
func messageLedgerEvents(rows []ledgerAttrRow, addr, bondDenom string) []ledgerEvent {
	return settleShareRewards(groupLedgerRows(rows), addr, bondDenom)
}

// shareReward is the coins one record of a reward event paid.
type shareReward struct {
	ev    ledgerEvent
	coins sdk.Coins
}

// settleShareRewards takes the share record reward events out of events and
// gives addr a ledgerRewardOnly event for each reward its message shows no
// receipt of. Every other event is kept, in order. A list with no reward
// event is returned as it is. An amount that cannot be read is left to the
// walk, which refuses the wallet at that height.
func settleShareRewards(events []ledgerEvent, addr, bondDenom string) []ledgerEvent {
	// A message dated more than once is settled at each dating by itself.
	type dating struct {
		msg    uint64
		height int64
	}
	rewards := map[dating][]shareReward{}
	var order []dating
	var kept []ledgerEvent
	found := false
	credit := func(ev ledgerEvent, amount string) ledgerEvent {
		ev.Type = ledgerRewardOnly
		ev.Attrs = []ledgerAttr{{Key: "receiver", Value: addr}, {Key: "amount", Value: amount}}
		return ev
	}
	for i, ev := range events {
		if ev.Type != ledgerShareReward {
			if found {
				kept = append(kept, ev)
			}
			continue
		}
		if !found {
			found, kept = true, append(kept, events[:i]...)
		}
		at := dating{ev.Msg, ev.Height}
		for _, rec := range ev.records() {
			if rec["withdraw_address"] != addr {
				continue
			}
			coins, err := ledgerCoins(rec["amount"], bondDenom)
			if err != nil {
				kept = append(kept, credit(ev, rec["amount"]))
				continue
			}
			if coins.Empty() {
				continue
			}
			if rewards[at] == nil {
				order = append(order, at)
			}
			rewards[at] = append(rewards[at], shareReward{ev, coins})
		}
	}
	if !found {
		return events
	}
	receipts := map[dating][]sdk.Coins{}
	for _, ev := range events {
		at := dating{ev.Msg, ev.Height}
		if ev.Type != ledgerCoinReceived || rewards[at] == nil {
			continue
		}
		for _, rec := range ev.records() {
			if rec["receiver"] != addr {
				continue
			}
			if coins, err := ledgerCoins(rec["amount"], bondDenom); err == nil {
				receipts[at] = append(receipts[at], coins)
			}
		}
	}
	for _, at := range order {
		for _, r := range unreceiptedRewards(rewards[at], receipts[at]) {
			kept = append(kept, credit(r.ev, r.coins.String()))
		}
	}
	return kept
}

// unreceiptedRewards is the rewards none of the message's receipts cover. A
// receipt of exactly a reward's coins is that reward's. A withdrawal over
// several records is receipted once for each record, so a reward is also
// covered when the receipts left over hold all of its coins together. Each
// receipt covers one reward.
func unreceiptedRewards(rewards []shareReward, receipts []sdk.Coins) []shareReward {
	used := make([]bool, len(receipts))
	var open []shareReward
	for _, r := range rewards {
		covered := false
		for i, c := range receipts {
			if !used[i] && c.IsAllGTE(r.coins) && r.coins.IsAllGTE(c) {
				used[i], covered = true, true
				break
			}
		}
		if !covered {
			open = append(open, r)
		}
	}
	left := sdk.Coins{}
	for i, c := range receipts {
		if !used[i] {
			left = left.Add(c...)
		}
	}
	var out []shareReward
	for _, r := range open {
		if left.IsAllGTE(r.coins) {
			left = left.Sub(r.coins...)
			continue
		}
		out = append(out, r)
	}
	return out
}
