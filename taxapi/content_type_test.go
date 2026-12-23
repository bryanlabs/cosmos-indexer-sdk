package taxapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// requireJSONAnswer fails unless rr is a 200 whose Content-Type is
// application/json. The site's period close (close-client.ts closeJson)
// refuses any other content type, and Go sniffs a body written with no
// Content-Type as text/plain.
func requireJSONAnswer(t *testing.T, what string, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("%s: status %d %s", what, rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get(apiContentType); got != apiJSONContentType {
		t.Fatalf("%s: Content-Type %q, want %q", what, got, apiJSONContentType)
	}
}

func TestWriteJSONDefaultsToJSONContentType(t *testing.T) {
	rr := httptest.NewRecorder()
	writeJSON(rr, map[string]any{"ok": true})
	requireJSONAnswer(t, "writeJSON with no Content-Type", rr)

	rr = httptest.NewRecorder()
	rr.Header().Set(apiContentType, problemContentType)
	writeJSON(rr, map[string]any{"ok": true})
	if got := rr.Header().Get(apiContentType); got != problemContentType {
		t.Fatalf("writeJSON replaced a Content-Type the handler set: %q", got)
	}
}

// The reference answers the site reads (catalog, tag vocabulary, memo check)
// are JSON by their Content-Type, not only by their body.
func TestReferenceAnswersHaveJSONContentType(t *testing.T) {
	s := NewServer(nil, NewOracle("http://oracle.invalid", "http://rest.invalid"), NativeAsset{})
	h := s.Handler()
	for _, path := range []string{
		"/catalog",
		"/tags/vocabulary",
		"/validators/attest/check?memo=bryanlabs-tax:jurisdiction+v1+country=ch",
		"/validators/attest/check?memo=not-a-memo",
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(apiMethodGET, path, nil))
		requireJSONAnswer(t, path, rr)
	}
}

func TestChainReleasesHasJSONContentType(t *testing.T) {
	db := isolatedAPIFixtureDB(t)
	if err := db.AutoMigrate(&ChainReleaseCheck{}); err != nil {
		t.Fatal(err)
	}
	s := NewServer(db, NewOracle("http://oracle.invalid", "http://rest.invalid"), NativeAsset{})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(apiMethodGET, "/chain/releases", nil))
	requireJSONAnswer(t, "/chain/releases with no watcher run", rr)

	if err := db.Create(&ChainReleaseCheck{CheckedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(apiMethodGET, "/chain/releases", nil))
	requireJSONAnswer(t, "/chain/releases after a watcher run", rr)
}
