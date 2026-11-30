package taxapi

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// A hot wallet under the busy cutoff is exchange-like when enough of its
// many senders are deposit addresses that pass everything through, and it
// never staked; the deposit addresses that sweep into it stop as
// exchange-like too. A validator's operator account, a wallet that staked,
// a service whose senders spend elsewhere and a wallet with few senders stay
// traced, and so does a wallet that sweeps into an exchange-like wallet
// another rule labelled.
func TestCommissionFlowHotWalletAndDepositAddressPostgres(t *testing.T) {
	s := flowPGServer(t)
	const hot, staker, service, small, operator = "cosmos1hot", "cosmos1staker", "cosmos1service", "cosmos1small", "cosmos1operator"
	rows := []string{
		"CREATE TABLE message_event_attributes (value text)",
		"CREATE TABLE block_event_attributes (value text)",
	}
	// sweep makes n deposit addresses that a customer funds and that forward
	// all of it to to, plus n/4 senders that keep most of what they got.
	sweep := func(to string, n int) {
		rows = append(rows,
			fmt.Sprintf("INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) SELECT 'transfer', '5000', 'uatom', 'cosmos1customer'||g, '%[1]s-dep'||g, '2025-02-01T00:00:00Z' FROM generate_series(1,%[2]d) g", to, n),
			fmt.Sprintf("INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) SELECT 'transfer', '5000', 'uatom', '%[1]s-dep'||g, '%[1]s', '2025-02-02T00:00:00Z' FROM generate_series(1,%[2]d) g", to, n),
			fmt.Sprintf("INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) SELECT 'transfer', '5000', 'uatom', 'cosmos1funder', '%[1]s-keep'||g, '2025-02-01T00:00:00Z' FROM generate_series(1,%[2]d) g", to, n/4),
			fmt.Sprintf("INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) SELECT 'transfer', '1000', 'uatom', '%[1]s-keep'||g, '%[1]s', '2025-02-02T00:00:00Z' FROM generate_series(1,%[2]d) g", to, n/4),
			// Row counts for the busy cutoff and the sender bound.
			fmt.Sprintf("INSERT INTO message_event_attributes SELECT '%s' FROM generate_series(1,%d)", to, 3*n),
		)
	}
	sweep(hot, 200)
	sweep(staker, 200)
	sweep(operator, 200)
	sweep(small, 150)
	sweep("cosmos1redeemer", 200)
	sweep("cosmos1unbonder", 200)
	rows = append(rows,
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp, validator_address) VALUES ('delegate', '100', 'uatom', '"+staker+"', '', '2024-06-01T00:00:00Z', 'cosmosvaloper1x')",
		// Staking rows that name the wallet on to_addr.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp, validator_address) VALUES ('redeem_shares', '100', 'uatom', '', 'cosmos1redeemer', '2024-06-01T00:00:00Z', 'cosmosvaloper1x'), ('undelegate', '100', 'uatom', '', 'cosmos1unbonder', '2024-06-01T00:00:00Z', 'cosmosvaloper1x')",
		// A wallet that held coins before the window and sweeps only what it
		// received inside it: the commission may still be there.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '9000', 'uatom', 'cosmos1funder', 'cosmos1opening', '2024-12-01T00:00:00Z'), ('transfer', '9000', 'uatom', 'cosmos1funder', 'cosmos1opening', '2025-02-01T00:00:00Z'), ('transfer', '9000', 'uatom', 'cosmos1opening', '"+hot+"', '2025-01-15T00:00:00Z')",
		// A wallet the hot wallet paid, which sent only that much back.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '1000', 'uatom', '"+hot+"', 'cosmos1refund', '2025-02-01T00:00:00Z'), ('transfer', '1000', 'uatom', 'cosmos1funder', 'cosmos1refund', '2025-02-02T00:00:00Z'), ('transfer', '1000', 'uatom', 'cosmos1refund', '"+hot+"', '2025-02-03T00:00:00Z')",
		// A wallet whose rewards are paid to the hot wallet: the synthetic
		// withdraw-address move is not a sweep.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '1000', 'uatom', 'cosmos1funder', 'cosmos1redirect', '2025-02-01T00:00:00Z'), ('transfer', '1', 'uatom', 'cosmos1redirect', '"+hot+"', '2025-02-02T00:00:00Z')",
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp, reward_trigger) VALUES ('transfer', '999000', 'uatom', 'cosmos1redirect', '"+hot+"', '2025-02-03T00:00:00Z', 'withdraw_address')",
		// A chain of two pass-through wallets into the hot wallet: only the
		// last stops, whichever is classified first.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '4000', 'uatom', 'cosmos1funder', 'cosmos1chaina', '2025-02-01T00:00:00Z'), ('transfer', '4000', 'uatom', 'cosmos1chaina', 'cosmos1chainb', '2025-02-02T00:00:00Z'), ('transfer', '4000', 'uatom', 'cosmos1chainb', '"+hot+"', '2025-02-03T00:00:00Z')",
		// The service: 250 patrons who pay it part and spend the rest elsewhere.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) SELECT 'transfer', '5000', 'uatom', 'cosmos1funder', 'cosmos1patron'||g, '2025-02-01T00:00:00Z' FROM generate_series(1,250) g",
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) SELECT 'transfer', '2000', 'uatom', 'cosmos1patron'||g, '"+service+"', '2025-02-02T00:00:00Z' FROM generate_series(1,250) g",
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) SELECT 'transfer', '3000', 'uatom', 'cosmos1patron'||g, 'cosmos1shop', '2025-02-03T00:00:00Z' FROM generate_series(1,250) g",
		"INSERT INTO message_event_attributes SELECT '"+service+"' FROM generate_series(1,750)",
		// A wallet that keeps a quarter, and one that also pays a second wallet.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '8000', 'uatom', 'cosmos1funder', 'cosmos1partial', '2025-02-01T00:00:00Z'), ('transfer', '6000', 'uatom', 'cosmos1partial', '"+hot+"', '2025-02-02T00:00:00Z')",
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '8000', 'uatom', 'cosmos1funder', 'cosmos1split', '2025-02-01T00:00:00Z'), ('transfer', '7900', 'uatom', 'cosmos1split', '"+hot+"', '2025-02-02T00:00:00Z'), ('transfer', '50', 'uatom', 'cosmos1split', 'cosmos1friend', '2025-02-03T00:00:00Z')",
		// A wallet that forwards 95%: a pass-through sender for the hot-wallet
		// rule, but kept traced so the rest is not booked as exchange-like.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '8000', 'uatom', 'cosmos1funder', 'cosmos1nearly', '2025-02-01T00:00:00Z'), ('transfer', '7600', 'uatom', 'cosmos1nearly', '"+hot+"', '2025-02-02T00:00:00Z')",
		// A wallet that sweeps all of it into a wallet labelled by another rule.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '8000', 'uatom', 'cosmos1funder', 'cosmos1tomemo', '2025-02-01T00:00:00Z'), ('transfer', '8000', 'uatom', 'cosmos1tomemo', 'cosmos1memoex', '2025-02-02T00:00:00Z')",
		// A wallet that sweeps all of it into the service.
		"INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp) VALUES ('transfer', '8000', 'uatom', 'cosmos1funder', 'cosmos1tosvc', '2025-02-01T00:00:00Z'), ('transfer', '8000', 'uatom', 'cosmos1tosvc', '"+service+"', '2025-02-02T00:00:00Z')",
	)
	for _, sql := range rows {
		require.NoError(t, s.db.Exec(sql).Error, sql)
	}
	n, err := s.hotSenders(hot, flowPGWindowStart, flowPGWindowEnd, flowHotMinSenders)
	require.NoError(t, err)
	require.Equal(t, flowHotMinSenders, n, "the count stops at the bound")
	n, err = s.hotSenders(small, flowPGWindowStart, flowPGWindowEnd, flowHotMinSenders)
	require.NoError(t, err)
	require.Equal(t, 187, n)

	loader := func(private bool) *dbFlowLoader {
		return &dbFlowLoader{s: s, chain: apiMainnet, labels: map[string]AddressLabel{
			operator:        {Chain: apiMainnet, Address: operator, Kind: labelValidatorOperator, Name: "Test Validator", Source: "derived:operator-account"},
			"cosmos1memoex": {Chain: apiMainnet, Address: "cosmos1memoex", Kind: labelExchangeLike, Name: "memo deposits", Source: flowMemoHeuristic},
		}, mu: &sync.Mutex{}, chans: map[string]string{}, private: private, targets: map[string]flowStop{}}
	}
	for _, order := range [][]string{{"cosmos1chainb", "cosmos1chaina"}, {"cosmos1chaina", "cosmos1chainb"}} {
		l := loader(true)
		got := map[string]flowStop{}
		for _, addr := range order {
			stop, err := l.stop(addr, flowPGWindowStart, flowPGWindowEnd)
			require.NoError(t, err, addr)
			got[addr] = stop
		}
		require.Equal(t, map[string]flowStop{"cosmos1chainb": {Class: flowExchangeLike, Detail: flowDepositHeuristic}, "cosmos1chaina": {}}, got, order)
	}
	l := loader(false)
	for addr, want := range map[string]flowStop{
		hot:                {Class: flowExchangeLike, Detail: flowHotHeuristic},
		hot + "-dep7":      {Class: flowExchangeLike, Detail: flowDepositHeuristic},
		staker:             {},
		staker + "-dep7":   {},
		operator:           {},
		operator + "-dep7": {},
		service:            {},
		"cosmos1tosvc":     {},
		small:              {},
		small + "-dep7":    {},
		"cosmos1partial":   {},
		"cosmos1split":     {},
		"cosmos1nearly":    {},
		"cosmos1tomemo":    {},
		"cosmos1redeemer":  {},
		"cosmos1unbonder":  {},
		"cosmos1opening":   {},
		"cosmos1refund":    {},
		"cosmos1redirect":  {},
		hot + "-keep3":     {},
	} {
		stop, err := l.stop(addr, flowPGWindowStart, flowPGWindowEnd)
		require.NoError(t, err, addr)
		require.Equal(t, want, stop, addr)
	}
	labels := map[string]AddressLabel{}
	for _, lab := range l.evidence().Labels {
		labels[lab.Address] = lab
	}
	require.Equal(t, labelExchangeLike, labels[hot].Kind)
	require.Contains(t, labels[hot].Evidence, "204 of 257 senders from 2025-01-01 to 2025-04-01 pass through to it; never staked")
	require.Equal(t, labelExchangeLike, labels[hot+"-dep7"].Kind)
	require.Contains(t, labels[hot+"-dep7"].Evidence, "exchange-like ("+flowHotHeuristic+")")
	require.NotContains(t, labels[hot+"-dep7"].Evidence, hot)
	var stored int64
	require.NoError(t, s.db.Model(&AddressLabel{}).Count(&stored).Error)
	require.Zero(t, stored, "window-dependent labels are never stored, even by a public run")
}

// A second dry run of the same validator into one directory is refused, so
// one hop plan cannot replace another's output.
func TestCommissionFlowDryRunRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	run := CommissionFlowRun{Validator: "cosmosvaloper1x"}
	require.NoError(t, writeCommissionFlowDryRun(dir, run, nil, CommissionFlowEvidence{}))
	require.ErrorContains(t, writeCommissionFlowDryRun(dir, run, nil, CommissionFlowEvidence{}), "already exists")
}
