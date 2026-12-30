package taxapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/shopspring/decimal"
)

// A historical balance is rebuilt by walking back from a recent anchor block
// T, whose state the node still serves, to the last block H of the requested
// day: every coin and staking movement the index recorded in (H, T] is undone.
// Only blocks after H need to be indexed, so a date is answerable as soon as
// the chain is indexed from that date to the tip.

// Ledger event phases inside one block, in execution order.
const (
	phaseBegin = 0
	phaseTx    = 1
	phaseEnd   = 2
)

type ledgerAttr struct{ Key, Value string }

// ledgerEvent is one indexed event that names the wallet, with its attributes
// in emitted order. Older SDK logs merge every event of a type within a
// message, so one event can hold several records.
type ledgerEvent struct {
	ID uint64
	// Msg is the message a transaction event belongs to, 0 for block events.
	Msg    uint64
	Height int64
	Time   time.Time
	Phase  int
	Type   string
	Attrs  []ledgerAttr
	// Evidence only, never queued for bank or stake reversal.
	settlement    []ledgerEvent
	clock         *stakingClock
	heldPrincipal string
}

// ledgerFee is a fee the ante handler took from the wallet.
type ledgerFee struct {
	Height int64
	Coins  sdk.Coins
}

// ledgerSlash is a validator slash in the window, with the fraction of bonded
// tokens it burned.
type ledgerSlash struct {
	Height     int64
	Validator  string
	Fraction   decimal.Decimal
	DoubleSign bool
}

type unbondingEntry struct {
	Validator      string
	CreationHeight int64
	Balance        *big.Int
}

// ledgerAnchor is the wallet's state at the anchor block, read from the node.
type ledgerAnchor struct {
	Height      int64
	Time        time.Time
	Bank        map[string]*big.Int
	Delegations map[string]*big.Int
	// Shares is the wallet's delegator shares per validator; a delegation
	// missing here is taken as its tokens, which holds only on a validator at
	// one token per share.
	Shares    map[string]decimal.Decimal
	Unbonding []unbondingEntry
	// Rates holds the tokens and delegator shares at the anchor of the
	// validators the history touches; a validator missing here is unknown.
	Rates map[string]validatorRate
}

// validatorRate is a validator's bonded tokens and delegator shares. A
// delegation is held as shares and shown as its tokens rounded down.
type validatorRate struct {
	Tokens *big.Int
	Shares decimal.Decimal
}

func (r validatorRate) unit() bool {
	return r.Tokens != nil && r.Shares.Equal(decimal.NewFromBigInt(r.Tokens, 0))
}

// rate is the validator's tokens per share.
func (r validatorRate) rate() (decimal.Decimal, bool) {
	if r.Tokens == nil || r.Shares.Sign() <= 0 {
		return decimal.Zero, false
	}
	return decimal.NewFromBigInt(r.Tokens, 0).DivRound(r.Shares, rateDigits), true
}

// rateSample is a validator's tokens and shares at the end of a block, read
// from chain state. The end of every UTC day is recorded.
type rateSample struct {
	Height int64
	Rate   validatorRate
}

type ledgerInput struct {
	Address   string
	Operator  string // the wallet's cosmosvaloper form, for its own create_validator
	BondDenom string
	Anchor    ledgerAnchor
	Events    []ledgerEvent
	Fees      []ledgerFee
	Slashes   []ledgerSlash
	// Samples holds the recorded rates before the anchor of the validators
	// whose rate is not one, ascending by height.
	Samples map[string][]rateSample
	// TransfersBelow is the first height with coin events when blocks before
	// it are rebuilt from transfer events, and zero otherwise. Below it a
	// bond, a self-bond and a completed unbonding move the wallet's liquid
	// coins without any bank event, so the staking events move them.
	TransfersBelow int64
	// CoinEventsFrom applies even when only the evidence prefix crosses eras.
	CoinEventsFrom int64
	// HoldsFrom is the first height an unbonding can be paid after its visit.
	HoldsFrom int64
	// RateAt, when set, reads a validator's rate at the end of a block from
	// chain state, for a point no recorded rate bounds on one side.
	RateAt func(v string, height int64) (validatorRate, error)
	// StateAt, when set, reads a validator's tokens and shares at the end of
	// a block from the node, never an archive, for proving one staking move.
	StateAt func(v string, height int64) (validatorRate, error)
	// OnAbsent, when set, hears of each delegation RateAt found no validator
	// for at a target, and whether it was shown as zero.
	OnAbsent func(v string, height int64, sp shareSpan, accepted bool)
	// Absent holds the validator and height pairs at which archive reads
	// proved the validator was not in state (before its creation block or
	// after its removal). A target there is settled by the archive's absent
	// rule without reading or valuing a rate.
	Absent map[AbsentAt]bool
	// FetchSamples, when set, reads a validator's recorded rates the first
	// time the walk needs them, in place of Samples.
	FetchSamples func(validator string) ([]rateSample, error)
	// RecordsNamedFrom, when set, is the first height from which every
	// redemption of a share record names the record's account (Gaia v15,
	// SDK 0.47, added the delegator to the reward withdrawal each redemption
	// makes). Below it a redemption can be missing from a record account's
	// events, so the account's targets there are refused.
	RecordsNamedFrom int64
}

// ledgerHoldings is the rebuilt state at one block, in base units.
type ledgerHoldings struct {
	Height      int64
	Liquid      map[string]*big.Int
	Delegations map[string]*big.Int
	Unbonding   map[string]*big.Int
	// DelegationError and UnbondingError bound, in base units, how far a
	// figure can be from the chain's. A delegation is rebuilt in shares; it is
	// off only where an event leaves the shares to rounding (an undelegation
	// names the tokens paid out, rounded down) or a slash falls between two
	// recorded rates. An unbonding entry is off when a slash reached it. A
	// validator missing from them is exact.
	DelegationError map[string]*big.Int
	UnbondingError  map[string]*big.Int
}

// ledgerInconsistent means the index and the anchor disagree: undoing the
// recorded movements produced a negative amount.
type ledgerInconsistent struct{ msg string }

func (e ledgerInconsistent) Error() string { return e.msg }

// records splits an event's attributes into one map per emitted record. A new
// record starts when a key repeats, which keeps merged logs and either
// attribute order (LSM emits amount before the address) apart. The execution
// index attributes (msg_index, and authz_msg_index once per authz nesting
// level) describe where the event ran, not a record, so they are left out:
// a nested call repeats authz_msg_index inside one record.
func (e ledgerEvent) records() []map[string]string {
	var out []map[string]string
	cur := map[string]string{}
	for _, a := range e.Attrs {
		if a.Key == "msg_index" || a.Key == "authz_msg_index" {
			continue
		}
		if _, dup := cur[a.Key]; dup {
			out = append(out, cur)
			cur = map[string]string{}
		}
		cur[a.Key] = a.Value
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

func ledgerCoins(v, bondDenom string) (sdk.Coins, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	if isDigits(v) {
		v += bondDenom
	}
	return sdk.ParseCoinsNormalized(v)
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func addInt(m map[string]*big.Int, k string, v *big.Int) {
	if cur, ok := m[k]; ok {
		cur.Add(cur, v)
		return
	}
	m[k] = new(big.Int).Set(v)
}

func subInt(m map[string]*big.Int, k string, v *big.Int) {
	addInt(m, k, new(big.Int).Neg(v))
}

func copyInts(m map[string]*big.Int) map[string]*big.Int {
	out := make(map[string]*big.Int, len(m))
	for k, v := range m {
		out[k] = new(big.Int).Set(v)
	}
	return out
}

func pruneZero(m map[string]*big.Int) map[string]*big.Int {
	for k, v := range m {
		if v.Sign() == 0 {
			delete(m, k)
		}
	}
	return m
}

func bondAmount(coins sdk.Coins, bondDenom string) *big.Int {
	return coins.AmountOf(bondDenom).BigInt()
}

// rateDigits is the precision of rebuilt rates and shares; the chain keeps 18
// decimal places.
const rateDigits = 36

// rateSlack is how far, relative, a validator's tokens per share can fall
// outside a slash: by the 18th place rounding of a payout, about 1e-29.
var rateSlack = decimal.New(1, -24)

// shareEpsilon covers the chain truncating shares to 18 decimal places.
var shareEpsilon = decimal.New(1, -18)

// rateBook bounds a validator's tokens per share at any block of the window.
// Between slashes a validator's rate never falls: every share issue and
// redemption rounds in the validator's favour. So the newest recorded rate
// before a point, lowered by the full fraction of each slash in between, and
// the oldest recorded rate after it, raised the same way, bound it. A
// validator at exactly one token per share at the anchor with no slash in the
// window was at one throughout. A side no recorded rate covers is read from
// chain state at the block that bounds it, when the walk can read it.
type rateBook struct {
	unit    map[string]bool
	samples map[string][]rateSample
	slashes map[string][]ledgerSlash
	anchor  int64
	read    func(v string, height int64) (validatorRate, error)
	// unread is the validator rates at a height the read did not return,
	// and absent those it answered the validator did not exist for.
	unread map[rateRead]bool
	absent map[rateRead]bool
	// fetch reads a validator's samples on first use; loaded marks those
	// read, and rates completes them with the anchor's as newRateBook does.
	fetch  func(string) ([]rateSample, error)
	loaded map[string]bool
	rates  map[string]validatorRate
	// state reads the exact states a staking move is proven from, kept in
	// states apart from the samples so the rate bounds do not change.
	state  func(v string, height int64) (validatorRate, error)
	states map[rateRead]*validatorRate
}

// samplesOf is v's samples, ascending, read on first use when the book
// fetches them.
func (b rateBook) samplesOf(v string) ([]rateSample, error) {
	if b.fetch == nil || b.loaded[v] {
		return b.samples[v], nil
	}
	got, err := b.fetch(v)
	if err != nil {
		return nil, err
	}
	var ss []rateSample
	for _, smp := range got {
		if smp.Height < b.anchor {
			ss = append(ss, smp)
		}
	}
	if r, ok := b.rates[v]; ok {
		ss = append(ss, rateSample{b.anchor, r})
	}
	sort.SliceStable(ss, func(i, j int) bool { return ss[i].Height < ss[j].Height })
	b.samples[v], b.loaded[v] = ss, true
	return ss, nil
}

type rateRead struct {
	v      string
	height int64
}

func newRateBook(in ledgerInput) rateBook {
	b := rateBook{unit: map[string]bool{}, samples: map[string][]rateSample{}, slashes: map[string][]ledgerSlash{}, anchor: in.Anchor.Height, read: in.RateAt, unread: map[rateRead]bool{}, absent: map[rateRead]bool{}, state: in.StateAt, states: map[rateRead]*validatorRate{}}
	for _, sl := range in.Slashes {
		b.slashes[sl.Validator] = append(b.slashes[sl.Validator], sl)
	}
	if in.FetchSamples != nil {
		b.fetch, b.loaded, b.rates = in.FetchSamples, map[string]bool{}, in.Anchor.Rates
		for v, r := range in.Anchor.Rates {
			if r.unit() && len(b.slashes[v]) == 0 {
				b.unit[v] = true
			}
		}
		return b
	}
	for v, ss := range in.Samples {
		for _, smp := range ss {
			if smp.Height < in.Anchor.Height {
				b.samples[v] = append(b.samples[v], smp)
			}
		}
	}
	for v, r := range in.Anchor.Rates {
		if r.unit() && len(b.slashes[v]) == 0 {
			b.unit[v] = true
		}
		b.samples[v] = append(b.samples[v], rateSample{in.Anchor.Height, r})
	}
	for _, ss := range b.samples {
		sort.SliceStable(ss, func(i, j int) bool { return ss[i].Height < ss[j].Height })
	}
	return b
}

// at bounds v's rate at a point after the end of block lastBefore, before the
// end of block firstAfter, and after the slashes up to height cut.
func (b rateBook) at(v string, lastBefore, firstAfter, cut int64) (decimal.Decimal, decimal.Decimal, error) {
	one := decimal.NewFromInt(1)
	if b.unit[v] {
		return one, one, nil
	}
	ss, err := b.samplesOf(v)
	if err != nil {
		return one, one, err
	}
	i := sort.Search(len(ss), func(k int) bool { return ss[k].Height > lastBefore }) - 1
	j := sort.Search(len(ss), func(k int) bool { return ss[k].Height >= firstAfter })
	// A side no sample bounds is read, one side at a time, and the bounds
	// are looked up again with the new sample.
	if (i < 0 && b.fill(v, lastBefore)) || (i >= 0 && j >= len(ss) && b.fill(v, firstAfter)) {
		return b.at(v, lastBefore, firstAfter, cut)
	}
	if i < 0 || j >= len(ss) {
		return one, one, ledgerUnknown{fmt.Sprintf("the tokens per share of %s around height %d are not recorded", v, cut)}
	}
	lo, okLo := ss[i].Rate.rate()
	hi, okHi := ss[j].Rate.rate()
	if !okLo || !okHi {
		return one, one, ledgerUnknown{fmt.Sprintf("%s has no delegator shares around height %d", v, cut)}
	}
	for _, sl := range b.slashes[v] {
		keep := one.Sub(sl.Fraction)
		if keep.Sign() <= 0 {
			return one, one, ledgerUnknown{fmt.Sprintf("slash of %s at height %d burned every token", v, sl.Height)}
		}
		if sl.Height > ss[i].Height && sl.Height <= cut {
			lo = lo.Mul(keep)
		}
		if sl.Height > cut && sl.Height <= ss[j].Height {
			hi = hi.DivRound(keep, rateDigits)
		}
	}
	if lo.GreaterThan(hi) && !lo.GreaterThan(hi.Mul(one.Add(rateSlack))) {
		// Token payouts are rounded to 18 places before they are rounded
		// down, which can lower the rate by a fraction of 1e-18 tokens.
		lo, hi = hi, lo
	}
	if lo.GreaterThan(hi) {
		return one, one, ledgerUnknown{fmt.Sprintf("the recorded tokens per share of %s fell by more than its slashes around height %d", v, cut)}
	}
	return lo, hi, nil
}

// fill reads v's rate at the end of block height from chain state and adds
// it as a sample. It reports false, and adds nothing, when the book has no
// read, the height is outside the walk, or the read fails; a rate is never
// guessed.
func (b rateBook) fill(v string, height int64) bool {
	key := rateRead{v, height}
	if b.read == nil || height < 1 || height > b.anchor || b.unread[key] {
		return false
	}
	r, err := b.read(v, height)
	if err != nil || r.Tokens == nil {
		b.unread[key] = true
		if errors.Is(err, errArchiveAbsent) {
			b.absent[key] = true
		}
		return false
	}
	ss := b.samples[v]
	at := sort.Search(len(ss), func(k int) bool { return ss[k].Height >= height })
	ss = append(ss, rateSample{})
	copy(ss[at+1:], ss[at:])
	ss[at] = rateSample{height, r}
	b.samples[v] = ss
	return true
}

// sharesFor bounds the shares that tokens between tlo and thi bought or were
// paid out for on v in block h: the tokens over the rate, truncated to the
// chain's 18 places. Truncation is monotone, so truncating the quotients at
// the rate's bounds bounds the chain's figure.
func (b rateBook) sharesFor(v string, h int64, tlo, thi decimal.Decimal) (decimal.Decimal, decimal.Decimal, error) {
	if b.unit[v] {
		return tlo, thi, nil
	}
	rlo, rhi, err := b.at(v, h-1, h, h)
	if err != nil {
		return tlo, thi, err
	}
	return shareTrunc(tlo.DivRound(rhi, rateDigits)), shareTrunc(thi.DivRound(rlo, rateDigits)), nil
}

// stateAt is v's tokens and shares at the end of block h: a sample the book
// holds, or the node's state, read once.
func (b rateBook) stateAt(v string, h int64) (validatorRate, bool) {
	if ss, err := b.samplesOf(v); err == nil {
		i := sort.Search(len(ss), func(k int) bool { return ss[k].Height >= h })
		if i < len(ss) && ss[i].Height == h && ss[i].Rate.Tokens != nil {
			return ss[i].Rate, true
		}
	}
	if b.state == nil || h < 1 || h > b.anchor {
		return validatorRate{}, false
	}
	key := rateRead{v, h}
	r, seen := b.states[key]
	if !seen {
		got, err := b.state(v, h)
		if err == nil && got.Tokens != nil {
			r = &got
		}
		b.states[key] = r
	}
	if r == nil {
		return validatorRate{}, false
	}
	return *r, true
}

// blockMove is how block h changed v's tokens and shares, from its state at
// the ends of blocks h-1 and h. pre is the state the block started from.
func (b rateBook) blockMove(v string, h int64) (pre validatorRate, dTokens, dShares decimal.Decimal, ok bool) {
	pre, ok = b.stateAt(v, h-1)
	if !ok || pre.Shares.Sign() <= 0 || pre.Tokens.Sign() <= 0 {
		return pre, decimal.Zero, decimal.Zero, false
	}
	post, ok := b.stateAt(v, h)
	if !ok {
		return pre, decimal.Zero, decimal.Zero, false
	}
	return pre, decimal.NewFromBigInt(post.Tokens, 0).Sub(decimal.NewFromBigInt(pre.Tokens, 0)), post.Shares.Sub(pre.Shares), true
}

// takenFor is the shares the chain takes from a validator in state r for a
// request of req tokens, and the tokens it pays for them: req over the rate
// truncated to 18 places, valued back and rounded down.
func takenFor(r validatorRate, req decimal.Decimal) (shares, tokens decimal.Decimal) {
	t := decimal.NewFromBigInt(r.Tokens, 0)
	shares = shareTrunc(r.Shares.Mul(req).DivRound(t, 40))
	return shares, chainTokens(shares.Mul(t).DivRound(r.Shares, 40))
}

// provenTake is the shares one undelegation or redelegation took from v in
// block h for a request of one of reqs, and the tokens it paid, when the
// block's change to v proves them: v lost exactly those tokens and those
// shares, so no other move touched v in the block. A slash in the block, a
// whole delegation taken, or any other move on v leaves it unproven.
func (b rateBook) provenTake(v string, h int64, reqs ...decimal.Decimal) (shares, tokens decimal.Decimal, ok bool) {
	pre, dT, dS, ok := b.blockMove(v, h)
	if !ok {
		return decimal.Zero, decimal.Zero, false
	}
	for _, req := range reqs {
		s, p := takenFor(pre, req)
		if dT.Equal(p.Neg()) && dS.Equal(s.Neg()) {
			return s, p, true
		}
	}
	return decimal.Zero, decimal.Zero, false
}

// provenIssue is the shares v issued in block h for tokens delegated to it,
// when v gained exactly those tokens and the shares the chain issues for
// them, tokens over the rate truncated to 18 places.
func (b rateBook) provenIssue(v string, h int64, tokens decimal.Decimal) (decimal.Decimal, bool) {
	pre, dT, dS, ok := b.blockMove(v, h)
	if !ok || !dT.Equal(tokens) {
		return decimal.Zero, false
	}
	s := shareTrunc(pre.Shares.Mul(tokens).DivRound(decimal.NewFromBigInt(pre.Tokens, 0), 40))
	return s, dS.Equal(s)
}

// requestedShareTokens is the bond tokens an unbond asked for, when the
// record names them apart from the tokens it paid.
func requestedShareTokens(rec map[string]string, bondDenom string) (decimal.Decimal, bool) {
	if rec["requested"] == "" {
		return decimal.Zero, false
	}
	coins, err := ledgerCoins(rec["requested"], bondDenom)
	if err != nil {
		return decimal.Zero, false
	}
	n := bondAmount(coins, bondDenom)
	if n == nil || n.Sign() <= 0 {
		return decimal.Zero, false
	}
	return decimal.NewFromBigInt(n, 0), true
}

// sharesLeft says the wallet certainly still holds shares on v at this point
// of the walk back, after the event being undone.
func sharesLeft(shares map[string]*shareSpan, v string) bool {
	sp, ok := shares[v]
	return ok && sp.lo.GreaterThan(shareEpsilon)
}

// shareTrunc truncates a computed quotient to the chain's 18 share places,
// first rounding off the last digits so a quotient that is exact on chain
// is not carried below itself by the division's own rounding.
func shareTrunc(q decimal.Decimal) decimal.Decimal {
	return q.Round(30).Truncate(18)
}

// tokensFor bounds the tokens shares were paid out at on v in block h, rounded
// down as the chain does.
func (b rateBook) tokensFor(v string, h int64, shares decimal.Decimal) (decimal.Decimal, decimal.Decimal, error) {
	if b.unit[v] {
		return shares.Floor(), shares.Floor(), nil
	}
	rlo, rhi, err := b.at(v, h-1, h, h)
	if err != nil {
		return shares, shares, err
	}
	return chainTokens(shares.Mul(rlo)), chainTokens(shares.Mul(rhi)), nil
}

// chainTokens is the whole tokens the chain shows for a share value: it
// rounds the product to 18 places (half to even) and then rounds down.
func chainTokens(x decimal.Decimal) decimal.Decimal {
	return x.RoundBank(18).Floor()
}

// shareSpan is the range a wallet's delegator shares on a validator are in.
type shareSpan struct{ lo, hi decimal.Decimal }

// shown is the delegation the chain shows for sp at the end of block h, its
// shares times the rate as chainTokens rounds it: the middle of the possible figures and
// how far the chain's can be from it.
func (b rateBook) shown(v string, h int64, sp shareSpan) (*big.Int, *big.Int, error) {
	rlo, rhi, err := b.at(v, h, h, h)
	if err != nil {
		return nil, nil, err
	}
	lo := sp.lo
	if lo.Sign() < 0 {
		lo = decimal.Zero
	}
	minT, maxT := chainTokens(lo.Mul(rlo)), chainTokens(sp.hi.Mul(rhi))
	if sp.hi.Sign() < 0 && sp.hi.GreaterThan(shareEpsilon.Mul(decimal.NewFromInt(-1000))) {
		// Truncation alone carried an emptied delegation just below zero.
		maxT = decimal.Zero
	}
	if maxT.Sign() < 0 {
		return maxT.BigInt(), new(big.Int), nil
	}
	mid := chainTokens(lo.Add(sp.hi).Div(decimal.NewFromInt(2)).Mul(rlo.Add(rhi).Div(decimal.NewFromInt(2))))
	if mid.LessThan(minT) {
		mid = minT
	}
	if mid.GreaterThan(maxT) {
		mid = maxT
	}
	bound := decimal.Max(mid.Sub(minT), maxT.Sub(mid))
	return mid.BigInt(), bound.BigInt(), nil
}

// walkBack rebuilds the wallet at each target height (all at or below the
// anchor). Targets are answered from the same event set, newest first, and
// the holdings at a target depend only on the anchor and the events above
// it. So when the rebuild stops on something the index lacks (a
// ledgerUnknown), the targets already answered above that point are
// returned with the error and the caller refuses only the rest. A day that is
// unclear by itself (a ledgerDayUnknown) is left out in the same way, but the
// days below it are still answered. Any other
// error returns no holdings.
func walkBack(in ledgerInput, targets []int64) (map[int64]ledgerHoldings, error) {
	w, err := newLedgerWalker(in)
	if err != nil {
		return nil, err
	}
	w.add(in.Events)
	order := append([]int64(nil), targets...)
	sort.Slice(order, func(i, j int) bool { return order[i] > order[j] })
	out := make(map[int64]ledgerHoldings, len(order))
	var unclear error
	for _, h := range order {
		if h > in.Anchor.Height {
			return nil, fmt.Errorf("target height %d is after the anchor %d", h, in.Anchor.Height)
		}
		hold, err := w.answer(h)
		var day ledgerDayUnknown
		if errors.As(err, &day) {
			unclear = err
			continue
		}
		if err != nil {
			var unk ledgerUnknown
			if errors.As(err, &unk) {
				return out, err
			}
			return nil, err
		}
		out[h] = hold
	}
	return out, unclear
}

// ledgerWalker undoes a wallet's events and fees from the anchor down. Its
// events can be added a height range at a time, highest range first, so a
// wallet with millions of events is walked without holding them all: each
// range is undone and dropped before the next is read. Walking the ranges in
// turn gives exactly what one walk over all of them gives.
type ledgerWalker struct {
	in      ledgerInput
	book    rateBook
	liquid  map[string]*big.Int
	shares  map[string]*shareSpan
	paid    map[uint64]*big.Int
	pending []ledgerEvent
	fees    []ledgerFee
	// unb keeps the wallet's unbonding events already added, which
	// unbondingAt reads for every target below them.
	unb []ledgerEvent
	// What stakeRecordsNamed reads of the events undone so far: whether a
	// staking record named no validator, and the validators a record
	// touched without naming its delegator.
	unnamedValidator bool
	unnamedDelegator map[string]bool
	// failedAt is the height of the event whose undo failed, set with the
	// error undo returns.
	failedAt int64
}

// newLedgerWalker starts the walk at the anchor. in.Events is not read; the
// events are given to add.
func newLedgerWalker(in ledgerInput) (*ledgerWalker, error) {
	w := &ledgerWalker{in: in, book: newRateBook(in), liquid: copyInts(in.Anchor.Bank), shares: map[string]*shareSpan{}, paid: map[uint64]*big.Int{}, unnamedDelegator: map[string]bool{}}
	w.in.Events = nil
	w.fees = append([]ledgerFee(nil), in.Fees...)
	sort.SliceStable(w.fees, func(i, j int) bool { return w.fees[i].Height > w.fees[j].Height })
	for v, d := range in.Anchor.Delegations {
		sh, ok := in.Anchor.Shares[v]
		if !ok {
			if !w.book.unit[v] {
				return nil, ledgerUnknown{fmt.Sprintf("the delegator shares on %s at the anchor are unknown", v)}
			}
			sh = decimal.NewFromBigInt(d, 0)
		}
		w.shares[v] = &shareSpan{sh, sh}
	}
	return w, nil
}

// add queues events, all below every event added before. A message's events
// are at one height, so each batch holds whole messages.
func (w *ledgerWalker) add(events []ledgerEvent) {
	batch := make([]ledgerEvent, 0, len(events))
	for _, e := range events {
		if e.settlement != nil {
			// Segments arrive newest first. Retain only the anchor prefix.
			if len(w.unb) == 0 || w.unb[0].settlement == nil {
				w.unb = append(w.unb, e)
			}
			continue
		}
		batch = append(batch, e)
	}
	sort.SliceStable(batch, func(i, j int) bool {
		a, b := batch[i], batch[j]
		if a.Height != b.Height {
			return a.Height > b.Height
		}
		if a.Phase != b.Phase {
			return a.Phase > b.Phase
		}
		return a.ID > b.ID
	})
	w.pending = append(w.pending, batch...)
	for id, n := range redeemedTokensByEvent(ledgerInput{Address: w.in.Address, BondDenom: w.in.BondDenom, Events: batch}) {
		w.paid[id] = n
	}
	for _, ev := range batch {
		switch ev.Type {
		case "unbond", "cancel_unbonding_delegation", "complete_unbonding", "delayed_unbonding", "unbacked_completion":
			for _, rec := range ev.records() {
				if rec["delegator"] == w.in.Address {
					w.unb = append(w.unb, ev)
					break
				}
			}
		}
	}
}

// undo reverses the queued events and the fees above h.
func (w *ledgerWalker) undo(h int64) error {
	// A share record's account is walked back only through the blocks whose
	// redemptions name it: the end of block h undoes blocks h+1 on.
	if cut := w.in.RecordsNamedFrom; h+1 < cut && isShareRecordAccount(w.in.Address) {
		if err := w.undo(cut - 1); err != nil {
			return err
		}
		w.failedAt = cut
		return ledgerUnknown{fmt.Sprintf("a share record's account is not named by its redemptions before height %d", cut)}
	}
	ei := 0
	for ei < len(w.pending) && w.pending[ei].Height > h {
		ev := w.pending[ei]
		if err := undoEvent(w.in, w.book, w.paid, ev, w.liquid, w.shares); err != nil {
			w.pending, w.failedAt = w.pending[ei:], ev.Height
			return err
		}
		w.noteNamed(ev)
		ei++
	}
	w.pending = w.pending[ei:]
	fi := 0
	for fi < len(w.fees) && w.fees[fi].Height > h {
		for _, c := range w.fees[fi].Coins {
			addInt(w.liquid, c.Denom, c.Amount.BigInt())
		}
		fi++
	}
	w.fees = w.fees[fi:]
	return nil
}

// noteNamed records what stakeRecordsNamed reads of an undone event.
func (w *ledgerWalker) noteNamed(ev ledgerEvent) {
	switch ev.Type {
	case "delegate", "unbond", "redelegate", "cancel_unbonding_delegation", "tokenize_shares", "redeem_shares":
	default:
		return
	}
	for _, rec := range ev.records() {
		vals := []string{rec["validator"], rec["source_validator"], rec["destination_validator"]}
		named := false
		for _, x := range vals {
			named = named || x != ""
		}
		if !named {
			w.unnamedValidator = true
		}
		if rec["delegator"] == "" {
			for _, x := range vals {
				if x != "" {
					w.unnamedDelegator[x] = true
				}
			}
		}
	}
}

// answer is the wallet at the end of block h, below every target answered
// before. Every event above h must have been added.
func (w *ledgerWalker) answer(h int64) (ledgerHoldings, error) {
	if err := w.undo(h); err != nil {
		return ledgerHoldings{}, err
	}
	in, book := w.in, w.book
	unb, unbErr, err := checkedUnbondingAt(ledgerInput{Address: in.Address, BondDenom: in.BondDenom, Anchor: in.Anchor, Events: w.unb, Slashes: in.Slashes, CoinEventsFrom: in.CoinEventsFrom, HoldsFrom: in.HoldsFrom}, h)
	var unclear ledgerUnknown
	refused := errors.As(err, &unclear)
	if err != nil && !refused {
		return ledgerHoldings{}, err
	}
	hold := ledgerHoldings{
		Height:          h,
		Liquid:          pruneZero(copyInts(w.liquid)),
		Delegations:     map[string]*big.Int{},
		Unbonding:       pruneZero(unb),
		DelegationError: map[string]*big.Int{},
		UnbondingError:  unbErr,
	}
	tiny := shareEpsilon.Mul(decimal.NewFromInt(1000))
	// Shares on a validator proved absent refuse the whole wallet, whatever
	// another validator's rates say, so they are checked first.
	for v, sp := range w.shares {
		if in.Absent[AbsentAt{v, h}] && (sp.lo.GreaterThan(tiny) || sp.hi.LessThan(tiny.Neg())) {
			return ledgerHoldings{}, ledgerInconsistent{fmt.Sprintf("the rebuilt delegation on %s at height %d is not zero, but the validator did not exist then", v, h)}
		}
	}
	for v, sp := range w.shares {
		if sp.hi.LessThanOrEqual(tiny.Neg()) {
			// Fewer than no shares: the index lacks an event that added
			// them (an undelegation it never saw, say). Later days were
			// rebuilt from the same gap and may show 0 for a delegation
			// that existed, so the whole wallet refuses.
			log.Printf("balance ledger: negative share span at height %d on validator %s [%s, %s]", h, hashLabel(v), sp.lo, sp.hi)
			return ledgerHoldings{}, ledgerInconsistent{fmt.Sprintf("rebuilt shares at height %d are below zero (%s to %s), so the index is missing an event", h, sp.lo, sp.hi)}
		}
		if sp.lo.Sign() <= 0 && sp.hi.LessThan(tiny) {
			// Emptied: no tokens at any rate, so no rate is needed.
			continue
		}
		// A pinned proof that v did not exist at h settles the day before
		// any rate is read or valued.
		proved := in.Absent[AbsentAt{v, h}]
		var amt, bound *big.Int
		var err error
		if !proved {
			amt, bound, err = book.shown(v, h, *sp)
		}
		if proved || (err != nil && book.absent[rateRead{v, h}]) {
			// The archive answered (or a proof shows) that v did not
			// exist at h, so no one held a delegation on it. That is the
			// wallet's figure only if its own rebuild allows zero and
			// none of its staking records on v leaves a delegator or
			// validator unnamed.
			switch {
			case sp.lo.GreaterThan(tiny) || sp.hi.LessThan(tiny.Neg()):
				if in.OnAbsent != nil {
					in.OnAbsent(v, h, *sp, false)
				}
				return ledgerHoldings{}, ledgerInconsistent{fmt.Sprintf("the rebuilt delegation on %s at height %d is not zero, but the validator did not exist then", v, h)}
			case !w.unnamedValidator && !w.unnamedDelegator[v]:
				if in.OnAbsent != nil {
					in.OnAbsent(v, h, *sp, true)
				}
				continue
			}
			if proved {
				// An unnamed record may be the wallet's, so the day is
				// valued as it would be without the proof.
				amt, bound, err = book.shown(v, h, *sp)
			}
		}
		if err != nil {
			return ledgerHoldings{}, err
		}
		if amt.Sign() != 0 || bound.Sign() != 0 {
			hold.Delegations[v] = amt
		}
		if bound.Sign() != 0 {
			hold.DelegationError[v] = bound
		}
	}
	for _, m := range []map[string]*big.Int{hold.Liquid, hold.Delegations, hold.Unbonding} {
		for k, v := range m {
			if v.Sign() < 0 {
				return ledgerHoldings{}, ledgerInconsistent{fmt.Sprintf("rebuilt %s for %s at height %d is negative (%s)", k, in.Address, h, v)}
			}
		}
	}
	if refused {
		// Last, so that what refuses more than this day is found first.
		return ledgerHoldings{}, ledgerDayUnknown{unclear}
	}
	return hold, nil
}

// stakeRecordsNamed says whether every staking record in events that may
// touch v names its delegator, and every one names a validator, so that none
// of them can be a change to the wallet's shares on v that the walk skipped.
func stakeRecordsNamed(events []ledgerEvent, v string) bool {
	for _, ev := range events {
		switch ev.Type {
		case "delegate", "unbond", "redelegate", "cancel_unbonding_delegation", "tokenize_shares", "redeem_shares":
		default:
			continue
		}
		for _, rec := range ev.records() {
			vals := []string{rec["validator"], rec["source_validator"], rec["destination_validator"]}
			named, touches := false, false
			for _, x := range vals {
				named = named || x != ""
				touches = touches || x == v
			}
			if !named || (touches && rec["delegator"] == "") {
				return false
			}
		}
	}
	return true
}

// undoEvent reverses one event's effect on the wallet's liquid balance and
// delegator shares.
func undoEvent(in ledgerInput, book rateBook, paid map[uint64]*big.Int, ev ledgerEvent, liquid map[string]*big.Int, shares map[string]*shareSpan) error {
	span := func(v string) *shareSpan {
		if sp, ok := shares[v]; ok {
			return sp
		}
		sp := &shareSpan{decimal.Zero, decimal.Zero}
		shares[v] = sp
		return sp
	}
	// add puts back shares between lo and hi the event took away.
	add := func(v string, lo, hi decimal.Decimal) {
		sp := span(v)
		sp.lo, sp.hi = sp.lo.Add(lo), sp.hi.Add(hi)
	}
	remove := func(v string, lo, hi decimal.Decimal) {
		sp := span(v)
		sp.lo, sp.hi = sp.lo.Sub(hi), sp.hi.Sub(lo)
	}
	one := decimal.NewFromInt(1)
	for _, rec := range ev.records() {
		switch ev.Type {
		case "coin_received", ledgerRewardOnly, "coin_spent":
			who := rec["receiver"]
			if ev.Type == "coin_spent" {
				who = rec["spender"]
			}
			if who != in.Address {
				continue
			}
			coins, err := ledgerCoins(rec["amount"], in.BondDenom)
			if err != nil {
				return fmt.Errorf("%s at height %d: %w", ev.Type, ev.Height, err)
			}
			for _, c := range coins {
				if ev.Type == "coin_spent" {
					addInt(liquid, c.Denom, c.Amount.BigInt())
				} else {
					subInt(liquid, c.Denom, c.Amount.BigInt())
				}
			}
		case "transfer":
			// Only blocks before coin events are read as transfers.
			if ev.Height >= in.TransfersBelow {
				continue
			}
			coins, err := ledgerCoins(rec["amount"], in.BondDenom)
			if err != nil {
				return fmt.Errorf("%s at height %d: %w", ev.Type, ev.Height, err)
			}
			for _, c := range coins {
				if rec["recipient"] == in.Address {
					subInt(liquid, c.Denom, c.Amount.BigInt())
				}
				if rec["sender"] == in.Address {
					addInt(liquid, c.Denom, c.Amount.BigInt())
				}
			}
		case "complete_unbonding":
			if rec["delegator"] != in.Address || ev.Height >= in.TransfersBelow {
				continue
			}
			coins, err := ledgerCoins(rec["amount"], in.BondDenom)
			if err != nil {
				return fmt.Errorf("%s at height %d: %w", ev.Type, ev.Height, err)
			}
			for _, c := range coins {
				subInt(liquid, c.Denom, c.Amount.BigInt())
			}
		case "delegate", "unbond", "redelegate", "cancel_unbonding_delegation", "tokenize_shares", "redeem_shares":
			if rec["delegator"] != in.Address {
				continue
			}
			coins, err := ledgerCoins(rec["amount"], in.BondDenom)
			if err != nil {
				return fmt.Errorf("%s at height %d: %w", ev.Type, ev.Height, err)
			}
			amt := decimal.NewFromBigInt(bondAmount(coins, in.BondDenom), 0)
			if ev.Type == "delegate" && ev.Height < in.TransfersBelow {
				addInt(liquid, in.BondDenom, amt.BigInt())
			}
			v := rec["validator"]
			wrap := func(err error) error { return fmt.Errorf("%s at height %d: %w", ev.Type, ev.Height, err) }
			switch ev.Type {
			case "delegate", "cancel_unbonding_delegation":
				if n, err := decimal.NewFromString(rec["new_shares"]); err == nil && ev.Type == "delegate" {
					remove(v, n, n)
					continue
				}
				lo, hi, err := book.sharesFor(v, ev.Height, amt, amt)
				if err != nil {
					return wrap(err)
				}
				remove(v, lo, hi)
			case "unbond":
				// The event names the tokens paid out, the shares' value
				// rounded down.
				if book.unit[v] {
					add(v, amt, amt)
					continue
				}
				if req, ok := requestedShareTokens(rec, in.BondDenom); ok && sharesLeft(shares, v) {
					// Before Gaia v15 the tokens asked for are known. The
					// chain takes them over the rate, truncated, and caps
					// that at the delegation's shares only when it takes
					// the whole delegation; shares left after the unbond
					// rule the cap out.
					lo, hi, err := book.sharesFor(v, ev.Height, req, req)
					if err != nil {
						return wrap(err)
					}
					add(v, lo, hi)
					continue
				}
				// Since Gaia v15 the event names only the tokens paid, so the
				// request was amt or amt+1. The validator's change in the
				// block can prove which and the shares taken. The tokens it
				// lost must be the tokens the event paid, or another move
				// touched it.
				if s, p, ok := book.provenTake(v, ev.Height, amt, amt.Add(one)); ok && p.Equal(amt) {
					add(v, s, s)
					continue
				}
				lo, hi, err := book.sharesFor(v, ev.Height, amt, amt.Add(one))
				if err != nil {
					return wrap(err)
				}
				add(v, lo, hi)
			case "tokenize_shares":
				// The event names the tokens asked for; the shares taken are
				// those tokens over the rate, truncated.
				lo, hi, err := book.sharesFor(v, ev.Height, amt, amt)
				if err != nil {
					return wrap(err)
				}
				add(v, lo, hi)
			case "redeem_shares":
				// LSM names the share tokens redeemed. They are paid out at
				// the validator's rate, rounded down, and the tokens are
				// delegated back to the wallet.
				tlo, thi := amt, amt
				if r, ok := paid[ev.ID]; ok && amt.Sign() == 0 {
					// The wallet is paid the record's tokens and delegates
					// them back, so its spend for this redemption names them.
					tlo = decimal.NewFromBigInt(r, 0)
					thi = tlo
				} else if amt.Sign() == 0 {
					z, err := redeemedShares(v, coins)
					if err != nil {
						return wrap(err)
					}
					if tlo, thi, err = book.tokensFor(v, ev.Height, z); err != nil {
						return wrap(err)
					}
				}
				lo, hi, err := book.sharesFor(v, ev.Height, tlo, thi)
				if err != nil {
					return wrap(err)
				}
				remove(v, lo, hi)
			case "redelegate":
				// The event names the tokens asked for; the destination
				// receives the source shares' value rounded down.
				src, dst := rec["source_validator"], rec["destination_validator"]
				// Each validator's change in the block can prove the shares
				// taken, the tokens moved and the shares issued for them.
				if s, p, ok := book.provenTake(src, ev.Height, amt); ok {
					add(src, s, s)
					if book.unit[dst] {
						remove(dst, p, p)
						continue
					}
					if n, ok := book.provenIssue(dst, ev.Height, p); ok {
						remove(dst, n, n)
						continue
					}
					lo, hi, err := book.sharesFor(dst, ev.Height, p, p)
					if err != nil {
						return wrap(err)
					}
					remove(dst, lo, hi)
					continue
				}
				lo, hi, err := book.sharesFor(src, ev.Height, amt, amt)
				if err != nil {
					return wrap(err)
				}
				add(src, lo, hi)
				paid := amt
				if !book.unit[src] {
					paid = amt.Sub(one)
				}
				if lo, hi, err = book.sharesFor(dst, ev.Height, paid, amt); err != nil {
					return wrap(err)
				}
				remove(dst, lo, hi)
			}
		case ledgerRecordTokenize, ledgerRecordRedeem:
			unitAt := func(v string, h int64) (bool, error) {
				if book.unit[v] {
					return true, nil
				}
				lo, hi, err := book.at(v, h-1, h, h)
				return err == nil && lo.Equal(one) && hi.Equal(one), err
			}
			if err := undoShareRecord(ev, rec, span, unitAt); err != nil {
				return err
			}
		case "create_validator":
			// The self-bond of a new validator names only the operator, and
			// a new validator issues one share per token.
			if rec["validator"] == "" || rec["validator"] != in.Operator {
				continue
			}
			coins, err := ledgerCoins(rec["amount"], in.BondDenom)
			if err != nil {
				return fmt.Errorf("%s at height %d: %w", ev.Type, ev.Height, err)
			}
			n := decimal.NewFromBigInt(bondAmount(coins, in.BondDenom), 0)
			if ev.Height < in.TransfersBelow {
				addInt(liquid, in.BondDenom, n.BigInt())
			}
			remove(rec["validator"], n, n)
		}
	}
	return nil
}

// redeemedTokensByEvent is the bond tokens each of the wallet's share
// redemptions delegated back, by redeem_shares event id, where the index
// names them. A redemption pays the tokens the redeemed shares are worth out
// to the wallet and delegates them back from it just before its event, so
// the wallet receives them and then spends them.
//
// A message can hold more than one redemption, and other bond movements of
// the wallet, when a contract, an authz grant or an interchain account
// redeems for it: one call can redeem a record on each of many validators
// and delegate more besides. So a redemption takes only its own spend, never
// the message's total. When the message's events are recorded one by one,
// its spend is the wallet's last event before the redemption, after any
// earlier redemption in the message, with the payout of the same tokens
// before it. A message with one redemption and one bond spend by the wallet
// names that spend when it comes before the redemption, or when the message
// is a merged log, which keeps no order between event types. Only a message
// whose events carry no msg_index (chains before SDK 0.50 tagged none) and
// repeat no event type is taken as merged; unique types alone could be single
// events. Any other redemption is valued from its share tokens at the
// validator's rate.
func redeemedTokensByEvent(in ledgerInput) map[uint64]*big.Int {
	byMsg := map[uint64][]ledgerEvent{}
	for _, ev := range in.Events {
		if ev.Phase == phaseTx && ev.Msg != 0 && ev.Type != ledgerRewardOnly {
			byMsg[ev.Msg] = append(byMsg[ev.Msg], ev)
		}
	}
	// lone is the bond tokens a single-record coin event moves for the
	// wallet, as spender or receiver by its type, or nil.
	lone := func(ev ledgerEvent, typ, who string) *big.Int {
		if ev.Type != typ {
			return nil
		}
		recs := ev.records()
		if len(recs) != 1 || recs[0][who] != in.Address {
			return nil
		}
		coins, err := ledgerCoins(recs[0]["amount"], in.BondDenom)
		if err != nil {
			return nil
		}
		if n := bondAmount(coins, in.BondDenom); n.Sign() > 0 {
			return n
		}
		return nil
	}
	out := map[uint64]*big.Int{}
	for _, evs := range byMsg {
		if !hasRedeem(evs) {
			continue
		}
		sort.SliceStable(evs, func(i, j int) bool { return evs[i].ID < evs[j].ID })
		redeems, spends := 0, []*big.Int{}
		var only, spentAt uint64
		merged, types := true, map[string]bool{}
		for _, ev := range evs {
			if types[ev.Type] {
				merged = false
			}
			types[ev.Type] = true
			for _, a := range ev.Attrs {
				if a.Key == "msg_index" {
					merged = false
				}
			}
			for _, rec := range ev.records() {
				switch {
				case ev.Type == "redeem_shares" && rec["delegator"] == in.Address:
					redeems++
					only = ev.ID
				case ev.Type == "coin_spent" && rec["spender"] == in.Address:
					coins, err := ledgerCoins(rec["amount"], in.BondDenom)
					if err != nil {
						continue
					}
					if n := bondAmount(coins, in.BondDenom); n.Sign() > 0 {
						spends = append(spends, n)
						spentAt = ev.ID
					}
				}
			}
		}
		if redeems == 1 && len(spends) == 1 && (merged || spentAt < only) {
			out[only] = new(big.Int).Set(spends[0])
			continue
		}
		start := 0
		for k, ev := range evs {
			if ev.Type != "redeem_shares" {
				continue
			}
			span := evs[start:k]
			start = k + 1
			recs := ev.records()
			if len(recs) != 1 || recs[0]["delegator"] != in.Address || len(span) < 2 {
				continue
			}
			spend := lone(span[len(span)-1], "coin_spent", "spender")
			if spend == nil {
				continue
			}
			for _, before := range span[:len(span)-1] {
				if got := lone(before, "coin_received", "receiver"); got != nil && got.Cmp(spend) == 0 {
					out[ev.ID] = new(big.Int).Set(spend)
					break
				}
			}
		}
	}
	return out
}

func hasRedeem(evs []ledgerEvent) bool {
	for _, ev := range evs {
		if ev.Type == "redeem_shares" {
			return true
		}
	}
	return false
}

// redeemedShares totals the tokenized shares of validator in coins.
func redeemedShares(validator string, coins sdk.Coins) (decimal.Decimal, error) {
	total := new(big.Int)
	for _, c := range coins {
		if strings.HasPrefix(c.Denom, validator+"/") {
			total.Add(total, c.Amount.BigInt())
		}
	}
	if total.Sign() == 0 {
		return decimal.Zero, fmt.Errorf("no tokenized shares of %s in %s", validator, coins)
	}
	return decimal.NewFromBigInt(total, 0), nil
}

// ledgerUnknown means the index lacks what the rebuild needs.
type ledgerUnknown struct{ msg string }

func (e ledgerUnknown) Error() string { return e.msg }

// ledgerDayUnknown is an unknown of one day alone. The unbonding balance is
// read anew for every day, so what is unclear at one says nothing of the days
// below it and the walk goes on.
type ledgerDayUnknown struct{ ledgerUnknown }

func (e ledgerDayUnknown) Unwrap() error { return e.ledgerUnknown }

// unbondingAt rebuilds the unbonding entries in flight at h, per validator:
// entries still open at the anchor that were created by h, plus what was
// cancelled from them after h, plus everything that completed after h minus
// the entries created after h that had also completed by the anchor. The
// second map bounds the figures a slash after h reached.
//
// An unbond event's amount is not always what its entry held. Before the
// SDK reported the undelegated amount, the event carried the tokens the
// message asked for, while the entry got those tokens turned into shares and
// back, rounded down, which on a validator below one token per share is one
// less; a slash after it lowers the entry further. The completion pays what
// the entries held. So the entries created after h are taken off in groups,
// one per completion: each entry matured at the first completion of its
// validator whose block time reached its completion time, and a group takes
// off what it asked for but never more than that completion paid. A
// completion that paid only entries created after h then cancels exactly;
// one that also paid an entry open at h is left no lower than with the
// amounts the events name.
func checkedUnbondingAt(in ledgerInput, h int64) (map[string]*big.Int, map[string]*big.Int, error) {
	proof, err := settlementAt(in, h)
	if err != nil {
		return nil, nil, err
	}
	resolved := proof.exact
	out := map[string]*big.Int{}
	bounds := map[string]*big.Int{}
	for _, e := range in.Anchor.Unbonding {
		if e.CreationHeight <= h && resolved[e.Validator] == nil {
			addInt(out, e.Validator, e.Balance)
		}
	}
	type entryKey struct {
		validator string
		height    int64
	}
	created := map[entryKey]*big.Int{}
	counts := map[entryKey]int{}
	completesByAnchor := map[entryKey]time.Time{}
	cancelled := map[entryKey]*big.Int{}
	type completion struct {
		height int64
		at     time.Time
		amount *big.Int
	}
	completions := map[string][]completion{}
	open := map[entryKey]*big.Int{}
	for _, e := range in.Anchor.Unbonding {
		k := entryKey{e.Validator, e.CreationHeight}
		if open[k] == nil {
			open[k] = new(big.Int)
		}
		open[k].Add(open[k], e.Balance)
	}
	for _, ev := range in.Events {
		if ev.Height <= h {
			continue
		}
		for _, rec := range ev.records() {
			if rec["delegator"] != in.Address || resolved[rec["validator"]] != nil {
				continue
			}
			coins, err := ledgerCoins(rec["amount"], in.BondDenom)
			if err != nil {
				continue
			}
			amt := bondAmount(coins, in.BondDenom)
			switch ev.Type {
			case "unbond":
				k := entryKey{rec["validator"], ev.Height}
				counts[k]++
				if c, ok := created[k]; ok {
					c.Add(c, amt)
				} else {
					created[k] = new(big.Int).Set(amt)
				}
				if done, err := time.Parse(time.RFC3339Nano, rec["completion_time"]); err == nil && !done.After(in.Anchor.Time) {
					completesByAnchor[k] = done
				}
			case "cancel_unbonding_delegation":
				ch, err := strconv.ParseInt(rec["creation_height"], 10, 64)
				if err != nil {
					continue
				}
				if ch <= h {
					addInt(out, rec["validator"], amt)
				} else {
					k := entryKey{rec["validator"], ch}
					if c, ok := cancelled[k]; ok {
						c.Add(c, amt)
					} else {
						cancelled[k] = new(big.Int).Set(amt)
					}
				}
			case "delayed_unbonding":
				if !proof.loose[rec["validator"]] && rec["validator"] != "" {
					addInt(out, rec["validator"], amt)
				}
			case "complete_unbonding":
				addInt(out, rec["validator"], amt)
				completions[rec["validator"]] = append(completions[rec["validator"]], completion{ev.Height, ev.Time, amt})
			}
		}
	}
	for _, cs := range completions {
		sort.SliceStable(cs, func(i, j int) bool {
			if cs[i].height == cs[j].height {
				return cs[i].amount.Sign() > cs[j].amount.Sign()
			}
			return cs[i].height < cs[j].height
		})
	}
	// asked is what the entries of each completion asked for, by validator
	// and the completion's index in completions.
	type group struct {
		validator string
		index     int
	}
	asked := map[group]*big.Int{}
	// Resolve later maturities first: an earlier payment cannot settle a later entry.
	keys := make([]entryKey, 0, len(completesByAnchor))
	for k := range completesByAnchor {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return completesByAnchor[keys[i]].After(completesByAnchor[keys[j]]) })
	for _, k := range keys {
		done := completesByAnchor[k]
		left := new(big.Int).Set(created[k])
		if c, ok := cancelled[k]; ok {
			left.Sub(left, c)
		}
		if left.Sign() <= 0 {
			subInt(out, k.validator, left)
			continue
		}
		// Block times are stored to the microsecond.
		due := done.Truncate(time.Microsecond)
		at := -1
		for i, c := range completions[k.validator] {
			if c.height > k.height && !c.at.IsZero() && !c.at.Before(due) {
				at = i
				break
			}
		}
		if at < 0 {
			if cancelled[k] != nil && open[k] == nil && left.Cmp(big.NewInt(int64(counts[k]))) <= 0 {
				// The cancels took the entry whole. The request was named
				// a unit above what the entry held.
				continue
			}
			subInt(out, k.validator, left)
			continue
		}
		c := completions[k.validator][at]
		if a := open[k]; a != nil {
			// A sole creation still open at the anchor never paid, even
			// if slashing or rounding left less than the request.
			if counts[k] == 1 {
				continue
			}
			if c.amount.Sign() == 0 && !proof.loose[k.validator] {
				return nil, nil, ledgerUnknown{"multiple creations with an open delayed entry"}
			}
			// Multiple ordinary entries may share a creation block.
			left.Sub(left, a)
			if left.Sign() <= 0 {
				continue
			}

		}
		if c.amount.Sign() == 0 && !proof.loose[k.validator] {
			return nil, nil, ledgerUnknown{"unresolved empty completion"}
		}
		g := group{k.validator, at}
		if a, ok := asked[g]; ok {
			a.Add(a, left)
		} else {
			asked[g] = left
		}
	}
	for g, a := range asked {
		paid := completions[g.validator][g.index].amount
		subInt(out, g.validator, minInt(a, paid))
	}
	for v, n := range resolved {
		if n.Sign() > 0 {
			out[v] = n
		}
	}
	// A slash reaches unbonding entries created at or after its infraction
	// height: any entry for a double sign, and for downtime only entries from
	// the two blocks before the slash. It takes up to its fraction of the
	// entry's starting balance, which the rebuilt figure, read after the
	// slash, already lacks.
	one := decimal.NewFromInt(1)
	for _, sl := range in.Slashes {
		if sl.Height > h && (sl.DoubleSign || sl.Height-2 <= h) {
			if v, ok := out[sl.Validator]; ok && v.Sign() > 0 {
				keep := one.Sub(sl.Fraction)
				taken := decimal.NewFromBigInt(v, 0)
				if keep.Sign() > 0 {
					taken = taken.Mul(sl.Fraction).Div(keep).Ceil().Add(one)
				}
				addInt(bounds, sl.Validator, taken.BigInt())
			}
		}
	}
	return out, bounds, nil
}

func minInt(a, b *big.Int) *big.Int {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}

// hashLabel names a validator in logs without printing its address.
func hashLabel(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:4])
}
