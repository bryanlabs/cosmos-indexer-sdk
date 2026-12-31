// retailproof runs the OPS-894 retail filing tie-out for one wallet (or one
// set of a person's wallets) and one tax year: unit conservation against the
// stored daily balances and the node, rewards against raw chain events,
// Form 8949 against Schedule D and the exported rows, the income total,
// price coverage, lot isolation and rerun determinism.
//
// It only reads. Database reads run in BEGIN READ ONLY with a 60 s
// statement timeout on the role the PG* environment names (use the
// incremental read-only role). Report endpoints are called one at a time,
// each twice, and the wallet must be under the event cap.
//
//	retailproof -wallets private/wallets.json -label W01 -api http://tax-api:8082 \
//	    -node http://node:1317 -oracle http://wasm-indexer:8080 -out private/
//
// The terminal and the sanitized file get labels, statuses, counts, reason
// codes and timings only. Addresses and amounts go to the private detail
// file, created 0600 in a 0700 folder.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type walletSet struct {
	Addresses []string `json:"addresses"`
	Shape     string   `json:"shape"`
	Source    string   `json:"source"`
}

type requestLog struct {
	API, Node, Oracle, DB int
	APIBytes              int64
	APIMillis             int64
	DBMillis              int64
}

type runner struct {
	api, node, oracle string
	archive           string
	db                *gorm.DB
	client            *http.Client
	req               requestLog
	native            string
	decimals          map[string]int
	oracleCache       map[string]oracleAnswer
	pegCache          map[string]error
	maxOracle         int
	hifo              bool
	excludeLM         bool
}

func main() {
	var (
		walletsPath = flag.String("wallets", "", "private JSON: label -> {addresses, shape, source}")
		label       = flag.String("label", "", "wallet label, e.g. W01")
		api         = flag.String("api", "http://cosmos-tax-sdk-api:8082", "tax API base (in-cluster)")
		node        = flag.String("node", "http://gaia-cosmoshub-4-fullnode-rpc.fullnodes.svc.cluster.local:1317", "our node REST")
		archive     = flag.String("archive", "https://api.cosmoshub-4-archive.citizenweb3.com", "archive node REST, asked only about validators")
		oracle      = flag.String("oracle", "http://wasm-indexer:8080", "price oracle base")
		year        = flag.Int("year", 2026, "tax year")
		asOf        = flag.String("as-of", "", "closing day (inclusive, UTC); default: last built balance day inside the year")
		outDir      = flag.String("out", "", "private evidence folder (0700)")
		eventCap    = flag.Int("event-cap", 5000, "largest lifetime taxable_events count per wallet")
		maxOracle   = flag.Int("max-oracle", 2000, "largest number of oracle price lookups")
		native      = flag.String("native", "uatom", "native denom")
		excludeLM   = flag.Bool("exclude-label-mismatch", false, "act as a filer who excludes every pending label-mismatch receipt (not suspected spam) as valueless; disclosed in the outcome")
		hifo        = flag.Bool("hifo", false, "also compare HIFO from 2026-01-01 against FIFO (two more 8949 fetches)")
		ignoreClock = flag.Bool("ignore-clock", false, "run inside minutes 20 to 40 (the hourly balance top-up)")
	)
	flag.Parse()
	if *walletsPath == "" || *label == "" || *outDir == "" {
		log.Fatal("need -wallets, -label and -out")
	}
	if m := time.Now().UTC().Minute(); m >= 20 && m < 40 && !*ignoreClock {
		log.Fatalf("minute %d is inside the hourly balance top-up window (20 to 40); start outside it", m)
	}
	st, err := os.Stat(*outDir)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		log.Fatalf("-out must be an existing folder with mode 0700")
	}
	raw, err := os.ReadFile(*walletsPath)
	if err != nil {
		log.Fatalf("wallets: %v", err)
	}
	var sets map[string]walletSet
	if err := json.Unmarshal(raw, &sets); err != nil {
		log.Fatalf("wallets: %v", err)
	}
	set, ok := sets[*label]
	if !ok || len(set.Addresses) == 0 {
		log.Fatalf("label %s is not in the wallet file", *label)
	}
	db, err := openReadOnly()
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	r := &runner{api: strings.TrimRight(*api, "/"), node: strings.TrimRight(*node, "/"), oracle: strings.TrimRight(*oracle, "/"),
		archive: strings.TrimRight(*archive, "/"),
		db:      db, client: &http.Client{Timeout: 5 * time.Minute}, native: *native, oracleCache: map[string]oracleAnswer{}, maxOracle: *maxOracle, hifo: *hifo, excludeLM: *excludeLM}
	started := time.Now()
	res := r.run(set, *label, *year, *asOf, *eventCap)
	res.Millis = time.Since(started).Milliseconds()
	res.Requests = r.req
	fx := res.Outcome.FilerExcludedReceipts
	res.Outcome = classify(res)
	res.Outcome.FilerExcludedReceipts = fx
	writeResults(*outDir, *label, res)
	pub, _ := json.MarshalIndent(res.public(), "", "  ")
	fmt.Println(string(pub))
}

func openReadOnly() (*gorm.DB, error) {
	// The PG* environment supplies host, user and password; these force the
	// session read only and keep JIT off for the small index lookups.
	dsn := "default_transaction_read_only=on jit=off application_name=ops894-retailproof"
	return gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
}

// readTx runs fn inside BEGIN READ ONLY with SET LOCAL statement_timeout.
func (r *runner) readTx(fn func(tx *gorm.DB) error) error {
	t0 := time.Now()
	defer func() { r.req.DBMillis += time.Since(t0).Milliseconds() }()
	tx := r.db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer tx.Rollback()
	if err := tx.Exec("SET TRANSACTION READ ONLY").Error; err != nil {
		return err
	}
	if err := tx.Exec("SET LOCAL statement_timeout = 60000").Error; err != nil {
		return err
	}
	r.req.DB += 2
	return fn(tx)
}

type walletResult struct {
	Label    string        `json:"label"`
	Shape    string        `json:"shape"`
	Wallets  int           `json:"wallets"`
	Status   string        `json:"status"`
	Reasons  []string      `json:"reasons,omitempty"`
	Period   string        `json:"period"`
	Checks   []checkResult `json:"checks"`
	Millis   int64         `json:"millis"`
	Requests requestLog    `json:"requests"`
	Outcome  Outcome       `json:"outcome"`
	private  map[string]any
}

func (w walletResult) public() walletResult { w.private = nil; return w }

func (w *walletResult) add(c checkResult, millis int64, perWallet string) {
	c.Millis = millis
	if perWallet != "" {
		c.Name = perWallet + ":" + c.Name
	}
	w.Checks = append(w.Checks, c)
	w.Status = worst(w.Status, c.Status)
	for _, rc := range c.Reasons {
		found := false
		for _, x := range w.Reasons {
			if x == rc {
				found = true
			}
		}
		if !found {
			w.Reasons = append(w.Reasons, rc)
		}
	}
	sort.Strings(w.Reasons)
	if c.Detail != nil {
		w.private[c.Name] = c.Detail
	}
}

func (r *runner) run(set walletSet, label string, year int, asOfFlag string, eventCap int) walletResult {
	res := walletResult{Label: label, Shape: set.Shape, Wallets: len(set.Addresses), Status: statusPass, private: map[string]any{}}
	fail := func(name, code string, err error) walletResult {
		c := checkResult{Name: name, Status: statusFail}
		c.reason(code)
		res.add(c, 0, "")
		if err != nil {
			res.private[name+":error"] = err.Error()
		}
		return res
	}
	start := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
	openDay := start.AddDate(0, 0, -1).Format("2006-01-02")
	var builtTo string
	if err := r.readTx(func(tx *gorm.DB) error {
		r.req.DB++
		return tx.Raw(`SELECT to_char(to_day, 'YYYY-MM-DD') FROM tax_balance_builds WHERE chain = 'mainnet' AND from_day <= ?::date`, openDay).Scan(&builtTo).Error
	}); err != nil || builtTo == "" {
		return fail("setup", "BALANCE_BUILD_UNREADABLE", err)
	}
	asOf := asOfFlag
	if asOf == "" {
		asOf = builtTo
		if yearEnd := fmt.Sprintf("%d-12-31", year); asOf > yearEnd {
			asOf = yearEnd
		}
	}
	if asOf > builtTo {
		return fail("setup", "AS_OF_PAST_BUILT_SPAN", nil)
	}
	asOfT, _ := time.Parse("2006-01-02", asOf)
	end := asOfT.AddDate(0, 0, 1)
	res.Period = start.Format("2006-01-02") + ".." + asOf
	if err := r.loadDecimals(); err != nil {
		return fail("setup", "ORACLE_DENOMS_UNREADABLE", err)
	}

	// Size gate: lifetime taxable rows per wallet, and no deferred wallet.
	for _, a := range set.Addresses {
		var n, deferred int64
		if err := r.readTx(func(tx *gorm.DB) error {
			r.req.DB += 2
			if err := tx.Raw(`SELECT (SELECT count(*) FROM (SELECT 1 FROM taxable_events WHERE from_addr = @a LIMIT @lim) f)
			  + (SELECT count(*) FROM (SELECT 1 FROM taxable_events WHERE to_addr = @a AND from_addr <> @a LIMIT @lim) t)`,
				map[string]any{"a": a, "lim": eventCap + 1}).Scan(&n).Error; err != nil {
				return err
			}
			return tx.Raw(`SELECT count(*) FROM tax_balance_deferred WHERE address = ?`, a).Scan(&deferred).Error
		}); err != nil {
			return fail("size_gate", "DB_ERROR", err)
		}
		if n > int64(eventCap) {
			return fail("size_gate", "OVER_EVENT_CAP", nil)
		}
		if deferred > 0 {
			return fail("size_gate", "BALANCE_DEFERRED", nil)
		}
	}
	res.add(checkResult{Name: "size_gate", Status: statusPass, Source: "taxable_events count, tax_balance_deferred",
		Counts: map[string]int{"cap": eventCap}}, 0, "")

	// Heights at the opening and closing day ends.
	openH, err := r.dayEndHeight(start)
	if err != nil {
		return fail("setup", "DAY_END_HEIGHT_UNREADABLE", err)
	}
	closeH, err := r.dayEndHeight(end)
	if err != nil {
		return fail("setup", "DAY_END_HEIGHT_UNREADABLE", err)
	}
	res.private["heights"] = map[string]int64{"open_day_end": openH, "close_day_end": closeH}

	joint := ""
	if len(set.Addresses) > 1 {
		joint = "&own_transfers=auto&wallets=" + url.QueryEscape(strings.Join(set.Addresses, ","))
	}
	if r.excludeLM {
		dec, n, err := r.labelMismatchDecisions(set.Addresses, start, end, joint)
		if err != nil {
			return fail("setup", "ASSET_REVIEW_UNREADABLE", err)
		}
		res.Outcome.FilerExcludedReceipts = n
		if dec != "" {
			joint += "&asset_decisions=" + url.QueryEscape(dec)
		}
	}
	for wi, addr := range set.Addresses {
		tag := ""
		if len(set.Addresses) > 1 {
			tag = fmt.Sprintf("w%d", wi+1)
		}
		r.checkWallet(&res, tag, addr, joint, start, end, asOf, openDay, openH, closeH)
		if res.Status == statusFail && hasSetupFailure(res) {
			break
		}
	}
	return res
}

func hasSetupFailure(res walletResult) bool {
	for _, c := range res.Checks {
		if strings.HasSuffix(c.Name, "fetch") && c.Status == statusFail {
			return true
		}
	}
	return false
}

func (r *runner) checkWallet(res *walletResult, tag, addr, joint string, start, end time.Time, asOf, openDay string, openH, closeH int64) {
	q := "address=" + url.QueryEscape(addr) + "&start=" + start.Format("2006-01-02") + "&end=" + end.Format("2006-01-02") + "&spam_policy=valueless" + joint
	endpoints := []struct{ name, path string }{
		{"events", "/events?format=generic&" + q},
		{"8949", "/8949?" + q},
		{"schedule-d", "/schedule-d?" + q},
		{"income", "/income?" + q},
		{"positions", "/positions?address=" + url.QueryEscape(addr) + "&date=" + asOf + "&spam_policy=valueless" + joint},
	}
	first, second := map[string][]byte{}, map[string][]byte{}
	t0 := time.Now()
	for pass := 0; pass < 2; pass++ {
		for _, ep := range endpoints {
			body, status, err := r.getAPI(ep.path)
			if err != nil || status != http.StatusOK {
				c := checkResult{Name: "fetch", Status: statusFail}
				c.reason(fmt.Sprintf("HTTP_%d_%s", status, strings.ToUpper(strings.ReplaceAll(ep.name, "-", "_"))))
				res.add(c, time.Since(t0).Milliseconds(), tag)
				if err != nil {
					res.private[tag+":fetch:error"] = err.Error()
				} else {
					res.private[tag+":fetch:body"] = string(body[:min(len(body), 2000)])
				}
				return
			}
			if pass == 0 {
				first[ep.name] = body
			} else {
				second[ep.name] = body
			}
		}
	}
	hashes := map[string]string{}
	for k, v := range first {
		s := sha256.Sum256(v)
		hashes[k] = hex.EncodeToString(s[:])
	}
	res.private[tag+":sha256"] = hashes
	fc := checkResult{Name: "fetch", Status: statusPass, Source: "tax API, in-cluster", Counts: map[string]int{"requests": 2 * len(endpoints)}}
	res.add(fc, time.Since(t0).Milliseconds(), tag)
	d := determinism(normalizeAll(first), normalizeAll(second))
	d.Source = "second identical request"
	res.add(d, 0, tag)

	rows, err := parseGenericCSV(first["events"])
	if err != nil {
		c := checkResult{Name: "parse", Status: statusFail}
		c.reason("EVENTS_UNPARSABLE")
		res.private[tag+":parse"] = err.Error()
		res.add(c, 0, tag)
		return
	}
	outside := 0
	excludedDenoms := map[string]bool{}
	for _, row := range rows {
		if row.Time.Before(start) || !row.Time.Before(end) {
			outside++
		}
		if row.excluded() {
			excludedDenoms[row.Denom] = true
		}
	}
	if outside > 0 {
		c := checkResult{Name: "period", Status: statusFail, Counts: map[string]int{"rows_outside": outside}}
		c.reason("ROW_OUTSIDE_PERIOD")
		res.add(c, 0, tag)
	}

	// (a) unit conservation and the closing state against our node.
	t1 := time.Now()
	open, errO := r.balanceDay(addr, openDay)
	closeDay, errC := r.balanceDay(addr, asOf)
	if errO != nil || errC != nil {
		c := checkResult{Name: "unit_conservation", Status: statusFail}
		c.reason("BALANCE_DAY_UNREADABLE")
		res.private[tag+":balance_day"] = fmt.Sprint(errO, errC)
		res.add(c, time.Since(t1).Milliseconds(), tag)
	} else {
		c := conservation(open, closeDay, rows, r.native, r.decimal)
		c.Source = "tax_balance_days (walk-back from chain state over raw chain events), not the lot engine"
		res.add(c, time.Since(t1).Milliseconds(), tag)
		t2 := time.Now()
		nodeState, err := r.nodeHoldings(addr, closeH)
		if err != nil {
			nc := checkResult{Name: "close_vs_node", Status: statusIncomplete, Source: "our Cosmos Hub node at the closing day-end height"}
			nc.reason("NODE_STATE_UNAVAILABLE")
			res.private[tag+":node"] = err.Error()
			res.add(nc, time.Since(t2).Milliseconds(), tag)
		} else {
			nc := nodeVsStored(closeDay, nodeState)
			nc.Source = "our Cosmos Hub node at the closing day-end height"
			res.add(nc, time.Since(t2).Milliseconds(), tag)
		}
		var pos struct {
			Address   string         `json:"address"`
			AsOf      string         `json:"as_of"`
			Positions []positionLine `json:"positions"`
		}
		if err := json.Unmarshal(first["positions"], &pos); err != nil {
			pc := checkResult{Name: "lots_vs_chain", Status: statusFail}
			pc.reason("POSITIONS_UNPARSABLE")
			res.add(pc, 0, tag)
		} else {
			pc := positionsVsChain(pos.Positions, closeDay, r.native, excludedDenoms, r.decimal)
			pc.Source = "tax_balance_days closing holdings"
			if sl := r.slashAttribution(&pc, closeDay, rows, closeH); sl != nil {
				res.private["slashes"+tag] = sl
			}
			if !strings.EqualFold(pos.Address, addr) {
				pc.Status = statusFail
				pc.reason("POSITIONS_FOR_OTHER_WALLET")
			}
			if pos.AsOf != asOf {
				pc.Status = statusFail
				pc.reason("POSITIONS_AS_OF_DIFFERS")
			}
			res.add(pc, 0, tag)
		}
	}

	ts := time.Now()
	sr := slashRowsVsChain(rows, r.native, r.blockTime, r.slashedAt)
	sr.Source = "an archive node's slashes of the row's validator before and after the row's block"
	res.add(sr, time.Since(ts).Milliseconds(), tag)

	// (b) every reward once, and at its day's price.
	t3 := time.Now()
	raw, err := r.chainRewards(addr, openH, closeH)
	if err != nil {
		c := checkResult{Name: "rewards_once", Status: statusFail}
		c.reason("CHAIN_EVENTS_UNREADABLE")
		res.private[tag+":rewards"] = err.Error()
		res.add(c, time.Since(t3).Milliseconds(), tag)
	} else {
		c := rewardsOnce(raw, rows, addr, r.decimal)
		c.Source = "raw withdraw_rewards and withdraw_tokenize_share_reward events (delegator attribute, tx code 0)"
		res.add(c, time.Since(t3).Milliseconds(), tag)
	}
	t4 := time.Now()
	pd := rewardPriceDay(rows, r.price, r.peg)
	pd.Source = "oracle /price for the row's UTC day (same price store the API reads: checks the day, not the price)"
	res.add(pd, time.Since(t4).Milliseconds(), tag)

	// (c) Form 8949, Schedule D and income.
	lines, err8 := parse8949(first["8949"])
	var sd scheduleD
	errD := json.Unmarshal(first["schedule-d"], &sd)
	if err8 != nil || errD != nil {
		c := checkResult{Name: "form_8949_schedule_d", Status: statusFail}
		c.reason("FORM_UNPARSABLE")
		res.private[tag+":forms"] = fmt.Sprint(err8, errD)
		res.add(c, 0, tag)
	} else {
		c := formTies(lines, sd, rows, addr)
		c.Source = "sum of the 8949 lines as printed; disposal rows of the exported events"
		res.add(c, 0, tag)
		res.add(transfersOutAsSales(lines, rows), 0, tag)
		if r.hifo {
			th := time.Now()
			hq := "/8949?" + q + "&lot_method=hifo&lot_method_since=" + start.Format("2006-01-02")
			b1, s1, e1 := r.getAPI(hq)
			b2, s2, e2 := r.getAPI(hq)
			h1, p1 := parse8949(b1)
			h2, p2 := parse8949(b2)
			if e1 != nil || e2 != nil || s1 != http.StatusOK || s2 != http.StatusOK || p1 != nil || p2 != nil {
				hc := checkResult{Name: "hifo_vs_fifo", Status: statusFail}
				hc.reason(fmt.Sprintf("HIFO_FETCH_%d_%d", s1, s2))
				res.add(hc, time.Since(th).Milliseconds(), tag)
			} else {
				res.add(hifoCheck(lines, h1, h2, b1, b2, oracleUnitPrice(rows, r.price)), time.Since(th).Milliseconds(), tag)
			}
		}
		iso := checkResult{Name: "lots_isolated", Status: statusPass, Source: "8949 Address column and acquired dates"}
		for _, l := range lines {
			if !strings.EqualFold(l.Address, addr) {
				iso.Status = statusFail
				iso.reason("LINE_FOR_OTHER_WALLET")
			}
			if !l.BasisUnknown && strings.TrimSpace(l.Acquired) == "" {
				iso.Status = statusFail
				iso.reason("KNOWN_BASIS_WITHOUT_DATE")
			}
		}
		iso.count("lines", len(lines))
		if joint != "" {
			own := 0
			for _, row := range rows {
				if row.Category == "transfer" && strings.Contains(joint, url.QueryEscape(row.From)) && strings.Contains(joint, url.QueryEscape(row.To)) {
					own++
				}
			}
			iso.count("own_transfer_rows", own)
		}
		res.add(iso, 0, tag)
	}
	inc, err := parseIncomeCSV(first["income"])
	if err != nil {
		c := checkResult{Name: "income_total", Status: statusFail}
		c.reason("INCOME_UNPARSABLE")
		res.add(c, 0, tag)
	} else {
		c := incomeTies(inc, rows)
		c.Source = "income rows as printed; reward, commission and income rows of the exported events"
		res.add(c, 0, tag)
	}

	// (d) price coverage.
	pc := priceCoverage(rows)
	pc.Source = "row price flags and named sources"
	res.add(pc, 0, tag)
}

// labelMismatchDecisions reads /asset-review for each address and returns
// the asset_decisions JSON that excludes every pending label-mismatch group
// that is not suspected spam, with the number of receipts it covers.
func (r *runner) labelMismatchDecisions(addrs []string, start, end time.Time, joint string) (string, int, error) {
	dec := map[string]map[string]string{}
	n := 0
	for _, a := range addrs {
		body, code, err := r.getAPI("/asset-review?address=" + url.QueryEscape(a) + "&start=" + start.Format("2006-01-02") + "&end=" + end.Format("2006-01-02") + "&spam_policy=valueless" + joint)
		// The review answers 409 with its full body while receipts are pending.
		if err != nil || (code != 200 && code != 409) {
			return "", 0, fmt.Errorf("asset-review status %d", code)
		}
		var ar struct {
			Groups []struct {
				DecisionKey   string   `json:"decision_key"`
				ReasonCodes   []string `json:"reason_codes"`
				Pending       int      `json:"pending"`
				SuspectedSpam bool     `json:"suspected_spam"`
			} `json:"groups"`
		}
		if err := json.Unmarshal(body, &ar); err != nil {
			return "", 0, err
		}
		for _, g := range ar.Groups {
			if g.Pending == 0 || g.SuspectedSpam || len(g.ReasonCodes) != 1 || g.ReasonCodes[0] != "label_mismatch" {
				continue
			}
			if _, ok := dec[g.DecisionKey]; !ok {
				dec[g.DecisionKey] = map[string]string{"mode": "exclude"}
			}
			n += g.Pending
		}
	}
	if len(dec) == 0 {
		return "", 0, nil
	}
	b, err := json.Marshal(dec)
	return string(b), n, err
}

func (r *runner) getAPI(path string) ([]byte, int, error) {
	t0 := time.Now()
	defer func() { r.req.APIMillis += time.Since(t0).Milliseconds() }()
	r.req.API++
	resp, err := r.client.Get(r.api + path)
	if err != nil {
		return nil, 0, errors.New("request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	r.req.APIBytes += int64(len(body))
	return body, resp.StatusCode, err
}

func (r *runner) getJSON(base string, path string, height int64, out any) error {
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	if height > 0 {
		req.Header.Set("x-cosmos-block-height", itoa(height))
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return errors.New("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

func (r *runner) loadDecimals() error {
	r.req.Oracle++
	var body struct {
		Denoms map[string]struct {
			Decimals int `json:"decimals"`
		} `json:"denoms"`
	}
	if err := r.getJSON(r.oracle, "/denoms?chain=mainnet", 0, &body); err != nil {
		return err
	}
	if len(body.Denoms) == 0 {
		return errors.New("oracle listed no denoms")
	}
	r.decimals = map[string]int{}
	for d, v := range body.Denoms {
		r.decimals[d] = v.Decimals
	}
	return nil
}

// decimal is the exponent of a raw denom's display unit: the oracle's
// listing first, then our node's bank metadata (the API's own fallback). LSM
// share denoms the API shows in base units use 0.
func (r *runner) decimal(denom string) (int, bool) {
	if d, ok := r.decimals[denom]; ok {
		return d, d >= 0
	}
	if strings.Contains(denom, "valoper") {
		return 0, true
	}
	r.req.Node++
	var body struct {
		Metadata struct {
			Base       string `json:"base"`
			Display    string `json:"display"`
			DenomUnits []struct {
				Denom    string `json:"denom"`
				Exponent int    `json:"exponent"`
			} `json:"denom_units"`
		} `json:"metadata"`
	}
	d := -1
	if err := r.getJSON(r.node, "/cosmos/bank/v1beta1/denoms_metadata/"+denom, 0, &body); err == nil {
		for _, u := range body.Metadata.DenomUnits {
			if u.Denom == body.Metadata.Display && body.Metadata.Display != "" {
				d = u.Exponent
			}
		}
	}
	r.decimals[denom] = d
	return d, d >= 0
}

func (r *runner) price(denom, day string) (oracleAnswer, error) {
	key := denom + "@" + day
	if a, ok := r.oracleCache[key]; ok {
		return a, nil
	}
	if len(r.oracleCache) >= r.maxOracle {
		return oracleAnswer{}, errors.New("oracle lookup cap reached")
	}
	r.req.Oracle++
	var body struct {
		USD    float64 `json:"usd"`
		Found  bool    `json:"found"`
		Date   string  `json:"date"`
		Source string  `json:"source"`
	}
	if err := r.getJSON(r.oracle, "/price?"+url.Values{"chain": {"mainnet"}, "denom": {denom}, "date": {day}}.Encode(), 0, &body); err != nil {
		return oracleAnswer{}, err
	}
	a := oracleAnswer{USD: body.USD, Date: body.Date, Found: body.Found}
	r.oracleCache[key] = a
	return a, nil
}

// dayEndHeight is the last indexed block before t (a UTC midnight), found by
// binary search over the height index.
func (r *runner) dayEndHeight(t time.Time) (int64, error) {
	var h int64
	err := r.readTx(func(tx *gorm.DB) error {
		var lo, hi int64
		r.req.DB++
		if err := tx.Raw(`SELECT max(height) FROM blocks WHERE chain_id = 1`).Scan(&hi).Error; err != nil {
			return err
		}
		lo = 5200791
		at := func(height int64) (time.Time, bool, error) {
			var ts []time.Time
			r.req.DB++
			err := tx.Raw(`SELECT time_stamp FROM blocks WHERE height >= ? AND chain_id = 1 ORDER BY height LIMIT 1`, height).Scan(&ts).Error
			if err != nil || len(ts) == 0 {
				return time.Time{}, false, err
			}
			return ts[0], true, nil
		}
		// Invariant: block lo is before t, block hi is at or after t.
		for hi-lo > 1 {
			mid := (lo + hi) / 2
			ts, ok, err := at(mid)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("no indexed block at or after %d", mid)
			}
			if ts.Before(t) {
				lo = mid
			} else {
				hi = mid
			}
		}
		// lo may be a height the index skips; take the indexed block at or below it.
		r.req.DB++
		return tx.Raw(`SELECT height FROM blocks WHERE chain_id = 1 AND height <= ? ORDER BY height DESC LIMIT 1`, lo).Scan(&h).Error
	})
	return h, err
}

// balanceDay reads the stored holdings in force at the end of day: the
// latest row at or before it.
func (r *runner) balanceDay(addr, day string) (holdings, error) {
	var h holdings
	type row struct {
		Day      string
		Height   int64
		Status   string
		Reason   string
		Holdings []byte
	}
	var rows []row
	err := r.readTx(func(tx *gorm.DB) error {
		r.req.DB++
		return tx.Raw(`SELECT to_char(day, 'YYYY-MM-DD') AS day, height, coalesce(status, '') AS status, coalesce(reason, '') AS reason, holdings::text AS holdings
		  FROM tax_balance_days WHERE chain = 'mainnet' AND address = ? AND day <= ?::date ORDER BY day DESC LIMIT 1`, addr, day).Scan(&rows).Error
	})
	if err != nil {
		return h, err
	}
	if len(rows) == 0 {
		// No stored row at or before the day: the wallet held nothing yet.
		return holdings{Day: day, Liquid: map[string]*big.Int{}, Delegations: map[string]*big.Int{}, Unbonding: map[string]*big.Int{}}, nil
	}
	h, err = parseHoldings(rows[0].Holdings)
	if err != nil {
		return h, err
	}
	h.Day, h.Height, h.Status, h.Reason = rows[0].Day, rows[0].Height, rows[0].Status, rows[0].Reason
	return h, nil
}

// nodeHoldings reads bank balances, delegations and unbonding from our node
// at a height inside its retained state.
func (r *runner) nodeHoldings(addr string, height int64) (holdings, error) {
	h := holdings{Liquid: map[string]*big.Int{}, Delegations: map[string]*big.Int{}, Unbonding: map[string]*big.Int{}}
	type page struct {
		NextKey string `json:"next_key"`
	}
	put := func(m map[string]*big.Int, k, v string) error {
		b, ok := new(big.Int).SetString(v, 10)
		if !ok {
			return fmt.Errorf("amount not an integer")
		}
		if m[k] == nil {
			m[k] = new(big.Int)
		}
		m[k].Add(m[k], b)
		return nil
	}
	next := ""
	for {
		var body struct {
			Balances []struct{ Denom, Amount string } `json:"balances"`
			Page     page                             `json:"pagination"`
		}
		r.req.Node++
		p := "/cosmos/bank/v1beta1/balances/" + addr + "?pagination.limit=500"
		if next != "" {
			p += "&pagination.key=" + url.QueryEscape(next)
		}
		if err := r.getJSON(r.node, p, height, &body); err != nil {
			return h, fmt.Errorf("bank: %w", err)
		}
		for _, b := range body.Balances {
			if err := put(h.Liquid, b.Denom, b.Amount); err != nil {
				return h, err
			}
		}
		if next = body.Page.NextKey; next == "" {
			break
		}
	}
	next = ""
	for {
		var body struct {
			Responses []struct {
				Delegation struct {
					Validator string `json:"validator_address"`
				} `json:"delegation"`
				Balance struct{ Denom, Amount string } `json:"balance"`
			} `json:"delegation_responses"`
			Page page `json:"pagination"`
		}
		r.req.Node++
		p := "/cosmos/staking/v1beta1/delegations/" + addr + "?pagination.limit=500"
		if next != "" {
			p += "&pagination.key=" + url.QueryEscape(next)
		}
		if err := r.getJSON(r.node, p, height, &body); err != nil {
			return h, fmt.Errorf("delegations: %w", err)
		}
		for _, d := range body.Responses {
			if err := put(h.Delegations, d.Delegation.Validator, d.Balance.Amount); err != nil {
				return h, err
			}
		}
		if next = body.Page.NextKey; next == "" {
			break
		}
	}
	next = ""
	for {
		var body struct {
			Responses []struct {
				Validator string `json:"validator_address"`
				Entries   []struct {
					Balance string `json:"balance"`
				} `json:"entries"`
			} `json:"unbonding_responses"`
			Page page `json:"pagination"`
		}
		r.req.Node++
		p := "/cosmos/staking/v1beta1/delegators/" + addr + "/unbonding_delegations?pagination.limit=500"
		if next != "" {
			p += "&pagination.key=" + url.QueryEscape(next)
		}
		if err := r.getJSON(r.node, p, height, &body); err != nil {
			return h, fmt.Errorf("unbonding: %w", err)
		}
		for _, u := range body.Responses {
			for _, e := range u.Entries {
				if err := put(h.Unbonding, u.Validator, e.Balance); err != nil {
					return h, err
				}
			}
		}
		if next = body.Page.NextKey; next == "" {
			break
		}
	}
	// A zero delegation is no holding.
	for k, v := range h.Delegations {
		if v.Sign() == 0 {
			delete(h.Delegations, k)
		}
	}
	return h, nil
}

// chainRewards reads the wallet's reward withdrawals as delegator from raw
// chain events (message and block events) in (lo, hi].
func (r *runner) chainRewards(addr string, lo, hi int64) ([]rawReward, error) {
	type attr struct {
		EventID int64
		Hash    string
		Height  int64
		Ts      time.Time
		Type    string
		Key     string
		Value   string
	}
	var msgRows, blockRows []attr
	err := r.readTx(func(tx *gorm.DB) error {
		r.req.DB += 2
		if err := tx.Raw(`
SELECT me.id AS event_id, x.hash, b.height, b.time_stamp AS ts, t.type, k.key, a.value
FROM message_events me
JOIN message_event_types t ON t.id = me.message_event_type_id
JOIN messages m ON m.id = me.message_id
JOIN txes x ON x.id = m.tx_id
JOIN blocks b ON b.id = x.block_id
JOIN message_event_attributes a ON a.message_event_id = me.id
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id
WHERE me.id IN (SELECT a0.message_event_id FROM message_event_attributes a0
                WHERE left(a0.value, 100) = left(@addr, 100) AND a0.value = @addr)
AND t.type IN ('withdraw_rewards', 'withdraw_tokenize_share_reward')
AND x.code = 0 AND b.chain_id = 1 AND b.height > @lo AND b.height <= @hi
ORDER BY b.height, me.id, a.index`, map[string]any{"addr": addr, "lo": lo, "hi": hi}).Scan(&msgRows).Error; err != nil {
			return fmt.Errorf("message events: %w", err)
		}
		return tx.Raw(`
SELECT be.id AS event_id, '' AS hash, b.height, b.time_stamp AS ts, t.type, k.key, a.value
FROM block_events be
JOIN block_event_types t ON t.id = be.block_event_type_id
JOIN blocks b ON b.id = be.block_id
JOIN block_event_attributes a ON a.block_event_id = be.id
JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id
WHERE be.id IN (SELECT a0.block_event_id FROM block_event_attributes a0
                WHERE left(a0.value, 100) = left(@addr, 100) AND a0.value = @addr)
AND t.type IN ('withdraw_rewards', 'withdraw_tokenize_share_reward')
AND b.chain_id = 1 AND b.height > @lo AND b.height <= @hi
ORDER BY b.height, be.id, a.index`, map[string]any{"addr": addr, "lo": lo, "hi": hi}).Scan(&blockRows).Error
	})
	if err != nil {
		return nil, err
	}
	var out []rawReward
	for _, src := range [][]attr{msgRows, blockRows} {
		type ev struct {
			first attr
			attrs map[string]string
		}
		var order []int64
		evs := map[int64]*ev{}
		for _, a := range src {
			e := evs[a.EventID]
			if e == nil {
				e = &ev{first: a, attrs: map[string]string{}}
				evs[a.EventID] = e
				order = append(order, a.EventID)
			}
			e.attrs[a.Key] = a.Value
		}
		for _, id := range order {
			e := evs[id]
			who := e.attrs["delegator"]
			if e.first.Type == "withdraw_tokenize_share_reward" {
				who = e.attrs["owner"]
				if who == "" {
					who = e.attrs["delegator"]
				}
			}
			if who != addr {
				continue
			}
			coins, err := parseCoins(e.attrs["amount"])
			if err != nil {
				return nil, err
			}
			for d, amt := range coins {
				out = append(out, rawReward{TxHash: e.first.Hash, Height: e.first.Height, Time: e.first.Ts, Validator: e.attrs["validator"],
					Denom: d, Amount: amt, Type: e.first.Type})
			}
			if len(coins) == 0 {
				out = append(out, rawReward{TxHash: e.first.Hash, Height: e.first.Height, Time: e.first.Ts, Validator: e.attrs["validator"],
					Amount: new(big.Int), Type: e.first.Type})
			}
		}
	}
	return out, nil
}

func writeResults(dir, label string, res walletResult) {
	pub, _ := json.MarshalIndent(res.public(), "", "  ")
	priv, _ := json.MarshalIndent(map[string]any{"result": res.public(), "detail": res.private}, "", "  ")
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for name, body := range map[string][]byte{
		filepath.Join(dir, label+"-"+stamp+".result.json"):         pub,
		filepath.Join(dir, label+"-"+stamp+".private-detail.json"): priv,
	} {
		if err := os.WriteFile(name, append(body, '\n'), 0o600); err != nil {
			log.Printf("write %s: %v", filepath.Base(name), err)
		}
	}
}
