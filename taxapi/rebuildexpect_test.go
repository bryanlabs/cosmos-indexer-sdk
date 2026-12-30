package taxapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

func TestRebuildExpectPinsRows(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rows := func(anchor int64, amount string) []byte {
		var b bytes.Buffer
		r := BalanceDay{Chain: "cosmoshub-4", Address: "a", Day: day, Height: 10, AnchorHeight: anchor, Holdings: `{"anchor_height":42,"liquid":{"uatom":"` + amount + `"}}`}
		if err := writeDayLines(&b, []BalanceDay{r, r}); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	sum := func(b []byte) string {
		h := sha256.Sum256(b)
		return hex.EncodeToString(h[:])
	}
	checked := rows(500, "7")
	// The precheck strips the field the way sed -E 's/"anchor_height":[0-9]+,//'
	// does: the first on each line only, so a nested one stays.
	stripped := strings.ReplaceAll(string(checked), `"day":"2026-12-01","height":10,"anchor_height":500,`, `"day":"2026-12-01","height":10,`)
	if strings.Count(stripped, `"anchor_height":42,`) != 2 {
		t.Fatal("fixture lost its nested field")
	}
	e := RebuildExpect{Before: sum(rows(50, "3")), After: sum([]byte(stripped))}

	if err := e.check(rows(50, "3"), rows(900, "7")); err != nil {
		t.Fatalf("a walk anchored higher with the same rows was refused: %v", err)
	}
	if err := e.check(rows(50, "3"), rows(900, "8")); err == nil || !strings.Contains(err.Error(), "rebuilt rows differ") {
		t.Fatalf("a changed amount was not refused: %v", err)
	}
	if err := e.check(rows(51, "3"), rows(500, "7")); err == nil || !strings.Contains(err.Error(), "stored rows differ") {
		t.Fatalf("a changed stored anchor was not refused: %v", err)
	}
	if err := e.check(rows(50, "4"), rows(500, "7")); err == nil {
		t.Fatal("a changed stored amount was not refused")
	}
	if err := (RebuildExpect{}).check(rows(1, "1"), rows(2, "2")); err != nil {
		t.Fatalf("no digests should check nothing: %v", err)
	}
}

// A day appended after the checked walk adds lines past Through and must not
// void the check; any difference up to Through still does.
func TestRebuildExpectThroughDay(t *testing.T) {
	line := func(day, amount string) string {
		return `{"chain":"c","address":"a","day":"` + day + `","height":1,"anchor_height":9,"status":"ok","reason":"","holdings":{"day":"2099-01-01","x":"` + amount + `"}}` + "\n"
	}
	sum := func(s string) string {
		h := sha256.Sum256(withoutAnchors([]byte(s)))
		return hex.EncodeToString(h[:])
	}
	raw := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	checked := line("2026-12-26", "1") + line("2026-12-27", "2")
	e := RebuildExpect{Before: raw(checked), After: sum(checked), Through: "2026-12-27"}
	grown := checked + line("2026-12-28", "3")
	if err := e.check([]byte(grown), []byte(grown)); err != nil {
		t.Fatalf("a later day voided the check: %v", err)
	}
	changed := line("2026-12-26", "1") + line("2026-12-27", "7")
	if e.check([]byte(changed), []byte(checked)) == nil || e.check([]byte(checked), []byte(changed)) == nil {
		t.Fatal("a changed checked day passed")
	}
	if e.check([]byte(checked+"{}\n"), []byte(checked)) == nil {
		t.Fatal("a line without a day passed")
	}
	e.Through = ""
	if e.check([]byte(grown), []byte(grown)) == nil {
		t.Fatal("without Through a later day must differ")
	}
}
