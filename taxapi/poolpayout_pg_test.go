package taxapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"

	dbpkg "github.com/DefiantLabs/cosmos-indexer/db"
	"github.com/DefiantLabs/cosmos-indexer/db/models"
	"github.com/DefiantLabs/cosmos-indexer/poolpayout"
	"github.com/DefiantLabs/cosmos-indexer/tax"
)

const (
	payoutBlockID  = 500
	payoutOther    = "ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2"
	payoutUnpriced = "ibc/00000000000000000000000000000000000000000000000000000000000000AA"
	payoutEscrow   = "cosmos1tx68a8k9yz54z06qfve9l2zxvgsz4ka3hr8962"
	payoutPool     = "cosmos1jv65s3grqf6v6jl3dp4t6c9t9rk99cd88lyufl"
	payoutFXXML    = `<?xml version="1.0"?><gesmes:Envelope xmlns:gesmes="http://www.gesmes.org/xml/2002-08-01" xmlns="http://www.ecb.int/vocabulary/2002-08-01/eurofxref"><Cube>
<Cube time="2023-12-29"><Cube currency="USD" rate="1.25"/><Cube currency="CHF" rate="1"/><Cube currency="GBP" rate="0.75"/></Cube>
<Cube time="2023-09-01"><Cube currency="USD" rate="1.25"/><Cube currency="CHF" rate="1"/><Cube currency="GBP" rate="0.75"/></Cube>
<Cube time="2023-08-16"><Cube currency="USD" rate="1.25"/><Cube currency="CHF" rate="1"/><Cube currency="GBP" rate="0.75"/></Cube>
<Cube time="2023-05-10"><Cube currency="USD" rate="1.25"/><Cube currency="CHF" rate="1"/><Cube currency="GBP" rate="0.75"/></Cube>
<Cube time="2023-05-01"><Cube currency="USD" rate="1.25"/><Cube currency="CHF" rate="1"/><Cube currency="GBP" rate="0.75"/></Cube>
</Cube></gesmes:Envelope>`
)

var payoutTime = time.Date(2023, 8, 16, 15, 0, 0, 0, time.UTC)

func payoutPoolCoin(id int) string { return fmt.Sprintf("pool%064X", id) }

// payoutInputs replays the pools once to learn the balances and supplies after
// the upgrade, so the plan built from the result adds up. No input is real.
func payoutInputs(t testing.TB, pools []*poolpayout.Pool, holders []*poolpayout.Holder) *poolpayout.Inputs {
	t.Helper()
	in := &poolpayout.Inputs{
		Pools: pools, Holders: holders, After: map[string]map[string]sdkmath.Int{},
		Delta: map[string]map[string]sdkmath.Int{}, Digests: map[string]string{"pools": "synthetic"},
	}
	for _, h := range holders {
		in.After[h.Address] = map[string]sdkmath.Int{}
		for _, p := range pools {
			for d := range p.Reserves {
				in.After[h.Address][d] = sdkmath.ZeroInt()
			}
		}
		for d, v := range h.Bal {
			in.After[h.Address][d] = v
		}
	}
	for _, p := range pools {
		p.SupplyBefore, p.SupplyAfter = sdkmath.ZeroInt(), sdkmath.ZeroInt()
		for _, h := range holders {
			if v, ok := h.Bal[p.Denom]; ok {
				p.SupplyBefore = p.SupplyBefore.Add(v)
			}
		}
	}
	first, err := poolpayout.BuildPlan(in, poolpayout.Selection{}, nil)
	require.NoError(t, err)
	for _, r := range first.Pools {
		for _, s := range r.Slots {
			if s.Owner == "" {
				continue
			}
			for _, e := range s.Events {
				if e.Type != "coin_spent" && e.Type != ledgerCoinReceived {
					continue
				}
				bal, ok := in.After[e.Attrs[0].Value]
				if !ok {
					continue
				}
				for _, c := range strings.Split(e.Attrs[1].Value, ",") {
					cut := strings.IndexFunc(c, func(r rune) bool { return r < '0' || r > '9' })
					n, ok := sdkmath.NewIntFromString(c[:cut])
					require.True(t, ok)
					if e.Type == "coin_spent" {
						n = n.Neg()
					}
					have, ok := bal[c[cut:]]
					if !ok {
						have = sdkmath.ZeroInt()
					}
					bal[c[cut:]] = have.Add(n)
				}
			}
		}
	}
	for _, p := range pools {
		for _, bal := range in.After {
			if v, ok := bal[p.Denom]; ok {
				p.SupplyAfter = p.SupplyAfter.Add(v)
			}
		}
	}
	return in
}

func payoutTestPool(t testing.TB, id int, first, second string, a, b int64) *poolpayout.Pool {
	t.Helper()
	key := make([]byte, 20)
	key[0], key[1] = 200, byte(id)
	reserve, err := bech32.ConvertAndEncode("cosmos", key)
	require.NoError(t, err)
	return &poolpayout.Pool{
		ID: id, Denom: payoutPoolCoin(id), Reserve: reserve,
		Reserves:      map[string]sdkmath.Int{first: sdkmath.NewInt(a), second: sdkmath.NewInt(b)},
		ReservesAfter: map[string]sdkmath.Int{first: sdkmath.ZeroInt(), second: sdkmath.ZeroInt()}, BatchIndex: 100, MsgIndex: 1000,
	}
}

type payoutFixture struct {
	s   *Server
	db  *sql.DB
	in  *poolpayout.Inputs
	dir string
	// site is the site's accounts database, with nothing in it.
	site *sql.DB
	// holder is in pools 1 and 2 and sends coins to its own wallet second,
	// which is in pool 1. dust is refunded on both attempts, retried on the
	// first and paid on the second. outsider holds no pool coin.
	holder, second, dust, retried, outsider string
}

func newPayoutFixture(t *testing.T) *payoutFixture {
	t.Helper()
	if os.Getenv("COSMOS_TAX_TEST_ISOLATED_DSN") == "" {
		t.Skip("set COSMOS_TAX_TEST_ISOLATED_DSN to a disposable loopback PostgreSQL server")
	}
	f := &payoutFixture{dir: t.TempDir(), holder: testAddress(t, 1), second: testAddress(t, 2), dust: testAddress(t, 3), retried: testAddress(t, 8), outsider: testAddress(t, 9)}
	held := func(addr string, signed bool, coins map[string]int64) *poolpayout.Holder {
		h := &poolpayout.Holder{Address: addr, Signed: signed, Bal: map[string]sdkmath.Int{apiUatom: sdkmath.NewInt(7)}}
		for d, v := range coins {
			h.Bal[d] = sdkmath.NewInt(v)
		}
		return h
	}
	one, two, three, four := payoutPoolCoin(1), payoutPoolCoin(2), payoutPoolCoin(3), payoutPoolCoin(4)
	f.in = payoutInputs(t, []*poolpayout.Pool{
		payoutTestPool(t, 1, apiUatom, payoutOther, 30_000_000, 60_000_000),
		payoutTestPool(t, 2, apiUatom, payoutUnpriced, 5_000_000, 9_000_000),
		payoutTestPool(t, 3, apiUatom, payoutOther, 1000, 900),
		payoutTestPool(t, 4, apiUatom, payoutOther, 1000, 900),
	}, []*poolpayout.Holder{
		held(f.holder, true, map[string]int64{one: 1_000_000, two: 400}),
		held(f.second, true, map[string]int64{one: 1_500_000}),
		held(testAddress(t, 4), false, map[string]int64{one: 500_000}),
		held(testAddress(t, 5), true, map[string]int64{two: 600}),
		held(f.dust, true, map[string]int64{three: 3}),
		held(testAddress(t, 6), true, map[string]int64{three: 4_999_987}),
		held(testAddress(t, 7), false, map[string]int64{three: 10}),
		held(f.retried, true, map[string]int64{four: 3}),
		held(testAddress(t, 10), true, map[string]int64{four: 4_999_997}),
	})

	database := isolatedAPIFixtureDB(t)
	require.NoError(t, dbpkg.MigrateModels(database))
	require.NoError(t, database.AutoMigrate(&tax.TaxableEvent{}, &ReportJob{}, &ReportBuild{}, &FailedTxFee{}, &FeeGrantUse{}, &BalanceBuild{}, &BalanceDay{}, &ValidatorKey{}, &ValidatorReportUsage{}, &ValidatorConsensus{}))
	require.NoError(t, database.Exec("CREATE INDEX idx_block_event_attr_value ON block_event_attributes (left(value, 100))").Error)
	exec := func(q string, args ...any) { require.NoError(t, database.Exec(q, args...).Error) }
	exec("INSERT INTO chains(id,chain_id) VALUES(1,'cosmoshub-4')")
	exec("INSERT INTO addresses(id,address) VALUES(1,'proposer')")
	exec("INSERT INTO message_types(id,message_type) VALUES(1,'/cosmos.bank.v1beta1.MsgSend')")
	exec("INSERT INTO blocks(id,chain_id,proposer_cons_address_id,height,time_stamp,tx_indexed,block_events_indexed) VALUES(?,1,1,16596000,?,true,true)", payoutBlockID, payoutTime)
	for i, r := range []tax.TaxableEvent{
		{Category: apiReward, ToAddr: f.holder, Amount: "4000000", Timestamp: time.Date(2023, 5, 1, 12, 0, 0, 0, time.UTC), RewardTrigger: "claim"},
		{Category: apiReward, ToAddr: f.outsider, Amount: "2000000", Timestamp: time.Date(2023, 5, 1, 12, 0, 0, 0, time.UTC), RewardTrigger: "claim"},
		{Category: apiTransfer, FromAddr: f.holder, ToAddr: f.second, Amount: "1000000", Timestamp: time.Date(2023, 5, 10, 12, 0, 0, 0, time.UTC)},
		{Category: apiTransfer, FromAddr: f.second, ToAddr: f.holder, Amount: "500000", Timestamp: time.Date(2023, 9, 1, 12, 0, 0, 0, time.UTC)},
		{Category: apiTransfer, FromAddr: f.holder, ToAddr: f.outsider, Amount: "250000", Timestamp: time.Date(2023, 9, 1, 13, 0, 0, 0, time.UTC)},
	} {
		id := uint(i + 1)
		height := int64(15_000_000 + i)
		if r.Timestamp.After(payoutTime) {
			height = 16_900_000 + int64(i)
		}
		exec("INSERT INTO blocks(id,chain_id,proposer_cons_address_id,height,time_stamp,tx_indexed,block_events_indexed) VALUES(?,1,1,?,?,true,true)", id, height, r.Timestamp)
		exec("INSERT INTO txes(id,block_id,hash,code,memo) VALUES(?,?,?,0,'')", id, id, fmt.Sprintf("PAYOUT%d", id))
		exec("INSERT INTO messages(id,tx_id,message_type_id,message_index) VALUES(?,?,1,0)", id, id)
		r.MessageID, r.Denom, r.BlockHeight, r.TxHash = id, apiUatom, height, fmt.Sprintf("PAYOUT%d", id)
		require.NoError(t, database.Omit(apiMessage).Create(&r).Error)
	}
	// What the chain returned for the block: one fee sweep at the start and,
	// at the end, an event of another lifecycle that names the holder.
	exec("INSERT INTO block_event_types(id,type) VALUES(1,'coin_spent'),(2,'coin_received'),(3,'transfer'),(4,'message')")
	exec("SELECT setval(pg_get_serial_sequence('block_event_types','id'),4)")
	exec("INSERT INTO block_event_attribute_keys(id,key) VALUES(1,'amount'),(2,'spender'),(3,'receiver'),(4,'sender'),(5,'recipient')")
	exec("SELECT setval(pg_get_serial_sequence('block_event_attribute_keys','id'),5)")
	exec("INSERT INTO block_events(id,index,lifecycle_position,block_id,block_event_type_id) VALUES(1,0,?,?,1),(2,1,?,?,2),(3,0,?,?,4)",
		models.BeginBlockEvent, payoutBlockID, models.BeginBlockEvent, payoutBlockID, models.EndBlockEvent, payoutBlockID)
	exec("SELECT setval(pg_get_serial_sequence('block_events','id'),3)")
	exec("INSERT INTO block_event_attributes(block_event_id,value,index,block_event_attribute_key_id) VALUES(1,'fees',0,2),(1,'5uatom',1,1),(2,?,0,3),(2,'5uatom',1,1),(3,?,0,4)", payoutPool, f.holder)

	prices := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/denoms" {
			_, _ = fmt.Fprintf(w, `{"denoms":{"uatom":{"symbol":"ATOM","decimals":6},%q:{"symbol":"UST","decimals":6}}}`, payoutOther)
			return
		}
		switch r.URL.Query().Get(apiDenom) {
		case apiUatom:
			_, _ = w.Write([]byte(`{"usd":8,"found":true}`))
		case payoutOther:
			_, _ = w.Write([]byte(`{"usd":0.5,"found":true}`))
		default:
			_, _ = w.Write([]byte(`{"found":false}`))
		}
	}))
	t.Cleanup(prices.Close)
	t.Setenv("NODE_REST_API", prices.URL)
	t.Setenv("NODE_RPC_API", prices.URL)
	fs, err := parseFX(strings.NewReader(payoutFXXML))
	require.NoError(t, err)
	f.s = &Server{
		db: database, native: DefaultNativeAsset, oracle: NewOracle(prices.URL, ""), poolPayoutTreatment: tax.PoolPayoutTaxableSwap,
		fx: &FXOracle{fixings: fs, loaded: time.Now(), points: map[string]FXPoint{}},
	}
	f.db, err = database.DB()
	require.NoError(t, err)
	f.site = payoutSite(t)
	return f
}

// payoutSite is the site's accounts database in a schema of its own.
func payoutSite(t *testing.T) *sql.DB {
	t.Helper()
	schema := fmt.Sprintf("payout_site_%d", time.Now().UnixNano())
	at, err := url.Parse(os.Getenv("COSMOS_TAX_TEST_ISOLATED_DSN"))
	require.NoError(t, err)
	q := at.Query()
	q.Set("search_path", schema)
	at.RawQuery = q.Encode()
	db, err := sql.Open("pgx", at.String())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = db.Close()
	})
	ddl, err := os.ReadFile(filepath.Join("..", "poolpayout", "testdata", "site.sql"))
	require.NoError(t, err)
	for _, q := range []string{"CREATE SCHEMA " + schema, string(ddl)} {
		_, err = db.Exec(q)
		require.NoError(t, err)
	}
	return db
}

// plan is what the tool plans once it has looked up who is protected, but for
// the wallets allowed names.
func (f *payoutFixture) plan(t *testing.T, sel poolpayout.Selection, allowed ...string) *poolpayout.Plan {
	t.Helper()
	allow := map[string]bool{}
	for _, a := range allowed {
		allow[a] = true
	}
	protection, err := poolpayout.LookupProtected(t.Context(), f.site, allow)
	require.NoError(t, err)
	plan, err := poolpayout.BuildPlan(f.in, sel, protection)
	require.NoError(t, err)
	for _, r := range plan.Pools {
		require.True(t, r.OK(), r.Failures)
	}
	return plan
}

// load stores the payouts of every holder the site does not protect.
func (f *payoutFixture) load(t *testing.T, allowed ...string) *poolpayout.Rollback {
	t.Helper()
	_, rb, err := poolpayout.Apply(t.Context(), f.db, f.site, f.plan(t, poolpayout.Selection{}, allowed...), filepath.Join(t.TempDir(), "rollback.json"))
	require.NoError(t, err)
	require.NotNil(t, rb)
	return rb
}

func (f *payoutFixture) undo(t *testing.T, rb *poolpayout.Rollback) {
	t.Helper()
	_, err := poolpayout.Undo(t.Context(), f.db, f.site, rb, poolpayout.UndoOptions{Protected: true})
	require.NoError(t, err)
}

// get is one endpoint's status and body for a wallet and period.
func (f *payoutFixture) get(t *testing.T, path, addr, start, end string, more ...string) string {
	t.Helper()
	q := url.Values{apiAddress: {addr}, apiStart: {start}, apiEnd: {end}, apiFormat: {apiGeneric}}
	for i := 0; i < len(more); i += 2 {
		q.Set(more[i], more[i+1])
	}
	rr := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path+"?"+q.Encode(), nil))
	return fmt.Sprintf("%d\n%s", rr.Code, rr.Body.String())
}

// outputs is every report a wallet's period can be downloaded as.
func (f *payoutFixture) outputs(t *testing.T, addr, start, end string, more ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, path := range []string{"/events", "/journal", api8949Path, "/income", "/schedule-d"} {
		out[path] = f.get(t, path, addr, start, end, more...)
		require.True(t, strings.HasPrefix(out[path], "200\n"), "%s: %.300s", path, out[path])
	}
	return out
}

// tables is every row of the named tables as Postgres prints it.
func (f *payoutFixture) tables(t *testing.T, names ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range names {
		var rows []string
		require.NoError(t, f.s.db.Raw("SELECT t::text FROM "+name+" t ORDER BY 1").Scan(&rows).Error)
		out[name] = strings.Join(rows, "\n")
	}
	return out
}

func (f *payoutFixture) payoutRows(t *testing.T, addr string) []tax.TaxableEvent {
	t.Helper()
	rows, err := f.s.blockEventRows(apiMainnet, addr, payoutTime.AddDate(0, -1, 0), payoutTime.AddDate(0, 1, 0))
	require.NoError(t, err)
	return rows
}

func TestPoolPayoutReadsOnlyTheWalletsOwnSlotsPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.load(t)
	whole, err := f.s.blockLifecycleAttrs([]uint{payoutBlockID})
	require.NoError(t, err)
	addresses := []string{f.outsider, payoutEscrow, payoutPool}
	for _, h := range f.in.Holders {
		addresses = append(addresses, h.Address)
	}
	for _, p := range f.in.Pools {
		addresses = append(addresses, p.Reserve)
	}
	want := map[blockLifecycle]bool{
		{payoutBlockID, models.BeginBlockEvent}: true,
		{payoutBlockID, models.EndBlockEvent}:   true,
	}
	paid := 0
	for i, addr := range addresses {
		own, err := f.s.walletLifecycleAttrs(apiMainnet, addr, []uint{1, payoutBlockID, 4})
		require.NoError(t, err)
		require.Equal(t, classifyBlockAttrs(whole, want, addr, nil), classifyBlockAttrs(own, want, addr, nil), "address %d", i)
		if i >= 3 && i < 3+len(f.in.Holders) {
			// The 5 attributes the chain's own events have, and at most two
			// movements of an escrow and a payout or refund in each of 2 pools.
			require.LessOrEqual(t, len(own), 5+2*2*(9+22), "address %d", i)
			require.Less(t, len(own), len(whole), "address %d", i)
		}
		if addr == f.outsider {
			require.Len(t, own, 5)
		}
		for _, r := range classifyBlockAttrs(own, want, addr, nil) {
			if r.RewardTrigger == tax.TriggerGravityDEXForcedWithdraw {
				paid++
			}
		}
	}
	require.Positive(t, paid)
}

func TestPoolPayoutReportBeforeAndAfterPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	const from, to = "2023-08-16", "2023-08-17"
	before := f.get(t, "/events", f.holder, from, to)
	require.Equal(t, 2, strings.Count(strings.TrimSpace(before), "\n")+1, "no row that day but the header")
	require.Empty(t, f.payoutRows(t, f.holder))
	rb := f.load(t)

	rows := f.payoutRows(t, f.holder)
	require.Len(t, rows, 6)
	groups := map[string][]string{}
	for _, r := range rows {
		require.Equal(t, string(tax.CategorySwap), r.Category)
		require.Equal(t, tax.TriggerGravityDEXForcedWithdraw, r.RewardTrigger)
		require.Contains(t, r.Detail, "gaia_v11_forced_withdrawal")
		side := "in"
		if r.FromAddr == f.holder {
			side = "out"
		}
		var detail struct {
			Group string `json:"swap_group"`
		}
		require.NoError(t, json.Unmarshal([]byte(r.Detail), &detail))
		require.NotEmpty(t, detail.Group)
		groups[detail.Group] = append(groups[detail.Group], side+" "+r.Amount+r.Denom)
	}
	var got []string
	for _, g := range groups {
		sort.Strings(g)
		got = append(got, strings.Join(g, "; "))
	}
	sort.Strings(got)
	require.Equal(t, []string{
		"in 10000000uatom; in 20000000" + payoutOther + "; out 1000000" + payoutPoolCoin(1),
		"in 2000000uatom; in 3600000" + payoutUnpriced + "; out 400" + payoutPoolCoin(2),
	}, got)

	in, err := f.s.readReportInput(apiMainnet, []string{f.holder}, payoutTime.AddDate(0, 0, -1), payoutTime.AddDate(0, 0, 1), false)
	require.NoError(t, err)
	reportRows, err := f.s.reviewedInputRows(apiMainnet, []string{f.holder}, in, nil, true)
	require.NoError(t, err)
	values := map[string]string{}
	for _, r := range reportRows {
		require.Equal(t, "swap", r.Category)
		values[r.Direction+" "+r.Denom] = fmt.Sprintf("%s missing=%t implied=%t", r.ValueUSD.String(), r.PriceMissing, r.PriceImplied)
	}
	// 1 pool coin of pool 1 for 10 ATOM at $8 and 20 of the other coin at
	// $0.50. A coin with no price leaves its swap's proceeds unknown, not low.
	require.Equal(t, map[string]string{
		"out " + payoutPoolCoin(1): "90 missing=false implied=true",
		"in " + apiUatom:           "16 missing=false implied=false",
		"in " + payoutOther:        "10 missing=false implied=false",
		"out " + payoutPoolCoin(2): "0 missing=true implied=false",
		"in " + payoutUnpriced:     "0 missing=true implied=false",
	}, values)
	// Form 8949 gains one line for each pool. The pool coins' basis is what the
	// wallet's own deposits gave them, unknown here as it made none.
	form := strings.Split(strings.TrimSpace(f.get(t, api8949Path, f.holder, from, to)), "\n")
	require.Len(t, form, 4)
	require.Contains(t, form[2], ",08/16/2023,90.00,0.00,90.00,true,false")
	require.Contains(t, form[3], "proceeds unknown")
	require.Contains(t, form[3], ",08/16/2023,0.00,0.00,0.00,true,true")
	// The reserve coins are held from that day at their value that day.
	lots := Build8949(append(reportRows, Row{Time: payoutTime.AddDate(0, 1, 0), Direction: apiOut, Category: apiSwap, Asset: "UST", Symbol: "UST", Denom: payoutOther, Amount: d(20), ValueUSD: d(15)}))
	sold := lots[len(lots)-1]
	require.True(t, sold.CostBasis.Equal(d(10)) && !sold.BasisUnknown, "%+v", sold)
	f.undo(t, rb)
	require.Equal(t, before, f.get(t, "/events", f.holder, from, to))
}

// The upgrade escrowed a wallet's pool coins and gave them back when the pool
// could not pay both reserve coins for them. Nothing left the wallet, so its
// reports are the ones from before the load, with nothing left for review.
func TestPoolPayoutRefundedWalletReportsPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	refunds := map[string]int{}
	plan, err := poolpayout.BuildPlan(f.in, poolpayout.Selection{}, nil)
	require.NoError(t, err)
	for _, s := range plan.Slots {
		refunds[s.Owner+" "+s.Kind]++
	}
	require.Equal(t, 2, refunds[f.dust+" refund"])
	require.Zero(t, refunds[f.dust+" payout"])
	require.Equal(t, 1, refunds[f.retried+" refund"])
	require.Equal(t, 1, refunds[f.retried+" payout"])

	years := func(addr string) map[string]string { return f.outputs(t, addr, "2023-01-01", "2024-01-01") }
	before := years(f.dust)
	f.load(t)
	require.Equal(t, before, years(f.dust))
	require.Empty(t, f.payoutRows(t, f.dust))

	rows := f.payoutRows(t, f.retried)
	var got []string
	for _, r := range rows {
		require.Equal(t, tax.TriggerGravityDEXForcedWithdraw, r.RewardTrigger)
		side := "in"
		if r.FromAddr == f.retried {
			side = "out"
		}
		got = append(got, side+" "+r.Amount+r.Denom)
	}
	sort.Strings(got)
	require.Equal(t, []string{"in 1" + payoutOther, "in 1" + apiUatom, "out 3" + payoutPoolCoin(4)}, got)
	require.NotContains(t, years(f.retried)["/events"], tax.ReviewUnclassifiedBlockMovement)
}

// A load made in rungs ends where one load of everyone does: the same rows in
// the same order and the same reports, whatever ids the rows took. The rungs
// here store the wallets out of the order the upgrade paid them in.
func TestPoolPayoutRungsMatchOneLoadPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	wallets := []string{f.holder, f.second}
	own := []string{apiOwnTransfers, ownTransfersAuto, apiWallets, strings.Join(wallets, ",")}
	stored := func() []string {
		var rows []string
		require.NoError(t, f.s.db.Raw(`SELECT concat_ws('|', be.index, be.lifecycle_position, t.type, a.index, k.key, a.value) FROM block_events be
 JOIN block_event_types t ON t.id = be.block_event_type_id JOIN block_event_attributes a ON a.block_event_id = be.id
 JOIN block_event_attribute_keys k ON k.id = a.block_event_attribute_key_id WHERE be.block_id = ? ORDER BY be.lifecycle_position, be.index, a.index`, payoutBlockID).Scan(&rows).Error)
		return rows
	}
	type state struct {
		stored  []string
		rows    map[string][]tax.TaxableEvent
		reports map[string]map[string]string
		joint   []Row
	}
	read := func() state {
		st := state{stored: stored(), rows: map[string][]tax.TaxableEvent{}, reports: map[string]map[string]string{}}
		for _, h := range f.in.Holders {
			st.rows[h.Address] = f.payoutRows(t, h.Address)
			st.reports[h.Address] = f.outputs(t, h.Address, "2023-01-01", "2024-01-01")
		}
		st.reports["own"] = f.outputs(t, f.holder, "2023-01-01", "2024-01-01", own...)
		in, err := f.s.readReportInput(apiMainnet, wallets, time.Time{}, payoutTime.AddDate(1, 0, 0), false)
		require.NoError(t, err)
		rows, err := f.s.reviewedInputRows(apiMainnet, wallets, in, nil, true)
		require.NoError(t, err)
		st.joint = MarkOwnTransfers(rows, wallets)
		return st
	}
	run := func(name string, sel poolpayout.Selection) *poolpayout.Rollback {
		plan := f.plan(t, sel)
		_, rb, err := poolpayout.Apply(t.Context(), f.db, f.site, plan, filepath.Join(f.dir, name))
		require.NoError(t, err)
		require.NotNil(t, rb)
		return rb
	}
	only := func(addrs ...string) poolpayout.Selection {
		sel := poolpayout.Selection{Accounts: map[string]bool{}}
		for _, a := range addrs {
			sel.Accounts[a] = true
		}
		return sel
	}

	untouched := read()
	rb := run("one-load", poolpayout.Selection{})
	want := read()
	require.NotEqual(t, untouched.reports, want.reports)
	f.undo(t, rb)
	require.Equal(t, untouched, read())

	for name, rungs := range map[string][]poolpayout.Selection{
		"by count":         {{Limit: 1}, {Limit: 3}, {}},
		"last paid first":  {only(testAddress(t, 10)), only(f.second, f.retried), {}},
		"one pool at last": {only(f.retried), only(f.second), {Pool: 1}, {}},
	} {
		var done []*poolpayout.Rollback
		for i, sel := range rungs {
			done = append(done, run(fmt.Sprintf("%s-%d", name, i), sel))
		}
		require.Equal(t, want, read(), name)
		for i := len(done) - 1; i >= 0; i-- {
			f.undo(t, done[i])
		}
		require.Equal(t, untouched, read(), name)
	}
}

// siteRows is every row of the site's accounts database as Postgres prints it.
func (f *payoutFixture) siteRows(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, table := range []string{"saved_reports", "tax_entities", "saved_report_closes", "tax_report_shares", "tax_close_schedules", "tax_close_package_runs"} {
		rows, err := f.site.Query("SELECT t::text FROM " + table + " t ORDER BY 1")
		require.NoError(t, err)
		for rows.Next() {
			var s string
			require.NoError(t, rows.Scan(&s))
			out[table] = append(out[table], s)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}
	return out
}

// leavesAlone checks that a load leaves the wallets the site's records name
// exactly as they were: no stored row, the same reports of the closed or saved
// period and of every other, and the records themselves unchanged. That it can
// fail is part of the test: allowing the same wallets changes both reports.
func (f *payoutFixture) leavesAlone(t *testing.T, start, end string, wallets ...string) {
	t.Helper()
	records := f.siteRows(t)
	reports := func(w string) []map[string]string {
		return []map[string]string{f.outputs(t, w, start, end), f.outputs(t, w, "2023-01-01", "2024-01-01")}
	}
	before := map[string][]map[string]string{}
	for _, w := range wallets {
		before[w] = reports(w)
	}
	rb := f.load(t)
	require.NotEmpty(t, rb.Events, "the other holders are stored")
	for _, w := range wallets {
		require.NotContains(t, rb.Accounts(), w)
		require.Empty(t, f.payoutRows(t, w))
		require.Equal(t, before[w], reports(w))
	}
	require.Equal(t, records, f.siteRows(t))
	f.undo(t, rb)

	rb = f.load(t, wallets...)
	for _, w := range wallets {
		require.Contains(t, rb.Accounts(), w)
		require.NotEqual(t, before[w][1], reports(w)[1], "the load would have changed this wallet's reports")
	}
	require.Equal(t, records, f.siteRows(t))
	f.undo(t, rb)
}

func (f *payoutFixture) siteExec(t *testing.T, q string, args ...any) {
	t.Helper()
	_, err := f.site.Exec(q, args...)
	require.NoError(t, err)
}

const siteReport = "INSERT INTO saved_reports (id, email, name, chain, addresses, start_date, end_date) VALUES ($1, 'e', 'r' || $1::int, 'cosmoshub', string_to_array($2, ','), $3, $4)"

func siteWallets(key string, wallets ...string) string {
	data, _ := json.Marshal(map[string]any{key: wallets})
	return string(data)
}

func TestPoolPayoutLeavesSavedReportsPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.siteExec(t, siteReport, 1, f.holder+","+f.second, "2023-01-01", "2023-12-31")
	f.leavesAlone(t, "2023-01-01", "2024-01-01", f.holder, f.second)
}

// A shared report is a snapshot, which can name a wallet its report no longer
// lists.
func TestPoolPayoutLeavesSharedReportsPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.siteExec(t, siteReport, 1, f.outsider, "2023-01-01", "2023-12-31")
	f.siteExec(t, "INSERT INTO tax_report_shares (report_id, email, token_hash, snapshot) VALUES (1, 'e', 'h', $1)", siteWallets("wallets", f.holder))
	f.leavesAlone(t, "2023-01-01", "2024-01-01", f.holder)
}

func TestPoolPayoutLeavesEntitiesPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.siteExec(t, "INSERT INTO tax_entities (email, name, type, addresses) VALUES ('e', 'n', 'llc', ARRAY[$1])", f.holder)
	f.leavesAlone(t, "2023-01-01", "2024-01-01", f.holder)
}

// A close protects its wallets whatever period it covers: one from before the
// payout too, since the pool coins were held, and are missed, before it.
func TestPoolPayoutLeavesClosedPeriodsPostgres(t *testing.T) {
	for name, period := range map[string][2]string{
		"before the payout": {"2023-01-01", "2023-08-01"}, "over the payout": {"2023-08-01", "2023-09-01"}, "after the payout": {"2023-09-01", "2023-10-01"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPayoutFixture(t)
			f.siteExec(t, siteReport, 1, f.outsider, period[0], period[1])
			f.siteExec(t, "INSERT INTO saved_report_closes (report_id, report_revision, state, closed_by, period_start, period_end, query) VALUES (1, 0, 'active', 'e', $1, $2, $3)",
				period[0], period[1], siteWallets("addresses", f.holder))
			f.leavesAlone(t, period[0], period[1], f.holder)
		})
	}
}

// The journal of a closed month is posted already. A holder with no close does
// gain the swap in the payout month, and in no month before it.
func TestPoolPayoutLeavesClosedJournalsPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.siteExec(t, siteReport, 1, f.outsider, "2023-08-01", "2023-09-01")
	f.siteExec(t, "INSERT INTO saved_report_closes (report_id, report_revision, state, closed_by, query) VALUES (1, 0, 'active', 'e', $1)", siteWallets("addresses", f.second))
	months := func(addr string) (out []string) {
		for _, m := range []string{"05", "07", "08", "09"} {
			start, err := time.Parse(time.DateOnly, "2023-"+m+"-01")
			require.NoError(t, err)
			out = append(out, f.get(t, "/journal", addr, "2023-"+m+"-01", start.AddDate(0, 1, 0).Format(time.DateOnly)))
		}
		return out
	}
	closed, open := months(f.second), months(f.holder)
	rb := f.load(t)
	require.Equal(t, closed, months(f.second))
	after := months(f.holder)
	require.Equal(t, open[:2], after[:2])
	require.NotEqual(t, open[2], after[2])
	f.undo(t, rb)
	f.load(t, f.second)
	require.NotEqual(t, closed[2], months(f.second)[2], "the load would have changed the closed month")
}

// A scheduled close builds packages of its report's and entity's wallets, and
// one sent keeps the wallets it was for in its manifest.
func TestPoolPayoutLeavesScheduledClosesPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.siteExec(t, siteReport, 1, f.second, "2023-09-01", "2023-10-01")
	f.siteExec(t, siteReport, 2, f.outsider, "2023-09-01", "2023-10-01")
	f.siteExec(t, "INSERT INTO tax_close_schedules (id, user_id, report_id, next_run_at) VALUES (1, 'u', 1, now())")
	f.siteExec(t, "INSERT INTO tax_close_package_runs (schedule_id, report_id, period_start, period_end, manifest) VALUES (1, 2, '2023-09-01', '2023-09-30', $1)", siteWallets("wallets", f.holder))
	f.leavesAlone(t, "2023-09-01", "2023-10-01", f.holder, f.second)
}

// The upgrade paid a wallet once for each pool it was in, all in one block. An
// own transfer of any date is carried only while the order of every such
// credit is known, so without that order the load would unpair them all.
func TestPoolPayoutOrderInTheBlock(t *testing.T) {
	row := func(wallet, pool, msg, attempt string) Row {
		detail := map[string]string{"source": "block_event", "phase": tax.BlockPhaseBegin, "pool_id": pool, attrMsgIndex: msg}
		if attempt != "" {
			detail[tax.AttributeAttempt] = attempt
		}
		data, err := json.Marshal(detail)
		require.NoError(t, err)
		return Row{
			Time: payoutTime, ChainID: apiHubChainID, Direction: "in", Category: apiSwap, Denom: apiUatom, Symbol: apiSymbolATOM, Amount: d(1),
			To: wallet, wallet: wallet, RewardTrigger: tax.TriggerGravityDEXForcedWithdraw, Detail: string(data),
		}
	}
	order := func(rows []Row) (out []int, fixed bool) {
		n := beginBlockOrder(rows, []int{0, 1, 2, 3}[:len(rows)])
		return singleOrder(n)
	}
	got, fixed := order([]Row{row("a", "3", "7", ""), row("a", "1", "9", "2"), row("b", "1", "8", ""), row("a", "1", "5", "")})
	require.True(t, fixed)
	require.Equal(t, []int{3, 2, 0, 1}, got)

	other := row("a", "2", "6", "")
	other.RewardTrigger = tax.TriggerCommunityPoolSpend
	_, fixed = order([]Row{row("a", "1", "5", ""), other})
	require.False(t, fixed, "a row of another kind has no known place")
	unread := row("a", "", "6", "")
	_, fixed = order([]Row{row("a", "1", "5", ""), unread})
	require.False(t, fixed)
}

func TestPoolPayoutLeavesOwnTransfersPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	wallets := []string{f.holder, f.second}
	marked := func() (pairs []string, payouts int) {
		in, err := f.s.readReportInput(apiMainnet, wallets, time.Time{}, payoutTime.AddDate(1, 0, 0), false)
		require.NoError(t, err)
		rows, err := f.s.reviewedInputRows(apiMainnet, wallets, in, nil, true)
		require.NoError(t, err)
		for _, r := range MarkOwnTransfers(rows, wallets) {
			if r.OwnTransfer {
				require.NotEqual(t, tax.TriggerGravityDEXForcedWithdraw, r.RewardTrigger)
				pairs = append(pairs, strings.Join([]string{r.wallet, r.Direction, r.TxHash, r.Amount.String(), r.ValueUSD.String()}, " "))
			}
			if r.RewardTrigger == tax.TriggerGravityDEXForcedWithdraw {
				payouts++
			}
		}
		return pairs, payouts
	}
	own := []string{apiOwnTransfers, ownTransfersAuto, apiWallets, f.holder + "," + f.second}
	pairs, payouts := marked()
	require.Len(t, pairs, 4, "both transfers pair, each with two legs")
	require.Zero(t, payouts)
	before := f.outputs(t, f.holder, "2023-01-01", "2023-08-01", own...)
	f.load(t)
	after, payouts := marked()
	require.Equal(t, pairs, after)
	require.Equal(t, 9, payouts)
	require.Equal(t, before, f.outputs(t, f.holder, "2023-01-01", "2023-08-01", own...))
}

func TestPoolPayoutLeavesReportingFXPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	eur := []string{"reporting_currency", "EUR"}
	lines := func(body string) []string { return strings.Split(strings.TrimSpace(body), "\n") }
	fx := func() string { return f.get(t, "/fx-series", f.holder, "2023-08-01", "2023-09-02", eur...) }
	rates, before := fx(), lines(f.get(t, "/events", f.holder, "2023-01-01", "2024-01-01", eur...))
	closed := f.outputs(t, f.holder, "2023-01-01", "2023-08-01", eur...)
	f.load(t)
	require.Equal(t, rates, fx())
	require.Equal(t, closed, f.outputs(t, f.holder, "2023-01-01", "2023-08-01", eur...))
	after := lines(f.get(t, "/events", f.holder, "2023-01-01", "2024-01-01", eur...))
	var kept []string
	added := 0
	for _, line := range after {
		if strings.Contains(line, tax.TriggerGravityDEXForcedWithdraw) {
			require.Contains(t, line, "EUR")
			added++
			continue
		}
		kept = append(kept, line)
	}
	require.Equal(t, 6, added)
	require.Equal(t, before, kept)
}

// reportJob is the wallet's cached report, computed when there is none.
func (f *payoutFixture) reportJob(t *testing.T, addr string, resync bool) *ReportJob {
	t.Helper()
	start, end := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	var job *ReportJob
	require.Eventually(t, func() bool {
		var err error
		job, err = f.s.getOrStartReportJob(apiMainnet, []string{addr}, start, end, "2023-01-01", "2024-01-01", apiCryptotaxcalculator, resync, nil, nil)
		require.NoError(t, err)
		require.NotEqual(t, ReportJobFailed, job.Status, job.Error)
		resync = false
		return job.Status == ReportJobReady
	}, 20*time.Second, 20*time.Millisecond)
	return job
}

func TestPoolPayoutMarksReadyReportsStalePostgres(t *testing.T) {
	f := newPayoutFixture(t)
	holder, outsider := f.reportJob(t, f.holder, false), f.reportJob(t, f.outsider, false)
	require.False(t, f.s.reportIsStale(holder, nil))
	rb := f.load(t)
	var stored []ReportJob
	require.NoError(t, f.s.db.Order("id").Find(&stored).Error)
	require.Len(t, stored, 2)
	for _, job := range stored {
		if job.ID == holder.ID {
			require.True(t, f.s.reportIsStale(&job, nil))
			require.Equal(t, holder.CSV, job.CSV, "the report as served stays until it is rebuilt")
			require.Equal(t, ReportJobReady, job.Status)
		} else {
			require.Equal(t, outsider.ID, job.ID)
			require.False(t, f.s.reportIsStale(&job, nil))
			require.Equal(t, outsider.CSV, job.CSV)
			require.Equal(t, outsider.UpdatedAt, job.UpdatedAt)
		}
	}
	rebuilt := f.reportJob(t, f.holder, true)
	require.NotEqual(t, holder.CSV, rebuilt.CSV)
	require.NotEqual(t, holder.ReviewFingerprint, rebuilt.ReviewFingerprint)
	f.undo(t, rb)
	require.Equal(t, holder.CSV, f.reportJob(t, f.holder, true).CSV)
}

func TestPoolPayoutTreatmentSettingPostgres(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "taxable_swap": true, "return_of_capital": false, "TAXABLE_SWAP": false} {
		got, valid := tax.ParsePoolPayoutTreatment(v)
		require.Equal(t, ok, valid, v)
		if ok {
			require.Equal(t, tax.PoolPayoutTaxableSwap, got)
		}
	}
	// Unset is the default, and the treatment changes no stored row: it reads
	// the same payout rows, which carry all another treatment needs.
	f := newPayoutFixture(t)
	f.load(t)
	set := f.payoutRows(t, f.holder)
	f.s.SetPoolPayoutTreatment("")
	require.Equal(t, set, f.payoutRows(t, f.holder))
	for _, r := range set {
		require.Contains(t, r.Detail, `"swap_group"`)
		require.Contains(t, r.Detail, tax.ReconstructedGaiaV11ForcedWithdrawal)
	}
}
