package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mask(t *testing.T, doc string) (string, *scanner) {
	t.Helper()
	var out bytes.Buffer
	s := newScanner(strings.NewReader(doc), &out, -1)
	if err := s.run(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	return out.String(), s
}

func TestScannerKeepsUnmaskedBytes(t *testing.T) {
	long := strings.Repeat("a", 1<<20-3) + `\\\"` + strings.Repeat(`\\`, 1<<19) + `x\"y`
	doc := `{"Run":{"Status":"reconciled","N":-1.5e3,"T":true,"F":false,"Z":null},` +
		`"Rows":[{"CreatedAt":"2026-01-01T00:00:00Z","Note":"a \"quoted\" \\ name é"}],` +
		`"Evidence":{"Labels":[{"Evidence":"account bytes","Kind":"x"}],"Wallets":[],"Long":"` + long + `"}}` + "\n"
	got, s := mask(t, doc)
	if got != doc {
		t.Fatalf("unmasked document changed (len %d vs %d)", len(got), len(doc))
	}
	if len(s.masked) != 0 || string(s.status) != "reconciled" {
		t.Fatalf("masked %v status %q", s.masked, s.status)
	}
	if !json.Valid([]byte(got)) {
		t.Fatal("output is not JSON")
	}
}

func TestScannerMasksOnlyTheListedPaths(t *testing.T) {
	doc := `{"Run":{"Status":"ok","ComputedAt":"2026-12-09T07:45:21Z"},"Rows":[{"CreatedAt":"keep","Snapshot":"keep"}],` +
		`"Evidence":{"Labels":[{"Evidence":"e","CreatedAt":"2026-12-09T07:45:21.3Z"},{"CreatedAt":"b"}],` +
		`"Wallets":[{"ClosingSource":{"Kind":"ledger_exact","Height":3}}],` +
		`"Archive":[{"Snapshot":"keep"}],` +
		`"PrivateProjections":[{"Snapshot":"1:2:"}],` +
		`"SourceCorrectionReads":[{"Snapshot":"279767739:279767739:","Status":"s"}],` +
		`"Resume":{"PriorAsOf":"2026-12-07","Refused":"a \"stop\" {changed}"},"MaxHops":10}}`
	got, s := mask(t, doc)
	want := `{"Run":{"Status":"ok","ComputedAt":null},"Rows":[{"CreatedAt":"keep","Snapshot":"keep"}],` +
		`"Evidence":{"Labels":[{"Evidence":"e","CreatedAt":null},{"CreatedAt":null}],` +
		`"Wallets":[{"ClosingSource":{"Kind":"ledger_exact","Height":3}}],` +
		`"Archive":[{"Snapshot":"keep"}],` +
		`"PrivateProjections":[{"Snapshot":null}],` +
		`"SourceCorrectionReads":[{"Snapshot":null,"Status":"s"}],` +
		`"MaxHops":10}}`
	if got != want {
		t.Fatalf("masked\n got %s\nwant %s", got, want)
	}
	var r struct{ PriorAsOf, Refused string }
	if err := json.Unmarshal(s.resume, &r); err != nil || r.PriorAsOf != "2026-12-07" || r.Refused != `a "stop" {changed}` {
		t.Fatalf("resume %s: %v", s.resume, err)
	}
	if s.masked["Run.ComputedAt"] != 1 || s.masked["Evidence.Labels[].CreatedAt"] != 2 || s.masked["Evidence.Resume"] != 1 ||
		s.masked["Evidence.SourceCorrectionReads[].Snapshot"] != 1 || s.masked["Evidence.PrivateProjections[].Snapshot"] != 1 {
		t.Fatalf("mask counts %v", s.masked)
	}
}

func gz(t *testing.T, dir, name, doc string) string {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	z.Write([]byte(doc))
	z.Close()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCompareNamesTheFirstDifferingPath(t *testing.T) {
	dir := t.TempDir()
	base := `{"Run":{"Status":"ok","ComputedAt":"%s"},"Rows":[],"Evidence":{"Labels":[{"Address":"cosmos1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq","CreatedAt":"%s"}],` +
		`"Wallets":[{"Address":"w"},{"Address":"cosmos1zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz","ClosingSource":{"Kind":"%s","Height":3}}],"Resume":%s}}` + "\n"
	f := func(stamp, kind, resume string) string {
		return fmtDoc(base, stamp, stamp, kind, resume)
	}
	a := gz(t, dir, "a.json.gz", f("2026-12-09T01:00:00Z", "ledger_exact", `{"PriorAsOf":"2026-12-07"}`))
	b := gz(t, dir, "b.json.gz", f("2026-12-09T02:00:00Z", "ledger_exact", `{}`))
	v, err := compare(a, b)
	if err != nil || !v.Identical || v.First != nil {
		t.Fatalf("masked-equal files: %+v %v", v, err)
	}
	if string(v.A.Resume) != `{"PriorAsOf":"2026-12-07"}` || v.A.Status != "ok" {
		t.Fatalf("file result %+v", v.A)
	}
	c := gz(t, dir, "c.json.gz", f("2026-12-09T03:00:00Z", "archive_exact", `{}`))
	v, err = compare(a, c)
	if err != nil || v.Identical || v.First == nil {
		t.Fatalf("differing files: %+v %v", v, err)
	}
	if v.First.PathA != "Evidence.Wallets[1].ClosingSource.Kind" || v.First.PathB != v.First.PathA {
		t.Fatalf("path %q %q", v.First.PathA, v.First.PathB)
	}
	if strings.Contains(v.First.ContextA, "cosmos1") || !strings.Contains(v.First.ContextA, "ADDR") {
		t.Fatalf("context not redacted: %s", v.First.ContextA)
	}
	short := gz(t, dir, "d.json.gz", `{"Run":{"Status":"ok","ComputedAt":"x"},"Rows":[]}`+"\n")
	if v, err = compare(a, short); err != nil || v.Identical || v.First == nil {
		t.Fatalf("shorter file: %+v %v", v, err)
	}
}

func fmtDoc(base string, args ...string) string {
	for _, a := range args {
		base = strings.Replace(base, "%s", a, 1)
	}
	return base
}

func TestValueDiffSplitsProvenanceFromValues(t *testing.T) {
	dir := t.TempDir()
	doc := `{"Run":{"Status":"ok","ComputedAt":"%s","DriftBase":"%s"},"Rows":[{"AmountBase":"1"}],"Evidence":{"Labels":[{"CreatedAt":"%s"}],` +
		`"Wallets":[{"ClosingSource":{"Kind":"%s","Height":3},"ActualLiquidBase":"%s"}],"Archive":[%s],` +
		`"SourceCorrectionReads":[{"Snapshot":"%s","Status":"n"}]}}`
	a := gz(t, dir, "a.json.gz", fmtDoc(doc, "t1", "0", "c1", "ledger_exact", "5", "", "1:1:"))
	b := gz(t, dir, "b.json.gz", fmtDoc(doc, "t2", "0", "c2", "archive_exact", "5", `{"Height":3}`, "2:2:"))
	r, err := valueDiff(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if r.ValueDiffs != 0 || r.ProvenanceDiffs == 0 {
		t.Fatalf("provenance only: %+v", r)
	}
	c := gz(t, dir, "c.json.gz", fmtDoc(doc, "t2", "0", "c2", "archive_exact", "6", `{"Height":3}`, "2:2:"))
	if r, err = valueDiff(a, c); err != nil || r.ValueDiffs != 1 {
		t.Fatalf("value diff: %+v %v", r, err)
	}
	for _, p := range r.Paths {
		if !p.Provenance && p.Path != "Evidence.Wallets[].ActualLiquidBase" {
			t.Fatalf("unexpected value path %+v", p)
		}
	}
}

func TestScannerDropsResumeWhereverItSits(t *testing.T) {
	for _, c := range []struct{ doc, want string }{
		{`{"Evidence":{"Resume":{"A":1},"B":2}}`, `{"Evidence":{"B":2}}`},
		{`{"Evidence":{"B":2,"Resume":"x"}}`, `{"Evidence":{"B":2}}`},
		{`{"Evidence":{"Resume":null}}`, `{"Evidence":{}}`},
		{`{"Evidence":{"A":1,"Resume":[1,{"x":"}"}],"B":2}}`, `{"Evidence":{"A":1,"B":2}}`},
		{"{\"Evidence\": {\n  \"A\": 1,\n  \"Resume\": {},\n  \"B\": 2\n}}", "{\"Evidence\": {\n  \"A\": 1,\n  \"B\": 2\n}}"},
		{`{"Run":{"Resume":1},"Evidence":{"X":{"Resume":1}}}`, `{"Run":{"Resume":1},"Evidence":{"X":{"Resume":1}}}`},
	} {
		got, _ := mask(t, c.doc)
		if got != c.want {
			t.Fatalf("%s\n got %s\nwant %s", c.doc, got, c.want)
		}
	}
}

func TestCompareIgnoresAnOmittedResume(t *testing.T) {
	dir := t.TempDir()
	a := gz(t, dir, "a.json.gz", `{"Run":{"Status":"ok"},"Evidence":{"A":1,"Resume":{"PriorAsOf":"2026-12-10","Refused":"cosmosvaloper1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"},"B":2}}`)
	b := gz(t, dir, "b.json.gz", `{"Run":{"Status":"ok"},"Evidence":{"A":1,"B":2}}`)
	v, err := compare(a, b)
	if err != nil || !v.Identical {
		t.Fatalf("%+v %v", v, err)
	}
	if strings.Contains(string(v.A.Resume), "cosmosvaloper1") || v.B.Resume != nil || v.A.Masked["Evidence.Resume"] != 1 {
		t.Fatalf("resume %s / %s, masked %v", v.A.Resume, v.B.Resume, v.A.Masked)
	}
}

func TestScannerRejectsABrokenMaskedValue(t *testing.T) {
	for _, doc := range []string{
		`{"Run":{"ComputedAt":{"a" 1}}}`,
		`{"Run":{"ComputedAt":[1 2]}}`,
		`{"Evidence":{"Resume":{"a":tru}}}`,
		`{"Evidence":{"Resume":{"a":1]}}`,
		`{"Run":{"ComputedAt":"x}}`,
	} {
		var out bytes.Buffer
		if err := newScanner(strings.NewReader(doc), &out, -1).run(); err == nil {
			t.Fatalf("accepted %s", doc)
		}
	}
}

func TestDifferencePathsRedactAddressKeys(t *testing.T) {
	dir := t.TempDir()
	k := "cosmos1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"
	a := gz(t, dir, "a.json.gz", `{"Run":{"Status":"ok"},"Evidence":{"Map":{"`+k+`":"1"}}}`)
	b := gz(t, dir, "b.json.gz", `{"Run":{"Status":"ok"},"Evidence":{"Map":{"`+k+`":"2"}}}`)
	v, err := compare(a, b)
	if err != nil || v.First == nil {
		t.Fatalf("%+v %v", v, err)
	}
	if strings.Contains(v.First.PathA, "cosmos1") || !strings.Contains(v.First.PathA, "ADDR") {
		t.Fatalf("path %s", v.First.PathA)
	}
	r, err := valueDiff(a, b)
	if err != nil || r.ValueDiffs != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	out, _ := json.Marshal(r)
	if strings.Contains(string(out), "cosmos1") {
		t.Fatalf("values report leaks an address: %s", out)
	}
	bad := gz(t, dir, "c.json.gz", `{"Run":{"Status":"ok"},"Evidence":{"Map":{"`+k+`":tru}}}`)
	if _, err := compare(a, bad); err == nil || strings.Contains(err.Error(), "cosmos1") || !strings.Contains(err.Error(), "Evidence.Map.ADDR") {
		t.Fatalf("syntax error %v", err)
	}
	named := gz(t, dir, k+".json.gz", `{"Run":{"Status":"ok"},"Evidence":{"Map":{"`+k+`":"1"}}}`)
	v, err = compare(named, b)
	out, _ = json.Marshal(v)
	if err != nil || strings.Contains(string(out), "cosmos1") {
		t.Fatalf("file name leaks: %s %v", out, err)
	}
	one := gz(t, dir, "d.json.gz", `{"Run":{"Status":"ok"},"Evidence":{"`+k+`":1}}`)
	r, err = valueDiff(one, gz(t, dir, "e.json.gz", `{"Run":{"Status":"ok"},"Evidence":{}}`))
	out, _ = json.Marshal(r)
	if err != nil || strings.Contains(string(out), "cosmos1") || r.ValueDiffs != 1 {
		t.Fatalf("one-sided key: %s %v", out, err)
	}
}

func TestValueDiffNullListsAndMissingMembers(t *testing.T) {
	dir := t.TempDir()
	a := gz(t, dir, "a.json.gz", `{"Run":{"Status":"ok"},"Rows":null,"Evidence":{"Wallets":null,"Resume":{"PriorAsOf":"x"},"Stops":[],"MaxHops":10}}`)
	b := gz(t, dir, "b.json.gz", `{"Run":{"Status":"ok"},"Rows":[],"Evidence":{"Wallets":[],"Stops":null,"MaxHops":10}}`)
	r, err := valueDiff(a, b)
	if err != nil || r.ValueDiffs != 0 || r.ProvenanceDiffs != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	c := gz(t, dir, "c.json.gz", `{"Run":{"Status":"ok"},"Rows":[{"A":"1"}],"Evidence":{"Wallets":[],"Stops":null}}`)
	if r, err = valueDiff(b, c); err != nil || r.ValueDiffs != 2 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestValueDiffRejectsATruncatedFile(t *testing.T) {
	dir := t.TempDir()
	doc := `{"Run":{"Status":"ok"},"Rows":[],"Evidence":{}}` + strings.Repeat(" ", 64)
	a := gz(t, dir, "a.json.gz", doc)
	raw, _ := os.ReadFile(a)
	cut := filepath.Join(dir, "cut.json.gz")
	os.WriteFile(cut, raw[:len(raw)-6], 0o600)
	if _, err := valueDiff(a, a); err != nil {
		t.Fatal(err)
	}
	if _, err := valueDiff(a, cut); err == nil {
		t.Fatal("accepted a truncated gzip")
	}
	if _, err := compare(a, cut); err == nil {
		t.Fatal("compare accepted a truncated gzip")
	}
	extra := gz(t, dir, "x.json.gz", doc+"{}")
	if _, err := valueDiff(a, extra); err == nil {
		t.Fatal("accepted data after the document")
	}
}

func TestValueDiffRealignsAfterAnExtraMember(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ a, b string }{
		{`{"Evidence":{"X":1,"Y":2}}`, `{"Evidence":{"X":1,"Resume":{},"Y":2}}`},
		{`{"Evidence":{"Wallets":[{"A":"1"}],"Resume":{},"Stops":[{"B":"2"}]}}`, `{"Evidence":{"Wallets":[{"A":"1"}],"Stops":[{"B":"2"}]}}`},
		{`{"Evidence":{"Wallets":[{"A":"1"}],"Stops":[{"B":"2"}]}}`, `{"Evidence":{"Wallets":[{"A":"1"}],"Resume":{},"Stops":[{"B":"2"}]}}`},
		{`{"Evidence":{"Wallets":[],"Z":3,"Resume":1}}`, `{"Evidence":{"Wallets":[],"Z":3}}`},
	} {
		r, err := valueDiff(gz(t, dir, "a.json.gz", c.a), gz(t, dir, "b.json.gz", c.b))
		if err != nil || r.ValueDiffs != 0 || r.ProvenanceDiffs != 1 || len(r.Paths) != 1 || r.Paths[0].Path != "Evidence.Resume" {
			t.Fatalf("%s / %s: %+v %v", c.a, c.b, r, err)
		}
	}
}

func TestReviewEdgeCases(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ a, b string }{
		{`{"Run":{"Status":"ok",xN":2}}`, `{"Run":{"Status":"ok","N":2}}`},
		{`{"Run":{"ComputedAt":"bad\q"}}`, `{"Run":{"ComputedAt":null}}`},
		{`{"Run":{"ComputedAt":"bad\u12"}}`, `{"Run":{"ComputedAt":null}}`},
	} {
		if v, err := compare(gz(t, dir, "a.json.gz", c.a), gz(t, dir, "b.json.gz", c.b)); err == nil {
			t.Fatalf("accepted %s: %+v", c.a, v)
		}
	}
	v, err := compare(gz(t, dir, "a.json.gz", `{"Evidence.Resume":1}`), gz(t, dir, "b.json.gz", `{"Evidence.Resume":2}`))
	if err != nil || v.Identical {
		t.Fatalf("literal dotted key masked: %+v %v", v, err)
	}
	v, err = compare(gz(t, dir, "a.json.gz", "{\"Evidence\":{\n  \"Resume\": {}\n}}"), gz(t, dir, "b.json.gz", `{"Evidence":{}}`))
	if err != nil || !v.Identical {
		t.Fatalf("pretty sole member: %+v %v", v, err)
	}
	r, err := valueDiff(gz(t, dir, "a.json.gz", `{"Evidence":{"Labels":[]}}`), gz(t, dir, "b.json.gz", `{"Evidence":{"ReadPrefix":[{}],"Labels":null}}`))
	if err != nil || r.ValueDiffs != 1 || r.Paths[0].Path != "Evidence.ReadPrefix" {
		t.Fatalf("null list after a one-sided member: %+v %v", r, err)
	}
	r, err = valueDiff(gz(t, dir, "a.json.gz", `{"Rows":[{"Memo":null}]}`), gz(t, dir, "b.json.gz", `{"Rows":[{}]}`))
	if err != nil || r.ValueDiffs != 1 {
		t.Fatalf("null vs absent member: %+v %v", r, err)
	}
	r, err = valueDiff(gz(t, dir, "a.json.gz", `{"Evidence":{"Wallets":[{"H":1},{"H":1}]}}`), gz(t, dir, "b.json.gz", `{"Evidence":{"ReadPrefix":[{}],"Wallets":[{"H":1},{"H":1}]}}`))
	if err != nil || r.ValueDiffs != 1 || r.Elements["Evidence.Wallets"] != [2]int{2, 2} {
		t.Fatalf("one-sided list before a shared one: %+v %v", r, err)
	}
}
