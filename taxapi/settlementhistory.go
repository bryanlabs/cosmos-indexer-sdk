package taxapi

import (
	"strconv"
	"time"

	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

// Look for empty queue visits even when the requested window contains no
// receipts. For affected wallets use a prefix through the segment top, not
// through the requested day. The latest prefix subsumes every older one.
func (s *Server) withSettlement(ids []int64, addr, op string, hi int64, events []ledgerEvent) ([]ledgerEvent, error) {
	var markers []string
	if err := s.db.Raw(delayedMarkersSQL, map[string]any{"addr": addr, "height": hi + 1, "ids": ids}).Scan(&markers).Error; err != nil {
		return nil, err
	}
	if len(markers) == 0 {
		return events, nil
	}
	rel, rp := s.effectiveRel()
	// Force address-driven reads, even in a block-driven segment. Preserve
	// effective inclusion dates and discard rolled-back message events.
	msg, block, unnamed := (&Server{}).ledgerQueries(rel)
	p := withParams(rp, map[string]any{qpAddr: addr, "op": op, qpIDs: ids, "lo": int64(0), "hi": hi})
	var mr, br []ledgerAttrRow
	if err := s.db.Raw(msg, withParams(p, map[string]any{"types": []string{"unbond", "cancel_unbonding_delegation"}})).Scan(&mr).Error; err != nil {
		return nil, err
	}
	// Pre-v15 unbonds name the staking sender elsewhere in the message.
	var msgs []uint64
	if err := s.db.Raw(unnamed, p).Scan(&msgs).Error; err != nil {
		return nil, err
	}
	older, ambiguous, err := s.attributeStakeRows(msgs, rel, rp, addr)
	if err != nil {
		return nil, err
	}
	named := groupLedgerRows(mr)
	for _, e := range older {
		if e.Type == "unbond" && e.Height <= hi {
			named = append(named, e)
		}
	}
	history, err := committedEvents(s.db, named)
	if err != nil {
		return nil, err
	}
	for _, e := range ambiguous {
		if e.Type == "unbond" && e.Height <= hi {
			history = append(history, ledgerEvent{Type: "ambiguous_creation"})
			break
		}
	}
	if err := s.creationEvidence(history); err != nil {
		return nil, err
	}
	if err := s.db.Raw("SELECT * FROM ("+block+") wallet WHERE phase = 2", withParams(p, map[string]any{"types": []string{"coin_received", "complete_unbonding"}})).Scan(&br).Error; err != nil {
		return nil, err
	}
	blocks, err := delayedUnbonds(s.db, ids, groupLedgerRows(br))
	if err != nil {
		return nil, err
	}
	var previous []int64
	for _, e := range blocks {
		if e.Type == "complete_unbonding" {
			previous = append(previous, e.Height-1)
		}
		if e.Type != "coin_received" {
			history = append(history, e)
		}
	}
	// Verify that this was actually the maturity block. A missing visit
	// cannot move the entry forward to some later empty queue visit.
	if err := inChunks(previous, func(chunk []int64) error {
		var rows []struct {
			Height    int64
			TimeStamp time.Time
		}
		if err := s.db.Raw(`SELECT height,time_stamp FROM blocks WHERE chain_id IN ? AND height IN ?`, ids, chunk).Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			history = append(history, ledgerEvent{Type: "before_maturity", Height: row.Height, Time: row.TimeStamp})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return append(events, ledgerEvent{Height: hi, Type: "settlement_history", settlement: history}), nil
}

// Read whole messages only for referenced creation heights. The ordinary
// stake walk still needs the requested amount for share reversal.
func (s *Server) creationEvidence(history []ledgerEvent) error {
	referenced := map[int64]bool{}
	for _, e := range history {
		if e.Type == "cancel_unbonding_delegation" {
			for _, r := range e.records() {
				h, _ := strconv.ParseInt(r["creation_height"], 10, 64)
				referenced[h] = true
			}
		}
	}
	var msgs []uint64
	targets := map[uint64][]int{}
	for i, e := range history {
		if e.Type == "unbond" && referenced[e.Height] {
			if targets[e.Msg] == nil {
				msgs = append(msgs, e.Msg)
			}
			targets[e.Msg] = append(targets[e.Msg], i)
		}
	}
	return inChunks(msgs, func(chunk []uint64) error {
		var rows []ledgerAttrRow
		if err := s.db.Raw(messageEventsQuery, map[string]any{"msgs": chunk}).Scan(&rows).Error; err != nil {
			return err
		}
		events, err := committedEvents(s.db, groupLedgerRows(rows))
		if err != nil {
			return err
		}
		byMsg := map[uint64][]ledgerEvent{}
		for _, e := range events {
			byMsg[e.Msg] = append(byMsg[e.Msg], e)
		}
		for id, es := range byMsg {
			held := unbondPaid(es)
			// Some indexes have just the adjacent module debit and credit.
			count := 0
			var pair string
			for i, e := range es {
				if e.Type == "unbond" {
					count += len(e.records())
				}
				if i == 0 || e.Type != "coin_received" || es[i-1].Type != "coin_spent" {
					continue
				}
				d, r := es[i-1].records(), e.records()
				if len(d) == 1 && len(r) == 1 && d[0]["spender"] == moduleAccount(stakingtypes.BondedPoolName) && r[0]["receiver"] == moduleAccount(stakingtypes.NotBondedPoolName) {
					if pair != "" || d[0]["amount"] != r[0]["amount"] {
						pair = "invalid"
					} else {
						pair = r[0]["amount"]
					}
				}
			}
			if count != 1 {
				continue
			}
			if held == "" {
				held = pair
			} else if pair != "" && pair != held {
				held = "invalid"
			}
			if held != "" {
				for _, i := range targets[id] {
					history[i].heldPrincipal = held
				}
			}
		}
		return nil
	})
}
