package taxapi

import (
	"encoding/json"
	"fmt"
	"hash"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/shopspring/decimal"
)

const (
	DecisionKeyGenesisPrefix = "genesis:"
	decisionKindGenesis      = "genesis"
	genesisAllocation        = "genesis_allocation"
	hub1LaunchDay            = "2019-03-13"
)

// genesisDecisionKey canonicalizes the account, not the key's case-sensitive prefix.
func genesisDecisionKey(key string) (string, error) {
	addr := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(key, DecisionKeyGenesisPrefix)))
	hrp, data, err := bech32.DecodeAndConvert(addr)
	if err != nil || hrp != "cosmos" || len(data) != 20 {
		return "", fmt.Errorf("genesis key requires a Cosmos Hub wallet address")
	}
	return DecisionKeyGenesisPrefix + addr, nil
}

func normalizeGenesisDecision(key string, d AssetDecision) (AssetDecision, error) {
	if _, err := genesisDecisionKey(key); err != nil {
		return AssetDecision{}, err
	}
	if d.Mode != AssetDecisionOverride || d.Token != "" || d.Quantity != "" || d.ValueUSD != "" || d.Classification != "" {
		return AssetDecision{}, fmt.Errorf("genesis override sets cost_basis_usd or unit_value_usd and acquired_date only")
	}
	if (d.CostBasisUSD == "") == (d.UnitValueUSD == "") {
		return AssetDecision{}, fmt.Errorf("genesis override requires exactly one of cost_basis_usd (total USD) or unit_value_usd (USD per ATOM)")
	}
	cost := d.CostBasisUSD
	if cost == "" {
		cost = d.UnitValueUSD
	}
	if err := validateDecimal(cost, false); err != nil {
		return AssetDecision{}, fmt.Errorf("genesis cost: %w", err)
	}
	if err := validateDate(d.AcquiredDate); err != nil {
		return AssetDecision{}, fmt.Errorf("acquired_date: %w", err)
	}
	if d.AcquiredDate < "0001-01-01" {
		return AssetDecision{}, fmt.Errorf("genesis acquisition date must have a positive year")
	}
	if d.AcquiredDate > hub1LaunchDay {
		return AssetDecision{}, fmt.Errorf("genesis acquisition date cannot be after Hub 1 launch (2019-03-13)")
	}
	return d, nil
}

// validateGenesisScope refuses foreign instructions even when the period has
// no genesis row. A valid remembered key can otherwise be idle in that period.
func validateGenesisScope(decisions AssetDecisions, addresses []string) error {
	wallets := map[string]bool{}
	for _, addr := range normalizedWalletScope(addresses) {
		wallets[strings.ToLower(addr)] = true
	}
	for key := range decisions {
		if decisionKeyKind(key) != decisionKindGenesis {
			continue
		}
		canonical, err := genesisDecisionKey(key)
		if err != nil {
			return err
		}
		if !wallets[strings.TrimPrefix(canonical, DecisionKeyGenesisPrefix)] {
			return fmt.Errorf("stale genesis decision: wallet is not in the requested set")
		}
	}
	return nil
}

// legacyGenesisAllocation uses the loader's post-gentx liquid balance plus
// its already-valued delegation and unbonding totals, all integer uatom.
// Vesting constrains those same coins; original_vesting, delegated_free,
// delegated_vesting and file_coins are NOT additional holdings.
func (s *Server) legacyGenesisAllocation(st *legacyEraState, addr string) (*tax.TaxableEvent, error) {
	if !st.inReports(hub1ChainID) {
		return nil, nil
	}
	var accounts []struct{ Liquid, Delegated, Unbonding string }
	err := s.db.Raw(fmt.Sprintf(`SELECT liquid::text, delegated::text, unbonding::text FROM %q.genesis_accounts WHERE chain_id = ? AND address = ? AND kind <> 'module'`, st.schema), hub1ChainID, addr).Scan(&accounts).Error
	if err != nil {
		return nil, fmt.Errorf("read Hub 1 genesis allocation: %w", err)
	}
	if len(accounts) == 0 {
		return nil, nil
	}
	if len(accounts) != 1 {
		return nil, fmt.Errorf("duplicate Hub 1 genesis allocation")
	}
	qty, err := genesisQuantity(accounts[0].Liquid, accounts[0].Delegated, accounts[0].Unbonding)
	if err != nil {
		return nil, err
	}
	if !qty.IsPositive() {
		return nil, nil
	}
	detail, _ := json.Marshal(map[string]string{"decision_key": DecisionKeyGenesisPrefix + addr, "basis": "unknown", "source": "legacy.genesis_accounts", "quantity_rule": "liquid+delegated+unbonding", "treatment": "opening_lot"})
	return &tax.TaxableEvent{Category: genesisAllocation, Amount: qty.String(), Denom: apiUatom, ToAddr: addr, Timestamp: st.earliest().Start.UTC(), ChainID: hub1ChainID, Detail: string(detail)}, nil
}

// validateGenesisDecisions checks the report's wallet scope and, while Hub 1
// is published, refuses an allocation that does not exist. Period-idle keys
// for real allocations are permitted.
func (s *Server) validateGenesisDecisions(chain string, addresses []string, decisions AssetDecisions) error {
	if err := ValidateAssetDecisions(decisions); err != nil {
		return assetReviewInputError{err}
	}
	if err := validateGenesisScope(decisions, addresses); err != nil {
		return assetReviewInputError{err}
	}
	for key := range decisions {
		if decisionKeyKind(key) != decisionKindGenesis {
			continue
		}
		if chainParam(chain) != apiMainnet {
			return assetReviewInputError{fmt.Errorf("genesis decisions apply only to Cosmos Hub mainnet")}
		}
		st := s.legacyEras(chain)
		if !st.inReports(hub1ChainID) {
			return assetReviewInputError{fmt.Errorf("genesis decisions require Hub 1 in reports")}
		}
		allocation, err := s.legacyGenesisAllocation(st, strings.TrimPrefix(key, DecisionKeyGenesisPrefix))
		if err != nil {
			return err
		}
		if allocation == nil {
			return assetReviewInputError{fmt.Errorf("stale genesis decision: wallet has no Hub 1 allocation")}
		}
	}
	return nil
}

func validateGenesisInput(input reportInput, decisions AssetDecisions) error {
	for key := range decisions {
		if decisionKeyKind(key) == decisionKindGenesis && !input.GenesisAllocations[key] {
			return assetReviewInputError{fmt.Errorf("stale genesis decision: allocation is absent from the report snapshot")}
		}
	}
	return nil
}

func genesisQuantity(parts ...string) (decimal.Decimal, error) {
	total := decimal.Zero
	for _, part := range parts {
		if part == "" {
			return decimal.Zero, fmt.Errorf("missing genesis holdings component")
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return decimal.Zero, fmt.Errorf("genesis holdings must be nonnegative integer uatom")
			}
		}
		n, err := decimal.NewFromString(part)
		if err != nil {
			return decimal.Zero, fmt.Errorf("invalid genesis holdings")
		}
		total = total.Add(n)
	}
	return total, nil
}

// markGenesisRow never values an allocation at launch-day FMV: its value is
// not income, and its basis comes only from its own explicit decision.
func markGenesisRow(r *Row) {
	if r.Category != genesisAllocation {
		return
	}
	r.PriceUSD, r.ValueUSD = decimal.Zero, decimal.Zero
	r.PriceMissing = false
	r.PriceImplied, r.PriceUserSupplied = false, false
	r.PriceOracleSource, r.UserPriceKey = "", ""
	r.AssetIdentity = nil
	r.DecimalsAssumed = false
	r.Symbol = "ATOM"
}

func applyGenesisDecision(r *Row, decisions AssetDecisions, used map[string]bool) error {
	key := DecisionKeyGenesisPrefix + strings.ToLower(r.To)
	d, ok := decisions[key]
	if !ok {
		return nil
	}
	var err error
	d, err = normalizeGenesisDecision(key, d)
	if err != nil {
		return err
	}
	acquired, _ := time.Parse(apiDateLayout, d.AcquiredDate)
	if acquired.After(r.Time.UTC()) {
		return fmt.Errorf("acquisition date cannot be after the allocation date")
	}
	basis := decimal.Zero
	if d.CostBasisUSD != "" {
		basis = decimal.RequireFromString(d.CostBasisUSD)
	} else {
		basis = r.Amount.Mul(decimal.RequireFromString(d.UnitValueUSD))
	}
	d.CostBasisUSD = basis.String()
	d.UnitValueUSD = ""
	d.AppliedFrom = key
	r.AssetDecision, r.ManualBasisUSD, r.ManualAcquiredDate = &d, &basis, &acquired
	var detail map[string]string
	_ = json.Unmarshal([]byte(r.Detail), &detail)
	if detail == nil {
		detail = map[string]string{}
	}
	detail["decision_key"], detail["applied_from"], detail["basis"], detail["acquired_date"], detail["cost_basis_usd"] = key, key, "user_supplied", d.AcquiredDate, basis.String()
	if d.AcquiredDate == "2017-04-06" && basis.Equal(r.Amount.Mul(decimal.RequireFromString("0.10"))) {
		detail["preset"] = "public_fundraiser"
	}
	b, _ := json.Marshal(detail)
	r.Detail = string(b)
	used[key] = true
	return nil
}

// GenesisReview is optional basis review, not a download-blocking identity review.
type GenesisReview struct {
	DecisionKey            string         `json:"decision_key"`
	Address                string         `json:"address"`
	ChainID                string         `json:"chain_id"`
	Quantity               string         `json:"quantity"`
	Pending                bool           `json:"pending"`
	Decision               *AssetDecision `json:"decision,omitempty"`
	AllocationDate         string         `json:"allocation_date"`
	Category               string         `json:"category"`
	Treatment              string         `json:"treatment"`
	BasisUnknown           bool           `json:"basis_unknown"`
	AcquisitionDateUnknown bool           `json:"acquisition_date_unknown"`
	Detail                 string         `json:"detail"`
}

// addGenesisReviews makes the optional opening decision discoverable even on
// a later-year asset review. It does not inject old rows into a period export.
func (s *Server) addGenesisReviews(chain string, addresses []string, end time.Time, rows []Row, decisions AssetDecisions) ([]Row, error) {
	st := s.legacyEras(chain)
	if !st.inReports(hub1ChainID) {
		return rows, nil
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Category == genesisAllocation {
			seen[row.To] = true
		}
	}
	var extra []Row
	err := s.withReadSnapshot(func(reader *Server) error {
		for _, addr := range addresses {
			if seen[addr] {
				continue
			}
			e, err := reader.legacyGenesisAllocation(st, addr)
			if err != nil {
				return err
			}
			if e == nil || !e.Timestamp.Before(end) {
				continue
			}
			amount := decimal.RequireFromString(e.Amount).Shift(-6)
			r := Row{Time: e.Timestamp, Category: genesisAllocation, Direction: "in", Symbol: "ATOM", Denom: apiUatom, Amount: amount, To: addr, ChainID: hub1ChainID, Detail: e.Detail, wallet: addr}
			if err := applyGenesisDecision(&r, decisions, map[string]bool{}); err != nil {
				return assetReviewInputError{err}
			}
			extra = append(extra, r)
		}
		return nil
	})
	return append(rows, extra...), err
}

func genesisReviews(rows []Row) []GenesisReview {
	out := []GenesisReview{}
	for _, r := range rows {
		if r.Category != genesisAllocation {
			continue
		}
		key := DecisionKeyGenesisPrefix + r.To
		g := GenesisReview{DecisionKey: key, Address: r.To, ChainID: r.ChainID, Quantity: r.Amount.String(), Pending: r.AssetDecision == nil,
			Decision: r.AssetDecision, AllocationDate: r.Time.UTC().Format(apiDateLayout), Category: genesisAllocation, Treatment: "opening_lot",
			BasisUnknown: r.ManualBasisUSD == nil, AcquisitionDateUnknown: r.ManualAcquiredDate == nil, Detail: r.Detail}
		out = append(out, g)
	}
	return out
}

// genesisLotHistoryStart ensures a period's sales consume the actual remaining
// opening inventory, not a fresh copy of the allocation on every tax year.
// Other report/preview rows remain period-local.
func (s *Server) genesisLotHistoryStart(chain string, start time.Time) time.Time {
	if s.legacyEras(chain).inReports(hub1ChainID) {
		return time.Time{}
	}
	return start
}

func rowsInPeriod(rows []Row, start, end time.Time) []Row {
	out := make([]Row, 0, len(rows))
	for _, row := range rows {
		if !row.Time.Before(start) && row.Time.Before(end) {
			out = append(out, row)
		}
	}
	return out
}

func disposalsInPeriod(form []Form8949Row, start, end time.Time) []Form8949Row {
	out := form[:0]
	for _, line := range form {
		sold, err := time.Parse(apiUSDateLayout, line.DateSold)
		if err == nil && !sold.Before(start) && sold.Before(end) {
			out = append(out, line)
		}
	}
	return out
}

// GenesisGroup is the optional opening-lot review group, kept separate from
// mandatory token-identity groups so pending here never blocks a download.
type GenesisGroup struct {
	Denom    string          `json:"denom"`
	Symbol   string          `json:"symbol"`
	Quantity string          `json:"total_quantity"`
	Pending  int             `json:"pending"`
	Items    []GenesisReview `json:"items"`
}

func genesisGroups(rows []Row) []GenesisGroup {
	items := genesisReviews(rows)
	out := []GenesisGroup{}
	if len(items) == 0 {
		return out
	}
	g := GenesisGroup{Denom: apiUatom, Symbol: apiSymbolATOM, Items: items}
	quantity := decimal.Zero
	for _, item := range items {
		quantity = quantity.Add(decimal.RequireFromString(item.Quantity))
		if item.Pending {
			g.Pending++
		}
	}
	g.Quantity = quantity.String()
	return append(out, g)
}

// Legacy source tables are not covered by the public evidence journal. Hash
// their full wallet history and genesis account facts in the same snapshot as
// the report input. Even a later-period preview binds its out-of-period basis.
func (s *Server) writeLegacyFingerprint(h hash.Hash, chain string, addresses []string) error {
	st := s.legacyEras(chain)
	if !st.active() {
		return nil
	}
	writeFinancialFingerprintRow(h, "legacy_eras", st.key())
	for _, addr := range normalizedWalletScope(addresses) {
		events, fees, err := s.legacyWalletRows(st, addr, time.Time{}, blockFingerprintEnd)
		if err != nil {
			return err
		}
		data, err := json.Marshal([]any{addr, events, fees})
		if err != nil {
			return err
		}
		writeFinancialFingerprintRow(h, "legacy_history", string(data))
	}
	if !st.inReports(hub1ChainID) {
		return nil
	}
	rows, err := s.db.Raw(fmt.Sprintf(`SELECT to_jsonb(g)::text FROM %q.genesis_accounts g WHERE chain_id = ? AND address IN ? ORDER BY address`, st.schema), hub1ChainID, addresses).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var exact string
		if err := rows.Scan(&exact); err != nil {
			return err
		}
		writeFinancialFingerprintRow(h, "genesis_account", exact)
	}
	return rows.Err()
}
