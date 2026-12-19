package taxapi

// bruteOracle is the rows a brute-force comparison (bruteCompare) runs on,
// test-only: production keeps a carry by the carry rule and never lists
// orders.
type bruteOracle struct {
	// base is a copy of the rows, each with its oracleID and rewardSpan,
	// and off the same with no carry paired.
	base, off []Row
	// node is each row's lot node: its wallet and asset class.
	node []string
	// legs is each carry's rows, by index, and pairs the carries in the
	// order their first legs come.
	legs  map[int][]int
	pairs []int
}

func newBruteOracle(rows []Row, class func(Row) string) *bruteOracle {
	o := &bruteOracle{legs: map[int][]int{}}
	for i, r := range rows {
		if p := r.carryPair(); p != 0 {
			if len(o.legs[p]) == 0 {
				o.pairs = append(o.pairs, p)
			}
			o.legs[p] = append(o.legs[p], i)
		}
	}
	o.base = append([]Row(nil), rows...)
	spans := rewardSpans(o.base)
	o.node = make([]string, len(rows))
	for i := range o.base {
		o.base[i].oracleID, o.base[i].rewardSpan = i, spans[i]
		o.node[i] = rowWalletKey(o.base[i]) + walletKeySep + class(o.base[i])
	}
	o.off = append([]Row(nil), o.base...)
	for i := range o.off {
		if o.off[i].carryPair() != 0 {
			unpairCarry(&o.off[i], "")
		}
	}
	return o
}

// all is every carry of the rows.
func (o *bruteOracle) all() map[int]bool {
	set := map[int]bool{}
	for _, p := range o.pairs {
		set[p] = true
	}
	return set
}

// withCarries is the rows with only the carries of set paired.
func (o *bruteOracle) withCarries(set map[int]bool) []Row {
	rows := append([]Row(nil), o.base...)
	for i := range rows {
		if p := rows[i].carryPair(); p != 0 && !set[p] {
			unpairCarry(&rows[i], "")
		}
	}
	return rows
}

// offRows is the rows with no carry paired.
func (o *bruteOracle) offRows([]Row) []Row { return append([]Row(nil), o.off...) }

// bruteComponent is one component of a carry set: its carries and its lot
// nodes.
type bruteComponent struct {
	pairs []int
	nodes map[string]bool
}

// components splits set by the lot nodes its carries join, transitively.
func (o *bruteOracle) components(set map[int]bool) []bruteComponent {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		p, ok := parent[x]
		if !ok || p == x {
			parent[x] = x
			return x
		}
		root := find(p)
		parent[x] = root
		return root
	}
	for _, p := range o.pairs {
		if !set[p] {
			continue
		}
		legs := o.legs[p]
		for _, i := range legs[1:] {
			if a, b := find(o.node[legs[0]]), find(o.node[i]); a != b {
				parent[b] = a
			}
		}
		find(o.node[legs[0]])
	}
	at := map[string]int{}
	var out []bruteComponent
	for _, p := range o.pairs {
		if !set[p] {
			continue
		}
		root := find(o.node[o.legs[p][0]])
		n, ok := at[root]
		if !ok {
			n = len(out)
			at[root] = n
			out = append(out, bruteComponent{nodes: map[string]bool{}})
		}
		out[n].pairs = append(out[n].pairs, p)
	}
	for x := range parent {
		if n, ok := at[find(x)]; ok {
			out[n].nodes[x] = true
		}
	}
	return out
}
