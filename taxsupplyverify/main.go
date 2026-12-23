// taxsupplyverify runs the taxsupply check for one day and denomination
// against the production database (read only) and a node holding state at
// that day's closing block.
//
// The holder inventory comes from the node's bank DenomOwners listing at the
// closing block, not from the stored rows. Each holder's stored row in force
// is read with the API's own per-address probe, in batches, so every
// statement is a bounded primary-key lookup. Stored accounts the node does
// not list cannot be enumerated that way: the result says
// stored_universe_unproven until a per-day rollup exists.
//
// Output is counts, statuses, heights and hashes only. Addresses and
// amounts are never printed. The database connection comes from the libpq
// environment (PGHOST, PGDATABASE, PGUSER, PGPASSWORD).
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi"
	"github.com/DefiantLabs/cosmos-indexer/taxsupply"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/jackc/pgx/v5"
)

type config struct {
	chain, day, denom  string
	rest, rpc, xcheck  string
	pages              int
	pageLimit          int
	quietFrom, quietTo int
	timeout            time.Duration
}

func main() {
	var c config
	flag.StringVar(&c.chain, "chain", "mainnet", "stored chain key")
	flag.StringVar(&c.day, "day", "", "UTC day, YYYY-MM-DD")
	flag.StringVar(&c.denom, "denom", "uatom", "bank denomination")
	flag.StringVar(&c.rest, "rest", "", "node REST base URL holding state at the closing block")
	flag.StringVar(&c.rpc, "rpc", "", "node RPC base URL for block identity")
	flag.StringVar(&c.xcheck, "xcheck-rpc", "", "optional second RPC whose block hash must agree")
	flag.IntVar(&c.pages, "owner-pages", 1, "holder pages to read, 0 for all")
	flag.IntVar(&c.pageLimit, "page-limit", 1000, "holders per page")
	flag.IntVar(&c.quietFrom, "quiet-from", 20, "pause from this minute of each hour")
	flag.IntVar(&c.quietTo, "quiet-to", 40, "until this minute")
	flag.DurationVar(&c.timeout, "http-timeout", 60*time.Second, "per request timeout")
	flag.Parse()
	sdk.GetConfig().SetBech32PrefixForAccount("cosmos", "cosmospub")
	if err := run(context.Background(), c, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "taxsupplyverify:", err)
		os.Exit(1)
	}
}

// report is what is printed: the check's result without the per-holder
// difference amount, plus how the evidence was gathered.
type report struct {
	taxsupply.Result
	Difference    string `json:"-"`
	DiffersByZero bool
	OwnerPages    int
	TipPayees     int
	NodeRequests  int
	DBStatements  int
	IndexTimesOK  bool
	XCheckHashOK  *bool
	Elapsed       string
}

type db struct {
	conn  *pgx.Conn
	count int
	n     *node
}

// query runs one statement in its own read-only transaction with a 60
// second statement timeout.
func (d *db) query(ctx context.Context, scan func(pgx.Rows) error, sql string, args ...any) error {
	d.n.quiet()
	d.count++
	tx, err := d.conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 60000"); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

type node struct {
	client *http.Client
	count  int
	cfg    config
}

// quiet waits out the hourly balance top-up window.
func (n *node) quiet() {
	for {
		m := time.Now().UTC().Minute()
		if m < n.cfg.quietFrom || m >= n.cfg.quietTo {
			return
		}
		time.Sleep(30 * time.Second)
	}
}

// get fetches base+path as JSON at height (0 for none) and checks the node
// answered at that height.
func (n *node) get(ctx context.Context, base, path string, height int64, out any) error {
	n.quiet()
	n.count++
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	if height > 0 {
		req.Header.Set("x-cosmos-block-height", strconv.FormatInt(height, 10))
	}
	for attempt := 0; ; attempt++ {
		resp, err := n.client.Do(req)
		if err == nil {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
			resp.Body.Close()
			switch {
			case rerr != nil:
				err = rerr
			case resp.StatusCode != http.StatusOK:
				err = fmt.Errorf("status %d", resp.StatusCode)
			case height > 0 && resp.Header.Get("x-cosmos-block-height") != strconv.FormatInt(height, 10):
				return errors.New("node answered at another height")
			default:
				return json.Unmarshal(body, out)
			}
		}
		if attempt == 3 {
			return fmt.Errorf("request failed: %w", err)
		}
		time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
	}
}

type rpcBlock struct {
	Result struct {
		BlockID struct {
			Hash string `json:"hash"`
		} `json:"block_id"`
		Block struct {
			Header struct {
				ChainID     string    `json:"chain_id"`
				Height      string    `json:"height"`
				Time        time.Time `json:"time"`
				LastBlockID struct {
					Hash string `json:"hash"`
				} `json:"last_block_id"`
			} `json:"header"`
		} `json:"block"`
	} `json:"result"`
}

func (n *node) block(ctx context.Context, base string, h int64) (rpcBlock, error) {
	var b rpcBlock
	if err := n.get(ctx, base, "/block?height="+strconv.FormatInt(h, 10), 0, &b); err != nil {
		return b, err
	}
	if b.Result.Block.Header.Height != strconv.FormatInt(h, 10) {
		return b, errors.New("block answered at another height")
	}
	return b, nil
}

type coin struct {
	Denom  string `json:"denom"`
	Amount string `json:"amount"`
}

func run(ctx context.Context, c config, w io.Writer) error {
	start := time.Now()
	target, err := time.Parse("2006-01-02", c.day)
	if err != nil || c.rest == "" || c.rpc == "" {
		return errors.New("need -day, -rest and -rpc")
	}
	conn, err := pgx.Connect(ctx, "")
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(ctx)
	n := &node{client: &http.Client{Timeout: c.timeout}, cfg: c}
	d := &db{conn: conn, n: n}
	chainID := taxapi.StoredChainID(c.chain)

	var build taxsupply.Build
	var from, to *time.Time
	var bFrom, aTo *time.Time
	if err := d.query(ctx, func(r pgx.Rows) error { return r.Scan(&from, &to, &bFrom, &aTo) },
		`SELECT from_day, to_day, building_from, appending_to FROM tax_balance_builds WHERE chain = $1`, c.chain); err != nil {
		return fmt.Errorf("build row: %w", err)
	}
	f := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format("2006-01-02")
	}
	build = taxsupply.Build{FromDay: f(from), ToDay: f(to), BuildingFrom: f(bFrom), AppendingTo: f(aTo)}

	// The closing block, found as the API's dayEndBlock finds it.
	var ids []int64
	if err := d.query(ctx, func(r pgx.Rows) error { var id int64; ids = append(ids, id); return r.Scan(&ids[len(ids)-1]) },
		`SELECT id FROM chains WHERE chain_id = $1`, chainID); err != nil || len(ids) != 1 {
		return fmt.Errorf("chain row: %v", err)
	}
	type ht struct {
		h  int64
		t  time.Time
		ok bool
	}
	first := func(from int64) (ht, error) {
		var o ht
		err := d.query(ctx, func(r pgx.Rows) error { o.ok = true; return r.Scan(&o.h, &o.t) },
			`SELECT height, time_stamp FROM blocks WHERE chain_id = $1 AND height >= $2 ORDER BY height LIMIT 1`, ids[0], from)
		return o, err
	}
	at := func(h int64) (ht, error) {
		var o ht
		err := d.query(ctx, func(r pgx.Rows) error { o.ok = true; return r.Scan(&o.h, &o.t) },
			`SELECT height, time_stamp FROM blocks WHERE chain_id = $1 AND height = $2 AND time_stamp IS NOT NULL LIMIT 1`, ids[0], h)
		return o, err
	}
	cutoff := target.AddDate(0, 0, 1)
	var tip ht
	if err := d.query(ctx, func(r pgx.Rows) error { tip.ok = true; return r.Scan(&tip.h, &tip.t) },
		`SELECT height, time_stamp FROM blocks WHERE chain_id = $1 ORDER BY height DESC LIMIT 1`, ids[0]); err != nil || !tip.ok || tip.t.Before(cutoff) {
		return fmt.Errorf("index tip before day end: %v", err)
	}
	lo, err := first(0)
	if err != nil || !lo.t.Before(cutoff) {
		return fmt.Errorf("day before first indexed block: %v", err)
	}
	l, r := lo.h, tip.h
	for l < r {
		mid := l + (r-l)/2
		b, err := first(mid)
		if err != nil {
			return err
		}
		if b.ok && !b.t.Before(cutoff) {
			r = mid
		} else {
			l = mid + 1
		}
	}
	next, err := first(l)
	if err != nil || !next.ok {
		return fmt.Errorf("day boundary: %v", err)
	}
	closing, err := at(next.h - 1)
	if err != nil || !closing.ok || !closing.t.Before(cutoff) {
		return fmt.Errorf("closing block not indexed: %v", err)
	}

	// Block identity from the node: chain id, hash, and that the next block
	// links back to it. Its times must equal the index's.
	nb, err := n.block(ctx, c.rpc, closing.h)
	if err != nil {
		return fmt.Errorf("node block: %w", err)
	}
	nn, err := n.block(ctx, c.rpc, next.h)
	if err != nil {
		return fmt.Errorf("node next block: %w", err)
	}
	hash := nb.Result.BlockID.Hash
	rep := report{}
	// The index keeps block times to the microsecond.
	rep.IndexTimesOK = nb.Result.Block.Header.Time.Truncate(time.Microsecond).Equal(closing.t) &&
		nn.Result.Block.Header.Time.Truncate(time.Microsecond).Equal(next.t) &&
		strings.EqualFold(nn.Result.Block.Header.LastBlockID.Hash, hash) && nb.Result.Block.Header.ChainID == chainID
	if c.xcheck != "" {
		xb, err := n.block(ctx, c.xcheck, closing.h)
		if err != nil {
			return fmt.Errorf("cross-check block: %w", err)
		}
		ok := strings.EqualFold(xb.Result.BlockID.Hash, hash) && xb.Result.Block.Header.ChainID == chainID
		rep.XCheckHashOK = &ok
	}
	src := func(label string) taxsupply.Source {
		return taxsupply.Source{ChainID: nb.Result.Block.Header.ChainID, Height: closing.h, BlockHash: hash, Label: label}
	}
	in := taxsupply.Input{
		Chain: c.chain, ChainID: chainID, Day: c.day, Denom: c.denom, Build: build,
		Close: taxsupply.Block{Height: closing.h, Hash: hash, Time: closing.t.UTC().Format(time.RFC3339Nano), NextTime: next.t.UTC().Format(time.RFC3339Nano)},
	}

	var sup struct {
		Amount coin `json:"amount"`
	}
	if err := n.get(ctx, c.rest, "/cosmos/bank/v1beta1/supply/by_denom?denom="+url.QueryEscape(c.denom), closing.h, &sup); err != nil || sup.Amount.Denom != c.denom {
		return fmt.Errorf("supply: %v", err)
	}
	in.Supply = taxsupply.Supply{Amount: sup.Amount.Amount, Source: src("node bank supply")}

	for _, name := range taxapi.FilteredModules(c.chain) {
		addr := taxapi.FilteredModuleAddress(c.chain, name)
		bank := map[string]string{}
		key := ""
		for {
			var page struct {
				Balances   []coin `json:"balances"`
				Pagination struct {
					NextKey string `json:"next_key"`
				} `json:"pagination"`
			}
			p := "/cosmos/bank/v1beta1/balances/" + addr + "?pagination.limit=1000"
			if key != "" {
				p += "&pagination.key=" + url.QueryEscape(key)
			}
			if err := n.get(ctx, c.rest, p, closing.h, &page); err != nil {
				return fmt.Errorf("module %s balances: %w", name, err)
			}
			for _, b := range page.Balances {
				bank[b.Denom] = b.Amount
			}
			if key = page.Pagination.NextKey; key == "" {
				break
			}
		}
		in.Modules = append(in.Modules, taxsupply.ModuleBalance{Name: name, Address: addr, Bank: bank, Source: src("node bank balances")})
	}

	owners := &taxsupply.Owners{Source: src("node bank denom owners")}
	key := ""
	for {
		var page struct {
			Owners []struct {
				Address string `json:"address"`
				Balance coin   `json:"balance"`
			} `json:"denom_owners"`
			Pagination struct {
				NextKey string `json:"next_key"`
			} `json:"pagination"`
		}
		p := "/cosmos/bank/v1beta1/denom_owners/" + url.PathEscape(c.denom) + "?pagination.limit=" + strconv.Itoa(c.pageLimit)
		if key != "" {
			p += "&pagination.key=" + url.QueryEscape(key)
		}
		if err := n.get(ctx, c.rest, p, closing.h, &page); err != nil {
			return fmt.Errorf("owners page %d: %w", rep.OwnerPages+1, err)
		}
		rep.OwnerPages++
		for _, o := range page.Owners {
			if o.Balance.Denom != c.denom {
				return errors.New("owner listing returned another denomination")
			}
			owners.Holders = append(owners.Holders, taxsupply.Holder{Address: o.Address, Amount: o.Balance.Amount})
		}
		key = page.Pagination.NextKey
		if key == "" {
			owners.Complete = true
			break
		}
		if c.pages > 0 && rep.OwnerPages >= c.pages {
			break
		}
	}
	in.Owners = owners

	// Consensus-key account addresses of every validator in state.
	key = ""
	for {
		var page struct {
			Validators []struct {
				ConsensusPubkey struct {
					Type string `json:"@type"`
					Key  []byte `json:"key"`
				} `json:"consensus_pubkey"`
			} `json:"validators"`
			Pagination struct {
				NextKey string `json:"next_key"`
			} `json:"pagination"`
		}
		p := "/cosmos/staking/v1beta1/validators?pagination.limit=500"
		if key != "" {
			p += "&pagination.key=" + url.QueryEscape(key)
		}
		if err := n.get(ctx, c.rest, p, closing.h, &page); err != nil {
			return fmt.Errorf("validators: %w", err)
		}
		for _, v := range page.Validators {
			if v.ConsensusPubkey.Type != "/cosmos.crypto.ed25519.PubKey" || len(v.ConsensusPubkey.Key) != 32 {
				continue
			}
			sum := sha256.Sum256(v.ConsensusPubkey.Key)
			a, err := bech32.ConvertAndEncode("cosmos", sum[:20])
			if err != nil {
				return err
			}
			in.TipPayees = append(in.TipPayees, a)
		}
		if key = page.Pagination.NextKey; key == "" {
			break
		}
	}

	// The consensus accounts whose stored days the API refuses, by its rule.
	var cons []string
	if err := d.query(ctx, func(r pgx.Rows) error { var c string; cons = append(cons, c); return r.Scan(&cons[len(cons)-1]) },
		`SELECT cons_address FROM tax_validator_consensus`); err != nil {
		return fmt.Errorf("recorded validators: %w", err)
	}
	consensus, err := taxapi.ConsensusAccounts(cons)
	if err != nil {
		return err
	}
	for a := range consensus {
		in.ConsensusAccounts = append(in.ConsensusAccounts, a)
	}
	sort.Strings(in.ConsensusAccounts)

	// Each holder's stored row in force, by the API's own probe.
	asked := map[string]bool{}
	var addrs []string
	for _, h := range owners.Holders {
		if !asked[h.Address] && !strings.Contains(h.Address, ",") {
			asked[h.Address] = true
			addrs = append(addrs, h.Address)
		}
	}
	accounts := map[string]*taxsupply.Account{}
	for i := 0; i < len(addrs); i += 1000 {
		j := min(i+1000, len(addrs))
		for _, a := range addrs[i:j] {
			accounts[a] = &taxsupply.Account{Address: a}
		}
		err := d.query(ctx, func(r pgx.Rows) error {
			var addr, status, reason, holdings string
			var day time.Time
			var height, anchor int64
			if err := r.Scan(&addr, &day, &height, &anchor, &status, &reason, &holdings); err != nil {
				return err
			}
			if day.After(*to) && status != taxapi.StoredStatusReindexPending {
				return nil
			}
			a := accounts[addr]
			if a == nil {
				return errors.New("row for an address not asked for")
			}
			a.Rows = append(a.Rows, taxsupply.Row{Day: day.UTC().Format("2006-01-02"), Height: height, AnchorHeight: anchor, Status: status, Reason: reason, Holdings: holdings})
			return nil
		}, `SELECT d.address, d.day, coalesce(d.height, 0), coalesce(d.anchor_height, 0), coalesce(d.status, ''), coalesce(d.reason, ''), d.holdings::text
FROM unnest(string_to_array($1, ',')) AS w(address)
CROSS JOIN LATERAL (SELECT b.address, b.day, b.height, b.anchor_height, b.status, b.reason, b.holdings FROM tax_balance_days b
  WHERE b.chain = $2 AND b.address = w.address AND b.day BETWEEN $3::date AND $4::date ORDER BY b.day DESC LIMIT 1) d`,
			strings.Join(addrs[i:j], ","), c.chain, build.FromDay, c.day)
		if err != nil {
			return fmt.Errorf("stored rows: %w", err)
		}
	}
	for _, a := range addrs {
		in.Accounts = append(in.Accounts, *accounts[a])
	}

	res, err := taxsupply.Check(in)
	if err != nil {
		return err
	}
	if !rep.IndexTimesOK || (rep.XCheckHashOK != nil && !*rep.XCheckHashOK) {
		// The node's block is not the one the index closed the day at.
		res.Issues = append(res.Issues, "close_block_identity")
		if res.Status != "mismatch" {
			res.Status = "incomplete"
		}
	}
	rep.Result = res
	rep.DiffersByZero = res.Difference == "" || res.Difference == "0"
	rep.NodeRequests, rep.DBStatements, rep.TipPayees = n.count, d.count, len(in.TipPayees)
	rep.Elapsed = time.Since(start).Round(time.Millisecond).String()
	enc := json.NewEncoder(w)
	enc.SetIndent("", " ")
	return enc.Encode(rep)
}
