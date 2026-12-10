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
			d.diff(general+"."+g, exact+"."+k, x[k], y[k])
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

func decoder(path string) (*json.Decoder, io.Closer, error) {
	rc, err := open(path)
	if err != nil {
		return nil, nil, err
	}
	dec := json.NewDecoder(bufio.NewReaderSize(rc, 1<<20))
	dec.UseNumber()
	return dec, rc, nil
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
func (d *valueDiffer) elements2(path string, a, b *json.Decoder) error {
	if err := expectDelim(a, '['); err != nil {
		return err
	}
	if err := expectDelim(b, '['); err != nil {
		return err
	}
	var na, nb int
	multi := multisetArrays[path]
	set := map[[32]byte]int{}
	for i := 0; ; i++ {
		ma, mb := a.More(), b.More()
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
	if _, err := a.Token(); err != nil {
		return err
	}
	if _, err := b.Token(); err != nil {
		return err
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

// object compares one object key by key, arrays inside it element-wise.
func (d *valueDiffer) object(path string, a, b *json.Decoder, arrays map[string]bool, skip map[string]bool) error {
	if err := expectDelim(a, '{'); err != nil {
		return err
	}
	if err := expectDelim(b, '{'); err != nil {
		return err
	}
	for {
		ka, oka, err := key(a)
		if err != nil {
			return err
		}
		kb, okb, err := key(b)
		if err != nil {
			return err
		}
		if !oka || !okb {
			if oka != okb {
				return fmt.Errorf("%s: one file has more keys (%q, %q)", path, ka, kb)
			}
			return nil
		}
		if ka != kb {
			return fmt.Errorf("%s: keys differ in order or presence (%q, %q)", path, ka, kb)
		}
		p := strings.TrimPrefix(path+"."+ka, ".")
		if arrays[p] {
			if err := d.elements2(p, a, b); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			continue
		}
		var x, y any
		if err := a.Decode(&x); err != nil {
			return err
		}
		if err := b.Decode(&y); err != nil {
			return err
		}
		if skip[p] {
			continue
		}
		d.diff(p, p, x, y)
	}
}

func valueDiff(fa, fb string) (ValueReport, error) {
	d := &valueDiffer{counts: map[string]*PathCount{}, elements: map[string][2]int{}, multi: map[string]string{}}
	a, ca, err := decoder(fa)
	if err != nil {
		return ValueReport{}, err
	}
	defer ca.Close()
	b, cb, err := decoder(fb)
	if err != nil {
		return ValueReport{}, err
	}
	defer cb.Close()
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
	if err := expectDelim(a, '{'); err != nil {
		return rep(), err
	}
	if err := expectDelim(b, '{'); err != nil {
		return rep(), err
	}
	for {
		ka, oka, err := key(a)
		if err != nil {
			return rep(), err
		}
		kb, okb, err := key(b)
		if err != nil {
			return rep(), err
		}
		if !oka || !okb {
			if oka != okb {
				return rep(), fmt.Errorf("one file has more top-level keys")
			}
			break
		}
		if ka != kb {
			return rep(), fmt.Errorf("top-level keys differ (%q, %q)", ka, kb)
		}
		switch ka {
		case "Rows":
			err = d.elements2("Rows", a, b)
		case "Evidence":
			err = d.object("Evidence", a, b, map[string]bool{
				"Evidence.ReadPrefix": true, "Evidence.Wallets": true, "Evidence.Labels": true, "Evidence.Archive": true,
				"Evidence.PrivateProjections": true, "Evidence.SourceCorrectionReads": true, "Evidence.Stops": true,
			}, nil)
		default:
			var x, y any
			if err = a.Decode(&x); err == nil {
				if err = b.Decode(&y); err == nil {
					d.diff(ka, ka, x, y)
				}
			}
		}
		if err != nil {
			return rep(), fmt.Errorf("%s: %w", ka, err)
		}
	}
	return rep(), nil
}
