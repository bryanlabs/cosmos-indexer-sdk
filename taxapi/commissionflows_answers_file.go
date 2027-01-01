package taxapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/shopspring/decimal"
)

// A segment is one file of saved index answers: the compressed event lists,
// one block per wallet window, then the index that names them, then a header
// saying what run read them, then a fixed trailer. Every part carries its own
// digest, and a block repeats the wallet and window it is for, so a damaged
// or misplaced part is found before it is used.

const (
	flowAnswerMagic  = "TXCFANS1"
	flowAnswerSchema = 1
	flowAnswerSuffix = ".answers"
	// flowAnswerTrailer is the index and header lengths, both digests and
	// the magic.
	flowAnswerTrailer = 8 + 8 + sha256.Size + sha256.Size + len(flowAnswerMagic)
)

var errFlowAnswerDamaged = errors.New("saved commission answers are damaged")

// flowAnswerHeader says which run read a segment's answers and how its index
// stood when it began.
type flowAnswerHeader struct {
	Schema     int
	Build      string
	Rules      string
	Chain      string
	From, AsOf time.Time
	Run        string
	Seq        int
	Marks      flowHistoryMarks
	Slashes    []flowSlashMark
	// Validator is the root of the validator whose trace read them.
	Validator string
}

// flowSlashMark is one slash scan as a run saw it. Digest covers the scan row
// and every loss it holds, all but when it was scanned.
type flowSlashMark struct {
	Digest string
	Time   time.Time
	// Open is whether the scan names no losses for some wallets, so a
	// wallet's own rows decide whether it is touched.
	Open bool
}

// flowAnswerBlock is where one wallet window's events are.
type flowAnswerBlock struct {
	Start  int64
	Off    int64
	Len    int64
	Digest [16]byte
	// Staked is whether any event names a validator, and OpenSlash whether
	// one is a slash whose loss could not be settled.
	Staked, OpenSlash bool
	file              *flowAnswerFile
}

// flowAnswerOpening is one encoded holdings read at the end of a day.
type flowAnswerOpening struct {
	Day    int64
	Strict bool
	Data   []byte
}

const (
	flowAnswerMemo uint8 = 1 << iota
	flowAnswerRows
	flowAnswerHot
	flowAnswerFanout
	flowAnswerStaked
	flowAnswerReceiver
	flowAnswerPass
)

// flowAnswerRecord is everything saved about one address, all over one run's
// window.
type flowAnswerRecord struct {
	Addr string
	Have uint8

	Memo                int
	Rows                int64
	RowsLimit           int
	Hot, HotLimit       int
	Fanout, FanoutLimit int
	Staked, Pass        bool
	Receiver, PassTo    string
	Events              []flowAnswerBlock
	Openings            []flowAnswerOpening
}

func (r *flowAnswerRecord) block(start time.Time) *flowAnswerBlock {
	for i := range r.Events {
		if r.Events[i].Start == start.Unix() {
			return &r.Events[i]
		}
	}
	return nil
}

func (r *flowAnswerRecord) opening(day int64, strict bool) *flowAnswerOpening {
	for i := range r.Openings {
		if r.Openings[i].Day == day && r.Openings[i].Strict == strict {
			return &r.Openings[i]
		}
	}
	return nil
}

var (
	flowAnswerEncoder, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(4))
	flowAnswerDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(8))
)

// flowAnswerFile is an open segment.
type flowAnswerFile struct {
	f *os.File
	// size grows while this run reads earlier blocks of the file.
	size atomic.Int64
}

func (f *flowAnswerFile) raw(b *flowAnswerBlock) ([]byte, error) {
	if b.Off < 0 || b.Len <= 0 || b.Off+b.Len > f.size.Load() {
		return nil, errFlowAnswerDamaged
	}
	buf := make([]byte, b.Len)
	if _, err := f.f.ReadAt(buf, b.Off); err != nil {
		return nil, fmt.Errorf("%w: %v", errFlowAnswerDamaged, err)
	}
	if sum := sha256.Sum256(buf); !bytes.Equal(sum[:16], b.Digest[:]) {
		return nil, errFlowAnswerDamaged
	}
	return buf, nil
}

// flowAnswerWriter builds one segment under a temporary name.
type flowAnswerWriter struct {
	dir      string
	file     *flowAnswerFile
	recs     map[string]*flowAnswerRecord
	openings []flowAnswerOpeningKey
}

// flowAnswerOpeningKey names one opening a trace asked for.
type flowAnswerOpeningKey struct {
	Addr   string
	Day    int64
	Strict bool
}

// flowAnswerIndex is a segment's index: its records, and every opening its
// trace asked for.
type flowAnswerIndex struct {
	Records  []*flowAnswerRecord
	Openings []flowAnswerOpeningKey
}

func newFlowAnswerWriter(dir string) (*flowAnswerWriter, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".writing-")
	if err != nil {
		return nil, err
	}
	return &flowAnswerWriter{dir: dir, file: &flowAnswerFile{f: f}, recs: map[string]*flowAnswerRecord{}}, nil
}

func (w *flowAnswerWriter) record(addr string) *flowAnswerRecord {
	r := w.recs[addr]
	if r == nil {
		r = &flowAnswerRecord{Addr: addr}
		w.recs[addr] = r
	}
	return r
}

// add appends a compressed event block for addr. b carries its start and
// flags.
func (w *flowAnswerWriter) add(addr string, b flowAnswerBlock, raw []byte) (flowAnswerBlock, error) {
	b.Off, b.Len, b.file = w.file.size.Load(), int64(len(raw)), w.file
	sum := sha256.Sum256(raw)
	copy(b.Digest[:], sum[:16])
	if _, err := w.file.f.WriteAt(raw, b.Off); err != nil {
		return b, err
	}
	w.file.size.Add(b.Len)
	r := w.record(addr)
	r.Events = append(r.Events, b)
	return b, nil
}

// seal writes the index, header and trailer, and gives the segment its name.
// The file stays open: this run keeps reading its blocks.
func (w *flowAnswerWriter) seal(h flowAnswerHeader) error {
	recs := make([]*flowAnswerRecord, 0, len(w.recs))
	for _, r := range w.recs {
		recs = append(recs, r)
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Addr < recs[j].Addr })
	var idx, head bytes.Buffer
	if err := gob.NewEncoder(&idx).Encode(flowAnswerIndex{Records: recs, Openings: w.openings}); err != nil {
		return err
	}
	if err := gob.NewEncoder(&head).Encode(h); err != nil {
		return err
	}
	index, header := flowAnswerEncoder.EncodeAll(idx.Bytes(), nil), flowAnswerEncoder.EncodeAll(head.Bytes(), nil)
	tail := make([]byte, 0, len(index)+len(header)+flowAnswerTrailer)
	tail = append(append(tail, index...), header...)
	tail = binary.LittleEndian.AppendUint64(tail, uint64(len(index)))
	tail = binary.LittleEndian.AppendUint64(tail, uint64(len(header)))
	is, hs := sha256.Sum256(index), sha256.Sum256(header)
	tail = append(append(append(tail, is[:]...), hs[:]...), flowAnswerMagic...)
	if _, err := w.file.f.WriteAt(tail, w.file.size.Load()); err != nil {
		return err
	}
	if err := w.file.f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(w.file.f.Name(), filepath.Join(w.dir, fmt.Sprintf("%s-%06d%s", h.Run, h.Seq, flowAnswerSuffix))); err != nil {
		return err
	}
	d, err := os.Open(w.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (w *flowAnswerWriter) discard() {
	_ = os.Remove(w.file.f.Name())
}

type flowAnswerTail struct {
	indexOff, indexLen int64
	indexSum           []byte
}

// readFlowAnswerHeader opens a segment and reads its header alone.
func readFlowAnswerHeader(path string) (*flowAnswerFile, flowAnswerHeader, flowAnswerTail, error) {
	var h flowAnswerHeader
	var t flowAnswerTail
	f, err := os.Open(path)
	if err != nil {
		return nil, h, t, err
	}
	bad := func() (*flowAnswerFile, flowAnswerHeader, flowAnswerTail, error) {
		f.Close()
		return nil, flowAnswerHeader{}, flowAnswerTail{}, errFlowAnswerDamaged
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 || st.Size() < int64(flowAnswerTrailer) {
		return bad()
	}
	end := make([]byte, flowAnswerTrailer)
	body := st.Size() - int64(flowAnswerTrailer)
	if _, err := f.ReadAt(end, body); err != nil || string(end[len(end)-len(flowAnswerMagic):]) != flowAnswerMagic {
		return bad()
	}
	il, hl := binary.LittleEndian.Uint64(end), binary.LittleEndian.Uint64(end[8:])
	if il > uint64(body) || hl > uint64(body) || il+hl > uint64(body) {
		return bad()
	}
	t = flowAnswerTail{indexLen: int64(il), indexOff: body - int64(hl) - int64(il), indexSum: end[16 : 16+sha256.Size]}
	raw, err := flowAnswerPart(f, body-int64(hl), int64(hl), end[16+sha256.Size:16+2*sha256.Size])
	if err != nil || gob.NewDecoder(bytes.NewReader(raw)).Decode(&h) != nil {
		return bad()
	}
	file := &flowAnswerFile{f: f}
	file.size.Store(t.indexOff)
	return file, h, t, nil
}

func flowAnswerPart(f io.ReaderAt, off, n int64, sum []byte) ([]byte, error) {
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, off); err != nil {
		return nil, errFlowAnswerDamaged
	}
	if got := sha256.Sum256(buf); !bytes.Equal(got[:], sum) {
		return nil, errFlowAnswerDamaged
	}
	raw, err := flowAnswerDecoder.DecodeAll(buf, nil)
	if err != nil {
		return nil, errFlowAnswerDamaged
	}
	return raw, nil
}

func (f *flowAnswerFile) index(t flowAnswerTail) (*flowAnswerIndex, error) {
	raw, err := flowAnswerPart(f.f, t.indexOff, t.indexLen, t.indexSum)
	if err != nil {
		return nil, err
	}
	var ix flowAnswerIndex
	if gob.NewDecoder(bytes.NewReader(raw)).Decode(&ix) != nil {
		return nil, errFlowAnswerDamaged
	}
	for _, r := range ix.Records {
		for i := range r.Events {
			r.Events[i].file = f
		}
	}
	return &ix, nil
}

// flowAnswerPut writes values with each string once per block.
type flowAnswerPut struct {
	b    []byte
	strs map[string]uint64
}

func (p *flowAnswerPut) int(v int64)   { p.b = binary.AppendVarint(p.b, v) }
func (p *flowAnswerPut) uint(v uint64) { p.b = binary.AppendUvarint(p.b, v) }
func (p *flowAnswerPut) bool(v bool) {
	if v {
		p.b = append(p.b, 1)
	} else {
		p.b = append(p.b, 0)
	}
}

func (p *flowAnswerPut) str(s string) {
	if i, ok := p.strs[s]; ok {
		p.uint(i + 1)
		return
	}
	if p.strs == nil {
		p.strs = map[string]uint64{}
	}
	p.strs[s] = uint64(len(p.strs))
	p.uint(0)
	p.uint(uint64(len(s)))
	p.b = append(p.b, s...)
}

// Decimals keep their coefficient and exponent, and the zero value stays the
// zero value, so a decoded event is the one that was read.
const (
	flowDecimalUnset = iota
	flowDecimalSmall
	flowDecimalBig
	flowDecimalBigNegative
)

func (p *flowAnswerPut) dec(d decimal.Decimal) {
	if d == (decimal.Decimal{}) {
		p.b = append(p.b, flowDecimalUnset)
		return
	}
	c := d.Coefficient()
	switch {
	case c.IsInt64():
		p.b = append(p.b, flowDecimalSmall)
		p.int(c.Int64())
	default:
		kind := byte(flowDecimalBig)
		if c.Sign() < 0 {
			kind = flowDecimalBigNegative
		}
		raw := c.Bytes()
		p.b = append(p.b, kind)
		p.uint(uint64(len(raw)))
		p.b = append(p.b, raw...)
	}
	p.int(int64(d.Exponent()))
}

func (p *flowAnswerPut) time(t time.Time) {
	p.bool(t.IsZero())
	if !t.IsZero() {
		p.int(t.Unix())
		p.uint(uint64(t.Nanosecond()))
	}
}

// flowAnswerGet reads what flowAnswerPut wrote. The first bad value sets bad
// and every later read gives zero values.
type flowAnswerGet struct {
	b    []byte
	strs []string
	bad  bool
}

func (g *flowAnswerGet) int() int64 {
	v, n := binary.Varint(g.b)
	if n <= 0 {
		g.bad, g.b = true, nil
		return 0
	}
	g.b = g.b[n:]
	return v
}

func (g *flowAnswerGet) uint() uint64 {
	v, n := binary.Uvarint(g.b)
	if n <= 0 {
		g.bad, g.b = true, nil
		return 0
	}
	g.b = g.b[n:]
	return v
}

func (g *flowAnswerGet) byte() byte {
	if len(g.b) == 0 {
		g.bad = true
		return 0
	}
	v := g.b[0]
	g.b = g.b[1:]
	return v
}

func (g *flowAnswerGet) bool() bool { return g.byte() == 1 }

func (g *flowAnswerGet) bytes() []byte {
	n := g.uint()
	if n > uint64(len(g.b)) {
		g.bad, g.b = true, nil
		return nil
	}
	v := g.b[:n]
	g.b = g.b[n:]
	return v
}

func (g *flowAnswerGet) str() string {
	if i := g.uint(); i > 0 {
		if i > uint64(len(g.strs)) {
			g.bad = true
			return ""
		}
		return g.strs[i-1]
	}
	s := string(g.bytes())
	g.strs = append(g.strs, s)
	return s
}

func (g *flowAnswerGet) dec() decimal.Decimal {
	kind := g.byte()
	var c *big.Int
	switch kind {
	case flowDecimalUnset:
		return decimal.Decimal{}
	case flowDecimalSmall:
		c = big.NewInt(g.int())
	case flowDecimalBig, flowDecimalBigNegative:
		c = new(big.Int).SetBytes(g.bytes())
		if kind == flowDecimalBigNegative {
			c.Neg(c)
		}
	default:
		g.bad = true
		return decimal.Decimal{}
	}
	return decimal.NewFromBigInt(c, int32(g.int()))
}

func (g *flowAnswerGet) time() time.Time {
	if g.bool() {
		return time.Time{}
	}
	s := g.int()
	return time.Unix(s, int64(g.uint())).UTC()
}

// encodeFlowAnswerEvents is addr's events from start to the run's as-of as
// one compressed block.
func encodeFlowAnswerEvents(addr string, start time.Time, events []flowEvent) []byte {
	p := flowAnswerPut{b: make([]byte, 0, 64+48*len(events))}
	p.str(addr)
	p.time(start)
	p.uint(uint64(len(events)))
	for i := range events {
		e := &events[i]
		p.time(e.Key.Time)
		p.int(e.Key.Height)
		p.uint(uint64(e.Key.Message))
		p.int(int64(e.Key.Sub))
		for _, s := range []string{e.Category, e.Dir, e.From, e.To, e.Validator, e.SrcValidator, e.Trigger, e.Detail, e.Lot, e.Consensus} {
			p.str(s)
		}
		p.dec(e.Amount)
		p.dec(e.Fraction)
		p.bool(e.PaidFromBid)
		p.bool(e.DoubleSign)
		p.int(e.Infraction)
	}
	return flowAnswerEncoder.EncodeAll(p.b, nil)
}

func decodeFlowAnswerEvents(raw []byte, addr string, start time.Time) ([]flowEvent, error) {
	b, err := flowAnswerDecoder.DecodeAll(raw, nil)
	if err != nil {
		return nil, errFlowAnswerDamaged
	}
	g := flowAnswerGet{b: b}
	if g.str() != addr || !g.time().Equal(start) {
		return nil, errFlowAnswerDamaged
	}
	n := g.uint()
	if g.bad || n > uint64(len(g.b)) {
		return nil, errFlowAnswerDamaged
	}
	events := make([]flowEvent, n)
	for i := range events {
		e := &events[i]
		e.Key = flowKey{Time: g.time(), Height: g.int(), Message: uint(g.uint()), Sub: int(g.int())}
		for _, s := range []*string{&e.Category, &e.Dir, &e.From, &e.To, &e.Validator, &e.SrcValidator, &e.Trigger, &e.Detail, &e.Lot, &e.Consensus} {
			*s = g.str()
		}
		e.Amount, e.Fraction = g.dec(), g.dec()
		e.PaidFromBid, e.DoubleSign = g.bool(), g.bool()
		e.Infraction = g.int()
	}
	if g.bad || len(g.b) != 0 {
		return nil, errFlowAnswerDamaged
	}
	return events, nil
}

func encodeFlowAnswerHoldings(h flowHoldings, source CommissionFlowHoldingSource) []byte {
	var p flowAnswerPut
	p.str(source.Kind)
	p.int(source.Height)
	p.uint(uint64(len(source.ReceiptHashes)))
	for _, r := range source.ReceiptHashes {
		p.str(r)
	}
	p.dec(h.Liquid)
	for _, m := range []map[string]decimal.Decimal{h.Staked, h.Unbonding} {
		p.bool(m == nil)
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		p.uint(uint64(len(keys)))
		for _, k := range keys {
			p.str(k)
			p.dec(m[k])
		}
	}
	return p.b
}

func decodeFlowAnswerHoldings(raw []byte) (flowHoldings, CommissionFlowHoldingSource, error) {
	g := flowAnswerGet{b: raw}
	var h flowHoldings
	source := CommissionFlowHoldingSource{Kind: g.str(), Height: g.int()}
	for n := g.uint(); n > 0 && !g.bad; n-- {
		source.ReceiptHashes = append(source.ReceiptHashes, g.str())
	}
	h.Liquid = g.dec()
	for _, m := range []*map[string]decimal.Decimal{&h.Staked, &h.Unbonding} {
		if !g.bool() {
			*m = map[string]decimal.Decimal{}
		}
		for n := g.uint(); n > 0 && !g.bad; n-- {
			k := g.str()
			if v := g.dec(); *m != nil {
				(*m)[k] = v
			}
		}
	}
	if g.bad || len(g.b) != 0 {
		return flowHoldings{}, CommissionFlowHoldingSource{}, errFlowAnswerDamaged
	}
	return h, source, nil
}
