package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// slashNode answers the slashes query as the chain does: from the state at the
// asked height, filtered by validator period, never by block height.
func slashNode(t *testing.T, periodAt map[int64]int64) *runner {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		state, _ := strconv.ParseInt(q.Header.Get("x-cosmos-block-height"), 10, 64)
		hi, _ := strconv.ParseInt(q.URL.Query().Get("ending_height"), 10, 64)
		out := ""
		for h, period := range periodAt {
			if (state == 0 || h <= state) && period <= hi {
				if out != "" {
					out += ","
				}
				out += fmt.Sprintf(`{"validator_period":"%d","fraction":"0.0001"}`, period)
			}
		}
		fmt.Fprintf(w, `{"slashes":[%s],"pagination":{"next_key":null}}`, out)
	}))
	t.Cleanup(srv.Close)
	return &runner{node: srv.URL, archive: srv.URL, client: srv.Client()}
}

func TestSlashedAtReadsTheBlock(t *testing.T) {
	r := slashNode(t, map[int64]int64{1200: 13, 98765: 40})
	for h, want := range map[int64]bool{1199: false, 1200: true, 1201: false, 98765: true, 13: false} {
		if got, err := r.slashedAt("v", h); err != nil || got != want {
			t.Errorf("height %d: %v %v, want %v", h, got, err, want)
		}
	}
	all, err := r.validatorSlashes(r.node, "v", 0)
	if err != nil || len(all) != 2 {
		t.Fatalf("got %+v %v", all, err)
	}
	r.archive = ""
	if _, err := r.slashedAt("v", 1200); err == nil {
		t.Fatal("no archive must be an error")
	}
}
