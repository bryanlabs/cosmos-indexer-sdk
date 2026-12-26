package taxapi

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/poolpayout"
)

// TestPoolPayoutFullSizePostgres loads a made-up block of the real one's size
// and measures one holder's reads before and after the reads were narrowed.
func TestPoolPayoutFullSizePostgres(t *testing.T) {
	if os.Getenv("COSMOS_TAX_POOL_PAYOUT_FULL") == "" {
		t.Skip("set COSMOS_TAX_POOL_PAYOUT_FULL to load and measure a full-size payout block")
	}
	f := newPayoutFixture(t)
	address := func(i int) string {
		key := make([]byte, 20)
		key[0], key[1], key[2], key[3] = 7, byte(i>>16), byte(i>>8), byte(i)
		a, err := bech32.ConvertAndEncode("cosmos", key)
		require.NoError(t, err)
		return a
	}
	holders := make([]*poolpayout.Holder, 11_500)
	for i := range holders {
		holders[i] = &poolpayout.Holder{Address: address(i), Signed: i%50 != 0, Bal: map[string]sdkmath.Int{}}
	}
	holders[1].Address = f.holder
	var pools []*poolpayout.Pool
	for i, n := range []int{7600, 350, 190, 630, 1900, 270, 345, 540, 195, 130, 67, 40, 12, 70, 13} {
		p := payoutTestPool(t, i+1, apiUatom, payoutOther, 4_000_000_000_000+int64(i), 9_000_000_000_000+int64(i))
		pools = append(pools, p)
		for j := range n {
			holders[(1+j*(i+1))%len(holders)].Bal[p.Denom] = sdkmath.NewInt(int64(1_000_000 + 7919*j%500_000))
		}
	}
	f.in = payoutInputs(t, pools, holders)
	plan, err := poolpayout.BuildPlan(f.in, poolpayout.Selection{}, nil, "")
	require.NoError(t, err)
	events, attributes := plan.Events()

	size := func() (bytes int64) {
		require.NoError(t, f.db.QueryRow("SELECT pg_total_relation_size('block_events') + pg_total_relation_size('block_event_attributes')").Scan(&bytes))
		return bytes
	}
	empty := f.tables(t, "block_events", "block_event_attributes")
	before, start := size(), time.Now()
	_, rb, err := poolpayout.Apply(t.Context(), f.db, plan, filepath.Join(f.dir, "full.json"))
	require.NoError(t, err)
	took := time.Since(start)
	saved, err := os.Stat(filepath.Join(f.dir, "full.json"))
	require.NoError(t, err)
	t.Logf("load: %d accounts, %d movements, %d events, %d attributes, %s, %d MB with indexes, rollback file %d MB",
		len(plan.Accounts), len(plan.Slots), events, attributes, took.Round(time.Millisecond), (size()-before)>>20, saved.Size()>>20)
	require.NoError(t, f.s.db.Exec("ANALYZE block_events, block_event_attributes").Error)

	want := map[blockLifecycle]bool{{payoutBlockID, models.BeginBlockEvent}: true, {payoutBlockID, models.EndBlockEvent}: true}
	measure := func(name string, read func() int) int {
		var from, to runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&from)
		start := time.Now()
		n := read()
		took := time.Since(start)
		runtime.ReadMemStats(&to)
		t.Logf("%s: %d, %s, %.1f MB allocated", name, n, took.Round(100*time.Microsecond), float64(to.TotalAlloc-from.TotalAlloc)/(1<<20))
		return n
	}
	whole := measure("holder, whole block (before): attribute rows", func() int {
		rows, err := f.s.blockLifecycleAttrs([]uint{payoutBlockID})
		require.NoError(t, err)
		require.NotEmpty(t, classifyBlockAttrs(rows, want, f.holder, nil))
		return len(rows)
	})
	require.Greater(t, whole, attributes)
	own := measure("holder, own slots (after): attribute rows", func() int {
		rows, err := f.s.walletLifecycleAttrs(apiMainnet, f.holder, []uint{payoutBlockID})
		require.NoError(t, err)
		require.NotEmpty(t, classifyBlockAttrs(rows, want, f.holder, nil))
		return len(rows)
	})
	require.Less(t, own, 5+len(pools)*2*(9+22))
	for name, addr := range map[string]string{"reserve account of the largest pool": pools[0].Reserve, "escrow account": payoutEscrow} {
		measure(name+": attribute rows", func() int {
			rows, err := f.s.walletLifecycleAttrs(apiMainnet, addr, []uint{payoutBlockID})
			require.NoError(t, err)
			return len(rows)
		})
		measure(name+": classified rows", func() int {
			rows, err := f.s.blockEventRows(apiMainnet, addr, payoutTime.AddDate(0, -1, 0), payoutTime.AddDate(0, 1, 0))
			require.NoError(t, err)
			return len(rows)
		})
	}
	measure("holder, /events report: bytes", func() int {
		return len(f.get(t, "/events", f.holder, "2023-01-01", "2023-12-31"))
	})
	_, blockQuery, _ := blockReadQueries("tx_reinclusions")
	measure("balance history window over the block: rows", func() int {
		var rows []map[string]any
		require.NoError(t, f.s.db.Raw(blockQuery, map[string]any{
			"ids": []int{1}, "lo": 16595999, "hi": 16596000, "addr": f.holder,
			"types": []string{"coin_spent", ledgerCoinReceived},
		}).Scan(&rows).Error)
		return len(rows)
	})

	start = time.Now()
	f.undo(t, rb)
	t.Logf("rollback: %s", time.Since(start).Round(time.Millisecond))
	require.Equal(t, empty, f.tables(t, "block_events", "block_event_attributes"))
}
