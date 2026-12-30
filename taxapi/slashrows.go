package taxapi

import (
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// Slash losses in reports (OPS-897). A validator slash burns part of the
// tokens bonded to it, and of the unbonding and redelegation entries the
// slash reaches. ScanSlashes settles each delegator's loss in base units
// from the chain state before the slash block; the report reads the stored
// losses as slash_loss rows, which take the slashed ATOM out of the wallet's
// lots by the report's lot method. slashreport.go says where the basis goes.

const (
	apiSlashLoss = string(tax.CategorySlashLoss)

	slashComponentBonded       = "bonded"
	slashComponentUnbonding    = "unbonding"
	slashComponentRedelegation = "redelegation"

	// slashSubIndexBase keeps slash rows' sub indexes clear of block event
	// ids, which other block rows use.
	slashSubIndexBase = 1 << 50

	// slashBondDenom is the Hub's bond denom, the denom every slash burns.
	// It is fixed rather than the server's native asset because report
	// readers are built without one (read_snapshot.go).
	slashBondDenom = apiUatom
)

// slashTablesSeen holds each database whose slash tables are known to
// exist; a database that never ran SlashLossesMigrate has no slash rows.
var slashTablesSeen sync.Map

func (s *Server) slashTablesExist() bool {
	key := any(s.db)
	if conn, err := s.db.DB(); err == nil {
		key = conn
	}
	if _, ok := slashTablesSeen.Load(key); ok {
		return true
	}
	if s.db.Migrator().HasTable(&SlashScan{}) && s.db.Migrator().HasTable(&SlashLoss{}) {
		slashTablesSeen.Store(key, true)
		return true
	}
	return false
}

// slashEventRows is addr's slash_loss rows for the slashes in [start, end):
// one row per part of each stored loss (bonded, unbonding, redelegation),
// and one incomplete row with no amount for a loss the scan could not
// settle. A slash scanned incomplete names no delegators, so a wallet that
// may have been staked to the validator then gets an incomplete row too. A
// period with no slash scan gives no rows and reads nothing more.
func (s *Server) slashEventRows(chain, addr string, start, end time.Time) ([]tax.TaxableEvent, error) {
	if !s.slashTablesExist() {
		return nil, nil
	}
	chain = chainParam(chain)
	q := s.db.Where("chain = ?", chain)
	if !start.IsZero() {
		q = q.Where("block_time >= ?", start)
	}
	if !end.IsZero() {
		q = q.Where("block_time < ?", end)
	}
	var scans []SlashScan
	if err := q.Order("height, validator").Find(&scans).Error; err != nil {
		return nil, err
	}
	if len(scans) == 0 {
		return nil, nil
	}
	var losses []SlashLoss
	lq := s.db.Where("chain = ? AND address = ?", chain, addr)
	if !start.IsZero() {
		lq = lq.Where("block_time >= ?", start)
	}
	if !end.IsZero() {
		lq = lq.Where("block_time < ?", end)
	}
	if err := lq.Find(&losses).Error; err != nil {
		return nil, err
	}
	type key struct {
		height    int64
		validator string
	}
	byScan := map[key]SlashLoss{}
	for _, l := range losses {
		byScan[key{l.Height, l.Validator}] = l
	}
	// Old exact results predate destination-unbonding validation. They
	// remain visible as incomplete until rescanned, never as stale losses.
	for i := range scans {
		if scans[i].Revision != slashScanRevision {
			scans[i].Status = slashIncomplete
			scans[i].Detail = "slash scan predates destination unbonding validation; rescan required"
			k := key{scans[i].Height, scans[i].Validator}
			if l, ok := byScan[k]; ok {
				l.Status, l.Reason = slashIncomplete, scans[i].Detail
				l.Bonded, l.Unbonding, l.Redelegation = "0", "0", "0"
				byScan[k] = l
			}
		}
	}
	var open []SlashScan
	for _, sc := range scans {
		if _, ok := byScan[key{sc.Height, sc.Validator}]; !ok && sc.Status != slashExact {
			open = append(open, sc)
		}
	}
	exposed, err := s.slashExposure(chain, addr, open)
	if err != nil {
		return nil, err
	}
	var out []tax.TaxableEvent
	for i, sc := range scans {
		l, ok := byScan[key{sc.Height, sc.Validator}]
		if !ok {
			if !exposed[key{sc.Height, sc.Validator}] {
				continue
			}
			l = SlashLoss{Status: slashIncomplete, Reason: sc.Detail}
		}
		out = append(out, s.slashLossRows(addr, sc, l, i)...)
	}
	return out, nil
}

// slashLossRows is the rows of one wallet's loss from one slash.
func (s *Server) slashLossRows(addr string, sc SlashScan, l SlashLoss, nth int) []tax.TaxableEvent {
	row := func(part int, component, amount, status, reason string) tax.TaxableEvent {
		detail := map[string]string{
			"source":       "block_event",
			"phase":        tax.BlockPhaseBegin,
			"event_type":   "slash",
			"component":    component,
			"slash_height": strconv.FormatInt(sc.Height, 10),
			"slash_reason": sc.Reason,
			"status":       status,
		}
		if reason != "" {
			detail["slash_note"] = reason
		}
		return tax.TaxableEvent{
			SubIndex:         slashSubIndexBase + nth*4 + part,
			Category:         apiSlashLoss,
			Amount:           amount,
			Denom:            slashBondDenom,
			FromAddr:         addr,
			ValidatorAddress: strings.TrimPrefix(sc.Validator, "valcons:"),
			Detail:           slashDetailJSON(detail),
			BlockHeight:      sc.Height,
			Timestamp:        sc.BlockTime,
		}
	}
	if l.Status != slashExact {
		reason := l.Reason
		if reason == "" {
			reason = "the slash could not be settled"
		}
		return []tax.TaxableEvent{row(0, "", "0", slashIncomplete, reason)}
	}
	var out []tax.TaxableEvent
	for i, p := range []struct{ component, amount string }{
		{slashComponentBonded, l.Bonded}, {slashComponentUnbonding, l.Unbonding}, {slashComponentRedelegation, l.Redelegation},
	} {
		if n, ok := new(big.Int).SetString(p.amount, 10); ok && n.Sign() > 0 {
			out = append(out, row(i+1, p.component, p.amount, slashExact, ""))
		}
	}
	return out
}

// slashDetailJSON writes detail with sorted keys, as the parser's rows do.
func slashDetailJSON(kv map[string]string) string {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Quote(k))
		b.WriteByte(':')
		b.WriteString(strconv.Quote(kv[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// slashExposure says, for each slash scanned incomplete, whether addr may
// have had stake the slash reached. The wallet's stored holdings at the end
// of the day before the slash decide it when they were built exactly: stake
// with the validator, or a delegation or redelegation to or from it in the
// unbonding period before the slash, is exposure. Without such a stored day,
// any delegation or redelegation to or from the validator before the slash
// is. A wallet with neither has no row.
func (s *Server) slashExposure(chain, addr string, scans []SlashScan) (map[struct {
	height    int64
	validator string
}]bool, error) {
	type key = struct {
		height    int64
		validator string
	}
	out := map[key]bool{}
	if len(scans) == 0 {
		return out, nil
	}
	var latest time.Time
	for _, sc := range scans {
		if sc.BlockTime.After(latest) {
			latest = sc.BlockTime
		}
	}
	type stakeEvent struct {
		ValidatorAddress string
		Category         string
		Detail           string
		Timestamp        time.Time
	}
	var events []stakeEvent
	if err := s.scopedTaxEvents(chain).
		Select("taxable_events.validator_address, taxable_events.category, taxable_events.detail, taxable_events.timestamp").
		Where("taxable_events.from_addr = ? AND taxable_events.category IN ? AND taxable_events.timestamp < ?", addr, []string{apiDelegate, apiRedelegate, "create_validator", "cancel_unbonding"}, latest).
		Order("taxable_events.timestamp").
		Scan(&events).Error; err != nil {
		return nil, err
	}
	touched := func(v string, from, to time.Time) bool {
		for _, e := range events {
			if e.Timestamp.Before(from) || !e.Timestamp.Before(to) {
				continue
			}
			if e.ValidatorAddress == v || (e.Category == apiRedelegate && detailValue(e.Detail, "source_validator") == v) {
				return true
			}
		}
		return false
	}
	build, err := s.balanceBuild(chain)
	if err != nil {
		return nil, err
	}
	for _, sc := range scans {
		k := key{sc.Height, sc.Validator}
		if strings.HasPrefix(sc.Validator, "valcons:") {
			// The validator is not known, so neither is the wallet's stake.
			out[k] = len(events) > 0
			continue
		}
		dayBefore := sc.BlockTime.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
		day, ok, err := s.storedBalanceDay(build, addr, dayBefore)
		if err != nil {
			return nil, err
		}
		var h ledgerHoldings
		if ok && day.Status == "" {
			if h, err = decodeHoldings(day.Height, day.Holdings); err != nil {
				ok = false
			}
		}
		if !ok || day.Status != "" {
			out[k] = touched(sc.Validator, time.Time{}, sc.BlockTime)
			continue
		}
		out[k] = h.Delegations[sc.Validator] != nil || h.Unbonding[sc.Validator] != nil ||
			h.DelegationError[sc.Validator] != nil || h.UnbondingError[sc.Validator] != nil ||
			touched(sc.Validator, sc.BlockTime.Add(-22*24*time.Hour), sc.BlockTime)
	}
	return out, nil
}
