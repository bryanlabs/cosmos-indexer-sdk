package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/poolpayout"
)

func testAddress(t *testing.T, n byte) string {
	t.Helper()
	key := make([]byte, 20)
	key[19] = n
	a, err := bech32.ConvertAndEncode("cosmos", key)
	require.NoError(t, err)
	return a
}

// testOptions is one made-up pool of two equal holders. The upgrade pays each
// half of both reserve coins and leaves nothing.
func testOptions(t *testing.T) options {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, records ...any) string {
		path := filepath.Join(dir, name)
		var data []byte
		for _, r := range records {
			line, err := json.Marshal(r)
			require.NoError(t, err)
			data = append(append(data, line...), '\n')
		}
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	type m = map[string]any
	one, two := testAddress(t, 1), testAddress(t, 2)
	return options{
		files: poolpayout.InputFiles{
			Pools: write("pools", []m{{
				"id": 1, "pool_denom": "poolA", "reserve": testAddress(t, 200), "supply_before": "200", "supply_after": "0",
				"reserve_16595999": m{"uatom": "20", "uother": "40"}, "reserve_16596000": m{"uatom": "0", "uother": "0"},
			}}),
			Indexes: write("indexes", m{"1": m{"batch_index": 5, "msg_index": 9}}),
			Holders: write("holders", m{"a": one, "bal": m{"poolA": "100", "uatom": "1"}, "seq": 3}, m{"a": two, "bal": m{"poolA": "100"}, "seq": 0, "pk": true}),
			After:   write("after", m{"a": one, "bal": m{"uatom": "11", "uother": "20"}}, m{"a": two, "bal": m{"uatom": "10", "uother": "20"}}),
			Delta:   write("delta", m{"delta": m{}}),
		},
		protected: write("protected"),
		all:       true,
	}
}

func TestDryRunNeedsNoDatabase(t *testing.T) {
	o := testOptions(t)
	o.noDB = true
	require.NoError(t, run(t.Context(), o))
}

// Nothing here may reach a database: the port is closed.
func TestRunRefuses(t *testing.T) {
	t.Setenv("DB_HOST", "127.0.0.1")
	t.Setenv("DB_PORT", "1")
	for name, c := range map[string]struct {
		change func(*options)
		want   string
	}{
		"no accounts chosen":         {func(o *options) { o.all = false }, "choose accounts"},
		"no protected accounts file": {func(o *options) { o.protected = "" }, "-protected is required"},
		"a write without a digest":   {func(o *options) { o.write, o.rollback = true, "r" }, "-write needs"},
		"a write without a rollback": {func(o *options) { o.write, o.digest = true, "d" }, "-write needs"},
		"a write without a database": {func(o *options) { o.write, o.noDB, o.digest, o.rollback = true, true, "d", "r" }, "-write needs"},
		"another plan's digest":      {func(o *options) { o.write, o.digest, o.rollback = true, "d", "r" }, "not the one given"},
		"no such rollback file":      {func(o *options) { o.undo = filepath.Join(t.TempDir(), "none") }, "no such file"},
	} {
		o := testOptions(t)
		c.change(&o)
		require.ErrorContains(t, run(t.Context(), o), c.want, name)
	}
}
