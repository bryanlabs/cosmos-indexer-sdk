package taxapi

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Reconciliation is a native-asset bank (liquid) movement statement. Staking
// principal leaves the bank on delegation and returns on completion, not on
// undelegation. Accrued rewards and changes in bonded value are not bank flows.
// All amounts are integer base units, represented as strings, never floats.
type Reconciliation struct {
	Address        string                      `json:"address"`
	Start          string                      `json:"start"`
	End            string                      `json:"end"`
	Denom          string                      `json:"denom"`
	Scope          string                      `json:"scope"`
	Opening        *string                     `json:"opening_base"`
	Inflows        *string                     `json:"inflows_base"`
	Outflows       *string                     `json:"outflows_base"`
	Closing        *string                     `json:"closing_base"`
	OnChainClosing *string                     `json:"on_chain_closing_base"`
	Residual       *string                     `json:"residual_base"`
	Status         string                      `json:"status"`
	Reason         string                      `json:"reason,omitempty"`
	OpeningBalance ReconciliationBalanceSource `json:"opening_balance"`
	ClosingBalance ReconciliationBalanceSource `json:"closing_balance"`
}

// Provenance only. Missing balance amounts are null at the statement level,
// not the zero-valued totals in an unavailable HistoricalBalance.
type ReconciliationBalanceSource struct {
	Date         string `json:"date"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	Height       int64  `json:"height,omitempty"`
	AnchorHeight int64  `json:"anchor_height,omitempty"`
	ChainID      string `json:"chain_id,omitempty"`
}

func reconciliationSource(b HistoricalBalance) ReconciliationBalanceSource {
	return ReconciliationBalanceSource{Date: b.Date, Status: b.Status, Reason: b.Reason, Height: b.Height, AnchorHeight: b.AnchorHeight, ChainID: b.ChainID}
}

type reconciliationUnavailable struct{ reason string }

func (e reconciliationUnavailable) Error() string { return e.reason }

type reconciliationInput struct {
	wallets    []string
	start, end time.Time
}

func parseReconciliation(q url.Values) (reconciliationInput, error) {
	fail := func(reason string) (reconciliationInput, error) {
		return reconciliationInput{}, assetReviewInputError{fmt.Errorf("%s", reason)}
	}
	for _, key := range []string{apiAddress, apiAddresses, apiStart, apiEnd, apiFormat, apiChain} {
		if len(q[key]) > 1 {
			return fail("reconciliation parameters must be supplied once")
		}
	}
	if q.Get(apiAddress) != "" && q.Get(apiAddresses) != "" {
		return fail("use address or addresses, not both")
	}
	raw := q.Get(apiAddresses)
	if raw == "" {
		raw = q.Get(apiAddress)
	}
	if len(raw) > 2048 {
		return fail("at most 10 account addresses per reconciliation")
	}
	list := strings.Split(raw, ",")
	if len(list) == 0 || len(list) > 10 {
		return fail("at most 10 account addresses per reconciliation")
	}
	seen := map[string]bool{}
	for i, a := range list {
		a = strings.TrimSpace(a)
		if !validReportAccount(a) || seen[a] {
			return fail("reconciliation needs distinct valid lowercase account addresses")
		}
		seen[a], list[i] = true, a
	}
	start, err := time.Parse(apiDateLayout, q.Get(apiStart))
	if err != nil {
		return fail("start must be YYYY-MM-DD")
	}
	end, err := time.Parse(apiDateLayout, q.Get(apiEnd))
	if err != nil {
		return fail("end must be YYYY-MM-DD (exclusive)")
	}
	if !start.Before(end) || start.Year() < 2019 || end.Sub(start) > 3660*24*time.Hour {
		return fail("reconciliation needs a positive period of at most 3660 days, starting in 2019 or later")
	}
	if f := q.Get(apiFormat); f != "" && f != "json" && f != apiCSV {
		return fail("format must be json or csv")
	}
	return reconciliationInput{list, start, end}, nil
}

func amountPointer(v decimal.Decimal) *string { text := v.String(); return &text }

func liquidNative(b HistoricalBalance, denom string) (decimal.Decimal, bool) {
	if b.Status != balanceExact && b.Status != balanceApproximate {
		return decimal.Zero, false
	}
	total := decimal.Zero
	for _, l := range b.Lines {
		if l.Bucket != apiLiquid || l.Denom != denom {
			continue
		}
		n, err := decimal.NewFromString(l.AmountBase)
		if err != nil || n.IsNegative() || !n.Equal(n.Truncate(0)) {
			return decimal.Zero, false
		}
		total = total.Add(n)
	}
	// A successfully rebuilt bank state omits zero holdings. This is the only
	// circumstance in which absence is evidence of zero.
	return total, true
}

func buildReconciliation(addr, denom string, start, end time.Time, opening, closing HistoricalBalance, in, out decimal.Decimal, flowStatus, reason string) Reconciliation {
	result := Reconciliation{Address: addr, Denom: denom, Start: start.Format(apiDateLayout), End: end.Format(apiDateLayout), Scope: "native_liquid", Status: "unavailable", Reason: reason, OpeningBalance: reconciliationSource(opening), ClosingBalance: reconciliationSource(closing)}
	o, ook := liquidNative(opening, denom)
	c, cok := liquidNative(closing, denom)
	if ook {
		result.Opening = amountPointer(o)
	}
	if cok {
		result.OnChainClosing = amountPointer(c)
	}
	if flowStatus != "unavailable" {
		result.Inflows, result.Outflows = amountPointer(in), amountPointer(out)
	}
	if !ook || !cok || flowStatus == "unavailable" {
		if result.Reason == "" {
			result.Reason = "an opening or closing balance could not be rebuilt; inspect the balance status and reason"
		}
		return result
	}
	computed := o.Add(in).Sub(out)
	residual := c.Sub(computed)
	result.Closing, result.Residual = amountPointer(computed), amountPointer(residual)
	result.Status = balanceExact
	if flowStatus != balanceExact || opening.Status != balanceExact || closing.Status != balanceExact || !residual.IsZero() {
		result.Status = balanceApproximate
		if !residual.IsZero() {
			result.Reason = "indexed bank movements do not tie to the rebuilt on-chain closing balance; residual is on-chain closing minus computed closing"
		}
	}
	return result
}

// nativeBankFlows reuses the ledger's effective-inclusion event and fee
// readers. Only bank events are counted, never a reward plus its bank receipt,
// and a share record reward the chain recorded no receipt of.
func (s *Server) nativeBankFlows(chain, addr string, lo, hi int64) (decimal.Decimal, decimal.Decimal, string, error) {
	ids, err := s.chainRowIDs(chain)
	if err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	missing, err := s.windowIndexed(ids, lo, hi)
	if err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	if missing > 0 {
		return decimal.Zero, decimal.Zero, "unavailable", reconciliationUnavailable{"the period contains unindexed blocks"}
	}
	holes, err := s.holeHeights(chain, addr, lo, hi)
	if err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	if len(holes) > 0 {
		return decimal.Zero, decimal.Zero, "unavailable", reconciliationUnavailable{"wallet transaction history has unresolved index holes"}
	}
	scan, err := s.ledgerScan(chain)
	if err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	if scan.FeeGrantsFrom == 0 || lo+1 < scan.FeeGrantsFrom || hi > scan.FeeGrantsTo {
		return decimal.Zero, decimal.Zero, "unavailable", reconciliationUnavailable{"fee attribution scan does not cover the period"}
	}
	early := chainParam(chain) == apiMainnet && lo+1 < hubCoinEventsFrom
	if early && (!s.earlyHub.transfers || !s.earlyHub.unnamedStaking) {
		return decimal.Zero, decimal.Zero, "unavailable", reconciliationUnavailable{"early transfer and staking attribution readers must both be enabled"}
	}
	operator, err := AccountOperator(addr)
	if err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	rel, rp := s.effectiveRel()
	msgSQL, blockSQL, _ := s.ledgerQueries(rel)
	types := []string{"coin_received", "coin_spent", ledgerShareReward}
	if early {
		types = append(types, "complete_unbonding")
	}
	params := withParams(rp, map[string]any{qpAddr: addr, "op": operator, qpIDs: ids, "lo": lo, "hi": hi, "types": types})
	var msgRows, blockRows []ledgerAttrRow
	if err := s.db.Raw(msgSQL, params).Scan(&msgRows).Error; err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	if err := s.db.Raw(blockSQL, params).Scan(&blockRows).Error; err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	events, err := messageLedgerEvents(s.db, msgRows, addr, s.native.Denom)
	if err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	events = append(events, groupLedgerRows(blockRows)...)
	if early {
		prev, unknown, err := s.prev6Events(ids, addr, lo, hi)
		if err != nil {
			return decimal.Zero, decimal.Zero, "unavailable", err
		}
		if unknown > 0 {
			return decimal.Zero, decimal.Zero, "unavailable", reconciliationUnavailable{"an early multisender transfer cannot be attributed"}
		}
		events = append(events, prev...)
		// Pre-v6 delegate records omit the delegator and have no bank transfer.
		// Match them to the wallet's classified staking rows using the same
		// strict attribution as the historical balance reader.
		stakes, unknown, err := s.unnamedStakingEvents(ids, addr, lo, min(hi, int64(hubCoinEventsFrom-1)))
		if err != nil {
			return decimal.Zero, decimal.Zero, "unavailable", err
		}
		if unknown > 0 {
			return decimal.Zero, decimal.Zero, "unavailable", reconciliationUnavailable{"an early staking movement cannot be attributed"}
		}
		for _, ev := range stakes {
			if ev.Type == "delegate" {
				events = append(events, ev)
			}
		}
	}
	// A nil node means unresolved failed fees stay unknown, with no RPC or writes.
	fees, unknown, err := s.ledgerFees(chain, ids, addr, lo, hi, nil)
	if err != nil {
		return decimal.Zero, decimal.Zero, "unavailable", err
	}
	if unknown > 0 {
		return decimal.Zero, decimal.Zero, "unavailable", reconciliationUnavailable{"failed transaction fee outcomes are unavailable"}
	}
	in, out, err := bankFlowSums(events, fees, addr, s.native.Denom, early)
	return in, out, balanceExact, err
}

func bankFlowSums(events []ledgerEvent, fees []ledgerFee, addr, denom string, early bool) (decimal.Decimal, decimal.Decimal, error) {
	in, out := decimal.Zero, decimal.Zero
	for _, ev := range events {
		for _, rec := range ev.records() {
			received, spent := false, false
			switch ev.Type {
			case "coin_received", ledgerRewardOnly:
				received = rec["receiver"] == addr
			case "coin_spent":
				spent = rec["spender"] == addr
			case "transfer":
				if early && ev.Height < hubCoinEventsFrom {
					received, spent = rec["recipient"] == addr, rec["sender"] == addr
				}
			case "complete_unbonding":
				if early && ev.Height < hubCoinEventsFrom {
					received = rec["delegator"] == addr
				}
			case "delegate":
				if early && ev.Height < hubCoinEventsFrom {
					spent = rec["delegator"] == addr
				}
			case "create_validator":
				if early && ev.Height < hubCoinEventsFrom {
					operator, err := AccountOperator(addr)
					spent = err == nil && rec["validator"] == operator
				}
			}
			if !received && !spent {
				continue
			}
			coins, err := ledgerCoins(rec["amount"], denom)
			if err != nil {
				return decimal.Zero, decimal.Zero, err
			}
			for _, coin := range coins {
				if coin.Denom != denom {
					continue
				}
				n := decimal.NewFromBigInt(coin.Amount.BigInt(), 0)
				if received {
					in = in.Add(n)
				}
				if spent {
					out = out.Add(n)
				}
			}
		}
	}
	for _, fee := range fees {
		for _, coin := range fee.Coins {
			if coin.Denom == denom {
				out = out.Add(decimal.NewFromBigInt(coin.Amount.BigInt(), 0))
			}
		}
	}
	return in, out, nil
}

// Legacy balances are independently closed against the next genesis. Their
// taxable events, unlike current bank events, are a classified movement view,
// so they are always marked approximate even when they tie exactly.
func (s *Server) legacyNativeFlows(chain, addr string, start, end time.Time) (decimal.Decimal, decimal.Decimal, error) {
	st := s.legacyEras(chain)
	events, fees, err := s.legacyWalletRows(st, addr, start, end)
	if err != nil {
		return decimal.Zero, decimal.Zero, err
	}
	in, out := decimal.Zero, decimal.Zero
	for _, e := range events {
		if e.Denom != s.native.Denom {
			continue
		}
		amount, err := decimal.NewFromString(e.Amount)
		if err != nil || amount.IsNegative() || !amount.Equal(amount.Truncate(0)) {
			return decimal.Zero, decimal.Zero, fmt.Errorf("unreadable legacy movement amount")
		}
		switch e.Category {
		case apiReward, apiCommission, "unbonding_complete", "gov_deposit_refund":
			if e.ToAddr == addr {
				in = in.Add(amount)
			}
		case apiDelegate, "create_validator", "cancel_unbonding", "gov_deposit":
			if e.FromAddr == addr {
				out = out.Add(amount)
			}
		case apiTransfer, "ibc_in", "ibc_out":
			if e.ToAddr == addr {
				in = in.Add(amount)
			}
			if e.FromAddr == addr {
				out = out.Add(amount)
			}
		case "undelegate", apiRedelegate, "gov_deposit_burn", "share_record", "slash_loss":
		default:
			return decimal.Zero, decimal.Zero, reconciliationUnavailable{"legacy period has a movement not supported by liquid reconciliation"}
		}
	}
	for _, fee := range fees {
		if fee.Denom != s.native.Denom {
			continue
		}
		amount, err := decimal.NewFromString(fee.Amount)
		if err != nil || amount.IsNegative() || !amount.Equal(amount.Truncate(0)) {
			return decimal.Zero, decimal.Zero, fmt.Errorf("unreadable legacy fee amount")
		}
		out = out.Add(amount)
	}
	return in, out, nil
}

const reconciliationNote = "UTC start inclusive, end exclusive. Opening is the bank balance at the end of the day before start; on-chain closing is the independently rebuilt bank balance at the end of the day before end. Amounts are native-denom integer base units. Closing = opening + inflows - outflows. Residual = on-chain closing - closing. This is liquid bank activity, not tax income or total wealth: delegation is an outflow, completed unbonding an inflow. Unclaimed rewards and bonded valuation changes are excluded. Exact requires both balances and movements to be exact with zero residual. Approximate includes a nonzero residual or legacy classified movements. Unavailable amounts are null, never an assumed zero. Balances are rebuilt from indexed chain events and a node-state anchor (or published legacy balance days), not a fresh archive proof at each endpoint."

func (s *Server) handleReconciliation(w http.ResponseWriter, r *http.Request) {
	input, err := parseReconciliation(r.URL.Query())
	if err != nil {
		writeTaxError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	chain := chainParam(r.URL.Query().Get(apiChain))
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	out := make([]Reconciliation, 0, len(input.wallets))
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		reader := &Server{db: tx, consensus: s.consensus, oracle: s.oracle, native: s.native, readOnlyLedger: true, legacy: s.legacy, legacySchema: s.legacySchema, earlyHub: s.earlyHub, ledgerAbsent: s.ledgerAbsent, feeMovesOff: s.feeMovesOff, feeMovePreview: s.feeMovePreview, feeMovesSeen: s.feeMovesSeen}
		for _, addr := range input.wallets {
			days := []time.Time{input.start.AddDate(0, 0, -1), input.end.AddDate(0, 0, -1)}
			balances, err := reader.historicalBalances(chain, addr, days, true)
			if err != nil {
				return err
			}
			opening, closing := balances[0], balances[1]
			in, outflow, status, reason := decimal.Zero, decimal.Zero, "unavailable", ""
			if opening.Status == balanceExact || opening.Status == balanceApproximate {
				if closing.Status == balanceExact || closing.Status == balanceApproximate {
					if opening.ChainID != closing.ChainID {
						reason = "cross-era reconciliation is unavailable; split the period at a Hub chain restart"
					} else if opening.ChainID != "" && opening.ChainID != apiHubChainID {
						in, outflow, err = reader.legacyNativeFlows(chain, addr, input.start, input.end)
						status, reason = balanceApproximate, "legacy flows use classified events rather than raw bank events"
					} else {
						in, outflow, status, err = reader.nativeBankFlows(chain, addr, opening.Height, closing.Height)
					}
					if err != nil {
						var unavailable reconciliationUnavailable
						if !errors.As(err, &unavailable) {
							return err
						}
						status, reason = "unavailable", unavailable.reason
					}
				}
			}
			out = append(out, buildReconciliation(addr, s.native.Denom, input.start, input.end, opening, closing, in, outflow, status, reason))
		}
		return nil
	}, statementReadOnly())
	if err != nil {
		// Database failures abort a snapshot, so no partial totals escape it.
		http.Error(w, "could not read reconciliation balances or movements", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Query().Get(apiFormat) == apiCSV {
		w.Header().Set(apiContentType, apiCSVContentType)
		w.Header().Set(apiContentDisposition, "attachment; filename=reconciliation.csv")
		writeReconciliationCSV(w, out)
		return
	}
	w.Header().Set(apiContentType, apiJSONContentType)
	writeJSON(w, map[string]any{apiChain: publicChain(chain), apiMethodologyVersion: MethodologyVersion, "wallets": out, apiNote: reconciliationNote})
}

func writeReconciliationCSV(w http.ResponseWriter, rows []Reconciliation) {
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"address", "start", "end", "denom", "scope", "opening_base", "inflows_base", "outflows_base", "closing_base", "on_chain_closing_base", "residual_base", "status", "reason", "opening_height", "closing_height", "opening_chain_id", "closing_chain_id"})
	value := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	for _, r := range rows {
		_ = cw.Write([]string{r.Address, r.Start, r.End, r.Denom, r.Scope, value(r.Opening), value(r.Inflows), value(r.Outflows), value(r.Closing), value(r.OnChainClosing), value(r.Residual), r.Status, r.Reason, fmt.Sprint(r.OpeningBalance.Height), fmt.Sprint(r.ClosingBalance.Height), r.OpeningBalance.ChainID, r.ClosingBalance.ChainID})
	}
	cw.Flush()
}
