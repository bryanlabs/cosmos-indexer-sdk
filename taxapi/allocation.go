package taxapi

func (x *claim) accepts(r releasePayment) bool {
	return r.height > x.maturity && r.amount.Sign() > 0 && (x.net.Cmp(r.amount) == 0 || !x.exact && fitsEntry(x.net, r.amount))
}

// Match all delayed claims to distinct receipts before judging ambiguity.
// An evidenced principal, less cancellations, has no rounding allowance.
func allocateReleases(xs []*claim, p []releasePayment) ([]int, error) {
	missing := ledgerUnknown{"unmatched delayed unbonding payment"}
	n := len(xs)
	if n != len(p) {
		return nil, missing
	}
	edges := make([][]int, n)
	owner := make([]int, n)
	for i, x := range xs {
		owner[i] = -1
		for j, r := range p {
			if x.accepts(r) {
				edges[i] = append(edges[i], j)
			}
		}
	}
	var augment func(int, []bool) bool
	augment = func(i int, seen []bool) bool {
		for _, j := range edges[i] {
			if seen[j] {
				continue
			}
			seen[j] = true
			if owner[j] < 0 || augment(owner[j], seen) {
				owner[j] = i
				return true
			}
		}
		return false
	}
	for i := range xs {
		if !augment(i, make([]bool, n)) {
			return nil, missing
		}
	}
	// Every alternative matching is a set of alternating cycles. In the
	// claim graph i -> owner[j], taking j changes i's creation delta by
	// at most one. Exits and cancellations never move. Check that every
	// cycle preserves the total at each creation height, not entry IDs.
	assigned := make([]int, n)
	reverse := make([][]int, n)
	for j, i := range owner {
		assigned[i] = j
	}
	for i, js := range edges {
		for _, j := range js {
			reverse[owner[j]] = append(reverse[owner[j]], i)
		}
	}
	for root, x := range xs {
		if x.exact || len(edges[root]) < 2 {
			continue
		}
		// Only vertices that can get back to root can close a cycle.
		back := map[int]bool{root: true}
		queue := []int{root}
		for k := 0; k < len(queue); k++ {
			for _, i := range reverse[queue[k]] {
				if !back[i] {
					back[i] = true
					queue = append(queue, i)
				}
			}
		}
		// Within this component path sums must be independent of the path.
		delta := map[int]int{root: 0}
		queue = queue[:1]
		for k := 0; k < len(queue); k++ {
			i := queue[k]
			for _, j := range edges[i] {
				next := owner[j]
				if !back[next] {
					continue
				}
				d := delta[i]
				if xs[i].created == x.created {
					d += p[j].amount.Cmp(p[assigned[i]].amount)
				}
				if old, ok := delta[next]; ok {
					if old != d {
						return nil, ledgerUnknown{"ambiguous delayed unbonding payment"}
					}
					continue
				}
				delta[next] = d
				queue = append(queue, next)
			}
		}
	}
	return owner, nil
}
