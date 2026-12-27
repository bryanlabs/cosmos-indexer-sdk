package servicehttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestEndpointPinsOriginAndEncodesQuery(t *testing.T) {
	hits := 0
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; _, _ = w.Write([]byte(`{}`)) }))
	defer attacker.Close()
	expected := "token&chain=other#fragment"
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("denom") != expected {
			t.Errorf("query injection: %v", r.URL.Query())
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, attacker.URL, http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer service.Close()
	endpoint, err := New(&http.Client{Timeout: time.Second}, service.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/price", attacker.URL, "//" + attacker.Listener.Addr().String(), "/../price"} {
		var out map[string]bool
		if err := endpoint.GetJSON(path, url.Values{"denom": {expected}}, &out); err != nil || !out["ok"] {
			t.Fatalf("path %q: %v %v", path, out, err)
		}
	}
	if err := endpoint.GetJSON("/redirect", url.Values{"denom": {expected}}, &struct{}{}); err == nil {
		t.Fatal("redirect accepted")
	}
	if hits != 0 {
		t.Fatalf("request escaped configured origin: %d", hits)
	}
}

func TestEndpointRejectsInvalidConfiguration(t *testing.T) {
	for _, origin := range []string{"file:///etc/passwd", "https://user:secret@example.com", "https://example.com?target=other", "https://example.com#fragment", "https:opaque", "//example.com"} {
		if _, err := New(&http.Client{Timeout: time.Second}, origin); err == nil {
			t.Fatalf("accepted %q", origin)
		}
	}
}

func TestStatusErrorKeepsJSONRPCErrorData(t *testing.T) {
	for _, retry := range []*Retry{nil, {For: time.Millisecond, Max: time.Millisecond, Answer: func(*StatusError) bool { return true }, Logf: func(string, ...any) {}}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":-1,"error":{"code":-32603,"message":"Internal error","data":"height 5 is not available, lowest height is 9"}}`))
		}))
		e, err := New(&http.Client{Timeout: time.Second}, srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		if retry != nil {
			e = e.WithRetry(*retry)
		}
		var out struct{}
		err = e.GetJSON("/block", url.Values{"height": {"5"}}, &out)
		srv.Close()
		se, ok := err.(*StatusError)
		if !ok || se.Code != 500 || se.Data != "height 5 is not available, lowest height is 9" || se.Message != "" {
			t.Fatalf("retry %v: got %#v", retry != nil, err)
		}
		if se.Error() != "service HTTP status 500" {
			t.Fatalf("error text names the body: %q", se.Error())
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":2,"message":"invalid denom","error":"text"}`))
	}))
	defer srv.Close()
	e, _ := New(&http.Client{Timeout: time.Second}, srv.URL)
	var out struct{}
	if se, ok := e.GetJSON("/x", nil, &out).(*StatusError); !ok || se.Message != "invalid denom" || se.Data != "" {
		t.Fatalf("REST message lost: %#v", se)
	}
}

func TestEndpointReadsEndWithContext(t *testing.T) {
	var slow atomic.Bool
	slow.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() {
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `{"n":1}`)
	}))
	defer srv.Close()
	plain, err := New(http.DefaultClient, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	retries := 0
	plain = plain.WithRetry(Retry{For: time.Hour, Timeouts: true, sleep: func(time.Duration) { retries++ }})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	var out struct{ N int }
	start := time.Now()
	if err := plain.WithContext(ctx).GetJSON("/n", nil, &out); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if took := time.Since(start); took > 5*time.Second || retries != 0 {
		t.Fatalf("a read ended by its caller took %s and %d more tries", took, retries)
	}

	slow.Store(false)
	if err := plain.GetJSON("/n", nil, &out); err != nil || out.N != 1 {
		t.Fatalf("the endpoint it was made from: %v, %d", err, out.N)
	}
}
