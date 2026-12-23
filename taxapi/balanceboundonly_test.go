package taxapi

import "testing"

func TestBoundOnlyComparesFiguresApartFromBounds(t *testing.T) {
	stored := `{"liquid":{"uatom":"5"},"delegations":{"v1":"100"}}`
	for _, c := range []struct {
		walk string
		want bool
	}{
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"100"},"delegation_error":{"v1":"1"}}`, true},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"100"},"unbonding_error":{"v1":"1"}}`, true},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"101"},"delegation_error":{"v1":"1"}}`, false},
		{`{"liquid":{"uatom":"6"},"delegations":{"v1":"100"},"delegation_error":{"v1":"1"}}`, false},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"100","v2":"0"},"delegation_error":{"v2":"1"}}`, false},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"100"}}`, false},
		{`not json`, false},
	} {
		if got := boundOnly(c.walk, stored); got != c.want {
			t.Errorf("boundOnly(%s) = %v, want %v", c.walk, got, c.want)
		}
	}
}

func TestWithinBoundAllowsOnlyStatedRounding(t *testing.T) {
	stored := `{"liquid":{"uatom":"5"},"delegations":{"v1":"0"},"delegation_error":{"v1":"1"}}`
	for _, c := range []struct {
		walk string
		want bool
	}{
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"1","v2":"0"},"delegation_error":{"v1":"1","v2":"1"}}`, true},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"1"}}`, true},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"2"},"delegation_error":{"v1":"1"}}`, false},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"0","v2":"1"}}`, false},
		{`{"liquid":{"uatom":"6"},"delegations":{"v1":"0"},"delegation_error":{"v1":"1"}}`, false},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"0"},"delegation_error":{"v1":"1"},"unbonding":{"v1":"1"}}`, false},
		{`{"liquid":{"uatom":"5"},"delegations":{"v1":"-1"}}`, false},
		{`not json`, false},
	} {
		if got := withinBound(c.walk, stored); got != c.want {
			t.Errorf("withinBound(%s) = %v, want %v", c.walk, got, c.want)
		}
	}
}
