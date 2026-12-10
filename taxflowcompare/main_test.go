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
		`"Resume":null,"MaxHops":10}}`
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
