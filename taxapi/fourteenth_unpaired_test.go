package taxapi

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// unpairedView is one wallet's replay of the rows keep selects: the order it
// runs them in and each one's Form 8949 lines, every field, with the
// wallet's address as form8949ForWallet gives it, and the open position,
// every field, of each queue keepPos selects by its asset.
func unpairedView(rows []Row, w string, joint bool, keep func(Row) bool, keepPos func(string) bool) string {
	e, p := newEngine8949(joint), newEnginePositions(joint)
	var out []string
	for _, r := range lotOrder(rows, joint) {
		e.step(r)
		e.stamp()
		for i := range e.out {
			e.out[i].Address = w
		}
		t := takeLines(e)
		p.step(r)
		if rowWalletKey(r) != w || !keep(r) {
			continue
		}
		out = append(out, fmt.Sprintf("row %d %s %s %s %s %s", r.oracleID, r.TxHash, r.Direction, r.Category, lotAsset(r), r.Amount))
		if t != "" {
			out = append(out, "lines "+t)
		}
	}
	e.close()
	p.close()
	prefix := ""
	if joint {
		prefix = w + walletKeySep
	}
	var positions []string
	for k, q := range p.lots {
		asset, ok := strings.CutPrefix(k, prefix)
		if !ok || !keepPos(asset) {
			continue
		}
		if f := positionText(asset, p.denoms[k], q); f != "" {
			positions = append(positions, "position "+f)
		}
	}
	sort.Strings(positions)
	return strings.Join(append(out, positions...), "\n")
}

// carriedClasses is each row's asset class over all of rows (every asset a
// lot engine keys a row of it by), the class of a position's asset, and the
// classes, by wallet and class, that hold a leg of a carry.
func carriedClasses(rows []Row) (func(Row) string, func(string) string, map[string]bool) {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if p, ok := parent[x]; ok && p != x {
			parent[x] = find(p)
			return parent[x]
		}
		parent[x] = x
		return x
	}
	for _, r := range rows {
		if a, b := find("l "+lotAsset(r)), find("p "+positionAsset(r)); a != b {
			parent[b] = a
		}
	}
	class := func(r Row) string { return find("l " + lotAsset(r)) }
	carried := map[string]bool{}
	for _, r := range rows {
		if r.ownPair != 0 || r.movePair != 0 {
			carried[rowWalletKey(r)+" "+class(r)] = true
		}
	}
	return class, func(asset string) string { return find("p " + asset) }, carried
}

// carriedText is the Form 8949 lines and open positions, sorted, of each
// wallet's classes that hold a carry, and which classes those are.
func carriedText(rows []Row, wallets []string) string {
	class, posClass, carried := carriedClasses(rows)
	var out []string
	for k := range carried {
		out = append(out, "carried "+k)
	}
	for _, w := range wallets {
		w = strings.ToLower(strings.TrimSpace(w))
		keep := func(r Row) bool { return carried[w+" "+class(r)] }
		keepPos := func(asset string) bool { return carried[w+" "+posClass(asset)] }
		for _, l := range strings.Split(unpairedView(rows, w, true, keep, keepPos), "\n") {
			if !strings.HasPrefix(l, "row ") && strings.TrimSpace(l) != "" {
				out = append(out, w+" "+strings.TrimPrefix(l, "lines "))
			}
		}
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// Finding 5 as a property: in every random history, for each wallet and
// each asset class (every asset a lot engine keys a row of it by, over the
// whole history) that holds no leg of a carry of that wallet, the wallet's
// replay of that class, its Form 8949 lines and its open positions are the
// same, byte for byte, with own transfers on as with them off.
func TestFourteenthUnpairedEqualsOff(t *testing.T) {
	var compared, unpairedLegs, mixed atomic.Int64
	runNetBlocks(t, thirteenthSeeds(300), func(seed int64, _ *netStats) string {
		hists := map[string]fourteenthHist{}
		for name, h := range thirteenthGenerated(seed) {
			hists[name] = fourteenthHist{h.rows, h.wallets}
		}
		for name, h := range fourteenthSpread(seed) {
			hists["spread "+name] = h
		}
		for name, h := range hists {
			rows := append([]Row(nil), h.rows...)
			for i := range rows {
				rows[i].oracleID = i
			}
			markOrderUnconfirmed(rows)
			on := MarkOwnTransfers(append([]Row(nil), rows...), h.wallets)
			class, posClass, carried := carriedClasses(on)
			for _, w := range h.wallets {
				w = strings.ToLower(strings.TrimSpace(w))
				keep := func(r Row) bool { return !carried[w+" "+class(r)] }
				keepPos := func(asset string) bool { return !carried[w+" "+posClass(asset)] }
				if a, b := unpairedView(on, w, true, keep, keepPos), unpairedView(rowsOfWallet(rows, w), w, false, keep, keepPos); a != b {
					return fmt.Sprintf("%s: %s with own transfers on\n%s\noff\n%s", name, w, a, b)
				}
				compared.Add(1)
				legs, other := false, false
				for _, r := range on {
					if rowWalletKey(r) != w {
						continue
					}
					other = other || carried[w+" "+class(r)]
					legs = legs || (r.OwnTransferUnpaired != "" && keep(r))
				}
				if legs {
					unpairedLegs.Add(1)
					if other {
						mixed.Add(1)
					}
				}
			}
		}
		return ""
	})
	t.Logf("%d wallets compared, %d with an unpaired leg in a class that holds no carry, %d of them with a carried class beside it", compared.Load(), unpairedLegs.Load(), mixed.Load())
	if unpairedLegs.Load() == 0 || mixed.Load() == 0 {
		t.Fatal("no wallet has an unpaired leg beside a carried class")
	}
}

// carriedRows picks a row by its wallet, by its asset class as of the end of
// its own UTC day, and by carries of that day or before: a later day's row
// that joins two assets, a later day's carry and another wallet's carry
// pick nothing.
func TestFourteenthCarriedRowsKeepTheirDay(t *testing.T) {
	day1 := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	row := func(wallet string, at time.Time, symbol, denom string, pair int) Row {
		return Row{wallet: wallet, Time: at, Symbol: symbol, Denom: denom, TxHash: "T", MessageID: 1, ownPair: pair}
	}
	joins := row("a", day2, "X", "ux", 0)
	joins.AssetIdentity = &AssetIdentity{RawDenom: "uy"}
	rows := []Row{
		row("a", day1, "X", "ux", 1),
		row("a", day1, "", "uy", 0),
		joins,
		row("a", day2, "", "uy", 0),
		row("a", day1, "Z", "uz", 0),
		row("a", day2, "Z", "uz", 2),
		row("b", day1, "X", "ux", 0),
	}
	want := []bool{true, false, true, true, false, true, false}
	if got := carriedRows(rows); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("carried rows %v, want %v", got, want)
	}
}
