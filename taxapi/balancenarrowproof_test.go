package taxapi

import (
	"math/big"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// A changed validator rate must not cost a full wallet rebuild when its
// truncated stake stays equal. Exercise selection against the actual walk,
// not only the arithmetic helper, including a one-uatom boundary crossing.
func TestNarrowedAppendMatchesFullRebuildPostgres(t *testing.T) {
	sc := newSegScenario(t)
	db, s := sc.s.db, sc.s
	small, boundary := testAddress(t, 80), testAddress(t, 81)
	v := sc.f.validators[1].op
	sc.f.share(small, v, decimal.NewFromInt(999))
	sc.f.share(boundary, v, decimal.NewFromInt(1000000000))
	sc.f.move(small, "uatom", 100)
	sc.f.move(boundary, "uatom", 100)
	sc.f.validators[1].tokens = "950000001"
	sc.f.rates[v] = decimal.RequireFromString("0.950000001")
	before, after := correctionDay(5), correctionDay(6)
	priorDays, priorEnds := spanDays(t, sc, before, before)
	days, ends := spanDays(t, sc, after, after)
	lo, hi := priorEnds[0].Height, ends[0].Height
	for _, val := range sc.f.validators {
		old := val.tokens
		if val.op == v {
			old = "950000000"
		}
		require.NoError(t, db.Exec("INSERT INTO tax_validator_rates VALUES (?, ?, ?, ?, ?), (?, ?, ?, ?, ?)", segChain, val.op, lo, old, val.shares, segChain, val.op, hi, val.tokens, val.shares).Error)
	}
	for _, a := range []string{small, boundary} {
		_, err := s.buildWalletDays(segChain, sc.ids, sc.node, a, priorDays, priorEnds, nil)
		require.NoError(t, err)
	}
	f := &appendTestNode{
		rates:      map[string][2]string{v: {"950000001", "1000000000"}},
		delegators: map[string][][2]string{v: {{small, "999"}, {boundary, "1000000000"}}},
		heights:    map[string]bool{},
	}
	build := BalanceBuild{Chain: segChain, FromDay: &before, ToDay: &before}
	plan, fallback, err := s.appendWallets(segChain, "cosmos", sc.ids, f.serve(t, "250"), LedgerScan{FeeGrantsTo: 100000}, build, lo, days, ends)
	require.NoError(t, err)
	require.Empty(t, fallback)
	require.Contains(t, plan.skipped, small)
	require.NotContains(t, plan.wallets, small)
	require.Contains(t, plan.wallets, boundary)
	skippedRows, deferred, err := s.walletDayChange(segChain, sc.ids, sc.node, small, days, ends)
	require.NoError(t, err)
	require.Zero(t, deferred)
	require.Empty(t, skippedRows, "a skipped staker's full rebuild must store zero rows")
	rows, deferred, err := s.walletDayChange(segChain, sc.ids, sc.node, boundary, days, ends)
	require.NoError(t, err)
	require.Zero(t, deferred)
	require.Len(t, rows, 1)
	h, err := decodeHoldings(hi, rows[0].Holdings)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(950000001), h.Delegations[v], "one-uatom changes must not be skipped")
	full, err := s.walletDayRows(segChain, sc.ids, sc.node, boundary, days, ends)
	require.NoError(t, err)
	require.Equal(t, full, rows)
}
