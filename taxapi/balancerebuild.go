package taxapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/taxapi/internal/servicehttp"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BalanceRebuild is what RebuildBalanceDaysFor replaced, or would replace.
type BalanceRebuild struct {
	From, To  time.Time
	Addresses int
	Before    int
	After     int
	Written   bool
	// RollupDays and RollupMissing are, for a bounded fence, the supply
	// rollup days it corrected and the fenced days that had none.
	RollupDays, RollupMissing int
}

// RebuildExpect pins the rows a rebuild may store to a walk checked before
// it. Before is the sha256 of the before lines as written; After is the
// sha256 of the after lines with each "anchor_height" field removed, since
// that is the tip the walk anchored at. An empty digest is not checked.
// Through, a YYYY-MM-DD day, limits both digests to lines of days up to it:
// days appended since the checked walk add lines after it and change none
// before, so they do not void the check.
type RebuildExpect struct {
	Before, After string
	Through       string
}

var (
	anchorField = regexp.MustCompile(`"anchor_height":[0-9]+,`)
	dayField    = regexp.MustCompile(`"day":"([0-9]{4}-[0-9]{2}-[0-9]{2})"`)
)

// balanceDayLine is a stored day as RebuildBalanceDaysFor writes it out.
type balanceDayLine struct {
	Chain        string          `json:"chain"`
	Address      string          `json:"address"`
	Day          string          `json:"day"`
	Height       int64           `json:"height"`
	AnchorHeight int64           `json:"anchor_height"`
	Status       string          `json:"status"`
	Reason       string          `json:"reason"`
	Holdings     json.RawMessage `json:"holdings"`
}

// RebuildBalanceDaysFor rebuilds the stored days of the addresses with the
// given address ids, and of the listed addresses, over the whole built span, after a correction to their
// history, through the same walk-back BuildBalanceDays runs. Every wallet is
// walked back first, writing nothing, fee outcomes included. With write set
// the rows are then replaced in one transaction that holds the build row's
// lock, so no build or append runs over it and readers see every corrected
// wallet or none. before receives each stored row of the span that the
// rebuild replaces and after each row it stores, as JSON lines, and rollback
// a SQL script that puts the before rows back; all three are written ahead of
// the commit. A wallet too heavy to rebuild stops it before anything is
// written. When expect names digests, rows that differ from them are not
// stored: the files are still written and the transaction rolls back.
func (s *Server) RebuildBalanceDaysFor(chain, prefix string, node *ledgerNode, addressIDs []int64, listed []string, workers int, write bool, before, after, rollback io.Writer, expect RebuildExpect, logf func(string, ...any)) (BalanceRebuild, error) {
	return s.RebuildBalanceDaysFrom(chain, prefix, node, addressIDs, listed, time.Time{}, workers, write, before, after, rollback, expect, logf)
}

// RebuildBalanceDaysFrom walks every day of a corrected suffix, compressing
// equal rows against the preserved prefix as usual. A pending correction is
// removed only with the complete replacement, never by a partial walk.
func (s *Server) RebuildBalanceDaysFrom(chain, prefix string, node *ledgerNode, addressIDs []int64, listed []string, fromDay time.Time, workers int, write bool, before, after, rollback io.Writer, expect RebuildExpect, logf func(string, ...any)) (BalanceRebuild, error) {
	if node == nil {
		return BalanceRebuild{}, errors.New("a balance rebuild reads the node, and none is configured")
	}
	addrs, err := s.rebuildAddresses(chain, prefix, addressIDs, listed)
	if err != nil {
		return BalanceRebuild{}, err
	}
	return s.rebuildBalanceDays(chain, prefix, node, addrs, fromDay, workers, write, before, after, rollback, expect, logf)
}

// SeedBalanceDaysFor stores the days of the listed accounts that have no
// stored day at all, over the whole built span, through the same walk-back
// and files as a rebuild. They are wallets the build never listed: every
// event naming them was indexed after it ran (an older height backfilled
// later), or none names them. A listed account that already has a stored
// day refuses the seed, as do filtered module and consensus accounts, whose
// days are not served.
func (s *Server) SeedBalanceDaysFor(chain, prefix string, node *ledgerNode, listed []string, workers int, write bool, before, after, rollback io.Writer, expect RebuildExpect, logf func(string, ...any)) (BalanceRebuild, error) {
	if node == nil {
		return BalanceRebuild{}, errors.New("a balance seed reads the node, and none is configured")
	}
	if len(listed) == 0 {
		return BalanceRebuild{}, errors.New("no addresses")
	}
	addrs, err := s.resolveBalanceAddresses(chain, prefix, nil, listed, false)
	if err != nil {
		return BalanceRebuild{}, err
	}
	unseeded, err := s.UnseededAddresses(chain, addrs)
	if err != nil {
		return BalanceRebuild{}, err
	}
	if len(unseeded) != len(addrs) {
		return BalanceRebuild{}, fmt.Errorf("%d of %d listed addresses are unseeded accounts; a seed stores only wallets with no stored day that are not module or consensus accounts", len(unseeded), len(addrs))
	}
	return s.rebuildBalanceDays(chain, prefix, node, addrs, time.Time{}, workers, write, before, after, rollback, expect, logf)
}

func (s *Server) rebuildBalanceDays(chain, prefix string, node *ledgerNode, addrs []string, fromDay time.Time, workers int, write bool, before, after, rollback io.Writer, expect RebuildExpect, logf func(string, ...any)) (BalanceRebuild, error) {
	var out BalanceRebuild
	build, err := s.balanceBuild(chain)
	if err != nil {
		return out, err
	}
	if build == nil {
		return out, errors.New("no balance build has finished yet")
	}
	// A running append writes only days after the finished span, so a dry
	// run may read beside it; the write refuses any build or append.
	if err := rebuildableBuild(*build); err != nil && (write || build.AppendingTo == nil) {
		return out, err
	}
	if write {
		if err := refuseSupplyBackfill(s.db, chain); err != nil {
			return out, err
		}
	}
	from, err := balanceRebuildStart(*build, fromDay)
	if err != nil {
		return out, err
	}
	if err := checkPendingBefore(s.db, chain, addrs, from); err != nil {
		return out, err
	}
	to := *build.ToDay
	out.From, out.To, out.Addresses = from, to, len(addrs)
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return out, err
	}
	var days []time.Time
	var ends []heightTime
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		ht, err := s.dayEndBlock(ids, d)
		if err != nil {
			return out, fmt.Errorf("end of %s: %w", d.Format(apiDateLayout), err)
		}
		days, ends = append(days, d), append(ends, ht)
	}

	reader := s.balanceReader()
	reader.rebuildStrict = &rebuildStrict{}
	// Every day of the span has ended below the tip any walk anchors at.
	if len(ends) > 0 {
		reader.rebuildStrict.tipFloor.Store(ends[len(ends)-1].Height)
	}
	rows := make([][]BalanceDay, len(addrs))
	var mu sync.Mutex
	var firstErr error
	work := make(chan int)
	// stop closes on the first address that fails for good: the batch can no
	// longer be written, so the rest is not walked.
	stop := make(chan struct{})
	quit := make(chan struct{})
	defer close(quit)
	frozen := rebuildFreezes(quit)
	var wg sync.WaitGroup
	done := 0
	for w := 0; w < max(workers, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				select {
				case <-stop:
					continue
				default:
				}
				a := addrs[i]
				walk := func() ([]BalanceDay, error) {
					// A walk that went on past a read the node failed to
					// serve may have left a day unknown that a clean walk
					// answers, so it counts as failed in transport.
					wn := *node
					wn.transient = new(atomic.Int64)
					r, deferred, err := reader.walletDayChange(chain, ids, &wn, a, days, ends)
					if err == nil && deferred > 0 {
						return nil, errors.New("heavy wallet could not be rebuilt completely; pending correction retained")
					}
					if err == nil && wn.transient.Load() > 0 {
						return nil, walkInterrupted{wn.transient.Load()}
					}
					return r, err
				}
				r, err := rebuildWalk(walk, frozen, stop, func(format string, a ...any) {
					mu.Lock()
					defer mu.Unlock()
					logf("balance rebuild: address %d of %d "+format, append([]any{i + 1, len(addrs)}, a...)...)
				})
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = fmt.Errorf("wallet %d: %w", i+1, err)
					close(stop)
				}
				rows[i] = r
				done++
				if done%50 == 0 {
					logf("balance rebuild: %d of %d addresses walked back", done, len(addrs))
				}
				mu.Unlock()
			}
		}()
	}
	for i := range addrs {
		work <- i
	}
	close(work)
	wg.Wait()
	if firstErr != nil {
		return out, firstErr
	}

	replace := func(tx *gorm.DB) error {
		var old []BalanceDay
		if err := tx.Where("chain = ? AND address IN ? AND day BETWEEN ? AND ?", chain, addrs, from.Format(apiDateLayout), to.Format(apiDateLayout)).Order("address, day").Find(&old).Error; err != nil {
			return err
		}
		out.Before = len(old)
		var beforeBuf, afterBuf bytes.Buffer
		if err := writeDayLines(&beforeBuf, old); err != nil {
			return fmt.Errorf("before rows: %w", err)
		}
		if _, err := before.Write(beforeBuf.Bytes()); err != nil {
			return fmt.Errorf("before rows: %w", err)
		}
		var all []BalanceDay
		for _, r := range rows {
			all = append(all, r...)
		}
		out.After = len(all)
		if err := writeDayLines(&afterBuf, all); err != nil {
			return fmt.Errorf("after rows: %w", err)
		}
		if _, err := after.Write(afterBuf.Bytes()); err != nil {
			return fmt.Errorf("after rows: %w", err)
		}
		if err := writeRollback(rollback, chain, addrs, from, to, old); err != nil {
			return fmt.Errorf("rollback: %w", err)
		}
		for _, w := range []io.Writer{before, after, rollback} {
			if f, ok := w.(interface{ Sync() error }); ok {
				if err := f.Sync(); err != nil {
					return err
				}
			}
		}
		if err := expect.check(beforeBuf.Bytes(), afterBuf.Bytes()); err != nil {
			return err
		}
		if !write {
			return nil
		}
		for i, a := range addrs {
			if err := replaceWalletDays(tx, chain, a, days, rows[i]); err != nil {
				return fmt.Errorf("wallet %d: %w", i+1, err)
			}
		}
		if err := fenceSupplyRollup(tx, chain, days[0]); err != nil {
			return err
		}
		return tx.Where("chain = ? AND address IN ?", chain, addrs).Delete(&BalanceAppended{}).Error
	}
	if !write {
		return out, replace(s.db)
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var b BalanceBuild
		if err := buildFields(tx).Clauses(clause.Locking{Strength: "UPDATE"}).Where("chain = ?", chain).Take(&b).Error; err != nil {
			return err
		}
		if err := rebuildableBuild(b); err != nil {
			return err
		}
		if err := refuseSupplyBackfill(tx, chain); err != nil {
			return err
		}
		if !b.FromDay.Equal(*build.FromDay) || !b.ToDay.Equal(to) || !b.UpdatedAt.Equal(build.UpdatedAt) {
			return errors.New("the balance build or correction fence changed during the walk-back")
		}
		if err := checkPendingBefore(tx, chain, addrs, from); err != nil {
			return err
		}
		if err := replace(tx); err != nil {
			return err
		}
		return tx.Model(&BalanceBuild{}).Where("chain = ?", chain).Update("updated_at", time.Now().UTC()).Error
	})
	if err != nil {
		return out, err
	}
	out.Written = true
	logf("balance rebuild: %d addresses, %s to %s, %d rows replaced by %d", len(addrs), from.Format(apiDateLayout), to.Format(apiDateLayout), out.Before, out.After)
	return out, nil
}

// check refuses before and after lines that differ from the pinned digests.
func (e RebuildExpect) check(before, after []byte) error {
	sum := func(b []byte) string {
		h := sha256.Sum256(throughDay(b, e.Through))
		return hex.EncodeToString(h[:])
	}
	if e.Before != "" {
		if got := sum(before); got != e.Before {
			return fmt.Errorf("the stored rows differ from the checked walk's (before digest %s)", got)
		}
	}
	if e.After != "" {
		if got := sum(withoutAnchors(after)); got != e.After {
			return fmt.Errorf("the rebuilt rows differ from the checked walk's (after digest %s)", got)
		}
	}
	return nil
}

// throughDay keeps the lines of days up to through, or all when it is empty.
// The top-level day comes first in a line; one without a day is kept, so it
// fails the digest rather than passing unseen.
func throughDay(lines []byte, through string) []byte {
	if through == "" {
		return lines
	}
	var out bytes.Buffer
	for _, line := range bytes.SplitAfter(lines, []byte("\n")) {
		if m := dayField.FindSubmatch(line); m != nil && string(m[1]) > through {
			continue
		}
		out.Write(line)
	}
	return out.Bytes()
}

// withoutAnchors removes the first "anchor_height" field of each line, as
// sed -E 's/"anchor_height":[0-9]+,//' does; the top-level field comes first.
func withoutAnchors(lines []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.SplitAfter(lines, []byte("\n")) {
		if loc := anchorField.FindIndex(line); loc != nil {
			out.Write(line[:loc[0]])
			out.Write(line[loc[1]:])
			continue
		}
		out.Write(line)
	}
	return out.Bytes()
}

// rebuildableBuild refuses a build that has no finished span or has a build
// or an append in progress.
func rebuildableBuild(b BalanceBuild) error {
	switch {
	case b.FromDay == nil || b.ToDay == nil:
		return errors.New("no balance build has finished yet")
	case b.BuildingFrom != nil:
		return fmt.Errorf("a build of %s to %s is unfinished", b.BuildingFrom.Format(apiDateLayout), b.BuildingTo.Format(apiDateLayout))
	case b.AppendingTo != nil:
		return fmt.Errorf("an append through %s is unfinished", b.AppendingTo.Format(apiDateLayout))
	}
	return nil
}

// rebuildAddresses resolves address ids to account addresses and adds the
// listed addresses, refusing ids that are missing, any address that is
// repeated or not an account of the prefix, and a listed address with no
// stored day on chain. An address named only by the chain's events (a
// contract that never signed) has no id, so it is listed by address; its
// stored days show it is a wallet of the build.
func (s *Server) rebuildAddresses(chain, prefix string, ids []int64, listed []string) ([]string, error) {
	return s.resolveBalanceAddresses(chain, prefix, ids, listed, true)
}

func (s *Server) resolveBalanceAddresses(chain, prefix string, ids []int64, listed []string, requireStored bool) ([]string, error) {
	if len(ids) == 0 && len(listed) == 0 {
		return nil, errors.New("no address ids or addresses")
	}
	seenID := map[int64]bool{}
	for _, id := range ids {
		if seenID[id] {
			return nil, fmt.Errorf("address id %d is listed twice", id)
		}
		seenID[id] = true
	}
	seen := map[string]bool{}
	addrs := make([]string, 0, len(ids)+len(listed))
	if len(ids) > 0 {
		var found []struct {
			ID      int64
			Address string
		}
		if err := s.db.Table("addresses").Select("id, address").Where("id IN ?", ids).Find(&found).Error; err != nil {
			return nil, err
		}
		if len(found) != len(ids) {
			return nil, fmt.Errorf("%d of %d address ids exist", len(found), len(ids))
		}
		for _, f := range found {
			if hrp, _, err := bech32.DecodeAndConvert(f.Address); err != nil || hrp != prefix {
				return nil, fmt.Errorf("address id %d is not an account", f.ID)
			}
			seen[f.Address] = true
			addrs = append(addrs, f.Address)
		}
	}
	for i, a := range listed {
		if hrp, _, err := bech32.DecodeAndConvert(a); err != nil || hrp != prefix {
			return nil, fmt.Errorf("listed address %d is not an account", i+1)
		}
		if seen[a] {
			return nil, fmt.Errorf("listed address %d is listed twice", i+1)
		}
		seen[a] = true
		addrs = append(addrs, a)
	}
	if requireStored && len(listed) > 0 {
		// One row of each is enough: a long list of accounts with years of
		// days would otherwise read all of them.
		var stored int
		if err := s.db.Raw(`SELECT count(*) FROM unnest(CAST(? AS text[])) k(address)
CROSS JOIN LATERAL (SELECT 1 FROM tax_balance_days d WHERE d.chain = ? AND d.address = k.address LIMIT 1) x`, "{"+strings.Join(listed, ",")+"}", chain).Scan(&stored).Error; err != nil {
			return nil, err
		}
		if stored != len(listed) {
			return nil, fmt.Errorf("%d of %d listed addresses have stored days", stored, len(listed))
		}
	}
	sort.Strings(addrs)
	return addrs, nil
}

func writeDayLines(w io.Writer, rows []BalanceDay) error {
	enc := json.NewEncoder(w)
	for _, r := range rows {
		if err := enc.Encode(balanceDayLine{Chain: r.Chain, Address: r.Address, Day: r.Day.Format(apiDateLayout), Height: r.Height, AnchorHeight: r.AnchorHeight, Status: r.Status, Reason: r.Reason, Holdings: json.RawMessage(r.Holdings)}); err != nil {
			return err
		}
	}
	return nil
}

// writeRollback writes a script that replaces the span's rows of addrs with
// rows, the ones stored before the rebuild.
func writeRollback(w io.Writer, chain string, addrs []string, from, to time.Time, rows []BalanceDay) error {
	q := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
	list := make([]string, len(addrs))
	for i, a := range addrs {
		list[i] = q(a)
	}
	var b strings.Builder
	b.WriteString("BEGIN;\n")
	fmt.Fprintf(&b, "DELETE FROM tax_balance_days WHERE chain = %s AND day BETWEEN %s AND %s AND address IN (%s);\n", q(chain), q(from.Format(apiDateLayout)), q(to.Format(apiDateLayout)), strings.Join(list, ","))
	for _, r := range rows {
		fmt.Fprintf(&b, "INSERT INTO tax_balance_days (chain, address, day, height, anchor_height, status, reason, holdings) VALUES (%s, %s, %s, %d, %d, %s, %s, %s);\n", q(r.Chain), q(r.Address), q(r.Day.Format(apiDateLayout)), r.Height, r.AnchorHeight, q(r.Status), q(r.Reason), q(r.Holdings))
	}
	b.WriteString("COMMIT;\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// rebuildRetryDelays are the pauses before each repeated walk of an address
// whose walk failed on a transient read error, about 15 minutes in all, long
// enough to outlast a fullnode restart.
var rebuildRetryDelays = []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second, 180 * time.Second, 300 * time.Second, 300 * time.Second}

// rebuildFrozenRetries bounds the walks of one address repeated because the
// process was stopped under them.
const rebuildFrozenRetries = 200

// rebuildWalk walks one address, repeating a read-only walk whole when the
// node or the network failed under it instead of losing the batch to one
// timed-out read. A walk that failed while this process was stopped (a
// SIGSTOP pause holds a read in flight past its wall-clock timeout) is
// repeated without using up a try: the failure says nothing about the node.
func rebuildWalk(walk func() ([]BalanceDay, error), frozen *atomic.Int64, stop <-chan struct{}, logf func(format string, a ...any)) ([]BalanceDay, error) {
	try, excused := 0, 0
	for {
		before := frozen.Load()
		r, err := walk()
		if err == nil || !rebuildTransient(err) {
			return r, err
		}
		// On a resume the timed-out read and the freeze tick fire together,
		// so the tick gets a moment to land before the failure is judged.
		if rebuildFreezeSettle > 0 {
			t := time.NewTimer(rebuildFreezeSettle)
			select {
			case <-t.C:
			case <-stop:
				t.Stop()
				return r, err
			}
		}
		if frozen.Load() != before && excused < rebuildFrozenRetries {
			excused++
			logf("failed a read while this process was paused, walking it again (%d of %d)", excused, rebuildFrozenRetries)
			select {
			case <-stop:
				return r, err
			default:
			}
			continue
		}
		if try >= len(rebuildRetryDelays) {
			return r, err
		}
		logf("hit a transient read error, walking it again in %s (try %d of %d)", rebuildRetryDelays[try], try+2, len(rebuildRetryDelays)+1)
		if !rebuildSleep(rebuildRetryDelays[try], stop) {
			return r, err
		}
		try++
	}
}

// rebuildFreezeGap is how far apart two one-second ticks must land for the
// process to count as having been stopped between them.
const rebuildFreezeGap = 5 * time.Second

// rebuildFreezeSettle is how long a transient failure waits for the freeze
// counter before it is judged, longer than the counter's one-second tick.
var rebuildFreezeSettle = 2 * time.Second

// rebuildFreezes counts the times this process was stopped for longer than
// rebuildFreezeGap, until quit closes.
var rebuildFreezes = func(quit <-chan struct{}) *atomic.Int64 {
	n := new(atomic.Int64)
	// Started before the first walk, so a stop under it is seen.
	t := time.NewTicker(time.Second)
	last := time.Now()
	go func() {
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				now := time.Now()
				if now.Sub(last) > rebuildFreezeGap {
					n.Add(1)
				}
				last = now
			}
		}
	}()
	return n
}

// rebuildSleep waits d, reporting false when stop closed first.
var rebuildSleep = func(d time.Duration, stop <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-stop:
		return false
	}
}

// rebuildStrict is a balance rebuild's hold on its node reads.
type rebuildStrict struct {
	tipFloor atomic.Int64
}

// holdTip refuses a tip below one the rebuild already walked from, as when
// the node restarted from an older state, so no wallet is walked to a lower
// anchor than the rest; the refusal is transient, since the node catches up.
func (g *rebuildStrict) holdTip(tip int64) error {
	for {
		f := g.tipFloor.Load()
		if tip < f {
			return nodeBehind{tip: tip, floor: f}
		}
		if tip == f || g.tipFloor.CompareAndSwap(f, tip) {
			return nil
		}
	}
}

// walkInterrupted is a walk that finished past reads the node failed to
// serve.
type walkInterrupted struct{ reads int64 }

func (e walkInterrupted) Error() string {
	return fmt.Sprintf("%d node reads failed in transport during the walk", e.reads)
}

type nodeBehind struct{ tip, floor int64 }

func (e nodeBehind) Error() string {
	return fmt.Sprintf("the node answers to height %d, below height %d this rebuild already walked from", e.tip, e.floor)
}

// rebuildTransient reports a read that failed in transport (a timeout, a
// refused or dropped connection, an overloaded or restarting node, a node
// behind the rebuild's tip) rather than on what the data says, so walking the
// address again can succeed. A misconfigured endpoint is not transient.
func rebuildTransient(err error) bool {
	var behind nodeBehind
	var below belowEnd
	var interrupted walkInterrupted
	if errors.As(err, &behind) || errors.As(err, &below) || errors.As(err, &interrupted) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	// An archive call the local pacing turned away is retried too: the
	// failed call before it may have spent the token.
	if errors.Is(err, errArchiveUnreachable) || errors.Is(err, errArchiveUnconfirmed) || errors.Is(err, errArchiveLimited) || h2Reset(err) {
		return true
	}
	var dns *net.DNSError
	if errors.As(err, &dns) && (dns.IsTemporary || dns.IsTimeout) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	var se *servicehttp.StatusError
	if errors.As(err, &se) {
		switch se.Code {
		case 429, 502, 503, 504:
			return true
		}
	}
	return false
}

// h2Reset reports an HTTP/2 stream the peer reset or a connection it shut
// down mid-read. net/http keeps those error types unexported, so their text
// is matched.
func h2Reset(err error) bool {
	m := err.Error()
	if strings.Contains(m, "stream error: ") {
		for _, code := range []string{"INTERNAL_ERROR", "REFUSED_STREAM", "CANCEL", "ENHANCE_YOUR_CALM"} {
			if strings.Contains(m, "; "+code) {
				return true
			}
		}
	}
	return strings.Contains(m, "http2: server sent GOAWAY") || strings.Contains(m, "http2: client connection lost")
}
