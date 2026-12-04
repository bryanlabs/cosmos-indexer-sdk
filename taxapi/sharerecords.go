package taxapi

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"gorm.io/gorm"

	"github.com/cosmos/cosmos-sdk/types/address"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/shopspring/decimal"
)

// A liquid staking share record keeps its delegation in its own module
// account, address.Module("lsm", "tokenizeshare_<record id>"). The record's
// delegation is created by another wallet's tokenize_shares and taken away by
// other wallets' redeem_shares, and neither event names the record's account:
// they name the wallet that tokenized or redeemed. Walked back on the events
// that name it, a record account keeps the delegation it had at the anchor on
// every earlier day, back past the day the record was created. So a record
// account is also given the tokenize_shares and redeem_shares events of its
// own record, as the types below, from the messages that name it (each
// tokenize sends the record its tokens, and each redemption from SDK 0.47 on
// withdraws the record's rewards, which names it even when they are zero).
const (
	ledgerRecordTokenize = "share_record_tokenize"
	ledgerRecordRedeem   = "share_record_redeem"
)

// lsmEventTypes are the events that move a share record's delegation.
var lsmEventTypes = []string{"tokenize_shares", "redeem_shares"}

// shareRecordSlack is how far a record's rebuilt shares at its creation may
// sit outside [T, T+1), T the share tokens it minted, before the walk is
// taken to have missed one of its events. A missed redemption moves the
// shares by whole share tokens.
var shareRecordSlack = decimal.New(5, -1)

// shareRecordDrift bounds, as a fraction of the share tokens minted, how far
// below them the record's shares can sit on a validator whose rate is not
// one. The tokens minted are the payout over the validator's rate before the
// delegator's unbond, truncated, and the record's shares the same payout over
// the rate after it. The unbond pays out its tokens rounded down, which
// leaves the validator up to one token more than its shares are worth, so
// the rate after it holds fewer shares per token, by under one part in the
// validator's remaining tokens. One part in a million covers every validator
// left with at least one ATOM. At a rate of one the unbond pays exactly and
// there is no drift.
var shareRecordDrift = decimal.New(1, -6)

// shareRecordAccount is the module account of share record id, under hrp.
func shareRecordAccount(hrp, id string) (string, error) {
	return bech32.ConvertAndEncode(hrp, address.Module("lsm", []byte("tokenizeshare_"+id)))
}

// moduleLength says whether addr is a 32-byte account, as every share
// record's module account is.
func moduleLength(addr string) (string, bool) {
	hrp, bz, err := bech32.DecodeAndConvert(addr)
	return hrp, err == nil && len(bz) == 32
}

// shareRecordIDBound is the lowest record id isShareRecordAccount tries up
// to. The Hub had made about 170,000 records by the end of 2026; the ids
// record events show raise the bound past it when they reach it
// (noteShareRecordID).
const shareRecordIDBound = 1 << 20

var (
	recordAccounts sync.Map // address -> recordScan
	recordIDMax    atomic.Uint64
)

// recordScan is what isShareRecordAccount found for an address, up to which
// record id.
type recordScan struct {
	found bool
	upTo  uint64
}

// noteShareRecordID records a record id an event named, so that
// isShareRecordAccount tries every id up to well past the highest seen.
func noteShareRecordID(id string) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return
	}
	for {
		cur := recordIDMax.Load()
		if n <= cur || recordIDMax.CompareAndSwap(cur, n) {
			return
		}
	}
}

// recordIDBound is the highest record id isShareRecordAccount tries now.
func recordIDBound() uint64 {
	return max(shareRecordIDBound, 2*recordIDMax.Load())
}

// isShareRecordAccount says whether addr is the module account of a share
// record with an id up to recordIDBound. The answer for a 32-byte account
// costs about 0.6 s the first time and is kept until the bound rises, so that
// a wallet that is no record never pays for its window's record reads.
func isShareRecordAccount(addr string) bool {
	_, bz, err := bech32.DecodeAndConvert(addr)
	if err != nil || len(bz) != 32 {
		return false
	}
	bound := recordIDBound()
	from := uint64(1)
	if v, ok := recordAccounts.Load(addr); ok {
		got := v.(recordScan)
		if got.found || got.upTo >= bound {
			return got.found
		}
		from = got.upTo + 1
	}
	found := false
	for id := from; id <= bound; id++ {
		if bytes.Equal(address.Module("lsm", []byte("tokenizeshare_"+strconv.FormatUint(id, 10))), bz) {
			found = true
			break
		}
	}
	recordAccounts.Store(addr, recordScan{found: found, upTo: bound})
	return found
}

// shareRecordID is the record a tokenize_shares or redeem_shares record
// moves: tokenize names it, a redemption names the record's share token,
// <validator>/<record id>.
func shareRecordID(typ string, rec map[string]string) string {
	switch typ {
	case "tokenize_shares", ledgerRecordTokenize:
		if id := rec["share_record_id"]; isDigits(id) {
			noteShareRecordID(id)
			return id
		}
	case "redeem_shares", ledgerRecordRedeem:
		coins, err := ledgerCoins(rec["amount"], "")
		if err != nil || len(coins) != 1 {
			return ""
		}
		if _, id, ok := strings.Cut(coins[0].Denom, "/"); ok && isDigits(id) {
			noteShareRecordID(id)
			return id
		}
	}
	return ""
}

// recordShareCount is the share tokens a record event names: the tokens a
// tokenize minted, or the tokens a redemption burned, on validator v.
func recordShareCount(typ string, rec map[string]string, v string) (decimal.Decimal, error) {
	field := "amount"
	if typ == ledgerRecordTokenize {
		field = "tokenized_shares"
	}
	coins, err := ledgerCoins(rec[field], "")
	if err != nil {
		return decimal.Zero, err
	}
	want := v + "/" + shareRecordID(typ, rec)
	if len(coins) != 1 || coins[0].Denom != want || !coins[0].Amount.IsPositive() {
		return decimal.Zero, fmt.Errorf("%s names %q, not one positive amount of %s", field, rec[field], want)
	}
	return decimal.NewFromBigInt(coins[0].Amount.BigInt(), 0), nil
}

// shareRecordEvents gives addr, when it is a share record's account, the
// tokenize_shares and redeem_shares records of its own record among events,
// as record events, taking only those in a message that names addr (named).
// Each event's record id is turned into its account and compared with addr,
// so no id is out of reach.
func shareRecordEvents(addr string, events []ledgerEvent, named map[uint64]bool) []ledgerEvent {
	hrp, ok := moduleLength(addr)
	if !ok {
		return nil
	}
	var out []ledgerEvent
	for _, ev := range events {
		if ev.Msg == 0 || !named[ev.Msg] {
			continue
		}
		typ := ""
		switch ev.Type {
		case "tokenize_shares":
			typ = ledgerRecordTokenize
		case "redeem_shares":
			typ = ledgerRecordRedeem
		default:
			continue
		}
		for _, rec := range ev.records() {
			id := shareRecordID(ev.Type, rec)
			if id == "" {
				continue
			}
			if acct, err := shareRecordAccount(hrp, id); err != nil || acct != addr {
				continue
			}
			keys := make([]string, 0, len(rec))
			for k := range rec {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			attrs := make([]ledgerAttr, 0, len(keys))
			for _, k := range keys {
				attrs = append(attrs, ledgerAttr{Key: k, Value: rec[k]})
			}
			out = append(out, ledgerEvent{ID: ev.ID, Msg: ev.Msg, Height: ev.Height, Time: ev.Time, Phase: ev.Phase, Type: typ, Attrs: attrs})
		}
	}
	return out
}

// undoShareRecord reverses a record event on the record's account, whose
// shares on the record's validator sp holds just after it.
//
// A redemption burns n share tokens and takes n shares from the record, or,
// when n is the record's shares truncated, all of them, and the record is
// then deleted. So just after a redemption the record holds no delegation and
// held at least n and under n+1 shares before it, or holds at least one share
// and held n more before it.
//
// A tokenize creates the record, which held nothing before it, and delegates
// the shares it minted share tokens for, truncated. Shares rebuilt for that
// point that do not fit the minted tokens mean a redemption the index does
// not name the record in was missed, and the record is refused rather than
// shown with a delegation it did not have.
func undoShareRecord(ev ledgerEvent, rec map[string]string, span func(string) *shareSpan, unit map[string]bool) error {
	v := rec["validator"]
	if v == "" {
		return ledgerInconsistent{fmt.Sprintf("the share record event at height %d names no validator", ev.Height)}
	}
	n, err := recordShareCount(ev.Type, rec, v)
	if err != nil {
		return ledgerInconsistent{fmt.Sprintf("the share record event at height %d: %v", ev.Height, err)}
	}
	tiny := shareEpsilon.Mul(decimal.NewFromInt(1000))
	one := decimal.NewFromInt(1)
	sp := span(v)
	switch ev.Type {
	case ledgerRecordTokenize:
		low := n.Sub(shareRecordSlack)
		if !unit[v] {
			low = low.Sub(n.Mul(shareRecordDrift))
		}
		if sp.lo.LessThan(low) || sp.hi.GreaterThan(n.Add(one).Add(shareRecordSlack)) {
			return ledgerInconsistent{fmt.Sprintf("the share record created at height %d minted %s share tokens, but its rebuilt shares on %s then are %s to %s, so the index is missing one of its redemptions", ev.Height, n, v, sp.lo, sp.hi)}
		}
		sp.lo, sp.hi = decimal.Zero, decimal.Zero
	case ledgerRecordRedeem:
		switch {
		case sp.lo.GreaterThan(tiny.Neg()) && sp.hi.LessThan(tiny):
			sp.lo, sp.hi = n, n.Add(one)
		case sp.lo.GreaterThanOrEqual(one.Sub(tiny)):
			sp.lo, sp.hi = sp.lo.Add(n), sp.hi.Add(n)
		default:
			return ledgerInconsistent{fmt.Sprintf("the share record's rebuilt shares on %s just after a redemption at height %d are %s to %s, neither none nor at least one", v, ev.Height, sp.lo, sp.hi)}
		}
	}
	return nil
}

// windowShareRecordEvents is shareRecordEventsFor for each of wallets over a
// window a few blocks wide, read from the window's blocks as blockReadQueries
// reads it: every tokenize_shares and redeem_shares event of the window, and
// then which of their messages name the record accounts they move.
func windowShareRecordEvents(db *gorm.DB, rel string, rp map[string]any, ids []int64, wallets []string, lo, hi int64) (map[string][]ledgerEvent, error) {
	seeded := seedShareRecordIDs(db)
	records := map[string]bool{}
	for _, w := range wallets {
		// Without the newest record id, every 32-byte wallet is read, and
		// its events matched by their own ids.
		if _, ok := moduleLength(w); ok && (!seeded || isShareRecordAccount(w)) {
			records[w] = true
		}
	}
	if len(records) == 0 {
		return nil, nil
	}
	var rows []ledgerAttrRow
	// The two event types are rare, so the planner would rather scan every
	// message event for them than read the window's messages' events by
	// index; the lateral reads hold it to the index (about 0.8 s for 2,000
	// blocks on the Hub, where the plain joins ran past a minute).
	if err := db.Raw(`
WITH wtx AS MATERIALIZED `+windowTxs(rel)+`,
ev AS MATERIALIZED (
  SELECT me.id, me.message_id, w.height, w.time_stamp, t.type FROM wtx w
  JOIN messages m ON m.tx_id = w.tx_id
  CROSS JOIN LATERAL (SELECT e.id, e.message_id, e.message_event_type_id FROM message_events e WHERE e.message_id = m.id OFFSET 0) me
  JOIN message_event_types t ON t.id = me.message_event_type_id
  WHERE t.type IN @types
)
SELECT ev.id AS event_id, ev.message_id, ev.height, ev.time_stamp, 1 AS phase, ev.type, k.key, a.value
FROM ev CROSS JOIN LATERAL (SELECT x.message_event_attribute_key_id, x.value, x.index FROM message_event_attributes x WHERE x.message_event_id = ev.id OFFSET 0) a
JOIN message_event_attribute_keys k ON k.id = a.message_event_attribute_key_id
ORDER BY ev.height, ev.id, a.index`, withParams(rp, map[string]any{qpIDs: ids, "lo": lo, "hi": hi, "types": lsmEventTypes})).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("window share record events: %w", err)
	}
	events := groupLedgerRows(rows)
	// Each candidate message and the record accounts its events move.
	all := map[uint64]bool{}
	for _, ev := range events {
		all[ev.Msg] = true
	}
	cand := map[string][]ledgerEvent{}
	var msgs []uint64
	var accts []string
	seenMsg, seenAcct := map[uint64]bool{}, map[string]bool{}
	for w := range records {
		got := shareRecordEvents(w, events, all)
		if len(got) == 0 {
			continue
		}
		cand[w] = got
		if !seenAcct[w] {
			seenAcct[w] = true
			accts = append(accts, w)
		}
		for _, ev := range got {
			if !seenMsg[ev.Msg] {
				seenMsg[ev.Msg] = true
				msgs = append(msgs, ev.Msg)
			}
		}
	}
	if len(cand) == 0 {
		return nil, nil
	}
	type namedRow struct {
		MessageID uint64
		Value     string
	}
	var hits []namedRow
	if err := db.Raw(`
SELECT DISTINCT me.message_id, a.value FROM unnest(CAST(@msgs AS bigint[])) AS q(id)
CROSS JOIN LATERAL (SELECT e.id, e.message_id FROM message_events e WHERE e.message_id = q.id OFFSET 0) me
CROSS JOIN LATERAL (SELECT x.value FROM message_event_attributes x WHERE x.message_event_id = me.id OFFSET 0) a
WHERE a.value IN @accts`, map[string]any{"msgs": msgArray(msgs), "accts": accts}).Scan(&hits).Error; err != nil {
		return nil, fmt.Errorf("share record naming messages: %w", err)
	}
	named := map[string]map[uint64]bool{}
	for _, h := range hits {
		if named[h.Value] == nil {
			named[h.Value] = map[uint64]bool{}
		}
		named[h.Value][h.MessageID] = true
	}
	out := map[string][]ledgerEvent{}
	for w, got := range cand {
		for _, ev := range got {
			if named[w][ev.Msg] {
				out[w] = append(out[w], ev)
			}
		}
	}
	return out, nil
}

var recordSeed struct {
	once sync.Once
	ok   bool
}

// seedShareRecordIDs notes, once a process, the id of the newest share record
// the index holds, so that isShareRecordAccount's scan reaches every record a
// window can name. It says whether the read succeeded (about 1.6 s on the
// Hub).
func seedShareRecordIDs(db *gorm.DB) bool {
	recordSeed.once.Do(func() {
		var v string
		err := db.Raw(`SELECT x.value FROM message_event_types t
JOIN message_events e ON e.message_event_type_id = t.id
JOIN message_event_attributes x ON x.message_event_id = e.id
JOIN message_event_attribute_keys k ON k.id = x.message_event_attribute_key_id
WHERE t.type = 'tokenize_shares' AND k.key = 'share_record_id'
ORDER BY e.id DESC LIMIT 1`).Scan(&v).Error
		switch {
		case err != nil:
		case v == "":
			recordSeed.ok = true
		case isDigits(v):
			noteShareRecordID(v)
			recordSeed.ok = true
		}
	})
	return recordSeed.ok
}

// msgArray is ids as a Postgres array literal.
func msgArray(ids []uint64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatUint(id, 10)
	}
	return "{" + strings.Join(parts, ",") + "}"
}
