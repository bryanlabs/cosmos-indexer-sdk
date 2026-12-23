package taxapi

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

var closingBulkDay = time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

func TestStoredClosingSkip(t *testing.T) {
	module := moduleAccount("distribution")
	require.NotEmpty(t, filteredModuleAccount(apiMainnet, module))
	wallet := testAddress(t, 7)
	clean := BalanceDay{Holdings: `{"liquid":{"uatom":"1"}}`}
	cases := []struct {
		name string
		addr string
		row  BalanceDay
		ok   bool
		want string
	}{
		{"no row in force", wallet, BalanceDay{}, false, closingNoRow},
		{"pending reindex", wallet, BalanceDay{Status: balanceReindexPending, Holdings: "{}"}, true, closingReindexPending},
		{"incomplete row", wallet, BalanceDay{Status: balanceIncompleteS, Reason: "x", Holdings: "{}"}, true, closingStatusRow},
		{"filtered module account", module, clean, true, closingFilteredModule},
		{"feemarket collector", moduleAccount("feemarket-fee-collector"), clean, true, closingFilteredModule},
		{"consensus account", wallet, clean, true, closingConsensus},
		{"consensus account with no row", wallet, BalanceDay{}, false, closingNoRow},
		{"module account on another chain", module, clean, true, ""},
		{"served row", wallet, clean, true, ""},
	}
	for _, c := range cases {
		chain := apiMainnet
		if c.name == "module account on another chain" {
			chain = apiTestnet
		}
		consensus := strings.HasPrefix(c.name, "consensus account")
		require.Equal(t, c.want, storedClosingSkip(chain, c.addr, c.row, c.ok, consensus), c.name)
		// The skip is exactly historicalBalances' choice between serving
		// the stored row and reading the wallet another way.
		served := c.ok && c.row.Status != balanceReindexPending && storedDayServed(chain, c.addr, c.row, consensus)
		require.Equal(t, served, c.want == "", c.name)
	}
}

func TestStoredRowInForce(t *testing.T) {
	from, to := time.Date(2025, 3, 3, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 20, 0, 0, 0, 0, time.UTC)
	build := &BalanceBuild{FromDay: &from, ToDay: &to}
	require.True(t, storedRowInForce(build, to, BalanceDay{}))
	require.False(t, storedRowInForce(build, to.AddDate(0, 0, 1), BalanceDay{}), "a day past the span has no row in force")
	require.False(t, storedRowInForce(build, to.AddDate(0, 0, 1), BalanceDay{Status: balanceIncompleteS}))
	require.True(t, storedRowInForce(build, to.AddDate(0, 0, 1), BalanceDay{Status: balanceReindexPending}), "a pending reindex fences later days")
}

// Each stored row shape the closing check meets, with the holdings and source
// the per-wallet read gives it.
func TestStoredFlowClosingFixtures(t *testing.T) {
	s := &Server{native: DefaultNativeAsset}
	ht := heightTime{Height: 500, TimeStamp: closingBulkDay.Add(23*time.Hour + 59*time.Minute)}
	addr := testAddress(t, 9)
	type want struct {
		kind      string
		liquid    string
		staked    map[string]string
		unbonding map[string]string
	}
	cases := []struct {
		name     string
		holdings string
		strict   want
		loose    want
	}{
		// Production stores a zero liquid balance by leaving the key out.
		{"empty wallet", `{}`, want{kind: "ledger_exact", liquid: "0"}, want{kind: "ledger_exact", liquid: "0"}},
		{"zero liquid, staked", `{"delegations":{"cosmosvaloper1a":"100"}}`,
			want{kind: "ledger_exact", liquid: "0", staked: map[string]string{"cosmosvaloper1a": "100"}},
			want{kind: "ledger_exact", liquid: "0", staked: map[string]string{"cosmosvaloper1a": "100"}}},
		{"liquid of other denoms only", `{"liquid":{"ibc/AB":"9"}}`, want{kind: "ledger_exact", liquid: "0"}, want{kind: "ledger_exact", liquid: "0"}},
		{"staked and unbonding", `{"liquid":{"ibc/AB":"9","uatom":"5"},"delegations":{"cosmosvaloper1a":"100","cosmosvaloper1b":"7"},"unbonding":{"cosmosvaloper1a":"3"}}`,
			want{kind: "ledger_exact", liquid: "5", staked: map[string]string{"cosmosvaloper1a": "100", "cosmosvaloper1b": "7"}, unbonding: map[string]string{"cosmosvaloper1a": "3"}},
			want{kind: "ledger_exact", liquid: "5", staked: map[string]string{"cosmosvaloper1a": "100", "cosmosvaloper1b": "7"}, unbonding: map[string]string{"cosmosvaloper1a": "3"}}},
		// A bounded stake is approximate: a private run refuses it and asks
		// the archive.
		{"approximate stake", `{"liquid":{"uatom":"5"},"delegations":{"cosmosvaloper1a":"100"},"delegation_error":{"cosmosvaloper1a":"50"}}`,
			want{liquid: "0"},
			want{kind: "ledger_approximate", liquid: "5", staked: map[string]string{"cosmosvaloper1a": "100"}}},
		// A stake bound over the limit makes the day incomplete either way.
		{"incomplete stake", `{"liquid":{"uatom":"5"},"unbonding":{"cosmosvaloper1a":"100"},"unbonding_error":{"cosmosvaloper1a":"101"}}`,
			want{liquid: "0"}, want{liquid: "0"}},
	}
	for _, c := range cases {
		for _, strict := range []bool{true, false} {
			w := c.loose
			if strict {
				w = c.strict
			}
			got := s.storedFlowClosing(apiMainnet, addr, BalanceDay{Holdings: c.holdings, AnchorHeight: 900}, ht, closingBulkDay, strict)
			require.NotNil(t, got, c.name)
			name := fmt.Sprintf("%s strict=%v", c.name, strict)
			require.Equal(t, w.kind, got.source.Kind, name)
			if w.kind != "" {
				require.Equal(t, int64(500), got.source.Height, name)
			}
			require.Equal(t, w.liquid, got.h.Liquid.String(), name)
			require.Len(t, got.h.Staked, len(w.staked), name)
			for v, amt := range w.staked {
				require.Equal(t, amt, got.h.Staked[v].String(), name)
			}
			require.Len(t, got.h.Unbonding, len(w.unbonding), name)
			for v, amt := range w.unbonding {
				require.Equal(t, amt, got.h.Unbonding[v].String(), name)
			}
			// The same answer as the per-wallet read's steps on the same row.
			hb := HistoricalBalance{Address: addr, Date: closingBulkDay.Format(apiDateLayout), Lines: []BalanceLine{}}
			require.NoError(t, s.fillStoredBalance(apiMainnet, nil, &hb, BalanceDay{Holdings: c.holdings, AnchorHeight: 900}, ht, closingBulkDay, flowHoldingsAmountsOnly))
			h, source, err := flowHistoricalHoldings(hb, s.native.Denom, strict)
			require.NoError(t, err)
			require.Equal(t, flowHoldingRead{h: h, source: source}, *got, name)
		}
	}
	require.Nil(t, s.storedFlowClosing(apiMainnet, addr, BalanceDay{Holdings: `{"liquid":{"uatom":"1.5"}}`}, ht, closingBulkDay, true), "a row that does not decode is left to the per-wallet read, which reports it")
}

// closingTestLoader is a loader whose per-wallet closing reads come from a
// filled shared history, so the read-ahead runs with no database.
func closingTestLoader(t *testing.T, addrs []string, per func(i int) flowHoldingRead) *dbFlowLoader {
	t.Helper()
	s := &Server{native: DefaultNativeAsset, flowShared: NewCommissionSharedHistory(1 << 30)}
	for i, a := range addrs {
		r := per(i)
		_, err := s.flowShared.read(flowSharedKey{kind: flowSharedHoldings, chain: apiMainnet, addr: a, start: closingBulkDay, strict: true}, func(e *flowSharedEntry) error {
			e.h, e.source, e.reader = r.h, r.source, &Server{}
			return nil
		})
		require.NoError(t, err)
	}
	l := &dbFlowLoader{s: s, chain: apiMainnet, private: true, mu: &sync.Mutex{}, labels: map[string]AddressLabel{}, waits: &flowWaits{}}
	l.pre = newFlowPrefetch(l, 3)
	return l
}

func closingFixture(i int) flowHoldingRead {
	h := flowHoldings{Liquid: decimal.NewFromInt(int64(i)), Staked: map[string]decimal.Decimal{}, Unbonding: map[string]decimal.Decimal{}}
	if i%3 == 0 {
		h.Staked["cosmosvaloper1a"] = decimal.NewFromInt(int64(10 * i))
	}
	if i%5 == 0 {
		h.Unbonding["cosmosvaloper1b"] = decimal.NewFromInt(7)
	}
	return flowHoldingRead{h: h, source: CommissionFlowHoldingSource{Kind: "ledger_exact", Height: 500}}
}

type closingAnswer struct {
	H     flowHoldings
	Known bool
	Err   string
}

func readClosings(l *dbFlowLoader, order []*flowWallet) []closingAnswer {
	var out []closingAnswer
	err := l.closingHoldings(order, closingBulkDay, func(i int, h flowHoldings, known bool) error {
		out = append(out, closingAnswer{H: h, Known: known})
		return nil
	})
	if err != nil {
		out = append(out, closingAnswer{Err: err.Error()})
	}
	return out
}

// The batched stored read and the per-wallet read give every wallet the
// same closing, across batches, with wallets the stored rows do not answer
// read one by one in between.
func TestClosingReadsStoredMatchesPerWallet(t *testing.T) {
	n := 2*flowClosingBatch + 37
	addrs := make([]string, n)
	order := make([]*flowWallet, n)
	for i := range addrs {
		addrs[i] = fmt.Sprintf("wallet-%04d", i)
		order[i] = &flowWallet{Addr: addrs[i]}
	}
	perWallet := closingTestLoader(t, addrs, closingFixture)
	perWallet.closingStoredRead = func(a []string, _ time.Time, _ bool) ([]*flowHoldingRead, error) {
		return make([]*flowHoldingRead, len(a)), nil
	}
	want := readClosings(perWallet, order)
	require.Len(t, want, n)
	require.Equal(t, int64(n), perWallet.waits.counts[flowCountClosingPerWallet].Load())

	// Stored rows answer two wallets in three; the shared history still
	// holds every wallet, so a wallet the stored read wrongly declined
	// would still match, and one it answered wrongly would not.
	bulk := closingTestLoader(t, addrs, closingFixture)
	batches := 0
	bulk.closingStoredRead = func(a []string, day time.Time, strict bool) ([]*flowHoldingRead, error) {
		require.True(t, day.Equal(closingBulkDay))
		require.True(t, strict)
		batches++
		out := make([]*flowHoldingRead, len(a))
		for j, addr := range a {
			var i int
			_, err := fmt.Sscanf(addr, "wallet-%04d", &i)
			require.NoError(t, err)
			if i%3 != 2 {
				r := closingFixture(i)
				out[j] = &r
			}
		}
		return out, nil
	}
	require.Equal(t, want, readClosings(bulk, order))
	require.Equal(t, 3, batches, "one stored read per batch of wallets")
	served := int64(0)
	for i := range n {
		if i%3 != 2 {
			served++
		}
	}
	require.Equal(t, served, bulk.waits.counts[flowCountClosingStored].Load())
	require.Equal(t, int64(n)-served, bulk.waits.counts[flowCountClosingPerWallet].Load())

	// A stored read that fails leaves every wallet to the per-wallet read.
	failing := closingTestLoader(t, addrs, closingFixture)
	failing.closingStoredRead = func([]string, time.Time, bool) ([]*flowHoldingRead, error) {
		return nil, errors.New("stored read failed")
	}
	require.Equal(t, want, readClosings(failing, order))
	require.Equal(t, int64(n), failing.waits.counts[flowCountClosingPerWallet].Load())

	// A stored answer the strict read refuses (approximate) reaches the
	// closing loop as unknown, as the per-wallet read's does.
	refused := closingTestLoader(t, addrs[:2], func(i int) flowHoldingRead {
		return flowHoldingRead{h: flowHoldings{Liquid: decimal.Zero, Staked: map[string]decimal.Decimal{}, Unbonding: map[string]decimal.Decimal{}}}
	})
	refused.closingStoredRead = func(a []string, _ time.Time, _ bool) ([]*flowHoldingRead, error) {
		r := flowHoldingRead{h: flowHoldings{Liquid: decimal.Zero, Staked: map[string]decimal.Decimal{}, Unbonding: map[string]decimal.Decimal{}}}
		return []*flowHoldingRead{&r, nil}, nil
	}
	got := readClosings(refused, order[:2])
	require.Len(t, got, 2)
	for _, g := range got {
		require.False(t, g.Known)
	}
	require.True(t, got[0].H.Liquid.IsZero())
}
