package taxapi

import (
	"errors"
	"strings"
	"time"
)

// feeChargedCondition keeps a fee row unless the chain is recorded as having
// charged nothing for it. A successful transaction paid its declared fee. A
// failed one paid it only when the ante handler passed and a message then
// failed; when the ante handler rejected the transaction (a wrong sequence,
// for one) its state was reverted and nothing was charged.
// tax_failed_tx_fees holds the outcome read from the chain's block results,
// with an empty charged column for nothing charged. The balance ledger applies
// the same rule (ledgerFees).
//
// The chain can include the same bytes twice, a rejected copy beside the copy
// that ran, and the index keeps one row per hash. A failed row with decoded
// messages is such a copy: the indexer stores decoded messages only for a
// transaction that ran, so those bytes paid their fee in another block even
// though the outcome recorded at the stored block is nothing (OPS-821).
const feeChargedCondition = `(txes.code = 0 OR NOT EXISTS (
 SELECT 1 FROM tax_failed_tx_fees uncharged
 WHERE uncharged.tx_id = fees.tx_id AND uncharged.charged = '')
 OR EXISTS (SELECT 1 FROM messages ran WHERE ran.tx_id = fees.tx_id AND NOT ran.opaque))`

// feeOutcomeUnknownColumn marks a failed transaction's fee whose outcome is
// not recorded: the chain may have charged it or nothing. A failed row with
// decoded messages is a copy that ran (see feeChargedCondition) and paid. The
// unique index on txes.hash keeps that payment from appearing twice.
const feeOutcomeUnknownColumn = `(txes.code <> 0 AND NOT EXISTS (
 SELECT 1 FROM tax_failed_tx_fees settled WHERE settled.tx_id = fees.tx_id)
 AND NOT EXISTS (SELECT 1 FROM messages ran WHERE ran.tx_id = fees.tx_id AND NOT ran.opaque)) AS outcome_unknown`

// walletFees loads every payer-side fee the chain charged in [start,end),
// including fees on failed transactions that passed the ante handler and
// transactions with no classified taxable event, and leaving out failed
// transactions recorded as charged nothing. A failed transaction with no
// recorded outcome comes back with OutcomeUnknown set: reports count it as
// nothing and show its declared amount beside the flag (OPS-810).
//
// A fee grant charges the granter, but blocks indexed before the indexer read
// the granter stored the signer as the payer. As in ledgerFees, a fee in
// tax_fee_grants is only ever its granter's, whichever account is stored.
//
// The fees count against the report's row budget: a fee sponsor can have over
// a million in a year, more than a report can hold.
func (s *Server) walletFees(chain, addr string, start, end time.Time) ([]feeRec, error) {
	if s.readOnlyLedger {
		return s.effectiveWalletFees(chain, addr, start, end)
	}
	start, end = start.UTC(), end.UTC()
	var payer struct{ ID uint }
	res := s.db.Table("addresses").Select("id").Where("address = ?", addr).Scan(&payer)
	if res.Error != nil {
		return nil, res.Error
	}
	// A granter is named by address in tax_fee_grants, so one with no
	// addresses row still has its granted fees read. No payer has id 0.
	//
	// Resolve the unique address before planning the fee query. A join hides
	// heavy payers from PostgreSQL's per-payer cardinality statistics.
	moves, mp := s.feeMovesRel()
	grants := s.feeGrantsRel()
	args := withParams(mp, map[string]any{evChains: chainIDs(chain), "payer": payer.ID, qpAddr: addr, apiStart: start, apiEnd: end})
	bounds := ""

	// On one chain, consensus timestamps are monotonic with height. Proven day
	// boundaries provide a redundant height range, letting a heavy payer's
	// narrow period use block/transaction indexes instead of lifetime fees.
	// Keep the original timestamp predicates and fall back without height
	// bounds when a boundary is absent, incomplete or not a whole UTC day.
	if start.Equal(start.UTC().Truncate(24*time.Hour)) && end.Equal(end.UTC().Truncate(24*time.Hour)) {
		var ids []int64
		err := s.db.Table("chains").Where("chain_id IN ?", chainIDs(chain)).Pluck("id", &ids).Error
		if err != nil {
			return nil, err
		}
		if len(ids) == 1 {
			lo, err := s.dayEndBlock(ids, start.AddDate(0, 0, -1))
			if err != nil && !feeBoundaryUnavailable(err) {
				return nil, err
			}
			if err == nil {
				hi, err := s.dayEndBlock(ids, end.AddDate(0, 0, -1))
				if err != nil && !feeBoundaryUnavailable(err) {
					return nil, err
				}
				if err == nil {
					args["lo"], args["hi"] = lo.Height, hi.Height
					bounds = " AND blocks.height > @lo AND blocks.height <= @hi"
				}
			}
		}
	}
	own, stored, err := s.ownFees(moves, grants, end.Sub(start), args)
	if err != nil {
		return nil, err
	}
	// The outcome checks run on the period's fees outside the OFFSET 0 fence.
	// Inside it their subqueries keep Postgres from joining in parallel, and
	// one process then hashes every transaction for a heavy payer. denoms is
	// LEFT JOINed because an inner join on it is estimated to drop most fees.
	fenced := func(check string) string { return strings.ReplaceAll(check, "txes.", "fees.") }
	query := `SELECT fees.id AS fee_id, fees.amount, denoms.base AS denom, fees.ts, fees.hash, ` + fenced(feeOutcomeUnknownColumn) + `
 FROM (SELECT own.id, own.tx_id, own.amount::text AS amount, own.denomination_id, blocks.time_stamp AS ts, txes.hash, txes.code
 FROM (` + own + `) own
 JOIN txes ON txes.id = own.tx_id
 JOIN blocks ON blocks.id = txes.block_id
 JOIN chains ON chains.id = blocks.chain_id
 WHERE own.denomination_id IS NOT NULL AND chains.chain_id IN @chains
 AND blocks.time_stamp >= @start AND blocks.time_stamp < @end` + bounds + ` OFFSET 0) fees
 LEFT JOIN denoms ON denoms.id = fees.denomination_id
 WHERE ` + fenced(feeChargedCondition) + `
 ORDER BY ts, fee_id` + s.rowBudget.limitSQL()
	var fees []feeRec
	if err := s.db.Raw(query, args).Scan(&fees).Error; err != nil {
		// Out of time on a wallet with more fees than the report may hold is
		// the wallet's size, as in readReviewWindows, not an upstream fault.
		if isReadDeadline(err) && s.rowBudget.over(stored) {
			return nil, reportTooLarge{Limit: s.rowBudget.limit}
		}
		return nil, err
	}
	if err := s.rowBudget.take(len(fees)); err != nil {
		return nil, err
	}
	return fees, nil
}

// indexedFees is the most fee rows a wallet is stored as the payer or granter
// of for walletFees to start from them. A wallet with more has the period's
// fees read once instead, which grows with the period, so in a short one that
// is the faster read sooner.
var indexedFees int64 = 600000

const (
	shortPeriod     = 92 * 24 * time.Hour
	shortPeriodFees = 50000
)

// ownFees is the relation of the wallet's fee rows for walletFees, adding its
// parameters to args, and the wallet's stored fee rows over all time, counted
// no further than the choice of relation needs. A fee grant decides whose a fee is before anything else.
// Without one, a fee in tax_fee_payer_moves is its true payer's: it leaves the
// stored payer's fees and joins the true payer's.
func (s *Server) ownFees(moves, grants string, period time.Duration, args map[string]any) (string, int64, error) {
	const row = `SELECT f.id, f.tx_id, f.amount, f.denomination_id FROM `
	most := indexedFees
	if period <= shortPeriod {
		most = min(most, shortPeriodFees)
	}
	args["most"] = most + 1
	var stored int64
	if err := s.db.Raw(`SELECT (SELECT count(*) FROM (SELECT 1 FROM fees WHERE payer_address_id = @payer LIMIT @most) p)
 + (SELECT count(*) FROM (SELECT 1 FROM `+grants+` g WHERE g.granter = @addr LIMIT @most) g)`, args).Scan(&stored).Error; err != nil {
		return "", 0, err
	}
	if stored > most {
		return row + `fees f
 LEFT JOIN ` + grants + ` g ON g.tx_id = f.tx_id
 LEFT JOIN ` + moves + ` mx ON mx.tx_id = f.tx_id AND mx.indexed_payer_id = f.payer_address_id
 WHERE CASE WHEN g.tx_id IS NULL THEN COALESCE(mx.payer_id, f.payer_address_id) = @payer ELSE g.granter = @addr END`, stored, nil
	}
	ungranted := `NOT EXISTS (SELECT 1 FROM ` + grants + ` g WHERE g.tx_id = f.tx_id)`
	return row + `fees f WHERE f.payer_address_id = @payer AND ` + ungranted + `
 AND NOT EXISTS (SELECT 1 FROM ` + moves + ` mx WHERE mx.tx_id = f.tx_id AND mx.indexed_payer_id = f.payer_address_id)
 UNION ALL ` + row + moves + ` mv
 JOIN fees f ON f.tx_id = mv.tx_id AND f.payer_address_id = mv.indexed_payer_id
 WHERE mv.payer_id = @payer AND ` + ungranted + `
 UNION ALL ` + row + grants + ` g JOIN fees f ON f.tx_id = g.tx_id WHERE g.granter = @addr`, stored, nil
}

// feeGrantsRel is the relation (tx_id, granter) of the fees a fee grant paid.
// It is empty for a reader that wants every fee at its stored payer.
func (s *Server) feeGrantsRel() string {
	if s.feeMovesOff {
		return "(SELECT NULL::bigint AS tx_id, NULL::text AS granter WHERE false)"
	}
	return FeeGrantUse{}.TableName()
}

func feeBoundaryUnavailable(err error) bool {
	var incomplete balanceIncomplete
	return errors.Is(err, errBalanceBeforeIndex) || errors.Is(err, errBalanceNotReached) || errors.As(err, &incomplete)
}
