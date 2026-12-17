package taxapi

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/kv"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
)

var ubdAt = time.Date(2026, 12, 17, 16, 17, 2, 0, time.UTC)

func ubdRead(entries []unbondingCalEntry, pool, notBonded int64) *unbondingRead {
	return &unbondingRead{Height: 100, BlockTime: ubdAt, ReadAt: ubdAt.Add(time.Second), Records: len(entries), Entries: entries,
		Pool: big.NewInt(pool), NotBondedTokens: big.NewInt(notBonded), Validators: 3, NotBondedValidators: 1}
}

func TestUnbondingCalendarSumsByCompletionDay(t *testing.T) {
	entries := []unbondingCalEntry{
		{ubdAt.Add(time.Hour), big.NewInt(1_000_000)},
		{ubdAt.Add(2 * time.Hour), big.NewInt(500_000)},
		{time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), big.NewInt(7)},
		{time.Date(2027, 1, 6, 23, 59, 59, 0, time.UTC), big.NewInt(3_000_000)},
		{ubdAt.Add(21*24*time.Hour - time.Minute), big.NewInt(40)},
		{ubdAt.Add(-time.Minute), big.NewInt(9)},
	}
	d, err := buildUnbondingCalendar(ubdRead(entries, 4_500_056+5, 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Days) != unbondingWindowDays || d.Days[0].Date != "2026-12-17" || d.Days[20].Date != "2027-01-06" {
		t.Fatalf("days %d from %s to %s", len(d.Days), d.Days[0].Date, d.Days[len(d.Days)-1].Date)
	}
	if d.Days[0].Atom != "1.500000" || d.Days[0].Entries != 2 || d.Days[1].Atom != "0.000007" || d.Days[20].Atom != "3.000000" {
		t.Fatalf("day sums %+v %+v %+v", d.Days[0], d.Days[1], d.Days[20])
	}
	if d.After != "0.000040" || d.Due != "0.000009" || d.Window != "4.500007" || d.Total != "4.500056" {
		t.Fatalf("after %s due %s window %s total %s", d.After, d.Due, d.Window, d.Total)
	}
	if !d.Check.Balanced || d.Check.Difference != "0.000000" || d.Height != 100 || d.AsOf != "2026-12-17T16:17:02Z" {
		t.Fatalf("check %+v height %d as_of %s", d.Check, d.Height, d.AsOf)
	}
}

// A read is refused unless the not-bonded pool equals every unbonding entry
// plus the not-bonded validators' tokens, to the uatom.
func TestUnbondingCalendarRefusesAnUnbalancedRead(t *testing.T) {
	entries := []unbondingCalEntry{{ubdAt.Add(time.Hour), big.NewInt(480_951_900)}}
	if _, err := buildUnbondingCalendar(ubdRead(entries, 480_951_900+10, 10)); err != nil {
		t.Fatal(err)
	}
	for _, pool := range []int64{480_951_900 + 9, 480_951_900 + 11, 10} {
		if _, err := buildUnbondingCalendar(ubdRead(entries, pool, 10)); err == nil || !strings.Contains(err.Error(), "does not balance") {
			t.Fatalf("pool %d: %v", pool, err)
		}
	}
}

type fakeUnbondingSource struct {
	reads []*unbondingRead
	errs  []error
	n     int
}

func (f *fakeUnbondingSource) read() (*unbondingRead, error) {
	i := f.n
	f.n++
	if i < len(f.errs) && f.errs[i] != nil {
		return nil, f.errs[i]
	}
	if i < len(f.reads) {
		return f.reads[i], nil
	}
	return f.reads[len(f.reads)-1], nil
}

func TestUnbondingCalendarCachesRetriesAndKeepsTheLastBalancedRead(t *testing.T) {
	good := ubdRead([]unbondingCalEntry{{ubdAt.Add(time.Hour), big.NewInt(5)}}, 15, 10)
	bad := ubdRead([]unbondingCalEntry{{ubdAt.Add(time.Hour), big.NewInt(6)}}, 15, 10)
	now := ubdAt
	src := &fakeUnbondingSource{reads: []*unbondingRead{bad, good}}
	c := &unbondingCalendar{src: src, now: func() time.Time { return now }}
	d, err := c.current()
	if err != nil || d.Days[0].Atom != "0.000005" || src.n != 2 {
		t.Fatalf("first read: %v reads %d", err, src.n)
	}
	now = now.Add(5 * time.Minute)
	if _, err := c.current(); err != nil || src.n != 2 {
		t.Fatalf("cached read: %v reads %d", err, src.n)
	}
	src.reads, src.errs, src.n = []*unbondingRead{bad}, nil, 0
	now = now.Add(10 * time.Minute)
	if d, err := c.current(); err != nil || d.Days[0].Atom != "0.000005" || src.n != unbondingTries {
		t.Fatalf("kept read: %v reads %d", err, src.n)
	}
	now = now.Add(unbondingKeepFor)
	if _, err := c.current(); err == nil || !strings.Contains(err.Error(), "does not balance") {
		t.Fatalf("stale read served: %v", err)
	}
}

func TestUnbondingRoute(t *testing.T) {
	src := &fakeUnbondingSource{reads: []*unbondingRead{ubdRead([]unbondingCalEntry{{ubdAt.Add(time.Hour), big.NewInt(5)}}, 15, 10)}}
	s := &Server{unbonding: &unbondingCalendar{src: src, now: func() time.Time { return ubdAt }}}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/staking/unbonding", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Days  []unbondingDay `json:"days"`
		Total string         `json:"total_atom"`
		Check struct {
			Balanced bool `json:"balanced"`
		} `json:"check"`
		Method map[string]string `json:"method"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Days) != 21 || out.Total != "0.000005" || !out.Check.Balanced || out.Method["check"] == "" {
		t.Fatalf("%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "cosmos1") || strings.Contains(rec.Body.String(), "cosmosvaloper") {
		t.Fatal("the answer names an address")
	}
	down := &fakeUnbondingSource{reads: src.reads, errs: []error{errors.New("down"), errors.New("down"), errors.New("down")}}
	empty := &Server{unbonding: &unbondingCalendar{src: down, now: func() time.Time { return ubdAt }}}
	rec = httptest.NewRecorder()
	empty.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/staking/unbonding", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d with no balanced read", rec.Code)
	}
	rec = httptest.NewRecorder()
	(&Server{}).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/staking/unbonding", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d with no node", rec.Code)
	}
}

// fakeUnbondingRPC answers the four reads the calendar makes, as our node does.
// One record belongs to a validator the validator list no longer names.
func fakeUnbondingRPC(t *testing.T, height int64, pool int64) *httptest.Server {
	t.Helper()
	ubd := []stakingtypes.UnbondingDelegation{
		{DelegatorAddress: "d1", ValidatorAddress: "v1", Entries: []stakingtypes.UnbondingDelegationEntry{
			{CompletionTime: ubdAt.Add(time.Hour), Balance: sdkmath.NewInt(2_000_000), InitialBalance: sdkmath.NewInt(2_000_000)},
			{CompletionTime: ubdAt.Add(50 * time.Hour), Balance: sdkmath.NewInt(3), InitialBalance: sdkmath.NewInt(3)},
		}},
		{DelegatorAddress: "d2", ValidatorAddress: "gone", Entries: []stakingtypes.UnbondingDelegationEntry{
			{CompletionTime: ubdAt.Add(30 * time.Hour), Balance: sdkmath.NewInt(480_951_900), InitialBalance: sdkmath.NewInt(480_951_900)},
		}},
	}
	var pairs kv.Pairs
	for i, u := range ubd {
		bz, err := u.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		pairs.Pairs = append(pairs.Pairs, kv.Pair{Key: []byte{0x32, byte(i)}, Value: bz})
	}
	store, err := pairs.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	vals := []stakingtypes.Validator{{OperatorAddress: "v1", Status: stakingtypes.Bonded, Tokens: sdkmath.NewInt(900)},
		{OperatorAddress: "v2", Status: stakingtypes.Unbonded, Tokens: sdkmath.NewInt(70)}}
	abci := func(w http.ResponseWriter, h int64, v []byte) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"response": map[string]any{"code": 0, "height": ubdItoa(h), "value": base64.StdEncoding.EncodeToString(v)}}})
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/header":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"header": map[string]any{"height": ubdItoa(height), "time": ubdAt.Format(time.RFC3339Nano)}}})
		case "/abci_query":
			path := strings.Trim(q.Get("path"), `"`)
			if path != "/store/staking/subspace" && q.Get("height") != ubdItoa(height) {
				t.Errorf("%s asked at height %q", path, q.Get("height"))
			}
			switch path {
			case "/store/staking/subspace":
				if q.Get("data") != "0x"+hex.EncodeToString([]byte{0x32}) {
					t.Errorf("subspace prefix %s", q.Get("data"))
				}
				abci(w, height, store)
			case "/cosmos.staking.v1beta1.Query/Pool":
				bz, _ := proto.Marshal(&stakingtypes.QueryPoolResponse{Pool: stakingtypes.Pool{NotBondedTokens: sdkmath.NewInt(pool), BondedTokens: sdkmath.NewInt(900)}})
				abci(w, height, bz)
			case "/cosmos.staking.v1beta1.Query/Validators":
				bz, _ := proto.Marshal(&stakingtypes.QueryValidatorsResponse{Validators: vals})
				abci(w, height, bz)
			default:
				http.Error(w, "unknown path", http.StatusBadRequest)
			}
		default:
			http.NotFound(w, r)
		}
	}))
}

func ubdItoa(v int64) string { return big.NewInt(v).String() }

// The store read counts a record whose validator is no longer listed, and the
// pool balances only with it.
func TestUnbondingNodeReadsEveryStoreRecord(t *testing.T) {
	const height = 34374355
	srv := fakeUnbondingRPC(t, height, 2_000_000+3+480_951_900+70)
	defer srv.Close()
	n, err := newUnbondingNode(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	r, err := n.read()
	if err != nil {
		t.Fatal(err)
	}
	if r.Height != height || r.Records != 2 || len(r.Entries) != 3 || r.Validators != 2 || r.NotBondedValidators != 1 || r.NotBondedTokens.Int64() != 70 {
		t.Fatalf("read %+v", r)
	}
	d, err := buildUnbondingCalendar(r)
	if err != nil {
		t.Fatal(err)
	}
	if d.Days[0].Atom != "2.000000" || d.Days[1].Atom != "480.951900" || d.Days[2].Atom != "0.000003" || d.Total != "482.951903" {
		t.Fatalf("days %+v total %s", d.Days[:3], d.Total)
	}
	short := fakeUnbondingRPC(t, height, 2_000_000+3+70)
	defer short.Close()
	n2, _ := newUnbondingNode(short.URL)
	r2, err := n2.read()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildUnbondingCalendar(r2); err == nil {
		t.Fatal("a pool short of the removed validator's record balanced")
	}
}

// TestUnbondingLiveNode reads our own node when TAX_UNBONDING_LIVE_RPC names
// its CometBFT RPC, and fails unless the read balances to the uatom.
func TestUnbondingLiveNode(t *testing.T) {
	origin := os.Getenv("TAX_UNBONDING_LIVE_RPC")
	if origin == "" {
		t.Skip("TAX_UNBONDING_LIVE_RPC not set")
	}
	n, err := newUnbondingNode(origin)
	if err != nil {
		t.Fatal(err)
	}
	var d *unbondingCalendarData
	for try := 1; try <= unbondingTries; try++ {
		r, err := n.read()
		if err != nil {
			t.Fatal(err)
		}
		if d, err = buildUnbondingCalendar(r); err == nil {
			break
		}
		t.Logf("try %d: %v", try, err)
	}
	if d == nil {
		t.Fatal("no balanced read")
	}
	t.Logf("height %d at %s: records %d entries %d; not-bonded pool %s = unbonding entries %s + not-bonded validator tokens %s (%d of %d validators), difference %s",
		d.Height, d.AsOf, d.Records, d.EntriesN, d.Check.NotBondedPool, d.Check.UnbondingEntries, d.Check.NotBondedValidators,
		d.Check.NotBondedValidatorsN, d.Check.Validators, d.Check.Difference)
	t.Logf("window %s after %s due %s total %s", d.Window, d.After, d.Due, d.Total)
	for _, day := range d.Days {
		t.Logf("%s %s ATOM (%d entries)", day.Date, day.Atom, day.Entries)
	}
}
