// Package poolpayout rebuilds the events of the Gaia v11 upgrade at
// cosmoshub-4 16596000, which closed the Gravity DEX pools and paid every pool
// coin holder out without emitting any, proves each pool adds up, and stores
// them as BeginBlock events of that block.
package poolpayout

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/bech32"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// Pool is one Gravity DEX pool as archive state shows it on both sides of the
// upgrade. BatchIndex and MsgIndex are the numbers its next batch and next
// withdrawal message would have taken.
type Pool struct {
	ID            int
	Denom         string
	Reserve       string
	Reserves      map[string]sdkmath.Int
	ReservesAfter map[string]sdkmath.Int
	SupplyBefore  sdkmath.Int
	SupplyAfter   sdkmath.Int
	BatchIndex    int64
	MsgIndex      int64
}

func (p *Pool) denoms() []string { return sortedKeys(p.Reserves) }

// Holder is one account's balances at 16595999. The upgrade paid only accounts
// that had signed a transaction or published a key.
type Holder struct {
	Address string
	Signed  bool
	Bal     map[string]sdkmath.Int
	key     []byte
}

// Inputs is everything the rebuild reads. After holds balances at 16596000 and
// Delta what the block's transactions and emitted events moved in it.
type Inputs struct {
	Pools   []*Pool
	Holders []*Holder
	After   map[string]map[string]sdkmath.Int
	Delta   map[string]map[string]sdkmath.Int
	// Digests names each input file's sha256.
	Digests map[string]string
}

// InputFiles are the paths ReadInputs reads. Holders and After can each be
// split over several files.
//
// A holders line is a JSON record of an account's balances ("bal"), of its
// sequence and public key ("seq", "pk"), or of both, or a bare address: an
// account some list says held a pool coin. Lines of one account add up, and an
// account a list names without a balance record is an error, so a list that was
// never read cannot be left out unnoticed. A record that names its height
// ("h") counts only for that height, so one file can hold both.
type InputFiles struct {
	Holders, After        []string
	Pools, Indexes, Delta string
}

type poolJSON struct {
	ID            json.Number       `json:"id"`
	Denom         string            `json:"pool_denom"`
	Reserve       string            `json:"reserve"`
	SupplyBefore  string            `json:"supply_before"`
	SupplyAfter   string            `json:"supply_after"`
	ReservesAt    map[string]string `json:"reserve_16595999"`
	ReservesAfter map[string]string `json:"reserve_16596000"`
}

type indexJSON struct {
	Batch *int64 `json:"batch_index"`
	Msg   *int64 `json:"msg_index"`
}

type balanceJSON struct {
	Address string            `json:"a"`
	Height  *int64            `json:"h"`
	Bal     map[string]string `json:"bal"`
	Seq     *uint64           `json:"seq"`
	PubKey  *bool             `json:"pk"`
}

// ReadInputs reads and checks the input files. Errors name a line, never an
// address or a balance.
func ReadInputs(f InputFiles) (*Inputs, error) {
	in := &Inputs{Digests: map[string]string{}}
	read := func(name, path string) ([]byte, error) {
		if path == "" {
			return nil, fmt.Errorf("the %s file is required", name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		in.Digests[name] = sha(data)
		return data, nil
	}

	data, err := read("pools", f.Pools)
	if err != nil {
		return nil, err
	}
	var pools []poolJSON
	if json.Unmarshal(data, &pools) != nil {
		return nil, fmt.Errorf("pools: %w", errNotJSON)
	}
	if data, err = read("indexes", f.Indexes); err != nil {
		return nil, err
	}
	indexes := map[string]indexJSON{}
	if json.Unmarshal(data, &indexes) != nil {
		return nil, fmt.Errorf("indexes: %w", errNotJSON)
	}
	if in.Pools, err = parsePools(pools, indexes); err != nil {
		return nil, err
	}

	readAll := func(name string, paths []string) ([][]byte, error) {
		if len(paths) == 0 {
			return nil, fmt.Errorf("the %s file is required", name)
		}
		var files [][]byte
		for i, path := range paths {
			label := name
			if i > 0 {
				label = fmt.Sprintf("%s file %d", name, i+1)
			}
			data, err := read(label, path)
			if err != nil {
				return nil, err
			}
			files = append(files, data)
		}
		return files, nil
	}
	files, err := readAll("holders", f.Holders)
	if err != nil {
		return nil, err
	}
	if in.Holders, err = parseHolders(files, in.Pools); err != nil {
		return nil, err
	}
	if files, err = readAll("after", f.After); err != nil {
		return nil, err
	}
	if in.After, err = parseAfter(files); err != nil {
		return nil, err
	}
	if data, err = read("delta", f.Delta); err != nil {
		return nil, err
	}
	var delta struct {
		Delta map[string]map[string]json.Number `json:"delta"`
	}
	if json.Unmarshal(data, &delta) != nil {
		return nil, fmt.Errorf("delta: %w", errNotJSON)
	}
	in.Delta = map[string]map[string]sdkmath.Int{}
	for addr, moved := range delta.Delta {
		in.Delta[addr] = map[string]sdkmath.Int{}
		for denom, v := range moved {
			amount, ok := sdkmath.NewIntFromString(v.String())
			if !ok {
				return nil, fmt.Errorf("delta: an amount is not a whole number")
			}
			in.Delta[addr][denom] = amount
		}
	}
	return in, nil
}

// errNotJSON stands for a decoder's error, which can quote the file.
var errNotJSON = errors.New("not the JSON it should be")

func parsePools(pools []poolJSON, indexes map[string]indexJSON) ([]*Pool, error) {
	var out []*Pool
	seen := map[string]bool{}
	for i, j := range pools {
		id, err := j.ID.Int64()
		if err != nil || id < 1 || id > maxPoolID {
			return nil, fmt.Errorf("pools: entry %d has a bad pool id", i+1)
		}
		p := &Pool{ID: int(id), Denom: j.Denom, Reserve: j.Reserve}
		idx := indexes[j.ID.String()]
		if idx.Batch == nil || idx.Msg == nil {
			return nil, fmt.Errorf("pool %d: no batch and message index", id)
		}
		p.BatchIndex, p.MsgIndex = *idx.Batch, *idx.Msg
		for _, name := range []string{fmt.Sprint(id), p.Denom, p.Reserve} {
			if name == "" || seen[name] {
				return nil, fmt.Errorf("pool %d: its id, pool coin or reserve account is missing or repeated", id)
			}
			seen[name] = true
		}
		var ok1, ok2 bool
		p.SupplyBefore, ok1 = parseAmount(j.SupplyBefore)
		p.SupplyAfter, ok2 = parseAmount(j.SupplyAfter)
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("pool %d: bad supply", id)
		}
		if p.Reserves, err = parseAmounts(j.ReservesAt); err != nil || len(p.Reserves) != 2 {
			return nil, fmt.Errorf("pool %d: reserves at 16595999 are not two coins", id)
		}
		if j.ReservesAfter == nil {
			return nil, fmt.Errorf("pool %d: no reserves at 16596000", id)
		}
		if p.ReservesAfter, err = parseAmounts(j.ReservesAfter); err != nil {
			return nil, fmt.Errorf("pool %d: bad reserves at 16596000", id)
		}
		out = append(out, p)
	}
	for _, p := range out {
		for d := range p.Reserves {
			if seen[d] {
				return nil, fmt.Errorf("pool %d: a reserve coin is itself a pool coin", p.ID)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// parseHolders keeps the accounts that hold a pool coin, in bank store order:
// by address length, then address bytes.
func parseHolders(files [][]byte, pools []*Pool) ([]*Holder, error) {
	poolCoin := map[string]bool{}
	for _, p := range pools {
		poolCoin[p.Denom] = true
	}
	type account struct {
		bal map[string]sdkmath.Int
		seq *uint64
		pk  *bool
	}
	accounts := map[string]*account{}
	err := eachLine("holders", files, beforeHeight, func(r balanceJSON) error {
		a := accounts[r.Address]
		if a == nil {
			a = &account{}
			accounts[r.Address] = a
		}
		if r.Bal != nil {
			bal, err := parseAmounts(r.Bal)
			if err != nil {
				return err
			}
			for d := range bal {
				if strings.HasPrefix(d, "pool") && !poolCoin[d] {
					return fmt.Errorf("holds a pool coin of no listed pool")
				}
			}
			if a.bal != nil && !sameAmounts(a.bal, bal) {
				return fmt.Errorf("gives an account other balances than an earlier line")
			}
			a.bal = bal
		}
		if r.Seq != nil {
			if a.seq != nil && *a.seq != *r.Seq {
				return fmt.Errorf("gives an account another sequence than an earlier line")
			}
			a.seq = r.Seq
		}
		if r.PubKey != nil {
			if a.pk != nil && *a.pk != *r.PubKey {
				return fmt.Errorf("gives an account another public key state than an earlier line")
			}
			a.pk = r.PubKey
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []*Holder
	unread, unsaid := 0, 0
	for _, addr := range sortedKeys(accounts) {
		a := accounts[addr]
		if a.bal == nil {
			unread++
			continue
		}
		holds := false
		for d, v := range a.bal {
			holds = holds || poolCoin[d] && v.IsPositive()
		}
		if !holds {
			continue
		}
		if a.seq == nil || *a.seq == 0 && a.pk == nil {
			unsaid++
			continue
		}
		h := &Holder{Address: addr, Signed: *a.seq != 0 || a.pk != nil && *a.pk, Bal: a.bal}
		if _, h.key, err = bech32.DecodeAndConvert(addr); err != nil {
			return nil, fmt.Errorf("holders: an account is not an address")
		}
		out = append(out, h)
	}
	if unread > 0 {
		return nil, fmt.Errorf("holders: %d accounts have no balance at %d", unread, beforeHeight)
	}
	if unsaid > 0 {
		return nil, fmt.Errorf("holders: nothing says whether %d accounts with a pool coin had signed", unsaid)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].key, out[j].key
		if len(a) != len(b) {
			return len(a) < len(b)
		}
		return bytes.Compare(a, b) < 0
	})
	return out, nil
}

func parseAfter(files [][]byte) (map[string]map[string]sdkmath.Int, error) {
	out := map[string]map[string]sdkmath.Int{}
	err := eachLine("after", files, tax.GaiaV11ForcedWithdrawal.Height, func(r balanceJSON) error {
		if r.Bal == nil {
			return nil
		}
		bal, err := parseAmounts(r.Bal)
		if err != nil {
			return err
		}
		if have, ok := out[r.Address]; ok && !sameAmounts(have, bal) {
			return fmt.Errorf("gives an account other balances than an earlier line")
		}
		out[r.Address] = bal
		return nil
	})
	return out, err
}

// sameAmounts compares balances; a coin left out is a zero.
func sameAmounts(a, b map[string]sdkmath.Int) bool {
	covers := func(a, b map[string]sdkmath.Int) bool {
		for d, v := range a {
			w, ok := b[d]
			if ok && !v.Equal(w) || !ok && !v.IsZero() {
				return false
			}
		}
		return true
	}
	return covers(a, b) && covers(b, a)
}

// ReadAddresses reads one address per line. A missing file is an error; an
// empty one is an empty list.
func ReadAddresses(path string) (map[string]bool, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	out := map[string]bool{}
	for i, line := range strings.Split(string(data), "\n") {
		if line = strings.ToLower(strings.TrimSpace(line)); line == "" {
			continue
		}
		if _, _, err := bech32.DecodeAndConvert(line); err != nil {
			return nil, "", fmt.Errorf("line %d is not an address", i+1)
		}
		out[line] = true
	}
	return out, sha(data), nil
}

// beforeHeight is the block before the upgrade.
var beforeHeight = tax.GaiaV11ForcedWithdrawal.Height - 1

// eachLine calls f with each line for the height. A bare address is a record
// with nothing but the account. Errors name the file and line, never what the
// line says.
func eachLine(name string, files [][]byte, height int64, f func(r balanceJSON) error) error {
	for i, data := range files {
		at := func(n int, err error) error { return fmt.Errorf("%s: file %d line %d %w", name, i+1, n, err) }
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(nil, 16<<20)
		n := 0
		for sc.Scan() {
			n++
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var r balanceJSON
			if line[0] != '{' {
				r.Address = strings.ToLower(string(line))
				if _, _, err := bech32.DecodeAndConvert(r.Address); err != nil {
					return at(n, errNotRecord)
				}
			} else if json.Unmarshal(line, &r) != nil || r.Address == "" || r.Bal == nil && r.Seq == nil && r.PubKey == nil {
				return at(n, errNotRecord)
			}
			if r.Height != nil && *r.Height != height {
				if *r.Height != beforeHeight && *r.Height != tax.GaiaV11ForcedWithdrawal.Height {
					return at(n, errors.New("is for another block"))
				}
				continue
			}
			if err := f(r); err != nil {
				return at(n, err)
			}
		}
		if sc.Err() != nil {
			return at(n+1, errNotRecord)
		}
	}
	return nil
}

var errNotRecord = errors.New("is not a balance record or an address")

func parseAmount(s string) (sdkmath.Int, bool) {
	v, ok := sdkmath.NewIntFromString(s)
	return v, ok && !v.IsNegative()
}

func parseAmounts(m map[string]string) (map[string]sdkmath.Int, error) {
	out := make(map[string]sdkmath.Int, len(m))
	for d, s := range m {
		v, ok := parseAmount(s)
		if !ok || d == "" {
			return nil, fmt.Errorf("an amount is not a whole number")
		}
		out[d] = v
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
