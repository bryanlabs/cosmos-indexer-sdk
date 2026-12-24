package taxapi

import (
	"math/big"
	"testing"

	"github.com/shopspring/decimal"
)

// Since Gaia v15 an unbond event names only the tokens paid out, the shares'
// value rounded down, so the request was the paid tokens or one more. Undone
// as a one-token span, the earlier delegation is shown with a bound of one and
// a middle a token off the chain's. The validator's tokens and shares at the
// ends of the block before and the block itself prove the shares taken, and
// with them the chain's delegation.
func TestUndoUnbondProvenByBlockMove(t *testing.T) {
	tokens := decimal.RequireFromString("1000200030004")
	shares := decimal.RequireFromString("1000000000000")
	req := decimal.NewFromInt(1000000)
	pre := validatorRate{tokens.BigInt(), shares}
	taken, paid := takenFor(pre, req)
	if !paid.Equal(req.Sub(decimal.NewFromInt(1))) {
		t.Fatalf("fixture pays %s for %s asked", paid, req)
	}
	post := validatorRate{tokens.Sub(paid).BigInt(), shares.Sub(taken)}
	after := decimal.RequireFromString("5000000.123456789012345678")
	chain := chainTokens(after.Add(taken).Mul(tokens).DivRound(shares, 40))
	const h = 100
	ev := ledgerEvent{ID: 1, Msg: 7, Height: h, Phase: 1, Type: "unbond", Attrs: []ledgerAttr{
		{Key: "validator", Value: "val"}, {Key: "delegator", Value: "w"},
		{Key: "amount", Value: paid.String() + "uatom"}, {Key: "completion_time", Value: "2026-01-01T00:00:00Z"},
	}}
	undo := func(in ledgerInput) (*big.Int, *big.Int) {
		t.Helper()
		book := newRateBook(in)
		held := map[string]*shareSpan{"val": {after, after}}
		if err := undoEvent(in, book, map[uint64]*big.Int{}, ev, map[string]*big.Int{}, held); err != nil {
			t.Fatal(err)
		}
		amt, bound, err := book.shown("val", h-1, *held["val"])
		if err != nil {
			t.Fatal(err)
		}
		return amt, bound
	}
	samples := map[string][]rateSample{"val": {{h - 1, pre}}}

	// The block's end state is the anchor's.
	in := ledgerInput{Address: "w", BondDenom: "uatom", Samples: samples,
		Anchor: ledgerAnchor{Height: h, Rates: map[string]validatorRate{"val": post}}}
	if amt, bound := undo(in); bound.Sign() != 0 || amt.Cmp(chain.BigInt()) != 0 {
		t.Fatalf("anchor at the block: %s ± %s, chain %s", amt, bound, chain)
	}

	// The block's end state is read from the node.
	later := validatorRate{new(big.Int).Sub(post.Tokens, big.NewInt(7)), post.Shares.Sub(decimal.NewFromInt(7))}
	in = ledgerInput{Address: "w", BondDenom: "uatom", Samples: samples,
		Anchor: ledgerAnchor{Height: h + 5, Rates: map[string]validatorRate{"val": later}},
		StateAt: func(v string, height int64) (validatorRate, error) {
			if v == "val" && height == h {
				return post, nil
			}
			return validatorRate{}, errArchiveAbsent
		}}
	if amt, bound := undo(in); bound.Sign() != 0 || amt.Cmp(chain.BigInt()) != 0 {
		t.Fatalf("block state read: %s ± %s, chain %s", amt, bound, chain)
	}

	// Another move on the validator in the same block leaves the shares
	// unproven and the one-token bound stands.
	busy := validatorRate{new(big.Int).Add(post.Tokens, big.NewInt(3)), post.Shares.Add(decimal.NewFromInt(3))}
	in = ledgerInput{Address: "w", BondDenom: "uatom", Samples: samples,
		Anchor: ledgerAnchor{Height: h, Rates: map[string]validatorRate{"val": busy}}}
	if _, bound := undo(in); bound.Sign() == 0 {
		t.Fatalf("another move in the block was taken as proof")
	}

	// A block change that fits a request but pays other tokens than the
	// event names is not this unbond alone, so the bound stands.
	evPaid := ev
	ev = ledgerEvent{ID: 1, Msg: 7, Height: h, Phase: 1, Type: "unbond", Attrs: []ledgerAttr{
		{Key: "validator", Value: "val"}, {Key: "delegator", Value: "w"},
		{Key: "amount", Value: req.String() + "uatom"}, {Key: "completion_time", Value: "2026-01-01T00:00:00Z"},
	}}
	in = ledgerInput{Address: "w", BondDenom: "uatom", Samples: samples,
		Anchor: ledgerAnchor{Height: h, Rates: map[string]validatorRate{"val": post}}}
	if _, bound := undo(in); bound.Sign() == 0 {
		t.Fatalf("a block change paying other tokens than the event was taken as proof")
	}
	ev = evPaid
}

// A redelegation names the tokens asked for; a one-token-per-share
// destination receives the source shares' value rounded down, amt or amt-1.
// Undone as that span, a destination the wallet did not hold before shows
// 0 ± 1. The source's change in the block proves the tokens moved.
func TestUndoRedelegateProvenByBlockMove(t *testing.T) {
	tokens := decimal.RequireFromString("1000200030004")
	shares := decimal.RequireFromString("1000000000000")
	pre := validatorRate{tokens.BigInt(), shares}
	// A request the source pays in full: the destination then held amt or
	// amt-1 tokens' worth less before, as far as the event tells.
	amt := decimal.NewFromInt(1000000)
	taken, paid := takenFor(pre, amt)
	for i := 0; !paid.Equal(amt); i++ {
		if i == 1000 {
			t.Fatal("no request in the fixture is paid in full")
		}
		amt = amt.Add(decimal.NewFromInt(1))
		taken, paid = takenFor(pre, amt)
	}
	post := validatorRate{tokens.Sub(paid).BigInt(), shares.Sub(taken)}
	dstPre := validatorRate{big.NewInt(9000000000), decimal.NewFromInt(9000000000)}
	dstPost := validatorRate{new(big.Int).Add(dstPre.Tokens, paid.BigInt()), dstPre.Shares.Add(paid)}
	const h = 100
	in := ledgerInput{Address: "w", BondDenom: "uatom",
		Samples: map[string][]rateSample{"src": {{h - 1, pre}}, "dst": {{h - 1, dstPre}}},
		Anchor:  ledgerAnchor{Height: h, Rates: map[string]validatorRate{"src": post, "dst": dstPost}}}
	ev := ledgerEvent{ID: 1, Msg: 7, Height: h, Phase: 1, Type: "redelegate", Attrs: []ledgerAttr{
		{Key: "source_validator", Value: "src"}, {Key: "destination_validator", Value: "dst"},
		{Key: "delegator", Value: "w"}, {Key: "amount", Value: amt.String() + "uatom"},
		{Key: "completion_time", Value: "2026-01-01T00:00:00Z"},
	}}
	book := newRateBook(in)
	held := map[string]*shareSpan{"dst": {paid, paid}}
	if err := undoEvent(in, book, map[uint64]*big.Int{}, ev, map[string]*big.Int{}, held); err != nil {
		t.Fatal(err)
	}
	got, bound, err := book.shown("dst", h-1, *held["dst"])
	if err != nil {
		t.Fatal(err)
	}
	if bound.Sign() != 0 || got.Sign() != 0 {
		t.Fatalf("destination before the redelegation: %s ± %s, chain 0", got, bound)
	}
	got, bound, err = book.shown("src", h-1, *held["src"])
	if err != nil {
		t.Fatal(err)
	}
	if want := chainTokens(taken.Mul(tokens).DivRound(shares, 40)); bound.Sign() != 0 || got.Cmp(want.BigInt()) != 0 {
		t.Fatalf("source before the redelegation: %s ± %s, chain %s", got, bound, want)
	}
}
