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

// generalize replaces every address in a path with {addr}.
func generalize(p string) string { return addrRe.ReplaceAllString(p, "{addr}") }

func (d *valueDiffer) note(general, exact string) {
	general, exact = generalize(general), redact([]byte(exact))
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
			e := exact + "." + redact([]byte(k))
			vx, okx := x[k]
			vy, oky := y[k]
			if okx != oky {
				d.note(general+"."+g, e+" (present in one file only)")
				continue
			}
			d.diff(general+"."+g, e, vx, vy)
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

// skipValue reads past one value token by token, holding none of it.
func skipValue(dec *json.Decoder) error {
	depth := 0
	for {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		if dl, ok := t.(json.Delim); ok {
			if dl == '{' || dl == '[' {
				depth++
			} else {
				depth--
			}
		}
		if depth == 0 {
			return nil
		}
	}
}

// fieldOrder is the order the encoder writes the members of each object
// whose members may be omitted (omitempty), so a member found in one file
// only is recognised without reading ahead.
var fieldOrder = map[string][]string{
	"": {"Run", "Rows", "Evidence"},
	"Evidence": {"ReadFailure", "ReadPrefix", "Wallets", "Labels", "Channels", "Archive",
		"PrivateProjections", "PrivateProfile", "SourceCorrectionReads", "SourceCorrectionProfile",
		"MaxHops", "LabelFile", "Resume", "Stops"},
}

func orderOf(path, k string) int {
	for i, f := range fieldOrder[path] {
		if f == k {
			return i
		}
	}
	return -1
}

// decodedList compares two decoded lists as elements2 compares streamed ones:
// null counts as empty, multiset lists ignore order and Snapshot.
func (d *valueDiffer) decodedList(path string, x, y any) {
	xs, okx := x.([]any)
	ys, oky := y.([]any)
	if (!okx && x != nil) || (!oky && y != nil) {
		d.note(path+"[]", path+"[]")
		return
	}
	d.elements[path] = [2]int{len(xs), len(ys)}
	if len(xs) != len(ys) {
		d.note(path+".length", path+".length")
	}
	if multisetArrays[path] {
		set := map[[32]byte]int{}
		for j, l := range [][]any{xs, ys} {
			for _, v := range l {
				if m, ok := v.(map[string]any); ok {
					delete(m, "Snapshot")
				}
				raw, _ := json.Marshal(v)
				set[sha256.Sum256(raw)] += 1 - 2*j
			}
		}
		extra := 0
		for _, n := range set {
			extra += max(n, -n)
		}
		d.multi[path] = fmt.Sprintf("%d elements in one file but not the other (Snapshot blanked)", extra)
		if extra > 0 {
			d.note(path+"[]", path+"[]")
		}
		return
	}
	for i := range min(len(xs), len(ys)) {
		d.diff(path+"[]", path+"["+strconv.Itoa(i)+"]", xs[i], ys[i])
	}
}

// object compares one object key by key, arrays inside it element-wise and
// objects named in objects streamed the same way. A member present in one
// file only (an omitted empty field) is found by the encoder's field order,
// read past without holding it and counted as a difference. Members of an
// object without a known order that do not line up are decoded whole and
// compared at the end.
func (d *valueDiffer) object(path string, a, b *json.Decoder, arrays, objects, skip map[string]bool) error {
	if err := expectDelim(a, '{'); err != nil {
		return err
	}
	if err := expectDelim(b, '{'); err != nil {
		return err
	}
	join := func(k string) string { return strings.TrimPrefix(path+"."+k, ".") }
	big := func(k string) bool { return arrays[join(k)] || objects[join(k)] }
	wrap := func(p string, err error) error { return fmt.Errorf("%s: %w", redact([]byte(p)), err) }
	decs := [2]*json.Decoder{a, b}
	pend := [2]map[string]any{{}, {}}
	var held [2]*string
	var done [2]bool
	compareDecoded := func(p string, x, y any) {
		switch {
		case skip[p]:
		case arrays[p]:
			d.decodedList(p, x, y)
		default:
			d.diff(p, p, x, y)
		}
	}
	// oneSided reads past side i's held member, known to be in that file only.
	oneSided := func(i int) error {
		k := *held[i]
		held[i] = nil
		if err := skipValue(decs[i]); err != nil {
			return wrap(join(k), err)
		}
		if !skip[join(k)] {
			d.note(join(k), join(k)+" (present in one file only)")
		}
		return nil
	}
	// park decodes side i's held member whole and keeps it for later.
	park := func(i int) error {
		k := *held[i]
		held[i] = nil
		var x any
		if err := decs[i].Decode(&x); err != nil {
			return wrap(join(k), err)
		}
		if y, ok := pend[1-i][k]; ok {
			delete(pend[1-i], k)
			if i == 0 {
				compareDecoded(join(k), x, y)
			} else {
				compareDecoded(join(k), y, x)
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
					if err = b.Decode(&y); err == nil {
						compareDecoded(p, x, y)
					}
				}
			}
			if err != nil {
				return wrap(p, err)
			}
			continue
		}
		// A member the other file already parked is matched with it.
		if parked := func() int {
			for i := range held {
				if held[i] != nil && pendHas(pend[1-i], *held[i]) {
					return i
				}
			}
			return -1
		}(); parked >= 0 {
			if err := park(parked); err != nil {
				return err
			}
			continue
		}
		// The members differ. When the field order knows both (or only one
		// is left), the earlier one is in one file only.
		if _, known := fieldOrder[path]; known {
			i := -1
			switch {
			case held[0] == nil:
				i = 1
			case held[1] == nil:
				i = 0
			default:
				oa, ob := orderOf(path, *held[0]), orderOf(path, *held[1])
				if oa >= 0 && ob >= 0 {
					i = 0
					if ob < oa {
						i = 1
					}
				}
			}
			if i >= 0 {
				if err := oneSided(i); err != nil {
					return err
				}
				continue
			}
		}
		// Otherwise park the one the other file already parked, else the one
		// that is not a large list or object, else A's.
		i := 0
		switch {
		case held[0] == nil:
			i = 1
		case held[1] == nil:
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
			d.note(p, p+" (present in one file only)")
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
		return rep(), fmt.Errorf("%s: %w", redact([]byte(fa)), err)
	}
	if err := b.finish(); err != nil {
		return rep(), fmt.Errorf("%s: %w", redact([]byte(fb)), err)
	}
	return rep(), nil
}
