package taxapi

import (
	"math/big"
	"sort"
	"strconv"
	"time"
)

type releasePayment struct {
	height int64
	amount *big.Int
}

func fitsEntry(net, amount *big.Int) bool {
	d := new(big.Int).Sub(net, amount)
	return d.Sign() >= 0 && d.Cmp(big.NewInt(1)) <= 0
}

// A queue visit is not an entitlement. Reconcile affected validators using
// every creation, cancellation, anchor entry and exit, independent of h.
// Other validators keep the ordinary completion and slash accounting.
func settlementAt(in ledgerInput, h int64) (map[string]*big.Int, error) {
	history := in.Events
	var top int64
	var clock *stakingClock
	for _, e := range in.Events {
		if e.settlement != nil && e.Height > top {
			top = e.Height
			history = e.settlement
			clock = e.clock
		}
	}
	out := map[string]*big.Int{}
	for _, e := range history {
		if e.Type == "ambiguous_creation" {
			return nil, ledgerUnknown{"ambiguous unbonding creation"}
		}
		if e.Type == "unbacked_completion" && e.Height >= in.CoinEventsFrom {
			return nil, ledgerUnknown{"missing ordinary pool payment"}
		}
		if e.Type != "complete_unbonding" && e.Type != "delayed_unbonding" {
			continue
		}
		for _, r := range e.records() {
			if r["delegator"] != in.Address {
				continue
			}
			v := r["validator"]
			if e.Type == "delayed_unbonding" && (v == "" || top > 0 && out[v] == nil) {
				return nil, ledgerUnknown{"unsubstantiated pool release"}
			}
			if e.Type == "complete_unbonding" && r["amount"] == "" {
				out[v] = new(big.Int)
			}
		}
	}
	for v := range out {
		n, err := resolveValidator(in, history, v, h, top > 0, clock)
		if err != nil {
			return nil, err
		}
		out[v] = n
	}
	return out, nil
}

type claim struct {
	created, maturity int64
	due, latest       time.Time
	proven            bool
	net               *big.Int
	open              bool
	exact             bool
}
type visit struct {
	height           int64
	at               time.Time
	paid             *big.Int
	empty, cancelled int
	entries          []*claim
}

// SQL headers are truncated to microseconds. SDK v0.47 Undelegate adds
// UnbondingTime to the header, then msg_server prints only RFC3339 seconds.
// Use inclusive bounds, never assume the discarded digits were zero.
type stakingClock struct {
	resolution  time.Duration
	knownPeriod func(time.Duration) bool
}

func (c stakingClock) completion(created time.Time, raw string) (time.Time, time.Time, bool) {
	d, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	if len(raw) > 19 && (raw[19] == '.' || raw[19] == ',') {
		return d, d, true
	}
	period := d.Sub(created.Truncate(time.Second))
	if !created.IsZero() && period > 0 && c.knownPeriod(period) && created.Add(period).Truncate(time.Second).Equal(d) {
		lo := created.Add(period)
		return lo, lo.Add(c.resolution - time.Nanosecond), true
	}
	// Other durations can still be bracketed, but equal printed seconds
	// alone cannot prove that two creations were merged by AddEntry.
	return d, d.Add(time.Second - time.Nanosecond), false
}

func (x *claim) sameInstant(y *claim) bool {
	return x.proven && y.proven && x.created == y.created && x.due.Equal(y.due) && x.latest.Equal(y.latest)
}

func resolveValidator(in ledgerInput, history []ledgerEvent, v string, h int64, complete bool, configured *stakingClock) (*big.Int, error) {
	clock := stakingClock{resolution: time.Microsecond, knownPeriod: func(d time.Duration) bool { return d == flowUnbondingPeriod }}
	if configured != nil {
		clock = *configured
	}
	before := func(at, due time.Time) bool {
		return !at.IsZero() && at.Add(clock.resolution-time.Nanosecond).Before(due)
	}
	unknown := ledgerUnknown{"incomplete or ambiguous unbonding lifecycle"}
	if v == "" {
		return nil, unknown
	}
	var visits []*visit
	byHeight := map[int64]*visit{}
	entries := map[int64][]*claim{}
	type cancel struct {
		created, height int64
		at              time.Time
		amount          *big.Int
	}
	var releases []releasePayment
	var cancels []cancel
	total := new(big.Int)
	previous := map[int64]time.Time{}
	for _, e := range history {
		if e.Type == "before_maturity" {
			previous[e.Height+1] = e.Time
			continue
		}
		for _, r := range e.records() {
			if r["delegator"] != in.Address || r["validator"] != v {
				continue
			}
			cs, err := ledgerCoins(r["amount"], in.BondDenom)
			if err != nil {
				return nil, unknown
			}
			n := bondAmount(cs, in.BondDenom)
			if !(e.Type == "complete_unbonding" && r["amount"] == "") && (len(cs) != 1 || n.Sign() <= 0) {
				return nil, unknown
			}
			switch e.Type {
			case "unbond":
				if held := e.heldPrincipal; held != "" {
					coins, err := ledgerCoins(held, in.BondDenom)
					if err != nil || len(coins) != 1 {
						return nil, unknown
					}
					actual := bondAmount(coins, in.BondDenom)
					if actual.Sign() <= 0 || !fitsEntry(n, actual) {
						return nil, unknown
					}
					n = actual
				}
				due, latest, proven := clock.completion(e.Time, r["completion_time"])
				if due.IsZero() || complete && (e.Time.IsZero() || !e.Time.Before(due)) {
					return nil, unknown
				}
				entries[e.Height] = append(entries[e.Height], &claim{created: e.Height, due: due, latest: latest, proven: proven, net: n, exact: e.heldPrincipal != ""})
			case "cancel_unbonding_delegation":
				ch, err := strconv.ParseInt(r["creation_height"], 10, 64)
				if err != nil || ch > e.Height {
					return nil, unknown
				}
				cancels = append(cancels, cancel{ch, e.Height, e.Time, n})
			case "complete_unbonding":
				q := byHeight[e.Height]
				if q == nil {
					q = &visit{height: e.Height, at: e.Time, paid: new(big.Int)}
					byHeight[e.Height] = q
					visits = append(visits, q)
				}
				if n.Sign() == 0 {
					q.empty++
				} else {
					q.paid.Add(q.paid, n)
				}
			case "delayed_unbonding":
				releases = append(releases, releasePayment{e.Height, n})
			}
		}
	}
	// A manually batched walker can receive a pre-attributed exit before its
	// creation batch. SQL callers always supply the prefix for empty markers.
	if !complete && len(entries) == 0 && len(visits) == 1 && len(releases) == 1 && releases[0].height > visits[0].height && len(cancels) == 0 && visits[0].paid.Sign() == 0 && visits[0].empty == 1 {
		if h < releases[0].height {
			total.Set(releases[0].amount)
		}
		return total, nil
	}
	sort.Slice(visits, func(i, j int) bool { return visits[i].height < visits[j].height })
	// A validator fraction is not an entry burn. Do not interpret a
	// possible loss as rounding, or assume the principal survived intact.
	exposed := func(x *claim, end int64) bool {
		for _, sl := range in.Slashes {
			if sl.Validator == v && sl.Height > x.created && sl.Height <= end && (sl.DoubleSign || sl.Height-2 <= x.created) && sl.Fraction.IsPositive() {
				return true
			}
		}
		return false
	}
	for _, c := range cancels {
		es := entries[c.created]
		if len(es) != 1 {
			return nil, unknown
		}
		x := es[0]
		// CancelUnbondingDelegation allows equality, not a later block time.
		if complete && (c.at.IsZero() || c.at.Add(clock.resolution-time.Nanosecond).After(x.due)) || exposed(x, c.height) {
			return nil, unknown
		}
		x.net.Sub(x.net, c.amount)
		if x.net.Sign() < 0 {
			return nil, unknown
		}
		for _, q := range visits {
			if q.height < c.height && !before(q.at, x.due) {
				return nil, unknown
			}
		}
		if x.created <= h && h < c.height {
			total.Add(total, c.amount)
		}
	}
	for _, a := range in.Anchor.Unbonding {
		if a.Validator != v {
			continue
		}
		// A summed anchor is proof only for the entire creation group.
		// Do not search subsets or apportion a rounding difference. Keep
		// individual claims for queue marker cardinality.
		es := entries[a.CreationHeight]
		if len(es) > 1 {
			sum := new(big.Int)
			for _, x := range es {
				sum.Add(sum, x.net)
			}
			if sum.Cmp(a.Balance) == 0 {
				for _, x := range es {
					if x.open || !x.exact || !x.sameInstant(es[0]) || exposed(x, in.Anchor.Height) {
						return nil, unknown
					}
					x.open = true
				}
				if a.CreationHeight <= h {
					total.Add(total, a.Balance)
				}
				continue
			}
		}
		var match *claim
		for _, x := range entries[a.CreationHeight] {
			if x.open || x.net.Sign() == 0 || !fitsEntry(x.net, a.Balance) || x.exact && x.net.Cmp(a.Balance) != 0 {
				continue
			}
			if match != nil && (match.net.Cmp(x.net) != 0 || !match.sameInstant(x) || match.exact != x.exact) {
				return nil, unknown
			}
			match = x
		}
		if match == nil {
			return nil, unknown
		}
		if exposed(match, in.Anchor.Height) {
			return nil, unknown
		}
		match.open = true
		if a.CreationHeight <= h {
			total.Add(total, a.Balance)
		}
	}
	for _, es := range entries {
		for _, x := range es {
			var q *visit
			for _, u := range visits {
				if u.height > x.created && !before(u.at, x.due) {
					if u.at.Before(x.latest) {
						return nil, unknown
					}
					q = u
					break
				}
			}
			if q == nil {
				if !x.open && x.net.Sign() > 0 {
					return nil, unknown
				}
				continue
			}
			// A stale queue marker at the original maturity is optional.
			// Never put a cancelled entry in the live visit or carry it forward.
			if x.net.Sign() == 0 {
				if !complete || before(previous[q.height], x.due) {
					q.cancelled++
				}
				continue
			}
			if complete && !before(previous[q.height], x.due) {
				return nil, unknown
			}
			q.entries = append(q.entries, x)
		}
	}
	var delayed []*claim
	for i := len(visits) - 1; i >= 0; i-- {
		q := visits[i]
		if q.empty > len(q.entries)+q.cancelled {
			return nil, unknown
		}
		var live []*claim
		for _, x := range q.entries {
			if !x.open && x.net.Sign() > 0 {
				if exposed(x, q.height) {
					return nil, unknown
				}
				live = append(live, x)
			}
		}
		// A paid sum can cover several entries. Permit a split with delayed
		// exits only when the remaining entries have identical histories.
		paid := 0
		if q.paid.Sign() > 0 {
			sum := new(big.Int)
			var rounding int64
			for _, x := range live {
				if !x.exact {
					rounding++
				}
				sum.Add(sum, x.net)
			}
			diff := new(big.Int).Sub(sum, q.paid)
			if diff.Sign() >= 0 && diff.Cmp(big.NewInt(rounding)) <= 0 {
				paid = len(live)
			} else {
				for _, x := range live {
					if x.created != live[0].created || x.net.Cmp(live[0].net) != 0 || x.exact != live[0].exact {
						return nil, unknown
					}
				}
				if len(live) == 0 || !fitsEntry(live[0].net, q.paid) || live[0].exact && live[0].net.Cmp(q.paid) != 0 {
					return nil, unknown
				}
				paid = 1
			}
			if paid == 0 {
				return nil, unknown
			}
			for _, x := range live {
				if x.created != live[0].created {
					return nil, unknown
				}
			}
			if live[0].created <= h && h < q.height {
				total.Add(total, q.paid)
			}
		}
		if len(live)-paid > q.empty || len(live) > 1 && paid == 0 && len(releases) == 1 {
			// SDK v0.47.7 UnbondingDelegation.AddEntry coalesces equal
			// creation heights and completion instants. Only infer that shape
			// for independently proven inputs. InsertUBDQueue can still emit
			// one marker per creation. With multiple markers require a sole
			// exit, otherwise leave separate claims to global allocation.
			if (q.empty != 1 && q.empty != len(live)) || paid != 0 || len(live) != len(q.entries) {
				return nil, unknown
			}
			merged := *live[0]
			merged.net = new(big.Int)
			for _, x := range live {
				if !x.exact || !x.sameInstant(&merged) {
					return nil, unknown
				}
				merged.net.Add(merged.net, x.net)
			}
			live = []*claim{&merged}
		}
		for _, x := range live[paid:] {
			x.maturity = q.height
			delayed = append(delayed, x)
		}
	}
	// Check every possible exit, not just one arbitrary equal-receipt match.
	for _, x := range delayed {
		for _, r := range releases {
			if x.accepts(r) && exposed(x, r.height) {
				return nil, unknown
			}
		}
	}
	owner, err := allocateReleases(delayed, releases)
	if err != nil {
		return nil, err
	}
	for j, r := range releases {
		if delayed[owner[j]].created <= h {
			total.Add(total, r.amount)
		}
		if r.height <= h {
			total.Sub(total, r.amount)
		}
	}
	if total.Sign() < 0 {
		return nil, unknown
	}
	return total, nil
}
