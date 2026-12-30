package taxapi

import (
	"fmt"
	"math"
	"math/big"
	"slices"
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

// settlementReach is how far before an empty queue visit, or before a pool
// payment with no visit at all, an entry could have been created: well over
// the unbonding period and the longest a consumer chain could hold it.
const (
	visitReach   = 500_000
	releaseReach = 1_000_000
)

// settled is what the evidence says of the validators that had an empty
// queue visit. exact holds the balances the evidence proves at h. The others
// are in loose: their evidence is unclear, but not for h, where the ordinary
// completion accounting holds, since no entry the unclear evidence could
// concern was open then.
type settled struct {
	exact map[string]*big.Int
	loose map[string]bool
}

// A queue visit is not an entitlement. Reconcile affected validators using
// every creation, cancellation, anchor entry and exit, independent of h.
// Other validators keep the ordinary completion and slash accounting. A
// validator that cannot be reconciled is unknown only at the heights between
// the creation and the last possible payment of an entry in doubt.
func settlementAt(in ledgerInput, h int64) (settled, error) {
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
	out := settled{exact: map[string]*big.Int{}, loose: map[string]bool{}}
	markers := map[string]bool{}
	for _, e := range history {
		if e.Type == "unbacked_completion" && e.Height >= in.CoinEventsFrom && e.Height > h {
			return settled{}, ledgerUnknown{"missing ordinary pool payment"}
		}
		if e.Type != "complete_unbonding" {
			continue
		}
		for _, r := range e.records() {
			if r["delegator"] == in.Address && r["amount"] == "" {
				markers[r["validator"]] = true
			}
		}
	}
	complete := top > 0
	history = attributeReleases(in, history, markers, h, complete, clock)
	for v := range markers {
		var n *big.Int
		var err error
		if ambiguousCreationFor(in, history, v) {
			err = ledgerUnknown{"ambiguous unbonding creation"}
		} else {
			n, _, err = resolveValidator(in, history, v, h, complete, clock, false)
		}
		if err == nil {
			out.exact[v] = n
			continue
		}
		if !complete || doubtAt(in, history, v, h, clock) {
			return settled{}, err
		}
		out.loose[v] = true
	}
	// A payment nothing accounts for leaves the days before it in doubt.
	for _, e := range history {
		if e.Type != "delayed_unbonding" || e.Height <= h || e.Height-releaseReach > h {
			continue
		}
		for _, r := range e.records() {
			v := r["validator"]
			if r["delegator"] != in.Address || v != "" && (markers[v] || !complete) {
				continue
			}
			claimed := false
			for l := range out.loose {
				claimed = claimed || visitedBefore(in, history, l, e.Height)
			}
			if !claimed {
				return settled{}, ledgerUnknown{"unsubstantiated pool release"}
			}
		}
	}
	return out, nil
}

// visitedBefore reports an empty queue visit of v below height.
func visitedBefore(in ledgerInput, history []ledgerEvent, v string, height int64) bool {
	for _, e := range history {
		if e.Type != "complete_unbonding" || e.Height >= height || e.Height < in.HoldsFrom {
			continue
		}
		for _, r := range e.records() {
			if r["delegator"] == in.Address && r["validator"] == v && r["amount"] == "" {
				return true
			}
		}
	}
	return false
}

// ambiguousCreationFor reports a creation that may be the wallet's, or whose
// principal is contradicted, close enough below an empty visit of v to be
// the entry that visit concerned.
func ambiguousCreationFor(in ledgerInput, history []ledgerEvent, v string) bool {
	for _, a := range history {
		if a.Type != "ambiguous_creation" || !maybeOf(a, v) {
			continue
		}
		for _, e := range history {
			if e.Type != "complete_unbonding" || a.Height > 0 && (e.Height <= a.Height || e.Height-visitReach > a.Height) {
				continue
			}
			for _, r := range e.records() {
				if r["delegator"] == in.Address && r["validator"] == v && r["amount"] == "" {
					return true
				}
			}
		}
	}
	return false
}

// maybeOf reports an event that names v, or no validator at all.
func maybeOf(e ledgerEvent, v string) bool {
	named := false
	for _, r := range e.records() {
		if r["validator"] == v {
			return true
		}
		named = named || r["validator"] != ""
	}
	return !named
}

// attributeReleases names the validator of a pool payment that could be any
// of several, when only one of them has an unpaid entry of that amount.
func attributeReleases(in ledgerInput, history []ledgerEvent, markers map[string]bool, h int64, complete bool, clock *stakingClock) []ledgerEvent {
	open := false
	for _, e := range history {
		if e.Type == "delayed_unbonding" {
			for _, r := range e.records() {
				open = open || r["delegator"] == in.Address && r["validator"] == ""
			}
		}
	}
	if !open || !complete {
		return history
	}
	claims := map[string][]*claim{}
	for v := range markers {
		_, xs, err := resolveValidator(in, history, v, h, complete, clock, true)
		if err != nil {
			if !visitedBefore(in, history, v, math.MaxInt64) {
				continue
			}
			// Its unpaid entries are not known, so it could be any payment's.
			return history
		}
		claims[v] = xs
	}
	out := append([]ledgerEvent(nil), history...)
	name := func(i int, v string) {
		out[i].Attrs = []ledgerAttr{{"delegator", in.Address}, {"validator", v}, {"amount", out[i].records()[0]["amount"]}}
	}
	alike := map[string][]int{}
	for i, e := range out {
		if e.Type != "delayed_unbonding" {
			continue
		}
		r := e.records()[0]
		if r["delegator"] != in.Address || r["validator"] != "" {
			continue
		}
		cs, err := ledgerCoins(r["amount"], in.BondDenom)
		if err != nil {
			continue
		}
		p := releasePayment{e.Height, bondAmount(cs, in.BondDenom)}
		owner, owners := "", 0
		for v, xs := range claims {
			for _, x := range xs {
				if x.accepts(p) {
					owner, owners = v, owners+1
					break
				}
			}
		}
		if owners == 1 {
			name(i, owner)
		} else if owners > 1 {
			k := fmt.Sprint(e.Height, " ", p.amount)
			alike[k] = append(alike[k], i)
		}
	}
	// Equal payments of one block are interchangeable. With as many entries
	// as payments, and none of them fitting another payment, any pairing
	// gives the same balances.
	for _, group := range alike {
		var owners []string
		sole := true
		for v, xs := range claims {
			for _, x := range xs {
				fits, others := false, false
				for j, e := range history {
					if e.Type != "delayed_unbonding" {
						continue
					}
					r := e.records()[0]
					cs, err := ledgerCoins(r["amount"], in.BondDenom)
					if r["delegator"] != in.Address || err != nil || r["validator"] != "" && r["validator"] != v || !x.accepts(releasePayment{e.Height, bondAmount(cs, in.BondDenom)}) {
						continue
					}
					if slices.Contains(group, j) {
						fits = true
					} else {
						others = true
					}
				}
				if fits {
					owners = append(owners, v)
					sole = sole && !others
				}
			}
		}
		if sole && len(owners) == len(group) {
			for n, i := range group {
				name(i, owners[n])
			}
		}
	}
	return out
}

// doubtAt reports whether an entry of v that the evidence leaves unclear
// could have been open at h: from the first creation an empty visit could
// concern to the last pool payment that could be its own.
func doubtAt(in ledgerInput, history []ledgerEvent, v string, h int64, configured *stakingClock) bool {
	clock := hubStakingClock()
	if configured != nil {
		clock = *configured
	}
	type visited struct {
		height int64
		at     time.Time
		paid   *big.Int
		empty  bool
	}
	type creation struct {
		height int64
		due    time.Time
		net    *big.Int
		exact  bool
		unsure bool
	}
	byHeight := map[int64]*visited{}
	var creations []*creation
	type exit struct {
		height int64
		amount *big.Int
	}
	var exits []exit
	cancels := map[int64]*big.Int{}
	for _, e := range history {
		if e.Type == "ambiguous_creation" && maybeOf(e, v) {
			creations = append(creations, &creation{height: e.Height, unsure: true})
			continue
		}
		for _, r := range e.records() {
			if r["delegator"] != in.Address || r["validator"] != v && !(e.Type == "delayed_unbonding" && r["validator"] == "") {
				continue
			}
			n := new(big.Int)
			if cs, err := ledgerCoins(r["amount"], in.BondDenom); err == nil {
				n = bondAmount(cs, in.BondDenom)
			}
			switch e.Type {
			case "unbond":
				due, _, _ := clock.completion(e.Time, r["completion_time"])
				if e.heldPrincipal == zeroPrincipal {
					n = new(big.Int)
				}
				creations = append(creations, &creation{height: e.Height, due: due, net: n, exact: e.heldPrincipal != "", unsure: due.IsZero()})
			case "cancel_unbonding_delegation":
				if ch, err := strconv.ParseInt(r["creation_height"], 10, 64); err == nil {
					if cancels[ch] == nil {
						cancels[ch] = new(big.Int)
					}
					cancels[ch].Add(cancels[ch], n)
				}
			case "complete_unbonding":
				q := byHeight[e.Height]
				if q == nil {
					q = &visited{height: e.Height, at: e.Time, paid: new(big.Int)}
					byHeight[e.Height] = q
				}
				q.paid.Add(q.paid, n)
				q.empty = q.empty || r["amount"] == ""
			case "delayed_unbonding":
				exits = append(exits, exit{e.Height, n})
			}
		}
	}
	visits := make([]*visited, 0, len(byHeight))
	for _, q := range byHeight {
		visits = append(visits, q)
	}
	sort.Slice(visits, func(i, j int) bool { return visits[i].height < visits[j].height })
	open := map[int64]bool{}
	for _, a := range in.Anchor.Unbonding {
		if a.Validator == v {
			open[a.CreationHeight] = true
		}
	}
	// The visit of a creation is the first one at or after its maturity.
	reached := func(q *visited, c *creation) bool {
		return q.height > c.height && (q.at.IsZero() || !q.at.Add(clock.resolution-time.Nanosecond).Before(c.due))
	}
	for i, q := range visits {
		if !q.empty || q.height < in.HoldsFrom {
			continue
		}
		from, unknown, certain := q.height, false, true
		unpaid, rounded := new(big.Int), int64(0)
		for _, c := range creations {
			if c.unsure {
				if c.height < q.height && (c.height == 0 || q.height-visitReach <= c.height) {
					from, unknown = min(from, c.height), true
				}
				continue
			}
			if !reached(q, c) || i > 0 && reached(visits[i-1], c) {
				continue
			}
			certain = false
			left := new(big.Int).Set(c.net)
			if x := cancels[c.height]; x != nil {
				left.Sub(left, x)
			}
			if left.Sign() <= 0 {
				continue
			}
			from = min(from, c.height)
			if !open[c.height] {
				unpaid.Add(unpaid, left)
				if !c.exact {
					rounded++
				}
			}
		}
		if certain && !unknown {
			// Nothing explains the visit.
			from, unknown = q.height-visitReach, true
		}
		if from == q.height {
			continue
		}
		unpaid.Sub(unpaid, q.paid)
		if !unknown && q.paid.Sign() > 0 && unpaid.Cmp(big.NewInt(rounded)) <= 0 && unpaid.Sign() >= 0 {
			// Paid in full at the visit. The empty record is a duplicate.
			continue
		}
		to, later := q.height, new(big.Int)
		for _, x := range exits {
			if x.height > q.height {
				to = max(to, x.height)
				later.Add(later, x.amount)
			}
		}
		if !unknown && later.Sign() == 0 && unpaid.Cmp(big.NewInt(rounded)) <= 0 {
			// No more than the rounding of requests whose principal was not
			// logged, never paid and not open at the anchor: they held none.
			continue
		}
		if later.Sign() == 0 && (unknown || unpaid.Sign() > 0) || !unknown && unpaid.Cmp(new(big.Int).Add(later, big.NewInt(rounded))) > 0 {
			// Something may be owed that was never seen paid.
			to = in.Anchor.Height + 1
		}
		if from <= h && h < to {
			return true
		}
	}
	return false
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

func hubStakingClock() stakingClock {
	return stakingClock{resolution: time.Microsecond, knownPeriod: func(d time.Duration) bool { return d == flowUnbondingPeriod }}
}

// resolveValidator gives v's unbonding balance at h. With claimsOnly it stops
// at the entries a later pool payment has to settle.
func resolveValidator(in ledgerInput, history []ledgerEvent, v string, h int64, complete bool, configured *stakingClock, claimsOnly bool) (*big.Int, []*claim, error) {
	clock := hubStakingClock()
	if configured != nil {
		clock = *configured
	}
	before := func(at, due time.Time) bool {
		return !at.IsZero() && at.Add(clock.resolution-time.Nanosecond).Before(due)
	}
	unknown := ledgerUnknown{"incomplete or ambiguous unbonding lifecycle"}
	if v == "" {
		return nil, nil, unknown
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
				return nil, nil, unknown
			}
			n := bondAmount(cs, in.BondDenom)
			if !(e.Type == "complete_unbonding" && r["amount"] == "") && (len(cs) != 1 || n.Sign() <= 0) {
				return nil, nil, unknown
			}
			switch e.Type {
			case "unbond":
				if e.heldPrincipal == zeroPrincipal {
					if !fitsEntry(n, new(big.Int)) {
						return nil, nil, unknown
					}
					n = new(big.Int)
				} else if held := e.heldPrincipal; held != "" {
					coins, err := ledgerCoins(held, in.BondDenom)
					if err != nil || len(coins) != 1 {
						return nil, nil, unknown
					}
					actual := bondAmount(coins, in.BondDenom)
					if actual.Sign() <= 0 || !fitsEntry(n, actual) {
						return nil, nil, unknown
					}
					n = actual
				}
				due, latest, proven := clock.completion(e.Time, r["completion_time"])
				if due.IsZero() || complete && (e.Time.IsZero() || !e.Time.Before(due)) {
					return nil, nil, unknown
				}
				entries[e.Height] = append(entries[e.Height], &claim{created: e.Height, due: due, latest: latest, proven: proven, net: n, exact: e.heldPrincipal != ""})
			case "cancel_unbonding_delegation":
				ch, err := strconv.ParseInt(r["creation_height"], 10, 64)
				if err != nil || ch > e.Height {
					return nil, nil, unknown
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
		return total, nil, nil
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
			return nil, nil, unknown
		}
		x := es[0]
		// CancelUnbondingDelegation allows equality, not a later block time.
		if complete && (c.at.IsZero() || c.at.Add(clock.resolution-time.Nanosecond).After(x.due)) || exposed(x, c.height) {
			return nil, nil, unknown
		}
		x.net.Sub(x.net, c.amount)
		if x.net.Sign() < 0 {
			return nil, nil, unknown
		}
		for _, q := range visits {
			if q.height < c.height && !before(q.at, x.due) {
				return nil, nil, unknown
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
						return nil, nil, unknown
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
				return nil, nil, unknown
			}
			match = x
		}
		if match == nil {
			return nil, nil, unknown
		}
		if exposed(match, in.Anchor.Height) {
			return nil, nil, unknown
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
						return nil, nil, unknown
					}
					q = u
					break
				}
			}
			if q == nil {
				if !x.open && x.net.Sign() > 0 {
					return nil, nil, unknown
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
				return nil, nil, unknown
			}
			q.entries = append(q.entries, x)
		}
	}
	var delayed []*claim
	for i := len(visits) - 1; i >= 0; i-- {
		q := visits[i]
		if q.empty > len(q.entries)+q.cancelled {
			return nil, nil, unknown
		}
		var live []*claim
		for _, x := range q.entries {
			if !x.open && x.net.Sign() > 0 {
				if exposed(x, q.height) {
					return nil, nil, unknown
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
						return nil, nil, unknown
					}
				}
				if len(live) == 0 || !fitsEntry(live[0].net, q.paid) || live[0].exact && live[0].net.Cmp(q.paid) != 0 {
					return nil, nil, unknown
				}
				paid = 1
			}
			if paid == 0 {
				return nil, nil, unknown
			}
			for _, x := range live {
				if x.created != live[0].created {
					return nil, nil, unknown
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
				return nil, nil, unknown
			}
			merged := *live[0]
			merged.net = new(big.Int)
			for _, x := range live {
				if !x.exact || !x.sameInstant(&merged) {
					return nil, nil, unknown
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
	if claimsOnly {
		return nil, delayed, nil
	}
	// Check every possible exit, not just one arbitrary equal-receipt match.
	for _, x := range delayed {
		for _, r := range releases {
			if x.accepts(r) && exposed(x, r.height) {
				return nil, nil, unknown
			}
		}
	}
	owner, err := allocateReleases(delayed, releases)
	if err != nil {
		return nil, nil, err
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
		return nil, nil, unknown
	}
	return total, nil, nil
}
