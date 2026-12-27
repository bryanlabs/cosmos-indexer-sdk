package taxapi

import (
	"math/big"
	"sort"
)

type releasePayment struct {
	height int64
	amount *big.Int
	used   bool
}

// A pre-v15 request can exceed the eventual payment by one. If two
// distinct amounts are possible we cannot tell which balance to restore.
func settledPayment(p []releasePayment, maturity int64, net *big.Int) (*big.Int, error) {
	match := -1
	for i, r := range p {
		if r.used || r.height <= maturity || r.amount.Sign() <= 0 {
			continue
		}
		d := new(big.Int).Sub(net, r.amount)
		if d.Sign() < 0 || d.Cmp(big.NewInt(1)) > 0 {
			continue
		}
		if match >= 0 && p[match].amount.Cmp(r.amount) != 0 {
			return nil, ledgerUnknown{"ambiguous delayed unbonding payment"}
		}
		if match < 0 || r.height < p[match].height {
			match = i
		}
	}
	if match < 0 {
		return nil, ledgerUnknown{"missing delayed unbonding payment"}
	}
	p[match].used = true
	return p[match].amount, nil
}

// An empty completion is not a payment. Check the loaded history even
// when the requested block falls between maturity and the missing receipt.
func checkEmptyMaturities(in ledgerInput) error {
	var markers map[string][]int64
	for _, e := range in.Events {
		if e.Type == "complete_unbonding" {
			for _, r := range e.records() {
				if r["delegator"] == in.Address && r["amount"] == "" {
					if markers == nil {
						markers = map[string][]int64{}
					}
					v := r["validator"]
					markers[v] = append(markers[v], e.Height)
				}
			}
		}
	}
	for v, hs := range markers {
		var releases, open []int64
		paid := map[int64]bool{}
		for _, e := range in.Events {
			if e.Type == "complete_unbonding" {
				for _, r := range e.records() {
					if r["delegator"] == in.Address && r["validator"] == v && r["amount"] != "" {
						paid[e.Height] = true
					}
				}
			}
			if e.Type == "delayed_unbonding" {
				for _, r := range e.records() {
					if r["validator"] == v && r["delegator"] == in.Address {
						releases = append(releases, e.Height)
					}
				}
			}
		}
		for _, a := range in.Anchor.Unbonding {
			if a.Validator == v {
				open = append(open, a.CreationHeight)
			}
		}
		sort.Slice(hs, func(i, j int) bool { return hs[i] > hs[j] })
		sort.Slice(releases, func(i, j int) bool { return releases[i] > releases[j] })
		sort.Slice(open, func(i, j int) bool { return open[i] > open[j] })
		for _, h := range hs {
			// Repeated queue processing in one block can emit a paid
			// group and then an empty event for the same validator.
			if paid[h] {
				continue
			}
			for len(open) > 0 && open[0] >= h {
				open = open[1:]
			}
			if len(open) > 0 {
				open = open[1:]
				continue
			}
			if len(releases) == 0 || releases[0] <= h {
				return ledgerUnknown{"empty unbonding maturity without settlement evidence"}
			}
			releases = releases[1:]
		}
	}
	return nil
}
