package taxapi

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// Slash losses (OPS-897). When a validator is slashed the chain burns part
// of the bonded tokens behind its delegations, and part of the unbonding and
// redelegation entries started at or after the infraction. A delegator's
// shares do not change; the tokens they are worth do. The loss of one
// delegator is computed here from the chain state before the slash block,
// with the SDK's own fixed-point arithmetic (LegacyDec, 18 decimal places),
// so it is the exact drop the chain shows, never an estimate.
//
// x/staking Keeper.Slash, as the Hub runs it, at the start of the slash
// block h with state as block h-1 left it:
//
//	amount        = power * PowerReduction (10^6)
//	slashAmount   = trunc(fraction * amount)
//	for each unbonding entry of the validator created at or after the
//	infraction height, unless it is mature and not on hold:
//	    total    += trunc(fraction * initial_balance)
//	    burned_e  = min(trunc(fraction * initial_balance), balance)
//	for each redelegation entry from the validator created at or after the
//	infraction height, unless mature and not on hold:
//	    total    += trunc(fraction * initial_balance)
//	    unbond min(fraction * shares_dst, delegation shares) on the
//	    destination validator; the tokens it was worth are burned
//	tokensToBurn  = clamp(slashAmount - total, 0, validator tokens)
//	validator tokens -= tokensToBurn (delegator shares unchanged)
//
// tokensToBurn is the burned_coins attribute of the slash event. Matching the
// formula against it checks the source entry set, not per-wallet attribution.
// Eligible destination unbondings use version-specific SDK rules not modeled
// here, so such a case is incomplete rather than incorrectly marked exact.

// legacyDecOne is 10^18, the scale of the SDK's LegacyDec.
var legacyDecOne = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// powerReduction is sdk.DefaultPowerReduction, tokens per unit of consensus
// power.
var powerReduction = big.NewInt(1_000_000)

// parseLegacyDec reads a LegacyDec string ("123", "123.450000000000000000")
// as its integer at 18 decimal places. It refuses anything the chain could
// not have written: a sign, more than 18 decimals, or no digits.
func parseLegacyDec(s string) (*big.Int, error) {
	s = strings.TrimSpace(s)
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || !isDigits(whole) || len(frac) > 18 || (frac != "" && !isDigits(frac)) {
		return nil, fmt.Errorf("%q is not a chain decimal", s)
	}
	n, ok := new(big.Int).SetString(whole+frac+strings.Repeat("0", 18-len(frac)), 10)
	if !ok {
		return nil, fmt.Errorf("%q is not a chain decimal", s)
	}
	return n, nil
}

// chopPrecisionAndRound divides a non-negative 36-place product by 10^18,
// rounding half to even, as the SDK does after every LegacyDec multiply and
// divide.
func chopPrecisionAndRound(x *big.Int) *big.Int {
	q, r := new(big.Int).QuoRem(x, legacyDecOne, new(big.Int))
	half := new(big.Int).Rsh(legacyDecOne, 1)
	switch r.Cmp(half) {
	case 1:
		q.Add(q, big.NewInt(1))
	case 0:
		if q.Bit(0) == 1 {
			q.Add(q, big.NewInt(1))
		}
	}
	return q
}

// decMul is LegacyDec.Mul.
func decMul(a, b *big.Int) *big.Int {
	return chopPrecisionAndRound(new(big.Int).Mul(a, b))
}

// decQuo is LegacyDec.Quo: the dividend times 10^36, divided down, then
// rounded half to even at 18 places.
func decQuo(a, b *big.Int) *big.Int {
	x := new(big.Int).Mul(a, legacyDecOne)
	x.Mul(x, legacyDecOne)
	x.Quo(x, b)
	return chopPrecisionAndRound(x)
}

// decMulIntTrunc is LegacyDec.MulInt(n).TruncateInt().
func decMulIntTrunc(dec, n *big.Int) *big.Int {
	return new(big.Int).Quo(new(big.Int).Mul(dec, n), legacyDecOne)
}

// sharesShown is Validator.TokensFromShares(shares).TruncateInt(): the tokens
// a delegation of shares on a validator of tokens and delegator shares is
// shown at, as every staking query answers it.
func sharesShown(shares, tokens, delegatorShares *big.Int) *big.Int {
	if shares.Sign() == 0 || delegatorShares.Sign() == 0 {
		return new(big.Int)
	}
	dec := decQuo(new(big.Int).Mul(shares, tokens), delegatorShares)
	return dec.Quo(dec, legacyDecOne)
}

// Slash case inputs, all read at the end of block h-1.

type slashDelegation struct {
	Address string
	Shares  *big.Int // LegacyDec
}

type slashUnbondingEntry struct {
	Address        string
	CreationHeight int64
	CompletionTime time.Time
	InitialBalance *big.Int
	Balance        *big.Int
	OnHold         bool
}

type slashRedelegationEntry struct {
	Address        string
	Dst            string
	CreationHeight int64
	CompletionTime time.Time
	InitialBalance *big.Int
	SharesDst      *big.Int // LegacyDec
	OnHold         bool
}

// slashDst is a redelegation's destination validator before the slash, with
// the delegator shares there of each delegator whose entry it slashes.
type slashDst struct {
	Tokens  *big.Int
	Shares  *big.Int            // LegacyDec
	Holders map[string]*big.Int // LegacyDec, by delegator
	// Destination unbondings are read as well: SDK versions that slash
	// them first cannot be modeled by removing delegation shares alone.
	Unbonding []slashUnbondingEntry
}

type slashCase struct {
	Height    int64
	Validator string
	BlockTime time.Time
	Fraction  *big.Int // LegacyDec
	Power     *big.Int
	Burned    *big.Int
	// Infraction is the infraction height, 0 when the index does not give
	// it (a double sign); it is then found from Burned, or the case is
	// incomplete.
	Infraction    int64
	Tokens        *big.Int
	Shares        *big.Int // LegacyDec
	Delegations   []slashDelegation
	Unbonding     []slashUnbondingEntry
	Redelegations []slashRedelegationEntry
	Dst           map[string]*slashDst
	// RecordAccount says whether a delegator is the module account of an
	// LSM share record, whose loss falls on the share token holders.
	RecordAccount func(addr string) bool
}

const (
	slashExact      = "exact"
	slashIncomplete = "incomplete"
)

// slashLossOf is one delegator's loss from one slash, in base units.
type slashLossOf struct {
	Address      string
	Bonded       *big.Int
	Unbonding    *big.Int
	Redelegation *big.Int
	Status       string
	Reason       string
}

func (l slashLossOf) total() *big.Int {
	t := new(big.Int).Add(l.Bonded, l.Unbonding)
	return t.Add(t, l.Redelegation)
}

type slashOutcome struct {
	Status     string
	Reason     string
	Infraction int64
	// Records counts the share record accounts among the delegators.
	Records int
	Losses  []slashLossOf
}

// slashedEntry reports whether the slash at blockTime reaches an entry
// created at creation: created at or after the infraction, and not mature
// unless held (Keeper.slashUnbondingDelegation, slashRedelegation).
func slashedEntry(creation, infraction int64, completion, blockTime time.Time, onHold bool) bool {
	if creation < infraction {
		return false
	}
	mature := !completion.After(blockTime)
	return !mature || onHold
}

// slashBurn is tokensToBurn for the entries created at or after infraction.
func (c slashCase) slashBurn(infraction int64) *big.Int {
	remaining := decMulIntTrunc(c.Fraction, new(big.Int).Mul(c.Power, powerReduction))
	for _, e := range c.Unbonding {
		if slashedEntry(e.CreationHeight, infraction, e.CompletionTime, c.BlockTime, e.OnHold) {
			remaining.Sub(remaining, decMulIntTrunc(c.Fraction, e.InitialBalance))
		}
	}
	for _, e := range c.Redelegations {
		if slashedEntry(e.CreationHeight, infraction, e.CompletionTime, c.BlockTime, e.OnHold) {
			remaining.Sub(remaining, decMulIntTrunc(c.Fraction, e.InitialBalance))
		}
	}
	if remaining.Sign() < 0 {
		remaining.SetInt64(0)
	}
	if remaining.Cmp(c.Tokens) > 0 {
		remaining.Set(c.Tokens)
	}
	return remaining
}

// infraction is the infraction height the slash used: the one given, or,
// when none is given, the one the burned amount settles. Any height at or
// below the lowest entry slashes the same entries, so a candidate stands for
// the set of entries it reaches; ok is false when the burned amount fits no
// set or more than one.
func (c slashCase) infraction() (int64, bool, string) {
	if c.Burned == nil {
		// Chains before burned_coins was emitted: a downtime's infraction
		// height is known from the slash height and the formula stands; a
		// double sign's is not and nothing settles it.
		if c.Infraction > 0 {
			return c.Infraction, true, ""
		}
		return 0, false, "the slash event names no burned amount and the infraction height is not indexed"
	}
	if c.Infraction > 0 {
		if c.slashBurn(c.Infraction).Cmp(c.Burned) != 0 {
			return 0, false, "the burned amount differs from the chain's slash formula for the entries read before the slash"
		}
		return c.Infraction, true, ""
	}
	heights := map[int64]bool{}
	for _, e := range c.Unbonding {
		heights[e.CreationHeight] = true
	}
	for _, e := range c.Redelegations {
		heights[e.CreationHeight] = true
	}
	cands := []int64{c.Height} // no entry created before the slash block is reached
	for h := range heights {
		cands = append(cands, h)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i] < cands[j] })
	var fit []int64
	for _, h := range cands {
		if c.slashBurn(h).Cmp(c.Burned) == 0 {
			fit = append(fit, h)
		}
	}
	switch {
	case len(fit) == 0:
		return 0, false, "the burned amount fits no set of the entries read before the slash"
	case len(fit) > 1 && c.slashReach(fit[0]) != c.slashReach(fit[len(fit)-1]):
		return 0, false, "the infraction height is not indexed and the burned amount fits more than one set of unbonding or redelegation entries"
	}
	return fit[0], true, ""
}

// slashReach names the entries a slash with infraction reaches.
func (c slashCase) slashReach(infraction int64) string {
	var b strings.Builder
	for i, e := range c.Unbonding {
		if slashedEntry(e.CreationHeight, infraction, e.CompletionTime, c.BlockTime, e.OnHold) {
			fmt.Fprintf(&b, "u%d,", i)
		}
	}
	for i, e := range c.Redelegations {
		if slashedEntry(e.CreationHeight, infraction, e.CompletionTime, c.BlockTime, e.OnHold) {
			fmt.Fprintf(&b, "r%d,", i)
		}
	}
	return b.String()
}

// destinationUnbondingReason refuses the unmodeled modern SDK path that
// burns destination unbondings before delegation shares. An inferred double
// sign height is settled only against source entries, so it cannot prove
// that an active destination entry predates the real infraction.
func (c slashCase) destinationUnbondingReason(infraction int64) string {
	for _, e := range c.Redelegations {
		if !slashedEntry(e.CreationHeight, infraction, e.CompletionTime, c.BlockTime, e.OnHold) {
			continue
		}
		d := c.Dst[e.Dst]
		if d == nil {
			continue
		}
		ubInfraction := c.Infraction
		for _, u := range d.Unbonding {
			if u.Address == e.Address && u.Balance.Sign() > 0 && slashedEntry(u.CreationHeight, ubInfraction, u.CompletionTime, c.BlockTime, u.OnHold) {
				return "eligible destination unbonding after redelegation needs version-specific slash arithmetic; loss not settled"
			}
		}
	}
	return ""
}

// compute is every delegator's loss from the slash. A delegator whose loss
// is zero in every part has no entry. When the slash as a whole cannot be
// settled every delegator and entry holder it reaches gets an incomplete
// entry with no amount.
func (c slashCase) compute() slashOutcome {
	out := slashOutcome{Status: slashExact}
	losses := map[string]*slashLossOf{}
	of := func(addr string) *slashLossOf {
		l := losses[addr]
		if l == nil {
			l = &slashLossOf{Address: addr, Bonded: new(big.Int), Unbonding: new(big.Int), Redelegation: new(big.Int), Status: slashExact}
			losses[addr] = l
		}
		return l
	}
	infraction, ok, why := c.infraction()
	if ok {
		why = c.destinationUnbondingReason(infraction)
		ok = why == ""
	}
	if !ok {
		out.Status, out.Reason = slashIncomplete, why
		for _, d := range c.Delegations {
			if d.Shares.Sign() > 0 {
				l := of(d.Address)
				l.Status, l.Reason = slashIncomplete, why
			}
		}
		for _, e := range c.Unbonding {
			if slashedEntry(e.CreationHeight, 0, e.CompletionTime, c.BlockTime, e.OnHold) {
				l := of(e.Address)
				l.Status, l.Reason = slashIncomplete, why
			}
		}
		for _, e := range c.Redelegations {
			if slashedEntry(e.CreationHeight, 0, e.CompletionTime, c.BlockTime, e.OnHold) {
				l := of(e.Address)
				l.Status, l.Reason = slashIncomplete, why
			}
		}
		return out.sorted(losses)
	}
	out.Infraction = infraction

	for _, e := range c.Unbonding {
		if !slashedEntry(e.CreationHeight, infraction, e.CompletionTime, c.BlockTime, e.OnHold) {
			continue
		}
		cut := decMulIntTrunc(c.Fraction, e.InitialBalance)
		if cut.Cmp(e.Balance) > 0 {
			cut.Set(e.Balance)
		}
		if cut.Sign() > 0 {
			l := of(e.Address)
			l.Unbonding.Add(l.Unbonding, cut)
		}
	}

	// Each redelegation slash unbonds on the destination in entry order, so
	// later entries see the destination as the earlier ones left it.
	dst := map[string]*slashDst{}
	for v, d := range c.Dst {
		h := make(map[string]*big.Int, len(d.Holders))
		for a, s := range d.Holders {
			h[a] = new(big.Int).Set(s)
		}
		dst[v] = &slashDst{Tokens: new(big.Int).Set(d.Tokens), Shares: new(big.Int).Set(d.Shares), Holders: h}
	}
	for _, e := range c.Redelegations {
		if !slashedEntry(e.CreationHeight, infraction, e.CompletionTime, c.BlockTime, e.OnHold) {
			continue
		}
		unbond := decMul(c.Fraction, e.SharesDst)
		if unbond.Sign() == 0 {
			continue
		}
		d := dst[e.Dst]
		if d == nil {
			l := of(e.Address)
			l.Status, l.Reason = slashIncomplete, "the redelegation's destination validator was not read before the slash"
			continue
		}
		held := d.Holders[e.Address]
		if held == nil || held.Sign() == 0 {
			// The chain skips an entry whose destination delegation is gone.
			continue
		}
		if unbond.Cmp(held) > 0 {
			unbond.Set(held)
		}
		before := sharesShown(held, d.Tokens, d.Shares)
		left := new(big.Int).Sub(d.Shares, unbond)
		issued := new(big.Int)
		if left.Sign() == 0 {
			issued.Set(d.Tokens)
		} else {
			issued = sharesShown(unbond, d.Tokens, d.Shares)
		}
		d.Tokens.Sub(d.Tokens, issued)
		d.Shares = left
		held.Sub(held, unbond)
		after := sharesShown(held, d.Tokens, d.Shares)
		l := of(e.Address)
		l.Redelegation.Add(l.Redelegation, new(big.Int).Sub(before, after))
	}

	burn := c.slashBurn(infraction)
	after := new(big.Int).Sub(c.Tokens, burn)
	for _, d := range c.Delegations {
		if d.Shares.Sign() == 0 {
			continue
		}
		if c.RecordAccount != nil && c.RecordAccount(d.Address) {
			out.Records++
			l := of(d.Address)
			l.Status, l.Reason = slashIncomplete, "the delegation is an LSM share record: the loss falls on the holders of its share tokens"
			continue
		}
		cut := new(big.Int).Sub(sharesShown(d.Shares, c.Tokens, c.Shares), sharesShown(d.Shares, after, c.Shares))
		if cut.Sign() > 0 {
			l := of(d.Address)
			l.Bonded.Add(l.Bonded, cut)
		}
	}
	return out.sorted(losses)
}

func (o slashOutcome) sorted(losses map[string]*slashLossOf) slashOutcome {
	for _, l := range losses {
		if l.Status == slashIncomplete {
			l.Bonded, l.Unbonding, l.Redelegation = new(big.Int), new(big.Int), new(big.Int)
		}
		if l.Status == slashIncomplete || l.total().Sign() > 0 {
			o.Losses = append(o.Losses, *l)
		}
	}
	sort.Slice(o.Losses, func(i, j int) bool { return o.Losses[i].Address < o.Losses[j].Address })
	return o
}
