package taxapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The live closing check reads, on a read-only connection, the wallets of
// each named validator's stored private version and their closing day, then
// reads their closings with the batched stored read and with the per-wallet
// read, and compares both with each other and with the stored evidence. It
// writes only counts, timings and reasons to its output file, never an
// address or an amount.
//
//	COMMISSION_CLOSING_LIVE_DIR      directory with validators.txt and, optionally, env.json
//	COMMISSION_CLOSING_LIVE_VERSION  stored version to compare with
//	COMMISSION_CLOSING_LIVE_DB_HOST, COMMISSION_CLOSING_LIVE_DB_PORT  with env.json
//	PGHOST, PGPORT, PGDATABASE, PGUSER, PGPASSWORD                     without it
//	COMMISSION_CLOSING_LIVE_OUT      output file
//	NODE_REST_API                    as for taxledger
func TestCommissionClosingStoredLive(t *testing.T) {
	dir := os.Getenv("COMMISSION_CLOSING_LIVE_DIR")
	if dir == "" {
		t.Skip("live check only")
	}
	version := os.Getenv("COMMISSION_CLOSING_LIVE_VERSION")
	require.NotEmpty(t, version)
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return strings.TrimSpace(string(b))
	}
	// The connection comes from env.json when the directory has one, and
	// otherwise from the standard PG* variables, as a Secret's keys mounted
	// with envFrom give them.
	dsn := "sslmode=disable default_transaction_read_only=on jit=off"
	if b, err := os.ReadFile(filepath.Join(dir, "env.json")); err == nil {
		var env map[string]string
		require.NoError(t, json.Unmarshal(b, &env))
		dsn = fmt.Sprintf("host=%s port=%s dbname=%s user=%s password=%s %s",
			os.Getenv("COMMISSION_CLOSING_LIVE_DB_HOST"), os.Getenv("COMMISSION_CLOSING_LIVE_DB_PORT"), env["DB_NAME"], env["DB_USER"], env["DB_PASS"], dsn)
	} else {
		require.True(t, os.IsNotExist(err), "env.json: %v", err)
		require.NotEmpty(t, os.Getenv("PGUSER"), "no env.json and no PGUSER")
	}
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	var ro string
	require.NoError(t, gdb.Raw("SHOW default_transaction_read_only").Scan(&ro).Error)
	require.Equal(t, "on", ro, "the live check must run read-only")
	// Every table the check reads, named before any is read, so a missing
	// grant stops it at once instead of partway through.
	var missing []string
	for _, table := range []string{"tax_commission_flow_versions", "tax_commission_flow_payloads", "tax_commission_flow_payload_chunks", "tax_balance_builds", "tax_balance_days", "chains", "blocks"} {
		var ok bool
		require.NoError(t, gdb.Raw("SELECT has_table_privilege(current_user, ?, 'SELECT')", table).Scan(&ok).Error)
		if !ok {
			missing = append(missing, table)
		}
	}
	require.Empty(t, missing, "the check's role cannot read these tables")
	s := &Server{db: gdb, native: DefaultNativeAsset}
	chain := apiMainnet

	type result struct {
		Wallets           int            `json:"wallets"`
		Served            int            `json:"served"`
		ServedUnknown     int            `json:"served_unknown"`
		Declined          map[string]int `json:"declined"`
		PerWalletMismatch int            `json:"per_wallet_mismatch"`
		StoredEqual       int            `json:"stored_equal"`
		StoredDiffers     int            `json:"stored_differs"`
		StoredArchive     int            `json:"stored_archive"`
		BulkSeconds       float64        `json:"bulk_seconds"`
		PerWalletSeconds  float64        `json:"per_wallet_seconds"`
	}
	out := map[string]*result{}
	mismatches := 0
	for n, validator := range strings.Fields(read("validators.txt")) {
		snapshot, err := s.LoadCommissionFlowVersion(version, chain, validator)
		require.NoError(t, err)
		var ev CommissionFlowEvidence
		require.NoError(t, json.Unmarshal([]byte(snapshot.EvidenceJSON), &ev))
		require.NotEmpty(t, ev.Wallets)
		day := ev.Wallets[0].ClosingDay
		addrs := make([]string, len(ev.Wallets))
		for i, w := range ev.Wallets {
			require.True(t, w.ClosingDay.Equal(day))
			addrs[i] = w.Address
		}
		r := &result{Wallets: len(addrs), Declined: map[string]int{}}
		began := time.Now()
		var reads []*flowHoldingRead
		var why []string
		for i := 0; i < len(addrs); i += flowClosingBatch {
			b, y, err := s.storedFlowClosings(chain, addrs[i:min(i+flowClosingBatch, len(addrs))], day, true)
			require.NoError(t, err)
			reads, why = append(reads, b...), append(why, y...)
		}
		r.BulkSeconds = time.Since(began).Seconds()
		for i, read := range reads {
			if read == nil {
				r.Declined[why[i]]++
				continue
			}
			r.Served++
			began := time.Now()
			h, source, err := s.readFlowHoldingsAt(chain, addrs[i], day, true)
			r.PerWalletSeconds += time.Since(began).Seconds()
			if err != nil || hashJSON([]any{h, source}) != hashJSON([]any{read.h, read.source}) {
				r.PerWalletMismatch++
				continue
			}
			if read.source.Kind == "" {
				r.ServedUnknown++
				if ev.Wallets[i].ClosingSource.Kind == "archive_exact" {
					r.StoredArchive++
				}
				continue
			}
			e := commissionFlowWalletEvidence(&flowWallet{}, read.h, day)
			stored := ev.Wallets[i]
			if stored.ClosingSource.Kind == read.source.Kind && stored.ClosingSource.Height == read.source.Height &&
				stored.ActualLiquidBase == e.ActualLiquidBase && hashJSON(stored.ActualStakedBase) == hashJSON(e.ActualStakedBase) &&
				hashJSON(stored.ActualUnbondingBase) == hashJSON(e.ActualUnbondingBase) {
				r.StoredEqual++
			} else {
				r.StoredDiffers++
			}
		}
		mismatches += r.PerWalletMismatch
		out[fmt.Sprintf("validator_%d", n+1)] = r
	}
	b, err := json.MarshalIndent(out, "", " ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(os.Getenv("COMMISSION_CLOSING_LIVE_OUT"), b, 0o600))
	require.Zero(t, mismatches, "the stored read must give every wallet it answers the per-wallet read's answer")
}
