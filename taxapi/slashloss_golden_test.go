package taxapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// slashGoldenDigest is slashGoldenText over lotGoldenSeeds taken on the
// engines before slash losses existed (492fa8a). Reports of wallets with no
// slash loss must give the same bytes.
const slashGoldenDigest = "b183fafa6706d5357b835864c3564c640dca29a200322c1c989cadb9644a91c7"

// slashGoldenText is, for every wallet of every random history of
// fifteenthHists, its Form 8949 CSV, Schedule D, journal CSV, every tax
// software CSV and the readiness summary as the API writes it. The methodology version, which
// every version bump changes, is written as a placeholder. It uses only
// functions that existed before slash losses.
func slashGoldenText(seed int64) []byte {
	hists := fifteenthHists(seed)
	names := make([]string, 0, len(hists))
	for name := range hists {
		names = append(names, name)
	}
	sort.Strings(names)
	jurisdiction := func(string) string { return "" }
	var out bytes.Buffer
	for _, name := range names {
		h := hists[name]
		fmt.Fprintf(&out, "== %s\n", name)
		for _, w := range h.wallets {
			own := rowsOfWallet(append([]Row(nil), h.rows...), w)
			fmt.Fprintf(&out, "-- %s\n", w)
			form := form8949ForWallet(append([]Row(nil), own...), w, false)
			_ = Write8949CSV(&out, form)
			// The slash section is absent for these wallets. Go's struct text
			// still names the empty field, which the JSON answer does not.
			sd := BuildScheduleD(form)
			out.WriteString(strings.Replace(fmt.Sprintf("%+v\n", sd), " SlashLosses:<nil> GiftsGiven:<nil>", "", 1))
			lines, err := BuildJournal(append([]Row(nil), own...), jurisdiction)
			fmt.Fprintf(&out, "journal err=%v\n", err)
			_ = WriteJournalCSV(&out, lines)
			for _, format := range []string{apiKoinly, apiCointracker, apiCoinledger, apiCryptotaxcalculator, apiCryptio, apiBitwave, apiGeneric} {
				fmt.Fprintf(&out, "csv %s err=%v\n", format, WriteCSV(&out, format, append([]Row(nil), own...)))
			}
			readiness, _ := json.Marshal(readinessForRows(own))
			fmt.Fprintf(&out, "%s\n", readiness)
		}
	}
	return bytes.ReplaceAll(out.Bytes(), []byte(MethodologyVersion), []byte("<methodology>"))
}

func slashGoldenSum() string {
	hash := sha256.New()
	for _, seed := range lotGoldenSeeds {
		hash.Write(slashGoldenText(seed))
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// Wallets with no slash loss give byte for byte what they gave before slash
// losses existed, over every random history the lot method golden uses.
func TestSlashLossGolden(t *testing.T) {
	text := slashGoldenText(lotGoldenSeeds[0])
	if !strings.Contains(string(text), "<methodology>") || len(text) < 10000 {
		t.Fatalf("golden text is too thin to prove anything (%d bytes)", len(text))
	}
	if got := slashGoldenSum(); got != slashGoldenDigest {
		t.Fatalf("output changed for wallets with no slash: digest %s, want %s", got, slashGoldenDigest)
	}
}
