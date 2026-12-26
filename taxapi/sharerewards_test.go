package taxapi

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	rewardOther  = "cosmos1otherowner"
	rewardRecord = "cosmos1recordaccount"
)

func reward(id, msg uint64, h int64, kv ...string) ledgerEvent {
	return msgEv(id, msg, h, ledgerShareReward, kv...)
}

// credits is the amounts of the reward-only events in events, and the rest.
func credits(events []ledgerEvent) (got []string, rest []ledgerEvent) {
	for _, ev := range events {
		if ev.Type == ledgerRewardOnly {
			got = append(got, fmt.Sprintf("%d %s", ev.Height, ev.Attrs[1].Value))
			continue
		}
		rest = append(rest, ev)
	}
	return got, rest
}

func TestSettleShareRewards(t *testing.T) {
	w := ledgerTestAddr
	recv := func(id, msg uint64, h int64, kv ...string) ledgerEvent {
		return msgEv(id, msg, h, "coin_received", kv...)
	}
	for name, c := range map[string]struct {
		events []ledgerEvent
		want   []string
	}{
		"no receipt": {
			[]ledgerEvent{reward(1, 1, 50, "withdraw_address", w, "amount", "7ibc/X,40uatom")},
			[]string{"50 7ibc/X,40uatom"},
		},
		"the same amount received": {
			[]ledgerEvent{recv(1, 1, 50, "receiver", w, "amount", "7ibc/X,40uatom"), reward(2, 1, 50, "withdraw_address", w, "amount", "7ibc/X,40uatom")},
			nil,
		},
		"received once for each record": {
			[]ledgerEvent{recv(1, 1, 50, "receiver", w, "amount", "15uatom"), recv(2, 1, 50, "receiver", w, "amount", "7ibc/X,25uatom"), reward(3, 1, 50, "withdraw_address", w, "amount", "7ibc/X,40uatom")},
			nil,
		},
		"received in one merged event with the record's own receipt": {
			[]ledgerEvent{recv(1, 1, 50, "receiver", rewardRecord, "amount", "40uatom", "receiver", w, "amount", "40uatom"), reward(2, 1, 50, "withdraw_address", w, "amount", "40uatom")},
			nil,
		},
		"only the record account received": {
			[]ledgerEvent{recv(1, 1, 50, "receiver", rewardRecord, "amount", "40uatom"), reward(2, 1, 50, "withdraw_address", w, "amount", "40uatom")},
			[]string{"50 40uatom"},
		},
		"received in another message": {
			[]ledgerEvent{recv(1, 1, 50, "receiver", w, "amount", "40uatom"), reward(2, 2, 50, "withdraw_address", w, "amount", "40uatom")},
			[]string{"50 40uatom"},
		},
		"a smaller receipt of something else": {
			[]ledgerEvent{recv(1, 1, 50, "receiver", w, "amount", "7uatom"), reward(2, 1, 50, "withdraw_address", w, "amount", "40uatom")},
			[]string{"50 40uatom"},
		},
		"one receipt covers one of two equal rewards": {
			[]ledgerEvent{recv(1, 1, 50, "receiver", w, "amount", "40uatom"), reward(2, 1, 50, "withdraw_address", w, "amount", "40uatom", "withdraw_address", w, "amount", "40uatom")},
			[]string{"50 40uatom"},
		},
		"another owner's reward": {
			[]ledgerEvent{reward(1, 1, 50, "withdraw_address", rewardOther, "amount", "40uatom", "withdraw_address", w, "amount", "3uatom")},
			[]string{"50 3uatom"},
		},
		"nothing paid": {
			[]ledgerEvent{reward(1, 1, 50, "withdraw_address", w, "amount", "")},
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, rest := credits(settleShareRewards(c.events, w, "uatom"))
			require.Equal(t, c.want, got)
			var others []ledgerEvent
			for _, ev := range c.events {
				if ev.Type != ledgerShareReward {
					others = append(others, ev)
				}
			}
			require.Equal(t, others, rest, "every other event is kept as it was")
		})
	}
	// Without a reward event the list itself comes back.
	plain := []ledgerEvent{recv(1, 1, 50, "receiver", w, "amount", "7uatom")}
	require.Equal(t, plain, settleShareRewards(plain, w, "uatom"))
}

func TestWalkBackShareRewardWithoutReceipt(t *testing.T) {
	walk := func(events ...ledgerEvent) map[int64]ledgerHoldings {
		got, err := walkBack(ledgerInput{
			Address: ledgerTestAddr, BondDenom: "uatom",
			Anchor: ledgerAnchor{Height: 100, Bank: map[string]*big.Int{"uatom": bi(1000), "ibc/X": bi(7)}},
			Events: settleShareRewards(events, ledgerTestAddr, "uatom"),
		}, []int64{50, 49})
		require.NoError(t, err)
		return got
	}
	only := reward(2, 1, 50, "withdraw_address", ledgerTestAddr, "amount", "7ibc/X,40uatom")
	got := walk(only)
	intsEqual(t, "after", got[50].Liquid, map[string]int64{"uatom": 1000, "ibc/X": 7})
	intsEqual(t, "before", got[49].Liquid, map[string]int64{"uatom": 960})
	got = walk(msgEv(1, 1, 50, "coin_received", "receiver", ledgerTestAddr, "amount", "7ibc/X,40uatom"), only)
	intsEqual(t, "before, with a receipt", got[49].Liquid, map[string]int64{"uatom": 960})

	// An amount that cannot be read refuses the wallet's earlier days.
	bad := settleShareRewards([]ledgerEvent{reward(2, 1, 50, "withdraw_address", ledgerTestAddr, "amount", "4 0uatom")}, ledgerTestAddr, "uatom")
	_, err := walkBack(ledgerInput{Address: ledgerTestAddr, BondDenom: "uatom", Anchor: ledgerAnchor{Height: 100, Bank: map[string]*big.Int{"uatom": bi(1000)}}, Events: bad}, []int64{49})
	require.Error(t, err)
}

// A reward-only withdrawal in a redemption's message leaves the redemption's
// own spend as it was read.
func TestShareRewardWithoutReceiptKeepsRedemption(t *testing.T) {
	token := ledgerTestVal + "/101"
	events := []ledgerEvent{
		msgEv(1, 9, 50, "coin_received", "receiver", ledgerTestAddr, "amount", "201uatom"),
		msgEv(2, 9, 50, "coin_spent", "spender", ledgerTestAddr, "amount", "201uatom"),
		msgEv(4, 9, 50, "redeem_shares", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "shares", "200"+token, "amount", "200uatom"),
	}
	in := ledgerInput{Address: ledgerTestAddr, BondDenom: "uatom", Events: events}
	want := redeemedTokensByEvent(in)
	require.Len(t, want, 1)
	in.Events = append([]ledgerEvent{}, events[:2]...)
	in.Events = append(in.Events, msgEv(3, 9, 50, ledgerRewardOnly, "receiver", ledgerTestAddr, "amount", "5uatom"), events[2])
	require.Equal(t, want, redeemedTokensByEvent(in))
}

// The wallet's ordinary walk, its block-driven reads, the segmented walk and
// the reconciliation's bank movements each count a share record reward once,
// whether or not the chain recorded its receipt.
func TestShareRewardWithoutReceiptPostgres(t *testing.T) {
	sc := newSegScenario(t)
	f, s, addr := sc.f, sc.s, sc.wallets[1]
	inBefore, outBefore, _, err := s.nativeBankFlows(segChain, addr, 238, 249)
	require.NoError(t, err)

	// A withdrawal of every record's rewards before SDK 0.47: no receipt.
	f.msg(240, fxe(ledgerShareReward, "withdraw_address", addr, "amount", "3ibc/AAA,700uatom"))
	f.move(addr, "uatom", 700)
	f.move(addr, "ibc/AAA", 3)
	// The same message since: one receipt a record, and their total.
	f.msg(242, fxe("coin_received", "receiver", addr, "amount", "40uatom"), fxe("coin_received", "receiver", addr, "amount", "50uatom"),
		fxe(ledgerShareReward, "withdraw_address", addr, "amount", "90uatom"))
	f.move(addr, "uatom", 90)
	// A delegation's reward.
	f.msg(244, fxe("withdraw_rewards", "delegator", addr, "amount", "20uatom", "validator", testValoper(t, 21)), fxe("coin_received", "receiver", addr, "amount", "20uatom"))
	f.move(addr, "uatom", 20)
	// A failed withdrawal: the index keeps its message without events.
	tx, m := f.id(), f.id()
	require.NoError(t, s.db.Exec("INSERT INTO txes VALUES (?, 246, ?, 5)", tx, fmt.Sprintf("HASH%d", tx)).Error)
	require.NoError(t, s.db.Exec("INSERT INTO messages VALUES (?, ?)", m, tx).Error)
	// Another owner's reward-only withdrawal changes nothing here.
	f.msg(247, fxe(ledgerShareReward, "withdraw_address", rewardOther, "amount", "900uatom"))

	in, out, status, err := s.nativeBankFlows(segChain, addr, 238, 249)
	require.NoError(t, err)
	require.Equal(t, balanceExact, status)
	require.Equal(t, "810", in.Sub(inBefore).String())
	require.Equal(t, outBefore.String(), out.String())

	var targets []heightTime
	for _, h := range []int64{239, 240, 241, 242, 243, 244, 245, 246, 247, 250} {
		targets = append(targets, heightTime{Height: h})
	}
	end := f.bank[addr]["uatom"].Int64()
	want := []int64{end - 810, end - 110, end - 110, end - 20, end - 20, end, end, end, end, end}
	blocked := &Server{db: s.db, native: s.native, readOnlyLedger: true, blockReads: true}
	check := func(name string, days []walletDay) {
		require.Len(t, days, len(targets), name)
		for i, d := range days {
			require.Empty(t, d.Status, "%s at %d: %s", name, targets[i].Height, d.Reason)
			require.Equal(t, want[i], d.Holdings.Liquid["uatom"].Int64(), "%s at %d", name, targets[i].Height)
			ibc := int64(0)
			if v := d.Holdings.Liquid["ibc/AAA"]; v != nil {
				ibc = v.Int64()
			}
			if targets[i].Height < 240 {
				ibc += 3
			}
			require.Equal(t, f.bank[addr]["ibc/AAA"].Int64(), ibc, "%s ibc at %d", name, targets[i].Height)
		}
	}
	days, _, err := s.rebuildHoldings(segChain, sc.ids, sc.node, addr, targets)
	require.NoError(t, err)
	check("walk", days)
	days, _, err = blocked.rebuildHoldings(segChain, sc.ids, sc.node, addr, targets)
	require.NoError(t, err)
	check("block reads", days)
	for _, segment := range []int64{1000, 3} {
		got, _, failed, err := s.segmentedHoldings(segChain, sc.ids, sc.node, sc.wallets, targets, segment, nil)
		require.NoError(t, err)
		require.Empty(t, failed)
		check(fmt.Sprintf("segments of %d", segment), got[addr])
	}
}
