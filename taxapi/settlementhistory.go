package taxapi

import "time"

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
	msg, block, _ := (&Server{}).ledgerQueries(rel)
	p := withParams(rp, map[string]any{qpAddr: addr, "op": op, qpIDs: ids, "lo": int64(0), "hi": hi})
	var mr, br []ledgerAttrRow
	if err := s.db.Raw(msg, withParams(p, map[string]any{"types": []string{"unbond", "cancel_unbonding_delegation"}})).Scan(&mr).Error; err != nil {
		return nil, err
	}
	history, err := committedEvents(s.db, groupLedgerRows(mr))
	if err != nil {
		return nil, err
	}
	if err := s.db.Raw("SELECT * FROM ("+block+") wallet WHERE phase = 2", withParams(p, map[string]any{"types": []string{"coin_received", "complete_unbonding"}})).Scan(&br).Error; err != nil {
		return nil, err
	}
	blocks, err := poolSettlements(s.db, ids, groupLedgerRows(br), true)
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
