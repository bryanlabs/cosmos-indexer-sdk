package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestValidatorSlashesBisection(t *testing.T) {
	heights := []int64{1200, 98765}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		lo, _ := strconv.ParseInt(q.URL.Query().Get("starting_height"), 10, 64)
		hi, _ := strconv.ParseInt(q.URL.Query().Get("ending_height"), 10, 64)
		out := `{"slashes":[`
		n := 0
		for _, h := range heights {
			if h >= lo && h <= hi {
				if n > 0 {
					out += ","
				}
				out += fmt.Sprintf(`{"validator_period":"1","fraction":"0.0001%d"}`, h%10)
				n++
			}
		}
		fmt.Fprint(w, out+`]}`)
	}))
	defer srv.Close()
	r := &runner{node: srv.URL, client: srv.Client()}
	got, err := r.validatorSlashes("v", 1000, 200000)
	if err != nil || len(got) != 2 || got[0].Height != 1200 || got[1].Height != 98765 {
		t.Fatalf("got %+v %v", got, err)
	}
	got, _ = r.validatorSlashes("v", 1201, 200000)
	if len(got) != 1 || got[0].Height != 98765 {
		t.Fatalf("lower bound ignored: %+v", got)
	}
}
