package taxapi

import (
	"fmt"
	"maps"
	"time"
)

// flowCorrectionReader is a loader that applies the native source
// corrections and keeps a receipt for every wallet window it reads.
type flowCorrectionReader interface {
	// correctionWallet reports whether a source correction names addr
	// in [start, end).
	correctionWallet(addr string, start, end time.Time) bool
	// correctionReceipts keeps, for each wallet a resume did not read
	// again, the receipt a full read of [Since, end) keeps. None of these
	// wallets is named by a correction in that window.
	// step is called after each wallet's receipt.
	correctionReceipts(wallets []*flowWallet, end time.Time, step func()) error
}

func (l *dbFlowLoader) correctionWallet(addr string, start, end time.Time) bool {
	p := l.s.commissionSourceCorrections
	if p == nil {
		return false
	}
	in := func(t time.Time) bool { return !t.Before(start) && t.Before(end) }
	for _, i := range p.feesByWallet[addr] {
		if in(p.Fees[i].Timestamp) {
			return true
		}
	}
	for _, i := range p.rewardsByWallet[addr] {
		if in(p.Rewards[i].Timestamp) {
			return true
		}
	}
	return false
}

// correctionReceipts runs the same correction step a full read runs, in one
// read snapshot of its own, over no rows: with no correction in a wallet's
// window that step reads no rows and keeps the not-applicable receipt, with
// the same preconditions and the snapshot it was checked in.
func (l *dbFlowLoader) correctionReceipts(wallets []*flowWallet, end time.Time, step func()) error {
	if l.s.commissionSourceCorrections == nil || len(wallets) == 0 {
		return nil
	}
	return l.s.withReadSnapshot(func(r *Server) error {
		for _, w := range wallets {
			if l.correctionWallet(w.Addr, w.Since, end) {
				return fmt.Errorf("commission resume left a corrected wallet unread")
			}
			if _, err := r.applyCommissionSourceCorrections(l.chain, w.Addr, w.Since, end, walletRows{}); err != nil {
				return err
			}
			step()
		}
		return nil
	})
}

// flowReceiptJournals is what a trace's receipt journals held at one point.
type flowReceiptJournals struct {
	corrections map[string]CommissionSourceCorrectionReceipt
	projections map[string]CommissionPrivateProjectionReceipt
}

func (s *Server) receiptJournals() flowReceiptJournals {
	var k flowReceiptJournals
	if j := s.sourceCorrectionReceipts; j != nil {
		j.mu.Lock()
		k.corrections = maps.Clone(j.rows)
		j.mu.Unlock()
	}
	if j := s.privateProjectionReceipts; j != nil {
		j.mu.Lock()
		k.projections = maps.Clone(j.rows)
		j.mu.Unlock()
	}
	return k
}

// restoreReceiptJournals puts the journals back as k found them, dropping
// every receipt kept since.
func (s *Server) restoreReceiptJournals(k flowReceiptJournals) {
	if j := s.sourceCorrectionReceipts; j != nil {
		j.mu.Lock()
		j.rows = k.corrections
		if j.rows == nil {
			j.rows = map[string]CommissionSourceCorrectionReceipt{}
		}
		j.mu.Unlock()
	}
	if j := s.privateProjectionReceipts; j != nil {
		j.mu.Lock()
		j.rows = k.projections
		if j.rows == nil {
			j.rows = map[string]CommissionPrivateProjectionReceipt{}
		}
		j.mu.Unlock()
	}
}
