package taxapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The live closing check reads, on a read-only connection, the wallets of
// validators' stored private versions and their closing day, then reads
// their closings with the batched stored read and with the per-wallet read,
// and compares both with each other and with the stored evidence. It writes
// only counts, timings and reasons to its output file, never an address or
// an amount.
//
//	COMMISSION_CLOSING_LIVE_DIR      directory with, optionally, validators.txt and env.json
//	COMMISSION_CLOSING_LIVE_VERSION  stored version to compare with
//	COMMISSION_CLOSING_LIVE_OUT      output file
//	COMMISSION_CLOSING_LIVE_MIN_WALLETS, COMMISSION_CLOSING_LIVE_MAX_WALLETS,
//	COMMISSION_CLOSING_LIVE_COUNT    without validators.txt: COUNT validators
//	                                 whose traced wallets are in [MIN, MAX]
//	COMMISSION_CLOSING_LIVE_DB_HOST, COMMISSION_CLOSING_LIVE_DB_PORT  with env.json
//	PGHOST, PGPORT, PGDATABASE, PGUSER, PGPASSWORD                     without it
//	NODE_REST_API                    as for taxledger
func TestCommissionClosingStoredLive(t *testing.T) {
	dir := os.Getenv("COMMISSION_CLOSING_LIVE_DIR")
	if dir == "" {
		t.Skip("live check only")
	}
	version := os.Getenv("COMMISSION_CLOSING_LIVE_VERSION")
	require.NotEmpty(t, version)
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

	var validators []string
	if b, err := os.ReadFile(filepath.Join(dir, "validators.txt")); err == nil {
		validators = strings.Fields(string(b))
	} else {
		require.True(t, os.IsNotExist(err), "validators.txt: %v", err)
		lo, hi, n := liveEnvInt(t, "COMMISSION_CLOSING_LIVE_MIN_WALLETS"), liveEnvInt(t, "COMMISSION_CLOSING_LIVE_MAX_WALLETS"), liveEnvInt(t, "COMMISSION_CLOSING_LIVE_COUNT")
		validators, err = closingLiveValidators(s, version, apiMainnet, lo, hi, n)
		require.NoError(t, err)
		require.Len(t, validators, n, "fewer validators in the wallet range than asked for")
	}
	require.NotEmpty(t, validators)
	out, err := runClosingLive(s, version, apiMainnet, validators)
	b, merr := json.MarshalIndent(out, "", " ")
	require.NoError(t, merr)
	require.NoError(t, os.WriteFile(os.Getenv("COMMISSION_CLOSING_LIVE_OUT"), b, 0o600))
	require.NoError(t, err)
	for name, r := range out {
		require.Zero(t, r.PerWalletMismatch, "%s: the stored read must give every wallet it answers the per-wallet read's answer", name)
	}
}

func liveEnvInt(t *testing.T, name string) int {
	t.Helper()
	n, err := strconv.Atoi(os.Getenv(name))
	require.NoError(t, err, name)
	return n
}

// closingLiveValidators picks n validators of a stored version whose run
// traced between lo and hi wallets, in an order fixed by the version and
// validator alone, so a rerun picks the same ones.
func closingLiveValidators(s *Server, version, chain string, lo, hi, n int) ([]string, error) {
	var out []string
	err := s.db.Raw(`SELECT validator FROM tax_commission_flow_versions
		WHERE version = ? AND chain = ? AND jsonb_typeof(run_json->'Wallets') = 'number'
		AND (run_json->>'Wallets')::int BETWEEN ? AND ?
		ORDER BY md5(version || ':' || validator) LIMIT ?`, version, chain, lo, hi, n).Scan(&out).Error
	return out, err
}

type closingLiveResult struct {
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

// runClosingLive compares each validator in turn and names them only by
// their place in the list. It returns what it finished with the first error.
func runClosingLive(s *Server, version, chain string, validators []string) (map[string]*closingLiveResult, error) {
	out := map[string]*closingLiveResult{}
	for n, validator := range validators {
		name := fmt.Sprintf("validator_%d", n+1)
		snapshot, err := s.LoadCommissionFlowVersion(version, chain, validator)
		if err != nil {
			return out, fmt.Errorf("%s: %w", name, err)
		}
		var ev CommissionFlowEvidence
		if err := json.Unmarshal([]byte(snapshot.EvidenceJSON), &ev); err != nil {
			return out, fmt.Errorf("%s: %w", name, err)
		}
		r, err := compareStoredClosings(s, chain, ev, true)
		if err != nil {
			return out, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = r
	}
	return out, nil
}

// closingEvidenceWallet is a wallet as the trace builds one, so the
// evidence it gives has every field the stored evidence has.
func closingEvidenceWallet(addr string) *flowWallet {
	w := &flowWallet{Addr: addr}
	for r := 0; r < flowRules; r++ {
		w.pools[r] = newFlowPools(r)
		w.Overdraw[r] = decimal.Zero
	}
	return w
}

// compareStoredClosings reads one stored version's closings both ways and
// compares them with each other and with what the version stored.
func compareStoredClosings(s *Server, chain string, ev CommissionFlowEvidence, strict bool) (*closingLiveResult, error) {
	r := &closingLiveResult{Wallets: len(ev.Wallets), Declined: map[string]int{}}
	if len(ev.Wallets) == 0 {
		return r, nil
	}
	day := ev.Wallets[0].ClosingDay
	addrs := make([]string, len(ev.Wallets))
	for i, w := range ev.Wallets {
		if !w.ClosingDay.Equal(day) {
			return r, fmt.Errorf("wallet %d closes on another day", i)
		}
		addrs[i] = w.Address
	}
	began := time.Now()
	var reads []*flowHoldingRead
	var why []string
	for i := 0; i < len(addrs); i += flowClosingBatch {
		b, y, err := s.storedFlowClosings(chain, addrs[i:min(i+flowClosingBatch, len(addrs))], day, strict)
		if err != nil {
			return r, err
		}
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
		h, source, err := s.readFlowHoldingsAt(chain, addrs[i], day, strict)
		r.PerWalletSeconds += time.Since(began).Seconds()
		if err != nil || hashJSON([]any{h, source}) != hashJSON([]any{read.h, read.source}) {
			r.PerWalletMismatch++
			continue
		}
		stored := ev.Wallets[i]
		if read.source.Kind == "" {
			r.ServedUnknown++
			if stored.ClosingSource.Kind == "archive_exact" {
				r.StoredArchive++
			}
			continue
		}
		e := commissionFlowWalletEvidence(closingEvidenceWallet(addrs[i]), read.h, day)
		if stored.ClosingSource.Kind == read.source.Kind && stored.ClosingSource.Height == read.source.Height &&
			stored.ActualLiquidBase == e.ActualLiquidBase && hashJSON(stored.ActualStakedBase) == hashJSON(e.ActualStakedBase) &&
			hashJSON(stored.ActualUnbondingBase) == hashJSON(e.ActualUnbondingBase) {
			r.StoredEqual++
		} else {
			r.StoredDiffers++
		}
	}
	return r, nil
}
