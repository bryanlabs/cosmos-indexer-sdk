package main

import (
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	indexerDB "github.com/DefiantLabs/cosmos-indexer/db"
)

func TestCommissionReadTimeoutPrivateOnly(t *testing.T) {
	for _, tc := range []struct {
		flows   bool
		version string
		timeout time.Duration
		valid   bool
	}{
		{false, "", 0, true}, {true, "", 0, true},
		{true, "private", time.Minute, true}, {true, "private", 0, true},
		{true, "", time.Minute, false}, {true, "  ", time.Minute, false},
		{false, "private", time.Minute, false}, {true, "private", -time.Second, false},
	} {
		if err := validateCommissionReadTimeout(tc.flows, tc.version, tc.timeout); (err == nil) != tc.valid {
			t.Fatalf("flows=%v version=%q timeout=%v: %v", tc.flows, tc.version, tc.timeout, err)
		}
	}
}

func TestCommissionRuntimeParamsPrivateOnly(t *testing.T) {
	for _, c := range []struct {
		name    string
		flows   bool
		version string
		want    []string
	}{
		{"ordinary_ledger", false, "", nil},
		{"version_without_flow_mode", false, "private-version", nil},
		{"flow_without_private_version", true, "", []string{"jit=off", "plan_cache_mode=force_custom_plan", "client_connection_check_interval=5000", "statement_timeout=7200000"}},
		{"private_commission", true, "private-version", []string{"jit=off", "plan_cache_mode=force_custom_plan", "client_connection_check_interval=5000", "statement_timeout=7200000", "effective_io_concurrency=200"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := commissionRuntimeParams(c.flows, c.version); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("runtime params = %v, want %v", got, c.want)
			}
		})
	}
}

func TestReadCommissionHopPlan(t *testing.T) {
	path := t.TempDir() + "/plan"
	if err := os.WriteFile(path, []byte("10 v1\n8 v1\n10 v2\n\n3 v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runs, err := readCommissionHopPlan(path, "ops847-proof-x-hops{hops}")
	if err != nil {
		t.Fatal(err)
	}
	want := []commissionHopRun{{hops: 10, only: "v1,v2", version: "ops847-proof-x-hops10"}, {hops: 8, only: "v1", version: "ops847-proof-x-hops8"}, {hops: 3, only: "v2", version: "ops847-proof-x-hops3"}}
	if !reflect.DeepEqual(runs, want) {
		t.Fatalf("plan %+v, want %+v", runs, want)
	}
	for _, bad := range []string{"", "10\n", "x v1\n", "0 v1\n", "5 v1\n5 v1\n", "5 v1 extra\n"} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readCommissionHopPlan(path, "v-hops{hops}"); err == nil {
			t.Fatalf("plan %q accepted", bad)
		}
	}
}

func TestCommissionShardListsRest(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(a, []byte("v1\nv2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte(" v4 \n\nv5"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, []byte("\n \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readCommissionShardLists(a + "," + b + ",")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || !got["v4"] || !got["v5"] {
		t.Fatalf("lists read as %v", got)
	}
	rest := commissionValidatorsOutside([]string{"v1", "v2", "v3", "v4", "v5", "v6"}, got)
	if strings.Join(rest, ",") != "v3,v6" {
		t.Fatalf("rest = %v", rest)
	}
	if rest := commissionValidatorsOutside([]string{"v1", "v2"}, got); len(rest) != 0 {
		t.Fatalf("every validator listed, rest = %v", rest)
	}
	for _, bad := range []string{empty, a + "," + empty, filepath.Join(dir, "missing.txt"), "", ",", a + ",," + b, "," + a, a + ", ," + b} {
		if _, err := readCommissionShardLists(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

// The settings reach the session, and PGOPTIONS does not: the statement
// timeout is the two hour backstop, not PGOPTIONS' 15 minutes.
func TestCommissionRuntimeParamsReachPostgres(t *testing.T) {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("COSMOS_TAX_TEST_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGOPTIONS", "-c statement_timeout=900000 -c test.pgoptions_probe=applied")
	pass, _ := u.User.Password()
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	db, err := indexerDB.PostgresDbConnect(u.Hostname(), port, strings.TrimPrefix(u.Path, "/"), u.User.Username(), pass, "silent", commissionRuntimeParams(true, "private-version")...)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"statement_timeout": "2h", "client_connection_check_interval": "5s", "plan_cache_mode": "force_custom_plan", "jit": "off", "effective_io_concurrency": "200"} {
		var got string
		if err := db.Raw("SELECT current_setting(?)", name).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	var probe *string
	if err := db.Raw("SELECT current_setting('test.pgoptions_probe', true)").Scan(&probe).Error; err != nil {
		t.Fatal(err)
	}
	if probe != nil && *probe != "" {
		t.Fatalf("PGOPTIONS reached the session: test.pgoptions_probe = %q", *probe)
	}
}
