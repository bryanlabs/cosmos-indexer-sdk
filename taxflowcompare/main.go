// taxflowcompare compares two commission flow dry-run results
// (taxledger --commission-dry-run-dir, one gzipped JSON document each)
// without holding either in memory, so results of many gigabytes compare in
// a small pod.
//
// The default mode blanks the fields that differ between two correct runs of
// the same generation and requires every other byte to match:
//
//	Run.ComputedAt                          when the run wrote its result
//	Evidence.Resume                         whether the run resumed a saved trace
//	                                        (the whole member is removed, since a
//	                                        full run may omit it)
//	Evidence.Labels[].CreatedAt             when a restored label was first made
//	Evidence.SourceCorrectionReads[].Snapshot  the read's Postgres snapshot
//	Evidence.PrivateProjections[].Snapshot     the read's Postgres snapshot
//
// It prints one JSON line per file and a verdict; on a difference it names the
// first differing field path in each file, with nearby bytes and every wallet
// or validator address (in values or in map keys) replaced by ADDR. A masked
// value is parsed as strictly as any other.
//
// -values instead walks both documents element by element and counts every
// differing field by path, split into accounting values and provenance (where
// a number was read from), printing paths and counts but no amounts.
package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var addrRe = regexp.MustCompile(`cosmos(valoper)?1[a-z0-9]{20,}`)

func redact(b []byte) string { return addrRe.ReplaceAllString(string(b), "ADDR") }

// dropRule is the member removed with its key: a full run may omit it, so
// writing null in its place would differ from a file without it.
const dropRule = "Evidence.Resume"

// maskRules are the blanked paths; "[]" stands for any array element.
var maskRules = [][]string{
	{"Run", "ComputedAt"},
	{"Evidence", "Labels", "[]", "CreatedAt"},
	{"Evidence", "SourceCorrectionReads", "[]", "Snapshot"},
	{"Evidence", "PrivateProjections", "[]", "Snapshot"},
}

func ruleName(r []string) string { return strings.ReplaceAll(strings.Join(r, "."), ".[]", "[]") }

type frame struct {
	arr bool
	key string
	idx int
}

// scanner copies one JSON document to w with the masked values replaced by
// null, tracking the path of every byte it writes.
type scanner struct {
	r      *bufio.Reader
	w      io.Writer
	wb     []byte
	out    int64
	in     int64
	stack  []frame
	masked map[string]int
	resume []byte
	status []byte

	// mute, while a masked value is parsed, sends emitted bytes to capture
	// (up to resumeCap) instead of the output.
	mute    bool
	capture *[]byte

	// stopAt, when not negative, records the path and nearby bytes of the
	// written byte at that offset.
	stopAt  int64
	atPath  string
	ctx     []byte
	ctxFrom int64
	ctxTo   int64
}

const resumeCap = 1 << 16

func newScanner(r io.Reader, w io.Writer, stopAt int64) *scanner {
	s := &scanner{r: bufio.NewReaderSize(r, 1<<20), w: w, masked: map[string]int{}, stopAt: stopAt, ctxFrom: -1}
	if stopAt >= 0 {
		s.ctxFrom, s.ctxTo = max(0, stopAt-300), stopAt+200
	}
	return s
}

func (s *scanner) path() string {
	var b strings.Builder
	for i, f := range s.stack {
		if f.arr {
			b.WriteString("[" + strconv.Itoa(f.idx) + "]")
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(f.key)
	}
	if b.Len() == 0 {
		return "(document)"
	}
	return redact([]byte(b.String()))
}

func (s *scanner) emit(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if s.mute {
		*s.capture = append(*s.capture, p...)
		return nil
	}
	end := s.out + int64(len(p))
	if s.stopAt >= 0 && s.atPath == "" && s.stopAt >= s.out && s.stopAt < end {
		s.atPath = s.path()
	}
	if s.ctxFrom >= 0 && end > s.ctxFrom && s.out < s.ctxTo {
		lo, hi := max(s.ctxFrom-s.out, 0), min(s.ctxTo-s.out, int64(len(p)))
		s.ctx = append(s.ctx, p[lo:hi]...)
	}
	s.out = end
	s.wb = append(s.wb, p...)
	if len(s.wb) >= 1<<20 {
		return s.flush()
	}
	return nil
}

func (s *scanner) flush() error {
	if len(s.wb) == 0 {
		return nil
	}
	_, err := s.w.Write(s.wb)
	s.wb = s.wb[:0]
	return err
}

func (s *scanner) readByte() (byte, error) {
	c, err := s.r.ReadByte()
	if err == nil {
		s.in++
	} else if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return c, err
}

func (s *scanner) ws() (byte, error) {
	for {
		c, err := s.readByte()
		if err != nil {
			return 0, err
		}
		switch c {
		case ' ', '\t', '\n', '\r':
			if err := s.emit([]byte{c}); err != nil {
				return 0, err
			}
		default:
			return c, nil
		}
	}
}

func (s *scanner) syntax(what string, c byte) error {
	return fmt.Errorf("input byte %d at %s: %s, found %q", s.in, s.path(), what, c)
}

func (s *scanner) matchRule() string {
	if s.mute {
		return ""
	}
	for _, r := range maskRules {
		if len(r) != len(s.stack) {
			continue
		}
		ok := true
		for i, f := range s.stack {
			if (r[i] == "[]") != f.arr || (!f.arr && r[i] != f.key) {
				ok = false
				break
			}
		}
		if ok {
			return ruleName(r)
		}
	}
	return ""
}

// run copies the whole document and checks nothing follows it.
func (s *scanner) run() error {
	c, err := s.ws()
	if err != nil {
		return err
	}
	if err := s.value(c); err != nil {
		return err
	}
	for {
		c, err := s.r.ReadByte()
		if err == io.EOF {
			return s.flush()
		}
		if err != nil {
			return err
		}
		s.in++
		if c != ' ' && c != '\n' && c != '\t' && c != '\r' {
			return s.syntax("end of document", c)
		}
		if err := s.emit([]byte{c}); err != nil {
			return err
		}
	}
}

// value copies one value whose first byte c has been read.
func (s *scanner) value(c byte) error {
	if rule := s.matchRule(); rule != "" {
		s.masked[rule]++
		if err := s.skip(c, nil); err != nil {
			return err
		}
		return s.emit([]byte("null"))
	}
	switch c {
	case '{':
		return s.object()
	case '[':
		return s.array()
	case '"':
		if err := s.emit([]byte{c}); err != nil {
			return err
		}
		var keep *[]byte
		if len(s.stack) == 2 && s.stack[0].key == "Run" && s.stack[1].key == "Status" && !s.stack[1].arr {
			s.status = []byte{}
			keep = &s.status
		}
		return s.str(true, keep, resumeCap)
	default:
		return s.literal(c)
	}
}

func (s *scanner) literal(c byte) error {
	buf, err := s.readLiteral(c)
	if err != nil {
		return err
	}
	return s.emit(buf)
}

// readLiteral reads a number, true, false or null whose first byte c has
// been read.
func (s *scanner) readLiteral(c byte) ([]byte, error) {
	buf := []byte{c}
	for {
		b, err := s.r.Peek(1)
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if !strings.ContainsRune("0123456789+-.eEtruefalsn", rune(b[0])) {
			break
		}
		x, _ := s.readByte()
		buf = append(buf, x)
	}
	switch {
	case string(buf) == "true", string(buf) == "false", string(buf) == "null":
	case json.Valid(buf) && (buf[0] == '-' || (buf[0] >= '0' && buf[0] <= '9')):
	default:
		return nil, s.syntax("a JSON value", c)
	}
	return buf, nil
}

// str copies a string body after its opening quote, through its closing
// quote, emitting it when emit is set and appending it to keep (up to limit
// bytes, or all of it when limit is negative) when keep is set.
func (s *scanner) str(emit bool, keep *[]byte, limit int) error {
	backslashes := 0
	for {
		chunk, err := s.r.ReadSlice('"')
		s.in += int64(len(chunk))
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
		if emit {
			if e := s.emit(chunk); e != nil {
				return e
			}
		}
		if keep != nil && (limit < 0 || len(*keep) < limit) {
			n := len(chunk)
			if limit >= 0 {
				n = min(n, limit-len(*keep))
			}
			*keep = append(*keep, chunk[:n]...)
		}
		if err == nil {
			// chunk ends in a quote; it closes the string unless an odd run
			// of backslashes escapes it.
			n := 0
			for i := len(chunk) - 2; i >= 0 && chunk[i] == '\\'; i-- {
				n++
			}
			if n == len(chunk)-1 {
				n += backslashes
			}
			backslashes = 0
			if n%2 == 0 {
				if keep != nil && len(*keep) > 0 {
					*keep = (*keep)[:len(*keep)-1]
				}
				return nil
			}
			continue
		}
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\\' {
			n := 0
			for i := len(chunk) - 1; i >= 0 && chunk[i] == '\\'; i-- {
				n++
			}
			if n == len(chunk) {
				n += backslashes
			}
			backslashes = n
		} else {
			backslashes = 0
		}
	}
}

// skip parses a masked value whose first byte c has been read with the same
// parser as any other value, then checks its raw bytes are valid JSON (string
// escapes included), copying up to resumeCap of them to keep when set.
// Masked values are small: times, snapshots and the resume note.
func (s *scanner) skip(c byte, keep *[]byte) error {
	raw := []byte{}
	s.mute, s.capture = true, &raw
	err := s.value(c)
	s.mute, s.capture = false, nil
	if err != nil {
		return err
	}
	if !json.Valid(raw) {
		return fmt.Errorf("input byte %d at %s: masked value is not valid JSON", s.in, s.path())
	}
	if keep != nil {
		*keep = append(*keep, raw[:min(len(raw), resumeCap)]...)
	}
	return nil
}

// wsRaw reads whitespace without emitting it and returns it with the first
// other byte.
func (s *scanner) wsRaw() (byte, []byte, error) {
	var w []byte
	for {
		c, err := s.readByte()
		if err != nil {
			return 0, nil, err
		}
		switch c {
		case ' ', '\t', '\n', '\r':
			w = append(w, c)
		default:
			return c, w, nil
		}
	}
}

// object copies one object. A member at dropRule is parsed and removed with
// its key and one separating comma, so a file with it and a file without it
// mask to the same bytes.
func (s *scanner) object() error {
	if err := s.emit([]byte{'{'}); err != nil {
		return err
	}
	c, pre, err := s.wsRaw()
	if err != nil {
		return err
	}
	if c == '}' {
		return s.emit(append(pre, c))
	}
	wrote := false
	var sep []byte
	for {
		if c != '"' {
			return s.syntax("an object key", c)
		}
		key := []byte{}
		if err := s.str(false, &key, -1); err != nil {
			return err
		}
		var mid, mid2 []byte
		if c, mid, err = s.wsRaw(); err != nil {
			return err
		}
		if c != ':' {
			return s.syntax("':'", c)
		}
		if c, mid2, err = s.wsRaw(); err != nil {
			return err
		}
		drop := !s.mute && len(s.stack) == 1 && !s.stack[0].arr && s.stack[0].key == "Evidence" && string(key) == "Resume"
		if drop {
			s.masked[dropRule]++
			s.resume = []byte{}
			s.stack = append(s.stack, frame{key: string(key)})
			err = s.skip(c, &s.resume)
		} else {
			if wrote {
				if err := s.emit(sep); err != nil {
					return err
				}
			}
			head := append(append([]byte{}, pre...), '"')
			head = append(append(head, key...), '"')
			head = append(append(append(head, mid...), ':'), mid2...)
			if err := s.emit(head); err != nil {
				return err
			}
			s.stack = append(s.stack, frame{key: string(key)})
			err = s.value(c)
			wrote = true
		}
		if err != nil {
			return err
		}
		s.stack = s.stack[:len(s.stack)-1]
		var after []byte
		if c, after, err = s.wsRaw(); err != nil {
			return err
		}
		switch c {
		case '}':
			if !wrote {
				// Every member was dropped: close as an empty object.
				return s.emit([]byte{c})
			}
			return s.emit(append(after, c))
		case ',':
			if !drop {
				sep = append(after, c)
			}
		default:
			return s.syntax("',' or '}'", c)
		}
		if c, pre, err = s.wsRaw(); err != nil {
			return err
		}
	}
}

func (s *scanner) array() error {
	if err := s.emit([]byte{'['}); err != nil {
		return err
	}
	c, err := s.ws()
	if err != nil {
		return err
	}
	if c == ']' {
		return s.emit([]byte{c})
	}
	for i := 0; ; i++ {
		s.stack = append(s.stack, frame{arr: true, idx: i})
		if err := s.value(c); err != nil {
			return err
		}
		s.stack = s.stack[:len(s.stack)-1]
		if c, err = s.ws(); err != nil {
			return err
		}
		if err := s.emit([]byte{c}); err != nil {
			return err
		}
		switch c {
		case ']':
			return nil
		case ',':
		default:
			return s.syntax("',' or ']'", c)
		}
		if c, err = s.ws(); err != nil {
			return err
		}
	}
}

func open(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	z, err := gzip.NewReader(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		f.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{z, f}, nil
}

// FileResult is what compare prints for each file.
type FileResult struct {
	File        string
	InputBytes  int64
	MaskedBytes int64
	SHA256      string
	Masked      map[string]int
	Status      string
	Resume      json.RawMessage `json:",omitempty"`
	Error       string          `json:",omitempty"`
}

// Difference is the first byte at which the masked documents differ.
type Difference struct {
	Offset   int64
	PathA    string
	PathB    string
	ContextA string
	ContextB string
}

type Verdict struct {
	Identical bool
	A, B      FileResult
	First     *Difference `json:",omitempty"`
}

// hashWriter hashes and counts what the scanner writes and passes it on.
type hashWriter struct {
	h interface {
		io.Writer
		Sum([]byte) []byte
	}
	next io.Writer
}

func (w hashWriter) Write(p []byte) (int, error) {
	w.h.Write(p)
	if w.next == nil {
		return len(p), nil
	}
	return w.next.Write(p)
}

// scanFile runs one scanner over path, writing its masked bytes to next.
func scanFile(path string, next io.Writer, stopAt int64) (FileResult, *scanner, error) {
	res := FileResult{File: redact([]byte(path))}
	rc, err := open(path)
	if err != nil {
		return res, nil, err
	}
	defer rc.Close()
	h := sha256.New()
	s := newScanner(rc, hashWriter{h, next}, stopAt)
	err = s.run()
	res.InputBytes, res.MaskedBytes, res.SHA256, res.Masked = s.in, s.out, hex.EncodeToString(h.Sum(nil)), s.masked
	res.Status = string(s.status)
	if s.resume != nil {
		r := []byte(redact(s.resume))
		if json.Valid(r) {
			res.Resume = r
		} else {
			res.Resume, _ = json.Marshal(string(r))
		}
	}
	return res, s, err
}

// compare scans both files at once and finds the first masked byte that
// differs; a second pass names its path in each file.
func compare(a, b string) (Verdict, error) {
	pa, wa := io.Pipe()
	pb, wb := io.Pipe()
	type done struct {
		r   FileResult
		err error
	}
	ca, cb := make(chan done, 1), make(chan done, 1)
	go func() { r, _, err := scanFile(a, wa, -1); wa.CloseWithError(err); ca <- done{r, err} }()
	go func() { r, _, err := scanFile(b, wb, -1); wb.CloseWithError(err); cb <- done{r, err} }()
	ra, rb := bufio.NewReaderSize(pa, 1<<20), bufio.NewReaderSize(pb, 1<<20)
	var off int64
	diff := int64(-1)
	bufA, bufB := make([]byte, 1<<20), make([]byte, 1<<20)
	for {
		na, ea := io.ReadFull(ra, bufA)
		nb, eb := io.ReadFull(rb, bufB)
		n := min(na, nb)
		if i := firstDiff(bufA[:n], bufB[:n]); i >= 0 {
			diff = off + int64(i)
			break
		}
		off += int64(n)
		if na != nb {
			diff = off
			break
		}
		endA := ea == io.EOF || ea == io.ErrUnexpectedEOF
		endB := eb == io.EOF || eb == io.ErrUnexpectedEOF
		if ea != nil && !endA {
			diff = off
			break
		}
		if eb != nil && !endB {
			diff = off
			break
		}
		if endA || endB {
			if endA != endB {
				diff = off
			}
			break
		}
	}
	// Drain so both scanners finish and report their whole-file results.
	go io.Copy(io.Discard, pa)
	go io.Copy(io.Discard, pb)
	da, db := <-ca, <-cb
	v := Verdict{A: da.r, B: db.r}
	if da.err != nil {
		v.A.Error = redact([]byte(da.err.Error()))
	}
	if db.err != nil {
		v.B.Error = redact([]byte(db.err.Error()))
	}
	if da.err != nil || db.err != nil {
		return v, fmt.Errorf("a file did not scan: %s %s", v.A.Error, v.B.Error)
	}
	v.Identical = diff < 0 && v.A.SHA256 == v.B.SHA256
	if diff < 0 && !v.Identical {
		return v, errors.New("streams matched but hashes differ")
	}
	if diff >= 0 {
		d := &Difference{Offset: diff}
		for i, f := range []string{a, b} {
			_, s, err := scanFile(f, nil, diff)
			if err != nil {
				return v, errors.New(redact([]byte(err.Error())))
			}
			p, c := s.atPath, redact(s.ctx)
			if p == "" {
				p = "(past the end)"
			}
			if i == 0 {
				d.PathA, d.ContextA = p, c
			} else {
				d.PathB, d.ContextB = p, c
			}
		}
		v.First = d
	}
	return v, nil
}

func firstDiff(a, b []byte) int {
	if bytes.Equal(a, b) {
		return -1
	}
	for i := range a {
		if a[i] != b[i] {
			return i
		}
	}
	return -1
}

func main() {
	values := flag.Bool("values", false, "count differing fields by path, split into accounting values and provenance")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: taxflowcompare [-values] A.json.gz B.json.gz")
	}
	flag.Parse()
	if flag.NArg() != 2 {
		flag.Usage()
		os.Exit(2)
	}
	if *values {
		rep, err := valueDiff(flag.Arg(0), flag.Arg(1))
		out, _ := json.Marshal(rep)
		fmt.Println(string(out))
		if err != nil {
			fmt.Fprintln(os.Stderr, "taxflowcompare:", redact([]byte(err.Error())))
			os.Exit(1)
		}
		if rep.ValueDiffs > 0 {
			os.Exit(3)
		}
		return
	}
	v, err := compare(flag.Arg(0), flag.Arg(1))
	out, _ := json.Marshal(v)
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintln(os.Stderr, "taxflowcompare:", redact([]byte(err.Error())))
		os.Exit(1)
	}
	if !v.Identical {
		os.Exit(3)
	}
}
