package poolpayout

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// inputFiles writes made-up input files, each value a file's content.
func inputFiles(t *testing.T, content map[string]string) InputFiles {
	t.Helper()
	dir := t.TempDir()
	write := func(name string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content[name]), 0o600))
		return path
	}
	split := func(name string) (out []string) {
		for i := 1; content[fmt.Sprint(name, i)] != ""; i++ {
			out = append(out, write(fmt.Sprint(name, i)))
		}
		return out
	}
	return InputFiles{Pools: write("pools"), Indexes: write("indexes"), Delta: write("delta"), Holders: split("holders"), After: split("after")}
}

// Holders come from more than one source: balances of the first list, the
// sequences read later, and lists of accounts found by following transfers,
// which are bare addresses whose balances are in a file of their own.
func TestReadInputsFromSeveralLists(t *testing.T) {
	a, b, c, none := testAddress(t, 1), testAddress(t, 2), testAddress(t, 3), testAddress(t, 4)
	record := func(addr, rest string) string { return fmt.Sprintf(`{"a":%q,%s}`, addr, rest) }
	lines := func(l ...string) string { return strings.Join(l, "\n") + "\n" }
	good := func() map[string]string {
		return map[string]string{
			"pools": fmt.Sprintf(`[{"id":1,"pool_denom":"poolA","reserve":%q,"supply_before":"30","supply_after":"0",
 "reserve_16595999":{"uatom":"20","uother":"40"},"reserve_16596000":{}}]`, testAddress(t, 200)),
			"indexes":  `{"1":{"batch_index":5,"msg_index":9}}`,
			"delta":    `{"delta":{}}`,
			"holders1": lines(record(a, `"h":16595999,"bal":{"poolA":"10","uatom":"1"}`), record(a, `"h":16596000,"bal":{"uatom":"8"}`), record(a, `"seq":3`)),
			"holders2": lines(b, none, "", c),
			"holders3": lines(b, c),
			"holders4": lines(record(b, `"h":16595999,"bal":{"poolA":"10"}`), record(b, `"seq":0,"pk":true`), record(none, `"bal":{"uatom":"4","poolA":"0"}`),
				record(c, `"bal":{"poolA":"10"},"seq":0,"pk":false`), record(a, `"bal":{"poolA":"10","uatom":"1","uother":"0"}`)),
			"after1": lines(record(a, `"h":16595999,"bal":{"poolA":"10"}`), record(a, `"h":16596000,"bal":{"uatom":"8"}`)),
			"after2": lines(record(b, `"bal":{}`), record(c, `"bal":{"poolA":"10"}`), record(b, `"bal":{"uatom":"0"}`)),
		}
	}
	in, err := ReadInputs(inputFiles(t, good()))
	require.NoError(t, err)
	var got []string
	for _, h := range in.Holders {
		got = append(got, fmt.Sprint(h.Address, h.Signed, h.Bal["poolA"]))
	}
	require.Equal(t, []string{a + "true 10", b + "true 10", c + "false 10"}, got)
	require.Len(t, in.After, 3)
	require.Equal(t, "8", in.After[a]["uatom"].String())
	require.Len(t, in.Digests, 9, "every file is pinned")

	// What is wrong is told by file, line and count, never by quoting it.
	secret := "987654321"
	for name, bad := range map[string]struct{ file, content, want string }{
		"a listed account never read":     {"holders2", lines(b, none, c, testAddress(t, 77), testAddress(t, 78)), "2 accounts have no balance at 16595999"},
		"a holder that may not have paid": {"holders1", lines(record(a, `"bal":{"poolA":"10","uatom":"1"}`)), "whether 1 accounts with a pool coin had signed"},
		"two balances of an account":      {"holders3", lines(b, record(a, `"bal":{"poolA":"`+secret+`"}`)), "file 3 line 2 gives an account other balances"},
		"two sequences of an account":     {"holders3", lines(record(a, `"seq":`+secret)), "file 3 line 1 gives an account another sequence"},
		"not an address":                  {"holders2", lines(b, "cosmos1"+secret), "file 2 line 2 is not a balance record or an address"},
		"not a record":                    {"holders2", lines(`{"a":"` + secret), "file 2 line 1 is not a balance record"},
		"an empty record":                 {"holders2", lines(record(a, `"x":1`)), "file 2 line 1 is not a balance record"},
		"another block":                   {"holders2", lines(record(a, `"h":5,"bal":{}`)), "file 2 line 1 is for another block"},
		"a broken amount":                 {"after2", lines(record(b, `"bal":{"uatom":"-`+secret+`"}`)), "file 2 line 1 an amount is not a whole number"},
		"an unknown pool coin":            {"holders2", lines(record(b, `"bal":{"pool`+secret+`":"1"}`)), "file 2 line 1 holds a pool coin of no listed pool"},
		"pools of another shape":          {"pools", `[{"id":1,"supply_before":` + secret + `}]`, "pools: not the JSON it should be"},
		"a pool id that is no number":     {"pools", `[{"id":` + secret + secret + secret + `}]`, "pools: entry 1 has a bad pool id"},
		"indexes of another shape":        {"indexes", `{"1":"` + secret + `"}`, "indexes: not the JSON it should be"},
		"a delta of another shape":        {"delta", `{"delta":{"` + a + `":"` + secret + `"}}`, "delta: not the JSON it should be"},
	} {
		content := good()
		content[bad.file] = bad.content
		_, err := ReadInputs(inputFiles(t, content))
		require.ErrorContains(t, err, bad.want, name)
		require.NotContains(t, err.Error(), secret, name)
		require.NotContains(t, err.Error(), "cosmos1", name)
	}
	content := good()
	content["after1"] = ""
	_, err = ReadInputs(inputFiles(t, content))
	require.ErrorContains(t, err, "the after file is required")
}
