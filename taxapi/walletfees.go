package taxapi

import (
	"errors"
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
	// A fee in tax_fee_payer_moves is its true payer's: it leaves the stored
	// payer's fees and joins the true payer's. A fee grant decides before
	// either.
	ungranted := `
 AND NOT EXISTS (SELECT 1 FROM ` + grants + ` g WHERE g.tx_id = fees.tx_id)`
	const projection = `SELECT fees.id AS fee_id, fees.amount::text AS amount, denoms.base AS denom, blocks.time_stamp AS ts, txes.hash AS hash, ` + feeOutcomeUnknownColumn
	const joins = `
 JOIN denoms ON denoms.id = fees.denomination_id
 JOIN txes ON txes.id = fees.tx_id
 JOIN blocks ON blocks.id = txes.block_id
 JOIN chains ON chains.id = blocks.chain_id
 WHERE chains.chain_id IN @chains AND blocks.time_stamp >= @start AND blocks.time_stamp < @end AND ` + feeChargedCondition
	query := `SELECT * FROM (` + projection + ` FROM fees` + joins + bounds + `
 AND fees.payer_address_id = @payer
 AND NOT EXISTS (SELECT 1 FROM ` + moves + ` mx WHERE mx.tx_id = fees.tx_id AND mx.indexed_payer_id = fees.payer_address_id)` + ungranted + `
 UNION ALL ` + projection + ` FROM ` + moves + ` mv
 JOIN fees ON fees.tx_id = mv.tx_id AND fees.payer_address_id = mv.indexed_payer_id` + joins + bounds + `
 AND mv.payer_id = @payer` + ungranted + `
 UNION ALL ` + projection + ` FROM ` + grants + ` fg
 JOIN fees ON fees.tx_id = fg.tx_id` + joins + bounds + `
 AND fg.granter = @addr
 ) attributed ORDER BY ts, fee_id`
	var fees []feeRec
	err := s.db.Raw(query, args).Scan(&fees).Error
	return fees, err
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
