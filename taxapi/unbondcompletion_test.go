package taxapi

import (
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"strconv"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// Before the SDK reported the undelegated amount, an unbond event named the
// tokens asked for and the entry held them turned into shares and back,
// rounded down: one token less on a validator below one token per share.
// The two fixtures are the two mainnet undelegations that left -1 before
// completions were paired with their entries, reduced to their shape with
// made-up amounts: one on a validator out of the active set (the message
// moves no coins between the pools), one on a bonded validator.

var unbondFixtureStart = time.Date(2022, 3, 1, 12, 0, 0, 123456789, time.UTC)

const unbondFixturePeriod = 21 * 24 * time.Hour

// timed is ev with the event's block time set, as the index loads it, to the
// microsecond the blocks table keeps.
func timed(e ledgerEvent, at time.Time) ledgerEvent {
	e.Time = at.Truncate(time.Microsecond)
	return e
}

func unbondFixture(bonded bool) ledgerInput {
	created := unbondFixtureStart
	due := created.Add(unbondFixturePeriod)
	asked, held := "1000uatom", "999uatom"
	msg := []ledgerEvent{
		timed(ev(10, 50, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", asked, "completion_time", due.Format(time.RFC3339Nano)), created),
	}
	if bonded {
		msg = append(msg,
			timed(ev(11, 50, phaseTx, "coin_spent", "spender", "cosmos1bondedpool", "amount", held), created),
			timed(ev(12, 50, phaseTx, "coin_received", "receiver", "cosmos1notbondedpool", "amount", held), created),
		)
	}
	// The completion is the first block whose time reaches the entry's
	// completion time.
	paidAt := due.Add(4 * time.Second)
	msg = append(msg,
		timed(ev(20, 80, phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", held), paidAt),
		timed(ev(21, 80, phaseEnd, "coin_received", "receiver", ledgerTestAddr, "amount", held), paidAt),
	)
	return ledgerInput{
		Address:   ledgerTestAddr,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Time:        due.Add(30 * 24 * time.Hour),
			Bank:        map[string]*big.Int{"uatom": bi(999)},
			Delegations: map[string]*big.Int{ledgerTestVal: bi(500)},
			Shares:      map[string]decimal.Decimal{ledgerTestVal: decimal.RequireFromString("500.500500500500500500")},
			Rates:       map[string]validatorRate{ledgerTestVal: rate(999000, 1000000)},
		},
		Samples: map[string][]rateSample{ledgerTestVal: {{40, rate(999000, 1000000)}, {90, rate(999000, 1000000)}}},
		Events:  msg,
	}
}

func TestUnbondingPaidBelowAskedIsNotNegative(t *testing.T) {
	for _, bonded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bonded=%v", bonded), func(t *testing.T) {
			in := unbondFixture(bonded)
			got, _ := unbondingAt(in, 49)
			intsEqual(t, "unbonding below the entry", pruneZero(got), map[string]int64{})
			if old, _ := unbondingAtEventAmounts(in, 49); old[ledgerTestVal].Int64() != -1 {
				t.Fatalf("the fixture no longer has the shape that refused: event amounts give %v", old)
			}
			res, err := walkBack(in, []int64{60, 49})
			if err != nil {
				var inc ledgerInconsistent
				if errors.As(err, &inc) {
					t.Fatalf("still refused: %v", err)
				}
				t.Fatal(err)
			}
			intsEqual(t, "h60 unbonding", pruneZero(res[60].Unbonding), map[string]int64{ledgerTestVal: 999})
			intsEqual(t, "h49 unbonding", pruneZero(res[49].Unbonding), map[string]int64{})
			if len(res[49].UnbondingError)+len(res[60].UnbondingError) > 0 {
				t.Fatalf("no slash reached the entry, got bounds %v %v", res[49].UnbondingError, res[60].UnbondingError)
			}
			if l := res[49].Liquid["uatom"]; l != nil && l.Sign() != 0 {
				t.Fatalf("liquid at h49 = %v, want 0", res[49].Liquid)
			}
		})
	}
}

// An entry open at the target on the same validator completes in its own
// block and is rebuilt exactly beside the short-paid one.
func TestUnbondingOpenEntryBesideShortPaidOne(t *testing.T) {
	in := unbondFixture(false)
	openDue := unbondFixtureStart.Add(-time.Hour).Add(unbondFixturePeriod)
	in.Events = append(in.Events,
		timed(ev(30, 40, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "300uatom", "completion_time", openDue.Format(time.RFC3339Nano)), unbondFixtureStart.Add(-time.Hour)),
		timed(ev(31, 79, phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "299uatom"), openDue.Add(3*time.Second)),
	)
	got, _ := unbondingAt(in, 45)
	intsEqual(t, "unbonding", pruneZero(got), map[string]int64{ledgerTestVal: 299})
	old, _ := unbondingAtEventAmounts(in, 45)
	if old[ledgerTestVal].Int64() != 298 {
		t.Fatalf("event amounts give %v, want 298 (one short)", old)
	}
}

// One completion that pays an entry open at the target together with one
// created after it is never taken below the event amounts' figure, nor below
// zero.
func TestUnbondingSharedCompletionIsBounded(t *testing.T) {
	in := unbondFixture(false)
	due := unbondFixtureStart.Add(unbondFixturePeriod)
	in.Events = []ledgerEvent{
		timed(ev(30, 49, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "300uatom", "completion_time", due.Add(-2*time.Second).Format(time.RFC3339Nano)), unbondFixtureStart.Add(-2*time.Second)),
		timed(ev(10, 50, phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "1000uatom", "completion_time", due.Format(time.RFC3339Nano)), unbondFixtureStart),
		timed(ev(20, 80, phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "1298uatom"), due.Add(time.Second)),
	}
	got, _ := unbondingAt(in, 49)
	intsEqual(t, "unbonding", pruneZero(got), map[string]int64{ledgerTestVal: 298})
	in.Events[2] = timed(ev(20, 80, phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", ledgerTestVal, "amount", "999uatom"), due.Add(time.Second))
	got, _ = unbondingAt(in, 49)
	if got[ledgerTestVal].Sign() < 0 {
		t.Fatalf("a shared completion went negative: %v", got)
	}
}

// unbondingAtEventAmounts is unbondingAt as it was before completions were
// paired with their entries: every entry created after h and completed by
// the anchor is taken off at its event amount.
func unbondingAtEventAmounts(in ledgerInput, h int64) (map[string]*big.Int, map[string]*big.Int) {
	out := map[string]*big.Int{}
	for _, e := range in.Anchor.Unbonding {
		if e.CreationHeight <= h {
			addInt(out, e.Validator, e.Balance)
		}
	}
	type entryKey struct {
		validator string
		height    int64
	}
	created := map[entryKey]*big.Int{}
	completesByAnchor := map[entryKey]bool{}
	cancelled := map[entryKey]*big.Int{}
	for _, ev := range in.Events {
		if ev.Height <= h {
			continue
		}
		for _, rec := range ev.records() {
			if rec["delegator"] != in.Address {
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
				if c, ok := created[k]; ok {
					c.Add(c, amt)
				} else {
					created[k] = new(big.Int).Set(amt)
				}
				if done, err := time.Parse(time.RFC3339Nano, rec["completion_time"]); err == nil && !done.After(in.Anchor.Time) {
					completesByAnchor[k] = true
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
			case "complete_unbonding":
				addInt(out, rec["validator"], amt)
			}
		}
	}
	for k := range completesByAnchor {
		done := new(big.Int).Set(created[k])
		if c, ok := cancelled[k]; ok {
			done.Sub(done, c)
		}
		subInt(out, k.validator, done)
	}
	return out, nil
}

// unbondChain simulates one delegator's unbonding entries the way the
// staking module keeps them: an entry made in a block completes at the end
// of the first block whose time reaches its completion time, and each
// block's completion of a validator pays every entry it matures in one
// event. short[i] is how much less than asked entry i held.
type unbondChain struct {
	times   []time.Time
	events  []ledgerEvent
	anchor  ledgerAnchor
	entries []simEntry
}

type simEntry struct {
	validator string
	height    int64
	done      time.Time
	asked     int64
	held      int64
	paidAt    int64
}

func simulateUnbonds(r *rand.Rand, short bool) unbondChain {
	const blocks = 120
	period := time.Duration(20+r.Intn(10)) * 6 * time.Second
	times := make([]time.Time, blocks+1)
	t0 := time.Date(2021, 6, 1, 0, 0, 0, 0, time.UTC)
	times[0] = t0
	for i := 1; i <= blocks; i++ {
		times[i] = times[i-1].Add(time.Duration(4000+r.Intn(4000))*time.Millisecond + time.Duration(r.Intn(1000))*time.Nanosecond)
	}
	vals := []string{ledgerTestVal, ledgerTestVal2}
	var c unbondChain
	c.times = times
	id := uint64(1)
	for hgt := 1; hgt <= blocks; hgt++ {
		if r.Intn(4) != 0 {
			continue
		}
		for n := 1 + r.Intn(2); n > 0; n-- {
			asked := int64(10 + r.Intn(500))
			held := asked
			if short && r.Intn(2) == 0 {
				held--
			}
			e := simEntry{validator: vals[r.Intn(2)], height: int64(hgt), done: times[hgt].Add(period), asked: asked, held: held}
			c.entries = append(c.entries, e)
			c.events = append(c.events, timed(ev(id, int64(hgt), phaseTx, "unbond", "delegator", ledgerTestAddr, "validator", e.validator, "amount", fmt.Sprintf("%duatom", asked), "completion_time", e.done.Format(time.RFC3339Nano)), times[hgt]))
			id++
		}
	}
	for hgt := 1; hgt <= blocks; hgt++ {
		paid := map[string]int64{}
		any := map[string]bool{}
		for i := range c.entries {
			e := &c.entries[i]
			if e.paidAt == 0 && e.height < int64(hgt) && !e.done.After(times[hgt]) {
				e.paidAt = int64(hgt)
				paid[e.validator] += e.held
				any[e.validator] = true
			}
		}
		for _, v := range vals {
			if any[v] {
				c.events = append(c.events, timed(ev(id, int64(hgt), phaseEnd, "complete_unbonding", "delegator", ledgerTestAddr, "validator", v, "amount", fmt.Sprintf("%duatom", paid[v])), times[hgt]))
				id++
			}
		}
	}
	c.anchor = ledgerAnchor{Height: blocks, Time: times[blocks]}
	for _, e := range c.entries {
		if e.paidAt == 0 {
			c.anchor.Unbonding = append(c.anchor.Unbonding, unbondingEntry{Validator: e.validator, CreationHeight: e.height, Balance: bi(e.held)})
		}
	}
	return c
}

// truth is what the entries open at the end of block h held, and whether a
// completion after h paid an entry open at h together with one made after h.
func (c unbondChain) truth(h int64) (map[string]int64, bool) {
	out := map[string]int64{}
	shared := false
	for _, e := range c.entries {
		if e.height <= h && (e.paidAt == 0 || e.paidAt > h) {
			out[e.validator] += e.held
			for _, o := range c.entries {
				if o.height > h && o.paidAt == e.paidAt && o.paidAt != 0 && o.validator == e.validator {
					shared = true
				}
			}
		}
	}
	for v, n := range out {
		if n == 0 {
			delete(out, v)
		}
	}
	return out, shared
}

// When every entry held what its event asked for, pairing completions with
// entries changes nothing: the figures are those the event amounts give.
func TestUnbondingPairingKeepsExactEntries(t *testing.T) {
	r := rand.New(rand.NewSource(819))
	for run := 0; run < 120; run++ {
		c := simulateUnbonds(r, false)
		in := ledgerInput{Address: ledgerTestAddr, BondDenom: "uatom", Anchor: c.anchor, Events: c.events}
		for h := int64(0); h <= c.anchor.Height; h++ {
			got, _ := unbondingAt(in, h)
			old, _ := unbondingAtEventAmounts(in, h)
			if fmt.Sprint(pruneZero(got)) != fmt.Sprint(pruneZero(old)) {
				t.Fatalf("run %d h %d: %v, event amounts give %v", run, h, got, old)
			}
		}
	}
}

// With entries that held one less than asked, the rebuild is the chain's
// figure, except where one completion paid an entry open at h together with
// a later one; there it is no lower than the event amounts give and never
// negative.
func TestUnbondingPairingMatchesShortEntries(t *testing.T) {
	r := rand.New(rand.NewSource(1215))
	exact, sharedSeen := 0, 0
	for run := 0; run < 120; run++ {
		c := simulateUnbonds(r, true)
		in := ledgerInput{Address: ledgerTestAddr, BondDenom: "uatom", Anchor: c.anchor, Events: c.events}
		for h := int64(0); h <= c.anchor.Height; h++ {
			got, _ := unbondingAt(in, h)
			want, shared := c.truth(h)
			if !shared {
				exact++
				if len(pruneZero(got)) != len(want) {
					t.Fatalf("run %d h %d: %v, chain %v", run, h, got, want)
				}
				for v, n := range want {
					if got[v] == nil || got[v].Int64() != n {
						t.Fatalf("run %d h %d: %v, chain %v", run, h, got, want)
					}
				}
				continue
			}
			sharedSeen++
			old, _ := unbondingAtEventAmounts(in, h)
			for v := range got {
				if got[v].Sign() < 0 || (old[v] != nil && got[v].Cmp(old[v]) < 0) || got[v].Int64() > want[v] {
					t.Fatalf("run %d h %d shared: %v, event amounts %v, chain %v", run, h, got, old, want)
				}
			}
		}
	}
	if exact == 0 || sharedSeen == 0 {
		t.Fatalf("simulation covered exact %d, shared %d", exact, sharedSeen)
	}
}
