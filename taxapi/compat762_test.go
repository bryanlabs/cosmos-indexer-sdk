package taxapi

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
)

// This file is the guard that a one-wallet report, and each wallet of a
// report over several wallets with own transfers off, comes out exactly as
// at 762a031: the same Form 8949 lines, positions and replay order. It uses
// only what 762a031 has, so the same file runs there: with COMPAT762_WRITE
// set to a path it writes the digest of every random history instead of
// checking, and testdata/compat762a031.txt was written that way by
// 762a031's own code (git archive 762a031, this file copied in). Nine
// histories were then written again: they sell on 2025-03-01 what was bought
// on 2024-03-01, which 762a031 called long-term. Exactly one year is
// short-term, and that one word is all that differs in them. Each
// wallet's text holds its rows in replay order with their order marks, its
// lines, its positions, its preview CSV and its readiness count of rows
// whose order is unconfirmed. With
// COMPAT762_SEED set it logs that history's text, on either commit, to see
// where the two differ.

const (
	compat762Histories = 2000
	compat762File      = "testdata/compat762a031.txt"
)

var (
	compat762Wallets = []string{"cosmos1compata", "cosmos1compatb", "cosmos1compatc"}
	compat762Day     = time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
)

// compat762Gen builds one random history over one to three wallets.
type compat762Gen struct {
	rng     *rand.Rand
	wallets []string
	rows    []Row
	msg     uint
}

func compat762Dec(i int64) decimal.Decimal { return decimal.NewFromInt(i) }

func (g *compat762Gen) other(w string) string {
	if len(g.wallets) == 1 || g.rng.Intn(3) == 0 {
		return "cosmos1compatoutside"
	}
	for {
		if o := g.wallets[g.rng.Intn(len(g.wallets))]; o != w {
			return o
		}
	}
}

func (g *compat762Gen) inSet(w string) bool {
	for _, x := range g.wallets {
		if x == w {
			return true
		}
	}
	return false
}

// row is one row of wallet w, with the person's own price, a missing
// price, an exclusion or an asset the review flagged, decided or not, now
// and then.
func (g *compat762Gen) row(w, category, dir, from, to, hash string, at time.Time, amount, price int64, msg uint, sub int) Row {
	r := Row{
		Time: at, Category: category, Direction: dir, Symbol: apiSymbolATOM, Denom: apiUatom,
		Amount: compat762Dec(amount), PriceUSD: compat762Dec(price), ValueUSD: compat762Dec(amount * price),
		From: from, To: to, TxHash: hash, MessageID: msg, SubIndex: sub, wallet: w,
	}
	switch g.rng.Intn(24) {
	case 0, 1, 2:
		r.PriceUserSupplied = true
	case 3, 4:
		if dir != apiOut {
			r.PriceMissing, r.PriceUSD, r.ValueUSD = true, decimal.Zero, decimal.Zero
		}
	case 5:
		r.Excluded = true
	case 6:
		r.AssetIdentity = &AssetIdentity{RawDenom: "ibc/" + strings.Repeat("C", 64)}
	case 7:
		r.AssetIdentity = &AssetIdentity{RawDenom: "ibc/" + strings.Repeat("D", 64), ExportLabel: "LOOK"}
		r.AssetDecision = &AssetDecision{ValueUSD: strconv.FormatInt(amount*price, 10)}
	}
	return r
}

func (g *compat762Gen) legs(category, from, to, hash string, at time.Time, amount, price int64, msg uint, sub int, trigger, detail string) []Row {
	var out []Row
	for _, w := range []string{from, to} {
		if !g.inSet(w) {
			continue
		}
		dir := "in"
		if w == from {
			dir = apiOut
		}
		r := g.row(w, category, dir, from, to, hash, at, amount, price, msg, sub)
		r.RewardTrigger, r.Detail = trigger, detail
		if dir == "in" && !g.inSet(from) && g.rng.Intn(5) == 0 {
			basis, acquired := compat762Dec(amount*(1+g.rng.Int63n(4))), at.AddDate(0, -1-g.rng.Intn(14), 0)
			r.ManualBasisUSD, r.ManualAcquiredDate = &basis, &acquired
		}
		out = append(out, r)
	}
	return out
}

func (g *compat762Gen) pick() string { return g.wallets[g.rng.Intn(len(g.wallets))] }

// message appends one message of transaction hash: a withdrawal of one to
// three rewards, alike or not, or of none, some moved on to another address
// naming their reward row or not, a transfer, a sale or a buy, of ATOM or
// now and then of OSMO.
func (g *compat762Gen) message(hash string, at time.Time, index int, loaded bool) []Row {
	g.msg++
	msg, w := g.msg, g.pick()
	var out []Row
	switch g.rng.Intn(5) {
	case 0, 1:
		price, n := 1+g.rng.Int63n(5), 1+g.rng.Intn(3)
		if g.rng.Intn(8) == 0 {
			out = append(out, g.legs(apiTransfer, w, g.other(w), hash, at, 1, price, msg, 0, tax.TriggerWithdrawAddress, "")...)
			break
		}
		for k := 0; k < n; k++ {
			if g.rng.Intn(2) == 0 {
				price = 1 + g.rng.Int63n(5)
			}
			out = append(out, g.row(w, apiReward, "in", "", w, hash, at, 1, price, msg, k))
		}
		sub := n
		for k := 0; k < n; k++ {
			if g.rng.Intn(2) == 0 {
				continue
			}
			detail := ""
			if g.rng.Intn(2) == 0 {
				detail = `{"protocol":"distribution","reward_sub":"` + strconv.Itoa(k) + `","reward_trigger":"claim"}`
			}
			out = append(out, g.legs(apiTransfer, w, g.other(w), hash, at, 1, price, msg, sub, tax.TriggerWithdrawAddress, detail)...)
			sub++
		}
	case 2:
		from, to := w, g.other(w)
		if g.rng.Intn(3) == 0 {
			from, to = "cosmos1compatoutside", w
		}
		out = g.legs(apiTransfer, from, to, hash, at, 1+g.rng.Int63n(3), 1+g.rng.Int63n(5), msg, 0, "", "")
	case 3:
		out = []Row{g.row(w, apiSwap, apiOut, w, "", hash, at, 1+g.rng.Int63n(2), 1+g.rng.Int63n(9), msg, 0)}
	default:
		out = []Row{g.row(w, apiSwap, "in", "", w, hash, at, 1+g.rng.Int63n(2), 1+g.rng.Int63n(9), msg, 0)}
	}
	osmo := g.rng.Intn(4) == 0
	for i := range out {
		out[i].MessageIndex, out[i].hasMessageIndex = index, loaded
		if osmo {
			out[i].Symbol, out[i].Denom = "OSMO", "uosmo"
		}
	}
	return out
}

// compat762History is seed's history: earlier lots, then two to six blocks
// of one to three transactions, their order in the block stored or not,
// each with one to three messages, their message index loaded or not, and
// a network fee now and then, its outcome unknown now and then, then a sale
// by each wallet the next day, all read in a random order. Now and then a
// transaction is a legacy one of cosmoshub-3 whose rows name no message, or
// a message's rows have no transaction hash, and the person tags rows and
// transactions.
func compat762History(seed int64) ([]Row, []string) {
	g := &compat762Gen{rng: rand.New(rand.NewSource(seed))}
	g.wallets = compat762Wallets[:1+g.rng.Intn(3)]
	for _, w := range g.wallets {
		for k := g.rng.Intn(3); k > 0; k-- {
			g.msg++
			at := compat762Day.AddDate(0, 0, -1-g.rng.Intn(500))
			g.rows = append(g.rows, g.row(w, apiReward, "in", "", w, "EARLY"+strconv.Itoa(int(g.msg)), at, 1+g.rng.Int63n(3), 1+g.rng.Int63n(5), g.msg, 0))
		}
	}
	for b, blocks := 0, 2+g.rng.Intn(5); b < blocks; b++ {
		at, stored := compat762Day.Add(time.Duration(b)*time.Minute), g.rng.Intn(2) == 0
		for k, txs := 0, 1+g.rng.Intn(3); k < txs; k++ {
			hash, loaded := fmt.Sprintf("B%dT%d", b, k), g.rng.Intn(2) == 0
			var tx []Row
			if g.rng.Intn(2) == 0 {
				fee := g.row(g.pick(), apiFee, apiOut, "", "", hash, at, 0, 3, 0, 0)
				fee.From, fee.Amount, fee.ValueUSD = fee.wallet, decimal.RequireFromString("0.01"), decimal.RequireFromString("0.03")
				fee.FeeOutcomeUnknown = g.rng.Intn(4) == 0
				tx = append(tx, fee)
			}
			for m, n := 0, 1+g.rng.Intn(3); m < n; m++ {
				rows := g.message(hash, at, m, loaded)
				if g.rng.Intn(10) == 0 {
					for i := range rows {
						rows[i].TxHash = ""
					}
				}
				tx = append(tx, rows...)
			}
			legacy := g.rng.Intn(6) == 0
			for i := range tx {
				tx[i].txSeq, tx[i].hasTxSeq = uint64(k), stored
				if legacy {
					tx[i].ChainID, tx[i].MessageID = hub3ChainID, 0
				}
			}
			g.rows = append(g.rows, tx...)
		}
	}
	for _, w := range g.wallets {
		g.msg++
		g.rows = append(g.rows, g.row(w, apiSwap, apiOut, w, "", "LATE"+w, compat762Day.AddDate(0, 0, 1), 1+g.rng.Int63n(3), 9, g.msg, 0))
	}
	tags := UserTags{}
	for _, r := range g.rows {
		if r.TxHash == "" || g.rng.Intn(12) != 0 {
			continue
		}
		tag := []string{TagSpam, TagProtocolDeposit, TagInternalTransfer}[g.rng.Intn(3)]
		if k := r.rowKey(); k != "" && g.rng.Intn(2) == 0 {
			tags[k] = tag
		} else {
			tags[strings.ToUpper(r.TxHash)] = tag
		}
	}
	g.rows = ApplyTags(g.rows, tags)
	g.rng.Shuffle(len(g.rows), func(i, j int) { g.rows[i], g.rows[j] = g.rows[j], g.rows[i] })
	return g.rows, g.wallets
}

// compat762Text is, for each wallet, its rows in replay order with their
// order marks, its Form 8949 lines, its positions, its preview CSV and its
// readiness count of rows whose order is unconfirmed, each wallet read on
// its own as in its own report.
func compat762Text(rows []Row, wallets []string) string {
	var b strings.Builder
	price := func(string) (decimal.Decimal, bool) { return compat762Dec(10), true }
	sorted := append([]string(nil), wallets...)
	sort.Strings(sorted)
	for _, w := range sorted {
		own := rowsOfWallet(rows, w)
		markOrderUnconfirmed(own)
		fmt.Fprintf(&b, "wallet %s\n", w)
		for _, r := range lotOrder(append([]Row(nil), own...), false) {
			fmt.Fprintf(&b, "row %s %s %s %d %d %s %s %s %s %v\n", r.TxHash, r.Category, r.Direction, r.MessageID, r.SubIndex, r.Amount, r.From, r.To, r.UserTag, r.OrderUnconfirmed)
		}
		for _, l := range form8949ForWallet(append([]Row(nil), own...), w, false) {
			fmt.Fprintf(&b, "line %s %s %s %s %s %s %s %v %v %v\n", l.Address, l.Description, l.DateAcquired, l.DateSold, l.Proceeds, l.CostBasis, l.GainLoss, l.LongTerm, l.BasisUnknown, l.ProceedsUnknown)
		}
		for _, p := range BuildPositions(append([]Row(nil), own...), compat762Day.AddDate(0, 0, 2), price) {
			fmt.Fprintf(&b, "position %s %s %s %s %s %v %d %s\n", p.Denom, p.Quantity, p.CostBasisUSD, p.BasisUnknownQty, p.UnrealizedGainUSD, p.PriceMissing, p.Lots, p.OldestLot)
		}
		var preview bytes.Buffer
		if err := WritePreviewCSV(&preview, apiSumm, append([]Row(nil), own...)); err != nil {
			fmt.Fprintf(&b, "preview error %v\n", err)
		}
		fmt.Fprintf(&b, "preview %x\n%s", sha256.Sum256(preview.Bytes()), preview.String())
		fmt.Fprintf(&b, "readiness order unconfirmed %d\n", readinessForRows(own).OrderUnconfirmed)
	}
	return b.String()
}

func compat762Digest(seed int64) (string, string) {
	text := compat762Text(compat762History(seed))
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))[:16], text
}

// Every one-wallet report, and every wallet of a report over several
// wallets with own transfers off, gives the Form 8949 lines, positions and
// replay order 762a031 gave, across random histories.
func TestOwnOffMatches762a031(t *testing.T) {
	if s := os.Getenv("COMPAT762_SEED"); s != "" {
		seed, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		digest, text := compat762Digest(seed)
		t.Logf("seed %d digest %s\n%s", seed, digest, text)
		return
	}
	if path := os.Getenv("COMPAT762_WRITE"); path != "" {
		var b strings.Builder
		for seed := int64(0); seed < compat762Histories; seed++ {
			digest, _ := compat762Digest(seed)
			fmt.Fprintf(&b, "%d %s\n", seed, digest)
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	f, err := os.Open(compat762File)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	want := map[int64]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var seed int64
		var digest string
		if _, err := fmt.Sscanf(sc.Text(), "%d %s", &seed, &digest); err != nil {
			t.Fatalf("%s: %v", compat762File, err)
		}
		want[seed] = digest
	}
	if len(want) != compat762Histories {
		t.Fatalf("%s holds %d histories, want %d", compat762File, len(want), compat762Histories)
	}
	single, failed := 0, 0
	for seed := int64(0); seed < compat762Histories; seed++ {
		_, wallets := compat762History(seed)
		if len(wallets) == 1 {
			single++
		}
		if digest, text := compat762Digest(seed); digest != want[seed] {
			failed++
			if failed <= 3 {
				t.Errorf("seed %d differs from 762a031 (COMPAT762_SEED=%d logs it on either commit):\n%s", seed, seed, text)
			}
		}
	}
	t.Logf("%d histories, %d of one wallet, %d differ", compat762Histories, single, failed)
	if failed > 0 {
		t.Fatalf("%d of %d histories differ from 762a031", failed, compat762Histories)
	}
}

const compat762WindowedFile = "testdata/compat762a031-windowed.txt"

// compat762Server is a server whose oracle answers ATOM and OSMO for every
// day of the random histories from its cache, so no request leaves it.
func compat762Server() *Server {
	o := NewOracle("", "")
	o.at[apiMainnet] = time.Now()
	o.denoms[apiMainnet] = map[string]DenomMeta{apiUatom: {Symbol: apiSymbolATOM, Decimals: 6}, "uosmo": {Symbol: "OSMO", Decimals: 6}}
	for day := compat762Day.AddDate(0, 0, -520); !day.After(compat762Day.AddDate(0, 0, 3)); day = day.AddDate(0, 0, 1) {
		for _, denom := range []string{apiUatom, "uosmo"} {
			o.prices[apiMainnet+"|"+denom+"|"+day.Format(apiDateLayout)] = priceCacheEntry{usd: 4, found: true, settled: true}
		}
	}
	return &Server{oracle: o}
}

// compat762Inputs is seed's history as the stored events, fees and
// positions each wallet reads, split into the window before compat762Day
// and the window from it on.
func compat762Inputs(seed int64) ([]string, []reportWindow, map[reportWindow]reportInput) {
	rows, wallets := compat762History(seed)
	windows := []reportWindow{{End: compat762Day}, {Start: compat762Day}}
	exec := execPositions{txSeq: map[string]uint64{}, msgIndex: map[uint]int{}}
	for _, r := range rows {
		if r.hasTxSeq && r.ChainID == "" && r.TxHash != "" {
			exec.txSeq[r.TxHash] = r.txSeq
		}
		if r.hasMessageIndex && r.MessageID != 0 {
			exec.msgIndex[r.MessageID] = r.MessageIndex
		}
	}
	inputs := map[reportWindow]reportInput{}
	for _, window := range windows {
		input := reportInput{Wallets: make([]walletRows, len(wallets))}
		for i, w := range wallets {
			input.Wallets[i].Exec = exec
			for _, r := range rows {
				if r.wallet != w || r.Time.Before(window.Start) || (!window.End.IsZero() && !r.Time.Before(window.End)) {
					continue
				}
				amount := r.Amount.Shift(6).String()
				if r.Category == apiFee {
					input.Wallets[i].Fees = append(input.Wallets[i].Fees, feeRec{Amount: amount, Denom: r.Denom, Ts: r.Time, Hash: r.TxHash, ChainID: r.ChainID, OutcomeUnknown: r.FeeOutcomeUnknown})
					continue
				}
				input.Wallets[i].Events = append(input.Wallets[i].Events, tax.TaxableEvent{
					MessageID: r.MessageID, SubIndex: r.SubIndex, Category: r.Category, Amount: amount, Denom: r.Denom,
					FromAddr: r.From, ToAddr: r.To, RewardTrigger: r.RewardTrigger, Detail: r.Detail,
					Timestamp: r.Time, TxHash: r.TxHash, ChainID: r.ChainID,
				})
			}
		}
		inputs[window] = input
	}
	return wallets, windows, inputs
}

// compat762WindowedText is the asset review of seed's history read in two
// windows: its readiness counts and the rows it keeps, in order, with their
// order marks.
func compat762WindowedText(seed int64) string {
	wallets, windows, inputs := compat762Inputs(seed)
	s := compat762Server()
	review, err := s.reviewedWindows(s, apiMainnet, wallets, windows, nil, func(window reportWindow) (reportInput, error) {
		return inputs[window], nil
	})
	if err != nil {
		return "error " + err.Error() + "\n"
	}
	var b strings.Builder
	readiness := review.readiness()
	fmt.Fprintf(&b, "readiness order unconfirmed %d fee outcome unknown %d\n", readiness.OrderUnconfirmed, readiness.FeeOutcomeUnknown)
	for _, r := range review.Rows {
		fmt.Fprintf(&b, "kept %s %s %s %d %d %s %s %v\n", r.TxHash, r.Category, r.Direction, r.MessageID, r.SubIndex, r.Amount, r.Denom, r.OrderUnconfirmed)
	}
	return b.String()
}

// Every asset review read in windows, one wallet or several with own
// transfers off, counts and keeps the rows 762a031 did, across random
// histories. COMPAT762_WRITE and COMPAT762_SEED work as in
// TestOwnOffMatches762a031, writing or logging the windowed text.
func TestOwnOffWindowedReviewMatches762a031(t *testing.T) {
	digest := func(seed int64) (string, string) {
		text := compat762WindowedText(seed)
		return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))[:16], text
	}
	if s := os.Getenv("COMPAT762_SEED"); s != "" {
		seed, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		d, text := digest(seed)
		t.Logf("seed %d windowed digest %s\n%s", seed, d, text)
		return
	}
	if path := os.Getenv("COMPAT762_WRITE"); path != "" {
		var b strings.Builder
		for seed := int64(0); seed < compat762Histories; seed++ {
			d, _ := digest(seed)
			fmt.Fprintf(&b, "%d %s\n", seed, d)
		}
		if err := os.WriteFile(path+"-windowed", []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	data, err := os.ReadFile(compat762WindowedFile)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var seed int64
		var d string
		if _, err := fmt.Sscanf(line, "%d %s", &seed, &d); err != nil {
			t.Fatalf("%s: %v", compat762WindowedFile, err)
		}
		want[seed] = d
	}
	if len(want) != compat762Histories {
		t.Fatalf("%s holds %d histories, want %d", compat762WindowedFile, len(want), compat762Histories)
	}
	marked, failed := 0, 0
	for seed := int64(0); seed < compat762Histories; seed++ {
		d, text := digest(seed)
		if !strings.HasPrefix(text, "readiness order unconfirmed 0 ") {
			marked++
		}
		if d != want[seed] {
			failed++
			if failed <= 3 {
				t.Errorf("seed %d windowed review differs from 762a031:\n%s", seed, text)
			}
		}
	}
	t.Logf("%d histories, %d with rows whose order is unconfirmed, %d differ", compat762Histories, marked, failed)
	if failed > 0 {
		t.Fatalf("%d of %d windowed reviews differ from 762a031", failed, compat762Histories)
	}
}
