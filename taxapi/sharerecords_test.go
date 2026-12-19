package taxapi

import (
	"errors"
	"github.com/DATA-DOG/go-sqlmock"
	"math/big"
	"strconv"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/shopspring/decimal"
)

// testAccount is a made-up account of n bytes, all b.
func testAccount(t *testing.T, hrp string, b byte, n int) string {
	t.Helper()
	bz := make([]byte, n)
	for i := range bz {
		bz[i] = b
	}
	s, err := bech32.ConvertAndEncode(hrp, bz)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func testRecord(t *testing.T, id string) string {
	t.Helper()
	a, err := shareRecordAccount("cosmos", id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// msgEv is a message event of message msg, as the index stores it.
func msgEv(id, msg uint64, h int64, typ string, kv ...string) ledgerEvent {
	e := ev(id, h, phaseTx, typ, kv...)
	e.Msg = msg
	return e
}

// liquidTokenize is the events of a Gaia x/liquid MsgTokenizeShares by w on
// val for record id: the delegator's unbonded tokens sent to the record's
// account and delegated from it, then tokenize_shares naming w.
func liquidTokenize(firstID, msg uint64, h int64, w, val, rec, id, tokens, minted string) []ledgerEvent {
	return []ledgerEvent{
		msgEv(firstID, msg, h, "coin_received", "receiver", rec, "amount", tokens+"uatom", "msg_index", "0"),
		msgEv(firstID+1, msg, h, "coin_spent", "spender", rec, "amount", tokens+"uatom", "msg_index", "0"),
		msgEv(firstID+2, msg, h, "tokenize_shares", "delegator", w, "validator", val, "share_owner", w,
			"share_record_id", id, "amount", tokens+"uatom", "tokenized_shares", minted+val+"/"+id, "msg_index", "0"),
	}
}

// liquidRedeem is the events of a redemption by w of n share tokens of record
// id: the record's rewards withdrawn (named even when zero), then
// redeem_shares naming w.
func liquidRedeem(firstID, msg uint64, h int64, w, val, rec, id, n string) []ledgerEvent {
	return []ledgerEvent{
		msgEv(firstID, msg, h, "withdraw_rewards", "amount", "", "validator", val, "delegator", rec, "msg_index", "0"),
		msgEv(firstID+1, msg, h, "redeem_shares", "delegator", w, "validator", val, "amount", n+val+"/"+id, "msg_index", "0"),
	}
}

func TestShareRecordEventsTakeOnlyTheOwnRecord(t *testing.T) {
	val := testAccount(t, "cosmosvaloper", 7, 20)
	w := testAccount(t, "cosmos", 3, 20)
	rec, other := testRecord(t, "42"), testRecord(t, "43")
	var events []ledgerEvent
	events = append(events, liquidTokenize(1, 11, 10, w, val, rec, "42", "1000", "1000")...)
	// A contract tokenizing twice in one message: only record 42 is rec's.
	events = append(events, liquidTokenize(4, 11, 10, w, val, other, "43", "500", "500")...)
	events = append(events, liquidRedeem(7, 12, 20, w, val, rec, "42", "400")...)
	// A redemption of record 42 in a message that does not name rec.
	events = append(events, liquidRedeem(9, 13, 30, w, val, other, "42", "100")...)
	got := shareRecordEvents(rec, events, map[uint64]bool{11: true, 12: true})
	if len(got) != 2 {
		t.Fatalf("got %d record events, want the tokenize and the named redemption: %+v", len(got), got)
	}
	if got[0].Type != ledgerRecordTokenize || got[0].ID != 3 || got[0].Height != 10 || got[0].Msg != 11 {
		t.Fatalf("tokenize = %+v", got[0])
	}
	if got[1].Type != ledgerRecordRedeem || got[1].ID != 8 || got[1].Height != 20 {
		t.Fatalf("redeem = %+v", got[1])
	}
	if r := got[1].records(); len(r) != 1 || r[0]["validator"] != val || r[0]["amount"] != "400"+val+"/42" {
		t.Fatalf("redeem records = %v", r)
	}
	// An ordinary 20-byte wallet is never a record's account, and the
	// wallet that tokenized keeps its own events only.
	if got := shareRecordEvents(w, events, map[uint64]bool{11: true, 12: true, 13: true}); len(got) != 0 {
		t.Fatalf("a 20-byte wallet got record events %+v", got)
	}
}

func shareRecordInput(rec, val string, anchorShares string, events []ledgerEvent) ledgerInput {
	in := ledgerInput{
		Address:   rec,
		BondDenom: "uatom",
		Anchor: ledgerAnchor{
			Height:      100,
			Bank:        map[string]*big.Int{},
			Delegations: map[string]*big.Int{},
			Shares:      map[string]decimal.Decimal{},
			Rates:       map[string]validatorRate{val: rate(1000, 1000)},
		},
		Events: events,
	}
	if anchorShares != "" {
		sh := decimal.RequireFromString(anchorShares)
		in.Anchor.Shares[val] = sh
		in.Anchor.Delegations[val] = sh.BigInt()
	}
	return in
}

// recordEvents is what ledgerStakeEvents gives a record account: the events
// that name it, then its own record's events from those messages.
func recordEvents(rec string, all []ledgerEvent) []ledgerEvent {
	named := map[uint64]bool{}
	var out []ledgerEvent
	for _, e := range all {
		for _, a := range e.Attrs {
			if a.Value == rec {
				named[e.Msg] = true
				if e.Type == "coin_received" || e.Type == "coin_spent" {
					out = append(out, e)
				}
				break
			}
		}
	}
	return append(out, shareRecordEvents(rec, all, named)...)
}

func TestWalkBackShareRecordStillOpen(t *testing.T) {
	val := testAccount(t, "cosmosvaloper", 7, 20)
	w := testAccount(t, "cosmos", 3, 20)
	rec := testRecord(t, "42")
	var all []ledgerEvent
	all = append(all, liquidTokenize(1, 11, 10, w, val, rec, "42", "1000", "1000")...)
	all = append(all, liquidRedeem(4, 12, 30, w, val, rec, "42", "400")...)
	// The record kept the fraction its tokenize did not mint a token for.
	in := shareRecordInput(rec, val, "600.5", recordEvents(rec, all))
	got, err := walkBack(in, []int64{40, 20, 5})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h40", got[40].Delegations, map[string]int64{val: 600})
	intsEqual(t, "h20", got[20].Delegations, map[string]int64{val: 1000})
	intsEqual(t, "h5 before the record existed", got[5].Delegations, map[string]int64{})
	intsEqual(t, "h5 liquid", got[5].Liquid, map[string]int64{})
	for _, h := range []int64{40, 20, 5} {
		if len(got[h].DelegationError) > 0 {
			t.Fatalf("h%d: a record still open rebuilds exactly, got bounds %v", h, got[h].DelegationError)
		}
	}

	// Before the fix the walk only had the coin events and kept the
	// anchor's delegation back past the record's creation.
	in.Events = nil
	for _, e := range all {
		if (e.Type == "coin_received" || e.Type == "coin_spent") && (e.Attrs[1].Value == rec || e.Attrs[0].Value == rec) {
			in.Events = append(in.Events, e)
		}
	}
	old, err := walkBack(in, []int64{5})
	if err != nil {
		t.Fatal(err)
	}
	if old[5].Delegations[val] == nil || old[5].Delegations[val].Int64() != 600 {
		t.Fatalf("the defect this fixes: without record events h5 = %v", old[5].Delegations)
	}
}

func TestWalkBackShareRecordFullyRedeemed(t *testing.T) {
	val := testAccount(t, "cosmosvaloper", 7, 20)
	w, w2 := testAccount(t, "cosmos", 3, 20), testAccount(t, "cosmos", 4, 20)
	rec := testRecord(t, "42")
	var all []ledgerEvent
	all = append(all, liquidTokenize(1, 11, 10, w, val, rec, "42", "1000", "1000")...)
	all = append(all, liquidRedeem(4, 12, 30, w, val, rec, "42", "400")...)
	// The last share tokens, held by another wallet, take the fraction too
	// and delete the record.
	all = append(all, liquidRedeem(6, 13, 60, w2, val, rec, "42", "600")...)
	in := shareRecordInput(rec, val, "", recordEvents(rec, all))
	in.Absent = map[AbsentAt]bool{{val, 5}: true}
	got, err := walkBack(in, []int64{70, 40, 20, 5})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h70 after the record was deleted", got[70].Delegations, map[string]int64{})
	for h, want := range map[int64]int64{40: 600, 20: 1000} {
		d := got[h].Delegations[val]
		if d == nil || d.Int64() < want || d.Int64() > want+1 {
			t.Fatalf("h%d: got %v, want %d plus the fraction under one share", h, d, want)
		}
		if b := got[h].DelegationError[val]; b == nil || b.Int64() > 1 {
			t.Fatalf("h%d: the unknown fraction is a bound of at most one token, got %v", h, b)
		}
	}
	// The validator did not exist before the record; that no longer
	// refuses the record, which held nothing then.
	intsEqual(t, "h5", got[5].Delegations, map[string]int64{})
}

func TestWalkBackShareRecordMissedRedemptionRefuses(t *testing.T) {
	val := testAccount(t, "cosmosvaloper", 7, 20)
	w := testAccount(t, "cosmos", 3, 20)
	rec := testRecord(t, "42")
	// A redemption the index does not name the record in (before SDK 0.47
	// a redemption with no rewards to withdraw named only the redeemer) is
	// missing: the record's shares at its creation do not fit what it
	// minted, so the days are refused rather than shown wrong.
	all := liquidTokenize(1, 11, 10, w, val, rec, "42", "1000", "1000")
	in := shareRecordInput(rec, val, "600.5", recordEvents(rec, all))
	got, err := walkBack(in, []int64{40, 5})
	var inc ledgerInconsistent
	if !errors.As(err, &inc) {
		t.Fatalf("a missed redemption must refuse the record, got %v %v", got, err)
	}
}

func TestUndoShareRecordRedeemNeedsWholeOrNone(t *testing.T) {
	val := testAccount(t, "cosmosvaloper", 7, 20)
	rec := testRecord(t, "42")
	red := liquidRedeem(1, 11, 30, testAccount(t, "cosmos", 3, 20), val, rec, "42", "5")
	got := shareRecordEvents(rec, red, map[uint64]bool{11: true})
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	shares := map[string]*shareSpan{val: {decimal.RequireFromString("0.4"), decimal.RequireFromString("0.4")}}
	span := func(v string) *shareSpan { return shares[v] }
	var inc ledgerInconsistent
	if err := undoShareRecord(got[0], got[0].records()[0], span, rateNotUnit); !errors.As(err, &inc) {
		t.Fatalf("a record left with part of a share after a redemption is impossible, got %v", err)
	}
}

// A tokenize of most of a small validator: the record's shares, the payout
// over the rate after the delegator's unbond, sit two shares under the
// tokens minted over the rate before it. That is rounding, not a missed
// redemption.
func TestUndoShareRecordTokenizeRateDrift(t *testing.T) {
	val := stakingtypes.Validator{Tokens: sdk.NewInt(95000000), DelegatorShares: sdk.NewDec(100000000)}
	sh, err := val.SharesFromTokens(sdk.NewInt(66500011))
	if err != nil {
		t.Fatal(err)
	}
	after, paid := val.RemoveDelShares(sh)
	pre, err := val.SharesFromTokens(paid)
	if err != nil {
		t.Fatal(err)
	}
	minted := pre.TruncateInt()
	_, issued := after.AddTokensFromDel(paid)
	v := testAccount(t, "cosmosvaloper", 7, 20)
	d := decimal.RequireFromString(issued.String())
	if d.GreaterThan(decimal.NewFromBigInt(minted.BigInt(), 0).Sub(shareRecordSlack)) {
		t.Fatalf("the case is meant to fall outside the fixed slack: minted %v issued %v", minted, issued)
	}
	sp := shareSpan{d, d}
	rec := map[string]string{"validator": v, "share_record_id": "42", "tokenized_shares": minted.String() + v + "/42"}
	if err := undoShareRecord(ledgerEvent{Type: ledgerRecordTokenize, Height: 10}, rec, func(string) *shareSpan { return &sp }, rateNotUnit); err != nil {
		t.Fatalf("paid %v minted %v issued %v: %v", paid, minted, issued, err)
	}
	// A whole share token fewer than the drift allows is still a missed
	// redemption.
	sp = shareSpan{d.Sub(decimal.NewFromInt(100)), d.Sub(decimal.NewFromInt(100))}
	var inc ledgerInconsistent
	if err := undoShareRecord(ledgerEvent{Type: ledgerRecordTokenize, Height: 10}, rec, func(string) *shareSpan { return &sp }, rateNotUnit); !errors.As(err, &inc) {
		t.Fatalf("100 shares short must refuse, got %v", err)
	}
}

// A share token amount, 400cosmosvaloper1.../42, is not an operator the
// wallet touched.
func TestTouchedValidatorsSkipShareTokenAmounts(t *testing.T) {
	v := testAccount(t, "cosmosvaloper", 7, 20)
	rec := testRecord(t, "42")
	got := touchedValidators(ledgerAnchor{}, recordEvents(rec, liquidRedeem(4, 12, 30, testAccount(t, "cosmos", 3, 20), v, rec, "42", "400")))
	if len(got) != 1 || !got[v] {
		t.Fatalf("touched = %v, want only the validator", got)
	}
}

// A record past the id isShareRecordAccount first scans to is still taken
// back to before its creation: its events are matched by their own id.
func TestWalkBackShareRecordHighID(t *testing.T) {
	val := testAccount(t, "cosmosvaloper", 7, 20)
	w := testAccount(t, "cosmos", 3, 20)
	id := "1048577"
	rec := testRecord(t, id)
	in := shareRecordInput(rec, val, "1000", recordEvents(rec, liquidTokenize(1, 11, 10, w, val, rec, id, "1000", "1000")))
	got, err := walkBack(in, []int64{20, 5})
	if err != nil {
		t.Fatal(err)
	}
	intsEqual(t, "h20", got[20].Delegations, map[string]int64{val: 1000})
	intsEqual(t, "h5 before the record existed", got[5].Delegations, map[string]int64{})
	if !isShareRecordAccount(rec) {
		t.Fatal("the id the tokenize named raises the scan bound past it")
	}
}

// Before redemptions named the record's account (Gaia v15), one the index
// cannot see would leave the record too small, so a record account's
// targets there are refused, and those from then on answered.
func TestWalkBackShareRecordBeforeNamedRedemptions(t *testing.T) {
	val := testAccount(t, "cosmosvaloper", 7, 20)
	w := testAccount(t, "cosmos", 3, 20)
	rec := testRecord(t, "42")
	var all []ledgerEvent
	all = append(all, liquidTokenize(1, 11, 10, w, val, rec, "42", "1000", "1000")...)
	all = append(all, liquidRedeem(4, 12, 60, w, val, rec, "42", "400")...)
	in := shareRecordInput(rec, val, "600.5", recordEvents(rec, all))
	in.RecordsNamedFrom = 50
	got, err := walkBack(in, []int64{70, 55, 49, 20})
	var unk ledgerUnknown
	if !errors.As(err, &unk) {
		t.Fatalf("a record account below the first named redemption must stop, got %v %v", got, err)
	}
	intsEqual(t, "h70", got[70].Delegations, map[string]int64{val: 600})
	intsEqual(t, "h55", got[55].Delegations, map[string]int64{val: 1000})
	// The end of block 49 undoes blocks 50 on, all named.
	intsEqual(t, "h49", got[49].Delegations, map[string]int64{val: 1000})
	if _, ok := got[20]; ok {
		t.Fatal("h20 is below the first named redemption and must not be answered")
	}
	// An ordinary wallet is not held to it.
	in = shareRecordInput(w, val, "", nil)
	in.RecordsNamedFrom = 50
	if _, err := walkBack(in, []int64{20}); err != nil {
		t.Fatal(err)
	}
}

// At a rate of one the record's shares are the tokens minted exactly, so a
// missed redemption of any whole share token refuses the record.
func TestUndoShareRecordUnitRateNoDrift(t *testing.T) {
	v := testAccount(t, "cosmosvaloper", 7, 20)
	rec := map[string]string{"validator": v, "share_record_id": "42", "tokenized_shares": "1000000000" + v + "/42"}
	sp := shareSpan{decimal.NewFromInt(999999100), decimal.NewFromInt(999999100)}
	span := func(string) *shareSpan { return &sp }
	var inc ledgerInconsistent
	if err := undoShareRecord(ledgerEvent{Type: ledgerRecordTokenize, Height: 10}, rec, span, rateUnit); !errors.As(err, &inc) {
		t.Fatalf("900 shares short at a unit rate must refuse, got %v", err)
	}
	sp = shareSpan{decimal.NewFromInt(999999100), decimal.NewFromInt(999999100)}
	if err := undoShareRecord(ledgerEvent{Type: ledgerRecordTokenize, Height: 10}, rec, span, rateNotUnit); err != nil {
		t.Fatalf("within a millionth on a validator whose rate is not one: %v", err)
	}
}

func rateNotUnit(string, int64) (bool, error) { return false, nil }
func rateUnit(string, int64) (bool, error)    { return true, nil }

// A validator at one token per share when the record is made gets no drift
// allowance, though a later slash takes it off one for the walk as a whole.
func TestWalkBackShareRecordUnitRateBeforeSlash(t *testing.T) {
	v := testAccount(t, "cosmosvaloper", 7, 20)
	r := testRecord(t, "42")
	a := testAccount(t, "cosmos", 3, 20)
	in := shareRecordInput(r, v, "999999100", recordEvents(r, liquidTokenize(1, 11, 10, a, v, r, "42", "1000000000", "1000000000")))
	in.Anchor.Rates[v] = rate(1900000000, 2000000000)
	unit := rate(2000000000, 2000000000)
	in.Samples = map[string][]rateSample{v: {{9, unit}, {10, unit}}}
	in.Slashes = []ledgerSlash{{Height: 80, Validator: v, Fraction: decimal.New(5, -2)}}
	got, err := walkBack(in, []int64{10, 5})
	var inc ledgerInconsistent
	if !errors.As(err, &inc) {
		t.Fatalf("900 shares short at a unit rate must refuse, got %v (h10 %v)", err, got[10].Delegations[v])
	}
}

// The segmented walk keeps the days above the cutoff when the record's
// history below it does not reconcile, as the eager walk does.
func TestSegmentedShareRecordCutoffKeepsAnsweredDays(t *testing.T) {
	v := testAccount(t, "cosmosvaloper", 7, 20)
	r := testRecord(t, "42")
	a := testAccount(t, "cosmos", 3, 20)
	in := shareRecordInput(r, v, "600", recordEvents(r, liquidTokenize(1, 11, 10, a, v, r, "42", "1000", "1000")))
	in.RecordsNamedFrom = 50
	eager, _ := walkBack(in, []int64{60, 5})
	if eager[60].Delegations[v] == nil {
		t.Fatalf("eager walk lost h60")
	}
	w, err := newLedgerWalker(in)
	if err != nil {
		t.Fatal(err)
	}
	h, err := w.answer(60)
	if err != nil {
		t.Fatal(err)
	}
	s := segWallet{walker: w, touched: map[string]bool{}, usable: []int{0, 1}, out: make([]walletDay, 2), held: map[int64]ledgerHoldings{60: h}}
	s.feed(in.Events, nil, 5, 60, "uatom")
	if err := s.finish([]heightTime{{Height: 60}, {Height: 5}}, slashWindow{}); err != nil {
		t.Fatal(err)
	}
	if s.out[0].Status == balanceIncompleteS {
		t.Fatalf("h60 refused: %s", s.out[0].Reason)
	}
	if s.out[1].Status != balanceIncompleteS {
		t.Fatalf("h5 answered below the cutoff")
	}
}

// The window reader reads every 32-byte wallet, so a record past the first
// id scan is matched by its own events' ids.
func TestWindowShareRecordHighIDRead(t *testing.T) {
	s, m := correctionTestSQL(t, nil)
	m.ExpectQuery("WITH wtx AS MATERIALIZED").WillReturnRows(sqlmock.NewRows([]string{"event_id"}))
	// An id past every scan bound so far, never noted.
	r := testRecord(t, strconv.FormatUint(recordIDBound()+7, 10))
	if _, err := windowShareRecordEvents(s.db, "", nil, []int64{1}, []string{r}, 20, 40); err != nil {
		t.Fatal(err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatalf("the window was not read for record 1048577: %v", err)
	}
}

// A batch with no 32-byte wallet reads nothing.
func TestWindowShareRecordOrdinaryReadsNothing(t *testing.T) {
	s, m := correctionTestSQL(t, nil)
	a := testAccount(t, "cosmos", 3, 20)
	got, err := windowShareRecordEvents(s.db, "", nil, []int64{1}, []string{a}, 20, 40)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The rate is read only when the rebuilt shares sit in the drift band, so a
// missing rate neither keeps a span outside it nor refuses an exact one.
func TestUndoShareRecordRateReadOnlyInDriftBand(t *testing.T) {
	v := testAccount(t, "cosmosvaloper", 7, 20)
	rec := map[string]string{"validator": v, "share_record_id": "42", "tokenized_shares": "1000" + v + "/42"}
	noRate := func(string, int64) (bool, error) { return false, ledgerUnknown{"no rate"} }
	for _, c := range []struct {
		shares string
		want   string
	}{{"600", "inconsistent"}, {"1000", "ok"}} {
		sp := shareSpan{decimal.RequireFromString(c.shares), decimal.RequireFromString(c.shares)}
		err := undoShareRecord(ledgerEvent{Type: ledgerRecordTokenize, Height: 10}, rec, func(string) *shareSpan { return &sp }, noRate)
		var inc ledgerInconsistent
		switch {
		case c.want == "ok" && err != nil, c.want == "inconsistent" && !errors.As(err, &inc):
			t.Errorf("%s shares: got %v, want %s", c.shares, err, c.want)
		}
	}
}
