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
	first, err := poolpayout.BuildPlan(in, poolpayout.Selection{}, nil, "")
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
	// holder is in pools 1 and 2 and sends coins to its own wallet second,
	// which is in pool 1. dust is refunded. outsider holds no pool coin.
	holder, second, dust, outsider string
}

func newPayoutFixture(t *testing.T) *payoutFixture {
	t.Helper()
	if os.Getenv("COSMOS_TAX_TEST_ISOLATED_DSN") == "" {
		t.Skip("set COSMOS_TAX_TEST_ISOLATED_DSN to a disposable loopback PostgreSQL server")
	}
	f := &payoutFixture{dir: t.TempDir(), holder: testAddress(t, 1), second: testAddress(t, 2), dust: testAddress(t, 3), outsider: testAddress(t, 9)}
	held := func(addr string, signed bool, coins map[string]int64) *poolpayout.Holder {
		h := &poolpayout.Holder{Address: addr, Signed: signed, Bal: map[string]sdkmath.Int{apiUatom: sdkmath.NewInt(7)}}
		for d, v := range coins {
			h.Bal[d] = sdkmath.NewInt(v)
		}
		return h
	}
	one, two, three := payoutPoolCoin(1), payoutPoolCoin(2), payoutPoolCoin(3)
	f.in = payoutInputs(t, []*poolpayout.Pool{
		payoutTestPool(t, 1, apiUatom, payoutOther, 30_000_000, 60_000_000),
		payoutTestPool(t, 2, apiUatom, payoutUnpriced, 5_000_000, 9_000_000),
		payoutTestPool(t, 3, apiUatom, payoutOther, 1000, 900),
	}, []*poolpayout.Holder{
		held(f.holder, true, map[string]int64{one: 1_000_000, two: 400}),
		held(f.second, true, map[string]int64{one: 1_500_000}),
		held(testAddress(t, 4), false, map[string]int64{one: 500_000}),
		held(testAddress(t, 5), true, map[string]int64{two: 600}),
		held(f.dust, true, map[string]int64{three: 3}),
		held(testAddress(t, 6), true, map[string]int64{three: 4_999_987}),
		held(testAddress(t, 7), false, map[string]int64{three: 10}),
	})

	database := isolatedAPIFixtureDB(t)
	require.NoError(t, dbpkg.MigrateModels(database))
	require.NoError(t, database.AutoMigrate(&tax.TaxableEvent{}, &ReportJob{}, &FailedTxFee{}, &FeeGrantUse{}, &BalanceBuild{}, &BalanceDay{}, &ValidatorKey{}, &ValidatorReportUsage{}, &ValidatorConsensus{}))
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
	return f
}

// load stores the payouts of every holder but the protected ones.
func (f *payoutFixture) load(t *testing.T, protected ...string) *poolpayout.Rollback {
	t.Helper()
	set := map[string]bool{}
	for _, a := range protected {
		set[a] = true
	}
	plan, err := poolpayout.BuildPlan(f.in, poolpayout.Selection{}, set, "protected")
	require.NoError(t, err)
	for _, r := range plan.Pools {
		require.True(t, r.OK(), r.Failures)
	}
	require.Equal(t, len(protected), plan.Protected)
	_, rb, err := poolpayout.Apply(t.Context(), f.db, plan, filepath.Join(f.dir, "rollback.json"))
	require.NoError(t, err)
	require.NotNil(t, rb)
	return rb
}

func (f *payoutFixture) undo(t *testing.T, rb *poolpayout.Rollback) {
	t.Helper()
	_, err := poolpayout.Undo(t.Context(), f.db, rb, false)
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
	f.load(t)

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
	f.undo(t, mustRollback(t, f))
	require.Equal(t, before, f.get(t, "/events", f.holder, from, to))
}

func mustRollback(t *testing.T, f *payoutFixture) *poolpayout.Rollback {
	t.Helper()
	rb, err := poolpayout.ReadRollback(filepath.Join(f.dir, "rollback.json"))
	require.NoError(t, err)
	return rb
}

// siteTables stands in for the site's own database, which the load has no
// connection to: were the tables beside the index they would still be left alone.
func (f *payoutFixture) siteTables(t *testing.T) []string {
	t.Helper()
	names := []string{"site_closed_periods", "site_saved_reports", "site_shared_reports", "site_close_journals", "site_scheduled_closes"}
	for _, name := range names {
		require.NoError(t, f.s.db.Exec("CREATE TABLE "+name+" (id int, addresses text, body text, updated_at timestamptz)").Error)
		for i, addr := range []string{f.holder, f.second, f.outsider} {
			require.NoError(t, f.s.db.Exec("INSERT INTO "+name+" VALUES (?, ?, 'as served', '2023-09-01T00:00:00Z')", i, addr).Error)
		}
	}
	return names
}

func TestPoolPayoutLeavesClosedPeriodsPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	names := f.siteTables(t)
	tables := f.tables(t, names...)
	// A period closed before the payout, for every wallet; one that covers
	// it, for a wallet whose close is on the protected list.
	outputs := func() map[string]map[string]string {
		return map[string]map[string]string{
			"holder":    f.outputs(t, f.holder, "2023-01-01", "2023-08-01"),
			"second":    f.outputs(t, f.second, "2023-01-01", "2023-08-01"),
			"outsider":  f.outputs(t, f.outsider, "2023-01-01", "2024-01-01"),
			"protected": f.outputs(t, f.second, "2023-01-01", "2024-01-01"),
		}
	}
	before := outputs()
	require.Contains(t, before["holder"]["/journal"], "2023-05-01")
	f.load(t, f.second)
	require.Equal(t, before, outputs())
	require.Equal(t, tables, f.tables(t, names...))
	require.NotEmpty(t, f.payoutRows(t, f.holder))
	require.Empty(t, f.payoutRows(t, f.second))
}

func TestPoolPayoutLeavesSavedAndSharedReportsPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.siteTables(t)
	before := f.tables(t, "site_saved_reports", "site_shared_reports")
	rb := f.load(t)
	require.Equal(t, before, f.tables(t, "site_saved_reports", "site_shared_reports"))
	f.undo(t, rb)
	require.Equal(t, before, f.tables(t, "site_saved_reports", "site_shared_reports"))
}

func TestPoolPayoutLeavesClosedJournalsPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.siteTables(t)
	before := f.tables(t, "site_close_journals")
	month := func(start, end string) string { return f.get(t, "/journal", f.holder, start, end) }
	closed := []string{month("2023-05-01", "2023-06-01"), month("2023-07-01", "2023-08-01")}
	payoutMonth := month("2023-08-01", "2023-09-01")
	f.load(t)
	require.Equal(t, closed, []string{month("2023-05-01", "2023-06-01"), month("2023-07-01", "2023-08-01")})
	require.Equal(t, before, f.tables(t, "site_close_journals"))
	require.NotEqual(t, payoutMonth, month("2023-08-01", "2023-09-01"), "the open payout month does gain the swap")
}

func TestPoolPayoutLeavesScheduledClosesPostgres(t *testing.T) {
	f := newPayoutFixture(t)
	f.siteTables(t)
	before := f.tables(t, "site_scheduled_closes")
	// A scheduled close works on a month after the payout.
	next := f.outputs(t, f.outsider, "2023-09-01", "2023-10-01")
	journal := f.get(t, "/income", f.holder, "2023-09-01", "2023-10-01")
	f.load(t)
	require.Equal(t, before, f.tables(t, "site_scheduled_closes"))
	require.Equal(t, next, f.outputs(t, f.outsider, "2023-09-01", "2023-10-01"))
	require.Equal(t, journal, f.get(t, "/income", f.holder, "2023-09-01", "2023-10-01"))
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
