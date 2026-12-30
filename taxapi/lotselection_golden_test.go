package taxapi

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// lotGoldenSeeds are the seeds of the random histories the FIFO golden
// text is taken over.
var lotGoldenSeeds = []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}

// lotGoldenText is every Form 8949 CSV and every position the FIFO engines
// give the random histories of fifteenthHists for seed: each wallet of each
// history on its own and with own transfers paired across its wallet set.
// It uses only functions that existed before lot methods, so the same text
// taken on that code is the golden one.
func lotGoldenText(seed int64) []byte {
	hists := fifteenthHists(seed)
	names := make([]string, 0, len(hists))
	for name := range hists {
		names = append(names, name)
	}
	sort.Strings(names)
	price := func(string) (decimal.Decimal, bool) { return decimal.RequireFromString("7.25"), true }
	far := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	for _, name := range names {
		h := hists[name]
		fmt.Fprintf(&out, "== %s\n", name)
		marked := MarkOwnTransfers(append([]Row(nil), h.rows...), h.wallets)
		joint := positionsAsOf(append([]Row(nil), h.rows...), far, true)
		for _, w := range h.wallets {
			fmt.Fprintf(&out, "-- %s joint\n", w)
			_ = Write8949CSV(&out, form8949ForWallet(marked, w, true))
			fmt.Fprintf(&out, "%+v\n", joint.positions(w, price))
			fmt.Fprintf(&out, "-- %s alone\n", w)
			own := rowsOfWallet(append([]Row(nil), h.rows...), w)
			_ = Write8949CSV(&out, form8949ForWallet(own, w, false))
			fmt.Fprintf(&out, "%+v\n", positionsAsOf(own, far, false).positions(w, price))
		}
	}
	return out.Bytes()
}

// lotGoldenDigest is the sha256 of lotGoldenText over every seed.
func lotGoldenDigest() string {
	hash := sha256.New()
	for _, seed := range lotGoldenSeeds {
		hash.Write(lotGoldenText(seed))
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// linesPrintedBeforeLotMethods is lines as %+v printed them before
// Form8949Row had a LotMethod, a SlashLoss and a Gift: the same text with those
// fields left out, so a digest taken over that print on older code still
// holds. It panics on a line that names a lot method, a slash or a gift, which
// a FIFO report of a wallet with neither does not.
func linesPrintedBeforeLotMethods(lines []Form8949Row) string {
	for _, l := range lines {
		if l.LotMethod != "" || l.SlashLoss || l.Gift != nil {
			panic(fmt.Sprintf("a FIFO line names lot method %q, a slash (%v) or a gift (%v)", l.LotMethod, l.SlashLoss, l.Gift))
		}
	}
	return strings.ReplaceAll(fmt.Sprintf("%+v", lines), " LotMethod: SlashLoss:false Gift:<nil>}", "}")
}
