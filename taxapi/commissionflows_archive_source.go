package taxapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	querytypes "github.com/cosmos/cosmos-sdk/types/query"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/jackc/pgx/v5/pgconn"
)

// The archive answers a fixed height of a finished chain, so the bytes it
// returns for one request do not depend on when it is asked. Everything here
// only changes when and how often a request is sent: the trace still makes
// every archive read itself, in its own order, through the same code, and
// retains the bytes it used as evidence.

// CommissionArchiveOptions tunes how archive requests are sent. Results do
// not depend on any of them.
type CommissionArchiveOptions struct {
	// Rate caps this process's archive requests a second, sent ahead or by
	// the trace. Zero does not pace.
	Rate float64
	// Ahead is how many requests may be in flight ahead of the trace. Zero
	// sends each request only when the trace asks.
	Ahead int
	// CacheDir, when set, keeps every good answer in this private directory
	// and answers a repeated request from it.
	CacheDir string
}

func (o CommissionArchiveOptions) validate() error {
	if o.Rate < 0 || o.Ahead < 0 || o.Ahead > maxCommissionArchiveAhead {
		return fmt.Errorf("commission archive rate must not be negative and requests ahead must be 0 to %d", maxCommissionArchiveAhead)
	}
	return nil
}

const maxCommissionArchiveAhead = 64

// flowArchiveAheadBytes bounds the answers held for the trace to take.
const flowArchiveAheadBytes = 128 << 20

// flowSourceUnavailableError is an outage of a source the trace reads, not an
// answer from it. A trace that ends on one stores nothing.
type flowSourceUnavailableError struct{ msg string }

func (e *flowSourceUnavailableError) Error() string { return e.msg }

// flowSourceUnavailable reports whether err is an outage of the archive, of
// our own node or of the index database rather than a finding about the
// chain or the accounts.
func flowSourceUnavailable(err error) bool {
	var u *flowSourceUnavailableError
	return errors.As(err, &u) || nodeOutage(err) || flowDatabaseUnavailable(err)
}

// flowDatabaseUnavailable reports whether err says the index database could
// not answer just now, rather than answering: a deadline (ours, a statement
// or lock timeout, or a cancelled read), a connection that failed or dropped,
// or a server that is shutting down, starting up or out of resources. Reads
// over a finished window return the same rows once the database answers, so
// none of these is a finding. A deterministic one (a read that always runs
// past its deadline) ends every run the same way; the run exits non-zero and
// the driver's bounded restart decides, instead of an immutable error row.
func flowDatabaseUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) || pgconn.Timeout(err) {
		return true
	}
	// A connection the server closed part way through an answer (a backend
	// killed without a goodbye) reaches the trace as a bare EOF from pgx.
	// Nothing else in a trace carries one: an archive answer that does not
	// decode becomes its own error with no cause attached, and a node answer
	// cut short is already an interrupted read.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		code := state.SQLState()
		if len(code) != 5 {
			return false
		}
		switch code[:2] {
		case "08", "53", "57", "58":
			// Connection exception, insufficient resources, operator
			// intervention (statement timeout, cancel, shutdown), system
			// error.
			return true
		}
		switch code {
		case "40P01", "55P03", "40001", "25P03", "25P04":
			// Deadlock, lock timeout and serialization failure (flowRead
			// already retried them), idle and transaction timeouts.
			return true
		}
		return false
	}
	// A failure pgx made itself below a server answer: connecting, or the
	// connection breaking during a read.
	var pg interface{ SafeToRetry() bool }
	if errors.As(err, &pg) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// flowArchiveKey names one request: the chain, the method and the whole query.
func flowArchiveKey(method string, q url.Values) string {
	sum := sha256.Sum256([]byte(apiHubChainID + "\n" + method + "\n" + q.Encode()))
	return hex.EncodeToString(sum[:])
}

func flowArchiveHeaderQuery(height int64) url.Values {
	return url.Values{"height": {strconv.FormatInt(height, 10)}}
}

func flowArchiveStateQuery(path string, height int64, request flowProtoRequest) (url.Values, error) {
	data, err := request.Marshal()
	if err != nil {
		return nil, err
	}
	return url.Values{"path": {strconv.Quote(path)}, "height": {strconv.FormatInt(height, 10)}, "data": {"0x" + hex.EncodeToString(data)}}, nil
}

const (
	flowArchiveBalancesPath    = "/cosmos.bank.v1beta1.Query/AllBalances"
	flowArchiveDelegationsPath = "/cosmos.staking.v1beta1.Query/DelegatorDelegations"
	flowArchiveUnbondingsPath  = "/cosmos.staking.v1beta1.Query/DelegatorUnbondingDelegations"
)

func flowArchivePage(key []byte) *querytypes.PageRequest {
	return &querytypes.PageRequest{Key: key, Limit: 1000}
}

func flowArchiveBalancesRequest(addr string, key []byte) *banktypes.QueryAllBalancesRequest {
	return &banktypes.QueryAllBalancesRequest{Address: addr, Pagination: flowArchivePage(key)}
}

func flowArchiveDelegationsRequest(addr string, key []byte) *stakingtypes.QueryDelegatorDelegationsRequest {
	return &stakingtypes.QueryDelegatorDelegationsRequest{DelegatorAddr: addr, Pagination: flowArchivePage(key)}
}

func flowArchiveUnbondingsRequest(addr string, key []byte) *stakingtypes.QueryDelegatorUnbondingDelegationsRequest {
	return &stakingtypes.QueryDelegatorUnbondingDelegationsRequest{DelegatorAddr: addr, Pagination: flowArchivePage(key)}
}

// flowArchiveResponses is the response message of each state query path the
// commission archive sends.
var flowArchiveResponses = map[string]func() flowProtoResponse{
	flowArchiveBalancesPath:    func() flowProtoResponse { return &banktypes.QueryAllBalancesResponse{} },
	flowArchiveDelegationsPath: func() flowProtoResponse { return &stakingtypes.QueryDelegatorDelegationsResponse{} },
	flowArchiveUnbondingsPath:  func() flowProtoResponse { return &stakingtypes.QueryDelegatorUnbondingDelegationsResponse{} },
}

// flowArchiveGoodAnswer reports whether raw is a complete answer to the
// request at the height it names: the only kind kept on disk. A state answer
// is good only when its value decodes as the response its query path names,
// so an answer the query would refuse is never kept or served from disk. An
// error answer, or one to a path with no known response, is never kept, so a
// later run asks again.
func flowArchiveGoodAnswer(method string, q url.Values, raw []byte) bool {
	height := q.Get("height")
	switch method {
	case "block":
		h, err := strconv.ParseInt(height, 10, 64)
		if err != nil {
			return false
		}
		_, err = flowArchiveHeader(string(raw), h)
		return err == nil
	case "abci_query":
		var body struct {
			Error  json.RawMessage
			Result struct {
				Response struct {
					Code   uint32 `json:"code"`
					Height string `json:"height"`
					Value  string `json:"value"`
				} `json:"response"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || (len(body.Error) > 0 && string(body.Error) != "null") {
			return false
		}
		r := body.Result.Response
		if r.Code != 0 || r.Height != height || r.Value == "" {
			return false
		}
		value, err := base64.StdEncoding.DecodeString(r.Value)
		if err != nil || len(value) == 0 {
			return false
		}
		path, err := strconv.Unquote(q.Get("path"))
		if err != nil {
			return false
		}
		response, ok := flowArchiveResponses[path]
		return ok && response().Unmarshal(value) == nil
	}
	return false
}

// flowArchiveDisk keeps good answers in a private directory, one file per
// request. A file that does not hold exactly a good answer to its request is
// removed and the request is sent again.
type flowArchiveDisk struct {
	dir string
}

// flowArchiveDiskSpace names the cache subdirectory for one archive
// endpoint: a digest of its origin and path, so answers from one endpoint
// are never served as another's and the endpoint itself is never written.
func flowArchiveDiskSpace(origin string) string {
	sum := sha256.Sum256([]byte("commission-archive-cache/v1\n" + origin))
	return "endpoint-" + hex.EncodeToString(sum[:8])
}

type flowArchiveDiskEntry struct {
	Key      string
	SHA256   string
	Response string
}

func newFlowArchiveDisk(dir, origin string) (*flowArchiveDisk, error) {
	st, err := os.Stat(dir)
	if err != nil || !filepath.IsAbs(dir) || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("commission archive cache directory must be an existing absolute private directory")
	}
	space := filepath.Join(dir, flowArchiveDiskSpace(origin))
	if err := os.Mkdir(space, 0o700); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("commission archive cache directory could not be prepared")
	}
	if st, err := os.Lstat(space); err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("commission archive cache directory must be an existing absolute private directory")
	}
	return &flowArchiveDisk{dir: space}, nil
}

func (d *flowArchiveDisk) path(key string) string {
	return filepath.Join(d.dir, key[:2], key+".json.gz")
}

func (d *flowArchiveDisk) has(key string) bool {
	_, err := os.Stat(d.path(key))
	return err == nil
}

func (d *flowArchiveDisk) get(key, method string, q url.Values) (json.RawMessage, bool) {
	f, err := os.Open(d.path(key))
	if err != nil {
		return nil, false
	}
	defer f.Close()
	var e flowArchiveDiskEntry
	bad := func() (json.RawMessage, bool) {
		_ = os.Remove(d.path(key))
		return nil, false
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		return bad()
	}
	if err := json.NewDecoder(z).Decode(&e); err != nil {
		return bad()
	}
	if _, err := io.Copy(io.Discard, z); err != nil {
		return bad()
	}
	sum := sha256.Sum256([]byte(e.Response))
	if e.Key != key || e.SHA256 != hex.EncodeToString(sum[:]) || !flowArchiveGoodAnswer(method, q, []byte(e.Response)) {
		return bad()
	}
	return json.RawMessage(e.Response), true
}

func (d *flowArchiveDisk) put(key, method string, q url.Values, raw json.RawMessage) bool {
	if !flowArchiveGoodAnswer(method, q, raw) {
		return false
	}
	sum := sha256.Sum256(raw)
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if err := json.NewEncoder(z).Encode(flowArchiveDiskEntry{Key: key, SHA256: hex.EncodeToString(sum[:]), Response: string(raw)}); err != nil {
		return false
	}
	if err := z.Close(); err != nil {
		return false
	}
	dir := filepath.Dir(d.path(key))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	tmp, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return false
	}
	_, werr := tmp.Write(buf.Bytes())
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), d.path(key)) != nil {
		_ = os.Remove(tmp.Name())
		return false
	}
	return true
}

const (
	flowWarmQueued = iota
	flowWarmRunning
	flowWarmDone
)

// flowArchiveWarm is one request sent ahead of the trace.
type flowArchiveWarm struct {
	state int
	done  chan struct{}
	raw   json.RawMessage
}

// flowArchiveAhead holds requests sent ahead until the trace asks for them.
type flowArchiveAhead struct {
	mu    sync.Mutex
	jobs  map[string]*flowArchiveWarm
	order []string
	bytes int
	sem   chan struct{}
}

// flowArchiveStats counts what became of archive requests. It is telemetry.
type flowArchiveStats struct {
	aheadSent    atomic.Int64
	aheadFailed  atomic.Int64
	aheadUsed    atomic.Int64
	aheadDropped atomic.Int64
	diskHits     atomic.Int64
	diskWrites   atomic.Int64
	inlineNanos  atomic.Int64
	sendNanos    atomic.Int64
	paceNanos    atomic.Int64
	retryNanos   atomic.Int64
}

func (a *flowArchive) configure(o CommissionArchiveOptions) error {
	if err := o.validate(); err != nil {
		return err
	}
	if o.Rate > 0 {
		// At most a second's worth is sent at once, so several jobs
		// that each keep their own rate stay near the sum of them.
		a.pace = newTokenBucket(o.Rate, max(1, min(o.Ahead, int(o.Rate))))
	}
	if o.Ahead > 0 {
		a.ahead = &flowArchiveAhead{jobs: map[string]*flowArchiveWarm{}, sem: make(chan struct{}, o.Ahead)}
	}
	if o.CacheDir != "" {
		d, err := newFlowArchiveDisk(o.CacheDir, a.origin)
		if err != nil {
			return err
		}
		a.disk = d
	}
	return nil
}

// send makes one request, paced.
func (a *flowArchive) send(method string, q url.Values, out *json.RawMessage) error {
	if a.pace != nil {
		began := time.Now()
		for !a.pace.take(time.Hour) {
		}
		a.stats.paceNanos.Add(int64(time.Since(began)))
	}
	a.callAttempts.Add(1)
	*out = nil
	began := time.Now()
	err := a.rpc.GetJSON(method, q, out)
	a.stats.sendNanos.Add(int64(time.Since(began)))
	return err
}

// warm sends one request ahead of the trace, once, and returns its key. A
// request that fails ahead is forgotten: the trace then sends it itself,
// with its own retries, and sees whatever it would have seen.
func (a *flowArchive) warm(method string, q url.Values) string {
	ah := a.ahead
	if ah == nil {
		return ""
	}
	key := flowArchiveKey(method, q)
	if a.disk != nil && a.disk.has(key) {
		return key
	}
	ah.mu.Lock()
	if ah.jobs[key] != nil {
		ah.mu.Unlock()
		return key
	}
	if len(ah.order) > 4*len(ah.jobs)+1024 {
		// Most of the list names answers the trace already took.
		held := ah.order[:0]
		for _, k := range ah.order {
			if j := ah.jobs[k]; j != nil && j.state == flowWarmDone {
				held = append(held, k)
			}
		}
		ah.order = held
	}
	for ah.bytes > flowArchiveAheadBytes && len(ah.order) > 0 {
		old := ah.order[0]
		ah.order = ah.order[1:]
		if j := ah.jobs[old]; j != nil && j.state == flowWarmDone {
			ah.bytes -= len(j.raw)
			delete(ah.jobs, old)
			a.stats.aheadDropped.Add(1)
		}
	}
	j := &flowArchiveWarm{done: make(chan struct{})}
	ah.jobs[key] = j
	ah.mu.Unlock()
	go func() {
		defer close(j.done)
		ah.sem <- struct{}{}
		defer func() { <-ah.sem }()
		ah.mu.Lock()
		if ah.jobs[key] != j {
			ah.mu.Unlock()
			return
		}
		j.state = flowWarmRunning
		ah.mu.Unlock()
		var raw json.RawMessage
		a.stats.aheadSent.Add(1)
		err := a.send(method, q, &raw)
		if err == nil && !flowArchiveGoodAnswer(method, q, raw) {
			// Anything but a complete answer at the height asked is left
			// for the trace to ask for and judge itself.
			err = fmt.Errorf("not a complete answer")
		}
		if err == nil && a.disk != nil && a.disk.put(key, method, q, raw) {
			a.stats.diskWrites.Add(1)
		}
		ah.mu.Lock()
		defer ah.mu.Unlock()
		if err != nil {
			a.stats.aheadFailed.Add(1)
			if ah.jobs[key] == j {
				delete(ah.jobs, key)
			}
			return
		}
		j.raw = raw
		if ah.jobs[key] == j {
			j.state = flowWarmDone
			ah.bytes += len(raw)
			ah.order = append(ah.order, key)
		}
	}()
	return key
}

// taken returns the answer sent ahead for key, waiting for one in flight. A
// request not yet started is dropped, since sending it now is no slower.
func (a *flowArchive) taken(key string) (json.RawMessage, bool) {
	ah := a.ahead
	if ah == nil {
		return nil, false
	}
	ah.mu.Lock()
	j := ah.jobs[key]
	if j == nil {
		ah.mu.Unlock()
		return nil, false
	}
	if j.state == flowWarmQueued {
		delete(ah.jobs, key)
		ah.mu.Unlock()
		a.stats.aheadDropped.Add(1)
		return nil, false
	}
	ah.mu.Unlock()
	<-j.done
	ah.mu.Lock()
	if ah.jobs[key] == j {
		ah.bytes -= len(j.raw)
		delete(ah.jobs, key)
	}
	ah.mu.Unlock()
	if j.raw == nil {
		return nil, false
	}
	a.stats.aheadUsed.Add(1)
	return j.raw, true
}

// forget drops requests sent ahead that the trace will not ask for.
func (a *flowArchive) forget(keys []string) {
	ah := a.ahead
	if ah == nil || len(keys) == 0 {
		return
	}
	ah.mu.Lock()
	for _, key := range keys {
		if j := ah.jobs[key]; j != nil {
			if j.state == flowWarmDone {
				ah.bytes -= len(j.raw)
			}
			delete(ah.jobs, key)
			a.stats.aheadDropped.Add(1)
		}
	}
	ah.mu.Unlock()
}

// warmHoldings sends ahead the first requests holdingsAt will make for addr
// at the end of day, and returns the keys of the ones only this wallet asks
// for. The day's two block headers are shared by every wallet that opens on
// it and are left for whichever asks first.
func (a *flowArchive) warmHoldings(s *Server, chain, addr string, day time.Time) []string {
	if a == nil || a.ahead == nil || chain != apiMainnet {
		return nil
	}
	if _, ok := a.cachedHoldings(addr, day); ok {
		return nil
	}
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return nil
	}
	last, err := s.dayEndBlock(ids, day)
	if err != nil {
		return nil
	}
	return a.warmHoldingsAt(addr, last.Height)
}

func (a *flowArchive) warmHoldingsAt(addr string, height int64) []string {
	for _, h := range []int64{height, height + 1} {
		if !a.headers.has(h) {
			a.warm("block", flowArchiveHeaderQuery(h))
		}
	}
	var keys []string
	for _, r := range []struct {
		path    string
		request flowProtoRequest
	}{
		{flowArchiveBalancesPath, flowArchiveBalancesRequest(addr, nil)},
		{flowArchiveDelegationsPath, flowArchiveDelegationsRequest(addr, nil)},
		{flowArchiveUnbondingsPath, flowArchiveUnbondingsRequest(addr, nil)},
	} {
		q, err := flowArchiveStateQuery(r.path, height, r.request)
		if err != nil {
			continue
		}
		if key := a.warm("abci_query", q); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}
