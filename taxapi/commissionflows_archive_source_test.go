package taxapi

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	querytypes "github.com/cosmos/cosmos-sdk/types/query"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"
)

// fakeFlowArchive answers block and state requests the way an archive node
// does, from the request alone, so the same request always gets the same
// bytes. It can be slow, refuse the first try of some requests and count.
type fakeFlowArchive struct {
	hits     atomic.Int64
	flaky    bool
	seen     sync.Map
	inFlight atomic.Int64
	peak     atomic.Int64
}

var fakeArchiveDay0 = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// fakeArchiveLast is the last indexed block of day d.
func fakeArchiveLast(d int) (time.Time, heightTime) {
	day := fakeArchiveDay0.AddDate(0, 0, d)
	at := day.AddDate(0, 0, 1).Add(-time.Second).Add(123456789 * time.Nanosecond)
	return day, heightTime{Height: int64(1000 + 10*d), TimeStamp: at.Truncate(time.Microsecond)}
}

func fakeArchiveSeed(parts ...string) uint64 {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return binary.BigEndian.Uint64(sum[:8])
}

func (f *fakeFlowArchive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits.Add(1)
	now := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		p := f.peak.Load()
		if now <= p || f.peak.CompareAndSwap(p, now) {
			break
		}
	}
	q := r.URL.Query()
	id := r.URL.Path + "?" + q.Encode()
	seed := fakeArchiveSeed(id)
	time.Sleep(time.Duration(seed%4) * time.Millisecond)
	if _, again := f.seen.LoadOrStore(id, true); f.flaky && !again && seed%7 == 0 {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	height, _ := strconv.ParseInt(q.Get("height"), 10, 64)
	if r.URL.Path == "/block" {
		d := int(height-1000) / 10
		_, last := fakeArchiveLast(d)
		at := last.TimeStamp.Add(789 * time.Nanosecond)
		if height%10 == 1 {
			at = fakeArchiveDay0.AddDate(0, 0, d+1).Add(5 * time.Second)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":-1,"result":{"block":{"header":{"chain_id":"cosmoshub-4","height":"%d","time":%q},"data":{"txs":["%x"]}}}}`, height, at.Format(time.RFC3339Nano), seed)
		return
	}
	path, _ := strconv.Unquote(q.Get("path"))
	data, _ := hex.DecodeString(strings.TrimPrefix(q.Get("data"), "0x"))
	// A wallet whose seed is a multiple of three answers in two pages.
	page := func(addr string, key []byte) (first, more bool) {
		paged := fakeArchiveSeed(addr, path)%3 == 0
		return len(key) == 0, paged && len(key) == 0
	}
	next := func(more bool) *querytypes.PageResponse {
		if more {
			return &querytypes.PageResponse{NextKey: []byte("second")}
		}
		return &querytypes.PageResponse{}
	}
	var raw []byte
	switch path {
	case flowArchiveBalancesPath:
		var req banktypes.QueryAllBalancesRequest
		_ = req.Unmarshal(data)
		first, more := page(req.Address, req.Pagination.Key)
		res := banktypes.QueryAllBalancesResponse{Pagination: next(more)}
		if first {
			res.Balances = sdk.NewCoins(sdk.NewInt64Coin("uatom", int64(fakeArchiveSeed(req.Address, q.Get("height"))%1e9)), sdk.NewInt64Coin("ibc/other", 7))
		} else {
			res.Balances = sdk.NewCoins(sdk.NewInt64Coin("uatom", 11))
		}
		raw, _ = res.Marshal()
	case flowArchiveDelegationsPath:
		var req stakingtypes.QueryDelegatorDelegationsRequest
		_ = req.Unmarshal(data)
		first, more := page(req.DelegatorAddr, req.Pagination.Key)
		res := stakingtypes.QueryDelegatorDelegationsResponse{Pagination: next(more)}
		n := int(fakeArchiveSeed(req.DelegatorAddr, "delegations") % 3)
		if strings.HasPrefix(req.DelegatorAddr, "zero-") {
			n = 2
		}
		if !first {
			n = 1
		}
		for i := 0; i < n; i++ {
			v := fmt.Sprintf("validator-%d-%t", i, first)
			amount := int64(fakeArchiveSeed(req.DelegatorAddr, v, q.Get("height"))%1e8) + 1
			if strings.HasPrefix(req.DelegatorAddr, "zero-") && i == 0 {
				// A delegation whose shares are worth no tokens any more.
				amount = 0
			}
			res.DelegationResponses = append(res.DelegationResponses, stakingtypes.DelegationResponse{
				Delegation: stakingtypes.Delegation{DelegatorAddress: req.DelegatorAddr, ValidatorAddress: v, Shares: math.LegacyNewDec(amount)},
				Balance:    sdk.NewInt64Coin("uatom", amount),
			})
		}
		raw, _ = res.Marshal()
	case flowArchiveUnbondingsPath:
		var req stakingtypes.QueryDelegatorUnbondingDelegationsRequest
		_ = req.Unmarshal(data)
		first, more := page(req.DelegatorAddr, req.Pagination.Key)
		res := stakingtypes.QueryDelegatorUnbondingDelegationsResponse{Pagination: next(more)}
		if first && fakeArchiveSeed(req.DelegatorAddr, "unbonding")%2 == 0 {
			amount := math.NewInt(int64(fakeArchiveSeed(req.DelegatorAddr, "unbonding", q.Get("height"))%1e7) + 1)
			res.UnbondingResponses = append(res.UnbondingResponses, stakingtypes.UnbondingDelegation{
				DelegatorAddress: req.DelegatorAddr, ValidatorAddress: "validator-0-true",
				Entries: []stakingtypes.UnbondingDelegationEntry{{CreationHeight: 5, CompletionTime: fakeArchiveDay0, InitialBalance: amount, Balance: amount}},
			})
		}
		raw, _ = res.Marshal()
	default:
		http.Error(w, "unknown path", http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": -1, "result": map[string]any{"response": map[string]any{"code": 0, "height": q.Get("height"), "value": base64.StdEncoding.EncodeToString(raw)}}})
}

type fakeArchiveRead struct {
	addr string
	day  int
}

// fakeArchivePlan is the order a trace opens wallets in: many wallets over
// more days than the header cache holds, the days not in order, so headers
// are fetched, reused, dropped and fetched again.
func fakeArchivePlan(n int) []fakeArchiveRead {
	var plan []fakeArchiveRead
	for i := 0; i < n; i++ {
		plan = append(plan, fakeArchiveRead{addr: fmt.Sprintf("wallet-%03d", i), day: int(fakeArchiveSeed("day", strconv.Itoa(i)) % 23)})
	}
	return plan
}

// readFakeArchivePlan makes the plan's reads in order, as the trace does. With
// ahead above zero the requests of the next wallets are sent first, as the
// read-ahead does, and every fifth of them is released unread.
func readFakeArchivePlan(t *testing.T, a *flowArchive, plan []fakeArchiveRead, ahead int) (string, string) {
	t.Helper()
	var holdings []string
	for i, r := range plan {
		for j := i + 1; j <= i+ahead && j < len(plan); j++ {
			_, last := fakeArchiveLast(plan[j].day)
			keys := a.warmHoldingsAt(plan[j].addr, last.Height)
			if j%5 == 0 {
				a.forget(keys)
			}
		}
		day, last := fakeArchiveLast(r.day)
		h, err := a.holdingsAtBlock(r.addr, day, last, "uatom")
		require.NoError(t, err, "wallet %d", i)
		require.Equal(t, "archive_exact", h.Source.Kind)
		holdings = append(holdings, fmt.Sprintf("%s %s %v %v %+v", r.addr, h.Liquid, h.Staked, h.Unbonding, h.Source))
	}
	evidence, err := json.Marshal(a.evidence(nil))
	require.NoError(t, err)
	return strings.Join(holdings, "\n"), string(evidence)
}

// A delegation the chain lists at zero tokens is left out, as the index
// leaves it out, so a wallet's holdings read the same from either source.
func TestFlowArchiveHoldingsLeaveOutZeroDelegations(t *testing.T) {
	noArchiveBackoff(t)
	server := httptest.NewServer(&fakeFlowArchive{})
	defer server.Close()
	a, err := newFlowArchive(server.URL)
	require.NoError(t, err)
	day, last := fakeArchiveLast(3)
	h, err := a.holdingsAtBlock("zero-wallet", day, last, "uatom")
	require.NoError(t, err)
	require.Equal(t, "archive_exact", h.Source.Kind)
	require.NotEmpty(t, h.Source.ReceiptHashes)
	require.Len(t, h.Staked, 1, "the zero delegation is left out, the other kept")
	for v, amount := range h.Staked {
		require.False(t, amount.IsZero(), v)
	}
	cached, ok := a.cachedHoldings("zero-wallet", day)
	require.True(t, ok)
	require.Equal(t, h.Staked, cached.Staked)
}

func noArchiveBackoff(t *testing.T) {
	t.Helper()
	prev := flowArchiveBackoff
	flowArchiveBackoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() { flowArchiveBackoff = prev })
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

// The trace's archive reads return the same holdings and retain the same
// receipts, byte for byte and in the same order, whether each request is
// sent only when the trace asks (the path before this change), sent ahead
// and concurrently, or answered from the answers kept on disk.
func TestFlowArchiveAheadAndDiskLeaveHoldingsAndEvidenceUnchanged(t *testing.T) {
	noArchiveBackoff(t)
	plan := fakeArchivePlan(120)
	for _, flaky := range []bool{false, true} {
		fake := &fakeFlowArchive{flaky: flaky}
		server := httptest.NewServer(fake)
		serial, err := newFlowArchive(server.URL)
		require.NoError(t, err)
		wantHoldings, wantEvidence := readFakeArchivePlan(t, serial, plan, 0)
		require.EqualValues(t, 1, fake.peak.Load(), "the old path asks one request at a time")
		serialHits := fake.hits.Load()
		server.Close()

		dir := privateDir(t)
		// The answers kept on disk belong to one endpoint, so the run that
		// keeps them and the runs that reuse them ask the same address.
		var cur atomic.Pointer[fakeFlowArchive]
		shared := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cur.Load().ServeHTTP(w, r) }))
		for _, ahead := range []int{1, 8, 64} {
			fake := &fakeFlowArchive{flaky: flaky}
			server := httptest.NewServer(fake)
			url := server.URL
			if ahead == 64 {
				cur.Store(fake)
				url = shared.URL
			}
			a, err := newFlowArchive(url)
			require.NoError(t, err)
			o := CommissionArchiveOptions{Ahead: ahead, Rate: 5000}
			if ahead == 64 {
				o.CacheDir = dir
			}
			require.NoError(t, a.configure(o))
			holdings, evidence := readFakeArchivePlan(t, a, plan, 6)
			require.Equal(t, wantHoldings, holdings, "flaky %t ahead %d", flaky, ahead)
			require.Equal(t, wantEvidence, evidence, "flaky %t ahead %d", flaky, ahead)
			require.Equal(t, serial.headerReuses.Load(), a.headerReuses.Load(), "the header cache is hit and missed exactly as before")
			require.Positive(t, a.stats.aheadUsed.Load())
			if ahead > 1 {
				require.Greater(t, fake.peak.Load(), int64(1), "requests overlap")
			}
			require.LessOrEqual(t, fake.peak.Load(), int64(ahead+1), "never more in flight than allowed ahead plus the trace's own")
			a.ahead.mu.Lock()
			held := len(a.ahead.jobs)
			a.ahead.mu.Unlock()
			require.LessOrEqual(t, held, 2*23+6*3, "answers the trace took or released are not kept")
			server.Close()
		}

		// A second run over the kept answers asks the archive nothing.
		fake = &fakeFlowArchive{}
		cur.Store(fake)
		server = shared
		for _, ahead := range []int{0, 8} {
			a, err := newFlowArchive(server.URL)
			require.NoError(t, err)
			require.NoError(t, a.configure(CommissionArchiveOptions{Ahead: ahead, CacheDir: dir}))
			holdings, evidence := readFakeArchivePlan(t, a, plan, 6)
			require.Equal(t, wantHoldings, holdings)
			require.Equal(t, wantEvidence, evidence)
			require.Zero(t, fake.hits.Load(), "flaky %t ahead %d: every answer came from disk", flaky, ahead)
			require.Zero(t, a.callAttempts.Load())
			require.Positive(t, a.stats.diskHits.Load())
		}
		server.Close()
		require.Positive(t, serialHits)
	}
}

func TestFlowArchiveDiskKeepsOnlyCompleteAnswersAndChecksThem(t *testing.T) {
	noArchiveBackoff(t)
	dir := privateDir(t)
	good := balancesAnswer(t, 123)
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(good)
	}))
	defer server.Close()
	d, err := newFlowArchiveDisk(dir, server.URL)
	require.NoError(t, err)
	q := balancesQuery(123)
	key := flowArchiveKey("abci_query", q)
	unknown := map[string][]string{"path": {strconv.Quote("/abci")}, "height": {"123"}, "data": {"0x00"}}
	require.False(t, d.put(flowArchiveKey("abci_query", unknown), "abci_query", unknown, good), "an answer to a path with no known response is not kept")
	value := balancesValue(t)
	for name, bad := range map[string]json.RawMessage{
		"undecodable":    abciQueryAnswer(t, 0, "123", "AA==", nil),
		"error answer":   abciQueryAnswer(t, 0, "123", value, map[string]any{"code": -32603, "message": "unavailable"}),
		"failed query":   abciQueryAnswer(t, 38, "123", value, nil),
		"another height": abciQueryAnswer(t, 0, "124", value, nil),
		"no state":       abciQueryAnswer(t, 0, "123", "", nil),
		"not base64":     abciQueryAnswer(t, 0, "123", "!", nil),
		"not an answer":  json.RawMessage(`<html>busy</html>`),
	} {
		require.False(t, d.put(key, "abci_query", q, bad), name)
		require.False(t, d.has(key), name)
	}
	require.True(t, d.put(key, "abci_query", q, good))
	raw, ok := d.get(key, "abci_query", q)
	require.True(t, ok)
	require.Equal(t, string(good), string(raw))
	// A file kept before answers were decoded is removed when read.
	stale := `{"result":{"response":{"code":0,"height":"123","value":"AA=="}}}`
	sum := sha256.Sum256([]byte(stale))
	var kept bytes.Buffer
	z := gzip.NewWriter(&kept)
	require.NoError(t, json.NewEncoder(z).Encode(flowArchiveDiskEntry{Key: key, SHA256: hex.EncodeToString(sum[:]), Response: stale}))
	require.NoError(t, z.Close())
	saved, err := os.ReadFile(d.path(key))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(d.path(key), kept.Bytes(), 0o600))
	_, ok = d.get(key, "abci_query", q)
	require.False(t, ok)
	require.False(t, d.has(key), "an undecodable answer on disk is removed")
	require.NoError(t, os.WriteFile(d.path(key), saved, 0o600))
	// The same bytes under another request's name are not that request's answer.
	other := balancesQuery(124)
	otherKey := flowArchiveKey("abci_query", other)
	require.NoError(t, os.MkdirAll(filepath.Dir(d.path(otherKey)), 0o700))
	body, err := os.ReadFile(d.path(key))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(d.path(otherKey), body, 0o600))
	_, ok = d.get(otherKey, "abci_query", other)
	require.False(t, ok)
	require.False(t, d.has(otherKey), "a file that is not its request's answer is removed")
	// A damaged file is removed and the request goes to the archive again.
	require.NoError(t, os.WriteFile(d.path(key), body[:len(body)/2], 0o600))
	a, err := newFlowArchive(server.URL)
	require.NoError(t, err)
	require.NoError(t, a.configure(CommissionArchiveOptions{CacheDir: dir}))
	var out json.RawMessage
	require.NoError(t, a.getJSON("abci_query", q, &out))
	require.Equal(t, string(good), string(out))
	require.EqualValues(t, 1, hits.Load())
	require.NoError(t, a.getJSON("abci_query", q, &out))
	require.EqualValues(t, 1, hits.Load(), "the rewritten answer is used")
	// Another endpoint never reads this one's answers.
	other2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(good)
	}))
	defer other2.Close()
	b, err := newFlowArchive(other2.URL)
	require.NoError(t, err)
	require.NoError(t, b.configure(CommissionArchiveOptions{CacheDir: dir}))
	require.NoError(t, b.getJSON("abci_query", q, &out))
	require.EqualValues(t, 2, hits.Load(), "a second endpoint asks its own archive")
	names, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, names, 2)
	for _, n := range names {
		require.NotContains(t, n.Name(), "127.0.0.1", "the endpoint is never written")
	}

	_, err = newFlowArchiveDisk(filepath.Join(dir, "missing"), server.URL)
	require.Error(t, err)
	open := t.TempDir()
	require.NoError(t, os.Chmod(open, 0o755))
	_, err = newFlowArchiveDisk(open, server.URL)
	require.Error(t, err, "a directory others can read is refused")
}

func balancesQuery(height int64) map[string][]string {
	return map[string][]string{"path": {strconv.Quote(flowArchiveBalancesPath)}, "height": {strconv.FormatInt(height, 10)}, "data": {"0x00"}}
}

// balancesAnswer is an archive's complete answer to a balances query at
// height.
func balancesAnswer(t *testing.T, height int64) json.RawMessage {
	t.Helper()
	return abciQueryAnswer(t, 0, strconv.FormatInt(height, 10), balancesValue(t), nil)
}

// balancesValue is an encoded balances response.
func balancesValue(t *testing.T) string {
	t.Helper()
	resp := banktypes.QueryAllBalancesResponse{Balances: sdk.NewCoins(sdk.NewInt64Coin("uatom", 1234))}
	raw, err := resp.Marshal()
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}

// abciQueryAnswer is an abci_query answer with the given code, height and value,
// carrying rpcErr as its error when it is not nil.
func abciQueryAnswer(t *testing.T, code uint32, height, value string, rpcErr map[string]any) json.RawMessage {
	t.Helper()
	body := map[string]any{"result": map[string]any{"response": map[string]any{"code": code, "height": height, "value": value}}}
	if rpcErr != nil {
		body["error"] = rpcErr
	}
	out, err := json.Marshal(body)
	require.NoError(t, err)
	return out
}

// An answer whose state is not the response its query names is never kept,
// so a later run that shares the cache asks the endpoint again and gets its
// answer.
func TestFlowArchiveDiskRefusesUndecodableState(t *testing.T) {
	noArchiveBackoff(t)
	dir := privateDir(t)
	var badHits, goodHits atomic.Int64
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badHits.Add(1)
		_, _ = w.Write([]byte(`{"result":{"response":{"code":0,"height":"123","value":"AA=="}}}`))
	}))
	defer bad.Close()
	answer := balancesAnswer(t, 123)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		goodHits.Add(1)
		_, _ = w.Write(answer)
	}))
	defer good.Close()
	d, err := newFlowArchiveDisk(dir, "one-endpoint")
	require.NoError(t, err)
	read := func(origin string) (banktypes.QueryAllBalancesResponse, error) {
		a, err := newFlowArchive(origin)
		require.NoError(t, err)
		a.disk = d
		var out banktypes.QueryAllBalancesResponse
		return out, a.query(flowRowsHolder, 123, flowArchiveBalancesPath, &banktypes.QueryAllBalancesRequest{Address: flowRowsHolder}, &out)
	}
	_, err = read(bad.URL)
	require.Error(t, err)
	out, err := read(good.URL)
	require.NoError(t, err)
	require.EqualValues(t, 1, goodHits.Load())
	require.Equal(t, "1234uatom", out.Balances.String())
	_, err = read(bad.URL)
	require.NoError(t, err, "the good answer is kept and served")
	require.EqualValues(t, 1, badHits.Load())
}

// An answer that is not a complete answer at the height asked is never taken
// from a request sent ahead: the trace asks for it itself and judges it.
func TestFlowArchiveAheadLeavesBadAnswersToTheTrace(t *testing.T) {
	noArchiveBackoff(t)
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"result":{"response":{"code":38,"height":"123","value":""}}}`))
	}))
	defer server.Close()
	a, err := newFlowArchive(server.URL)
	require.NoError(t, err)
	require.NoError(t, a.configure(CommissionArchiveOptions{Ahead: 4, CacheDir: privateDir(t)}))
	q := balancesQuery(123)
	key := a.warm("abci_query", q)
	require.Eventually(t, func() bool { return a.stats.aheadFailed.Load() == 1 }, 5*time.Second, time.Millisecond)
	_, ok := a.taken(key)
	require.False(t, ok)
	require.False(t, a.disk.has(key))
	var out json.RawMessage
	require.NoError(t, a.getJSON("abci_query", q, &out))
	require.Contains(t, string(out), `"code":38`)
	require.EqualValues(t, 2, hits.Load())
	require.False(t, a.disk.has(key), "a failed query is not kept")
}

func TestFlowArchivePacesEveryRequest(t *testing.T) {
	fake := &fakeFlowArchive{}
	server := httptest.NewServer(fake)
	defer server.Close()
	a, err := newFlowArchive(server.URL)
	require.NoError(t, err)
	require.NoError(t, a.configure(CommissionArchiveOptions{Rate: 40, Ahead: 32}))
	began := time.Now()
	const n = 60
	for i := 0; i < n; i++ {
		_, last := fakeArchiveLast(0)
		a.warm("abci_query", mustStateQuery(t, fmt.Sprintf("wallet-%d", i), last.Height))
	}
	require.Eventually(t, func() bool {
		return a.stats.aheadSent.Load() == n && fake.inFlight.Load() == 0 && fake.hits.Load() == n
	}, 10*time.Second, 5*time.Millisecond)
	// Sixty requests at forty a second with thirty-two allowed at once: the
	// first thirty-two may go together, the rest wait their turn.
	require.GreaterOrEqual(t, time.Since(began), time.Duration(float64(n-32)/40*float64(time.Second))-50*time.Millisecond)
	require.Positive(t, a.stats.paceNanos.Load())
}

func mustStateQuery(t *testing.T, addr string, height int64) map[string][]string {
	t.Helper()
	q, err := flowArchiveStateQuery(flowArchiveBalancesPath, height, flowArchiveBalancesRequest(addr, nil))
	require.NoError(t, err)
	return q
}

func TestCommissionArchiveOptionBounds(t *testing.T) {
	o := CommissionFlowBuildOptions{Version: "v", Build: "b", AsOf: flowTestStart, ArchiveRPC: "http://archive.invalid"}
	require.NoError(t, o.validate())
	o.Archive = CommissionArchiveOptions{Rate: 2.5, Ahead: maxCommissionArchiveAhead}
	require.NoError(t, o.validate())
	o.Archive.Ahead++
	require.Error(t, o.validate())
	o.Archive = CommissionArchiveOptions{Rate: -1}
	require.Error(t, o.validate())
	o.Archive = CommissionArchiveOptions{Ahead: 4}
	o.ArchiveRPC = ""
	require.Error(t, o.validate(), "archive tuning without an archive is a mistake in the command")
}
