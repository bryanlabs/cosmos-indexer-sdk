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
