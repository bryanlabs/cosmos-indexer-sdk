package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// provenance names the fields that say where a number was read from, not
// what it is. Everything else in a result is an accounting value.
func provenance(path string) bool {
	for _, p := range []string{
		"Run.ComputedAt", "Evidence.Resume", "Evidence.Labels[].CreatedAt",
		"Evidence.Archive", "Evidence.SourceCorrectionReads", "Evidence.PrivateProjections",
		"Evidence.Wallets[].OpeningSource.Kind", "Evidence.Wallets[].OpeningSource.ReceiptHashes",
		"Evidence.Wallets[].ClosingSource.Kind", "Evidence.Wallets[].ClosingSource.ReceiptHashes",
	} {
		if path == p || strings.HasPrefix(path, p+".") || strings.HasPrefix(path, p+"[]") {
			return true
		}
	}
	return false
}

// multisetArrays are compared as multisets of elements, since their order
// or count follows which reads happened, not what the trace found.
var multisetArrays = map[string]bool{
	"Evidence.Archive": true, "Evidence.SourceCorrectionReads": true, "Evidence.PrivateProjections": true,
}

type PathCount struct {
	Path       string
	Count      int
	Provenance bool
	Examples   []string `json:",omitempty"`
}

type ValueReport struct {
	ValueDiffs      int
	ProvenanceDiffs int
	Paths           []PathCount
	Elements        map[string][2]int
	Multisets       map[string]string `json:",omitempty"`
}

type valueDiffer struct {
	counts   map[string]*PathCount
	elements map[string][2]int
	multi    map[string]string
}

func (d *valueDiffer) note(general, exact string) {
	c := d.counts[general]
	if c == nil {
		c = &PathCount{Path: general, Provenance: provenance(general)}
		d.counts[general] = c
	}
	c.Count++
	if len(c.Examples) < 5 {
		c.Examples = append(c.Examples, exact)
	}
}

// diff walks two decoded values and notes every differing leaf.
func (d *valueDiffer) diff(general, exact string, a, b any) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			d.note(general, exact)
			return
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		for k := range keys {
			g := k
			if addrRe.MatchString(k) {
				g = "{addr}"
			}
			d.diff(general+"."+g, exact+"."+redact([]byte(k)), x[k], y[k])
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			d.note(general+"[]", exact+"[]")
			return
		}
		for i := range x {
			d.diff(general+"[]", exact+"["+strconv.Itoa(i)+"]", x[i], y[i])
		}
	default:
		if !reflect.DeepEqual(a, b) {
			d.note(general, exact+" ("+shape(a)+" vs "+shape(b)+")")
		}
	}
}

// shape says what kind of value a differing leaf holds without printing it:
// absent, zero, or a positive or negative amount.
func shape(v any) string {
	switch x := v.(type) {
	case nil:
		return "absent"
	case string:
		if r, ok := new(big.Rat).SetString(x); ok {
			switch r.Sign() {
			case 0:
				return "zero"
			case 1:
				return "positive"
			}
			return "negative"
		}
		return "text"
	case json.Number:
		return "number"
	case bool:
		return "bool"
	}
	return "other"
}

type source struct {
	dec *json.Decoder
	r   io.Reader
	io.Closer
}

func decoder(path string) (*source, error) {
	rc, err := open(path)
	if err != nil {
		return nil, err
	}
	r := bufio.NewReaderSize(rc, 1<<20)
	dec := json.NewDecoder(r)
	dec.UseNumber()
	return &source{dec, r, rc}, nil
}

// finish reads the rest of the file, so a truncated or corrupt gzip stream
// (checked at its end) fails, and requires only whitespace after the
// document.
func (s *source) finish() error {
	rest := io.MultiReader(s.dec.Buffered(), s.r)
	buf := make([]byte, 1<<16)
	for {
		n, err := rest.Read(buf)
		for _, c := range buf[:n] {
			if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
				return fmt.Errorf("data after the document")
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := t.(json.Delim); !ok || d != want {
		return fmt.Errorf("expected %q, found %v", want, t)
	}
	return nil
}

func key(dec *json.Decoder) (string, bool, error) {
	if !dec.More() {
		_, err := dec.Token()
		return "", false, err
	}
	t, err := dec.Token()
	if err != nil {
		return "", false, err
	}
	k, ok := t.(string)
	if !ok {
		return "", false, fmt.Errorf("expected a key, found %v", t)
	}
	return k, true, nil
}

// elements compares one array element by element, or as a multiset.
// A null list (a nil slice) counts as an empty one.
func (d *valueDiffer) elements2(path string, a, b *json.Decoder) error {
	nullA, err := openList(a)
	if err != nil {
		return err
	}
	nullB, err := openList(b)
	if err != nil {
		return err
	}
	var na, nb int
	multi := multisetArrays[path]
	set := map[[32]byte]int{}
	for i := 0; ; i++ {
		ma, mb := !nullA && a.More(), !nullB && b.More()
		if !ma && !mb {
			break
		}
		var x, y any
		if ma {
			if err := a.Decode(&x); err != nil {
				return err
			}
			na++
		}
		if mb {
			if err := b.Decode(&y); err != nil {
				return err
			}
			nb++
		}
		if multi {
			for j, v := range []any{x, y} {
				if (j == 0 && !ma) || (j == 1 && !mb) {
					continue
				}
				if m, ok := v.(map[string]any); ok {
					delete(m, "Snapshot")
				}
				raw, _ := json.Marshal(v)
				set[sha256.Sum256(raw)] += 1 - 2*j
			}
			continue
		}
		if ma != mb {
			continue
		}
		d.diff(path+"[]", path+"["+strconv.Itoa(i)+"]", x, y)
	}
	if !nullA {
		if _, err := a.Token(); err != nil {
			return err
		}
	}
	if !nullB {
		if _, err := b.Token(); err != nil {
			return err
		}
	}
	d.elements[path] = [2]int{na, nb}
	if na != nb {
		d.note(path+".length", path+".length")
	}
	if multi {
		extra := 0
		for _, n := range set {
			if n < 0 {
				n = -n
			}
			extra += n
		}
		d.multi[path] = fmt.Sprintf("%d elements in one file but not the other (Snapshot blanked)", extra)
		if extra > 0 {
			d.note(path+"[]", path+"[]")
		}
	}
	return nil
}

// openList reads the start of a list, reporting true for null.
func openList(dec *json.Decoder) (bool, error) {
	t, err := dec.Token()
	if err != nil {
		return false, err
	}
	if t == nil {
		return true, nil
	}
	if d, ok := t.(json.Delim); !ok || d != '[' {
		return false, fmt.Errorf("expected a list, found %s", shape(t))
	}
	return false, nil
}

// object compares one object key by key, arrays inside it element-wise and
// objects named in objects streamed the same way. Members come in the same
// order from the same encoder; one present in a single file (an omitted
// empty field) or out of order is decoded whole and compared at the end,
// counted as a difference when the other file lacks it.
func (d *valueDiffer) object(path string, a, b *json.Decoder, arrays, objects, skip map[string]bool) error {
	if err := expectDelim(a, '{'); err != nil {
		return err
	}
	if err := expectDelim(b, '{'); err != nil {
		return err
	}
	join := func(k string) string { return strings.TrimPrefix(path+"."+k, ".") }
	big := func(k string) bool { return arrays[join(k)] || objects[join(k)] }
	decs := [2]*json.Decoder{a, b}
	pend := [2]map[string]any{{}, {}}
	var held [2]*string
	var done [2]bool
	// park decodes side i's held member whole and keeps it for later.
	park := func(i int) error {
		k := *held[i]
		held[i] = nil
		var x any
		if err := decs[i].Decode(&x); err != nil {
			return fmt.Errorf("%s: %w", redact([]byte(join(k))), err)
		}
		if y, ok := pend[1-i][k]; ok {
			delete(pend[1-i], k)
			if !skip[join(k)] {
				if i == 0 {
					d.diff(join(k), join(k), x, y)
				} else {
					d.diff(join(k), join(k), y, x)
				}
			}
			return nil
		}
		pend[i][k] = x
		return nil
	}
	for {
		for i := range decs {
			if held[i] == nil && !done[i] {
				k, ok, err := key(decs[i])
				if err != nil {
					return err
				}
				if ok {
					held[i] = &k
				} else {
					done[i] = true
				}
			}
		}
		if done[0] && done[1] {
			break
		}
		if held[0] != nil && held[1] != nil && *held[0] == *held[1] {
			p := join(*held[0])
			held = [2]*string{}
			var err error
			switch {
			case arrays[p]:
				err = d.elements2(p, a, b)
			case objects[p]:
				err = d.object(p, a, b, arrays, objects, skip)
			default:
				var x, y any
				if err = a.Decode(&x); err == nil {
					if err = b.Decode(&y); err == nil && !skip[p] {
						d.diff(p, p, x, y)
					}
				}
			}
			if err != nil {
				return fmt.Errorf("%s: %w", redact([]byte(p)), err)
			}
			continue
		}
		// The members differ: park the one the other file already parked,
		// else the one that is not a large list or object, else A's.
		i := 0
		switch {
		case held[0] == nil:
			i = 1
		case held[1] == nil:
			i = 0
		case pendHas(pend[0], *held[1]):
			i = 1
		case pendHas(pend[1], *held[0]):
			i = 0
		case big(*held[0]) && !big(*held[1]):
			i = 1
		}
		if err := park(i); err != nil {
			return err
		}
	}
	keys := map[string]bool{}
	for _, m := range pend {
		for k := range m {
			keys[k] = true
		}
	}
	for k := range keys {
		p := join(k)
		if !skip[p] {
			d.note(p, redact([]byte(p))+" (present in one file only)")
		}
	}
	return nil
}

func pendHas(m map[string]any, k string) bool { _, ok := m[k]; return ok }

func valueDiff(fa, fb string) (ValueReport, error) {
	d := &valueDiffer{counts: map[string]*PathCount{}, elements: map[string][2]int{}, multi: map[string]string{}}
	rep := func() ValueReport {
		r := ValueReport{Elements: d.elements, Multisets: d.multi}
		for _, c := range d.counts {
			r.Paths = append(r.Paths, *c)
			if c.Provenance {
				r.ProvenanceDiffs += c.Count
			} else {
				r.ValueDiffs += c.Count
			}
		}
		sort.Slice(r.Paths, func(i, j int) bool { return r.Paths[i].Path < r.Paths[j].Path })
		return r
	}
	a, err := decoder(fa)
	if err != nil {
		return rep(), err
	}
	defer a.Close()
	b, err := decoder(fb)
	if err != nil {
		return rep(), err
	}
	defer b.Close()
	err = d.object("", a.dec, b.dec, map[string]bool{
		"Rows":                true,
		"Evidence.ReadPrefix": true, "Evidence.Wallets": true, "Evidence.Labels": true, "Evidence.Archive": true,
		"Evidence.PrivateProjections": true, "Evidence.SourceCorrectionReads": true, "Evidence.Stops": true,
	}, map[string]bool{"Evidence": true}, nil)
	if err != nil {
		return rep(), err
	}
	if err := a.finish(); err != nil {
		return rep(), fmt.Errorf("%s: %w", fa, err)
	}
	if err := b.finish(); err != nil {
		return rep(), fmt.Errorf("%s: %w", fb, err)
	}
	return rep(), nil
}
