package taxapi

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/tax"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// NativeAsset is this deployment's chain-native token. The indexer/API is
// generic, but each process (mainnet, testnet, or an added chain like Noble)
// serves exactly one chain, so its native asset is fixed at startup via env
// (see taxapid/main.go) rather than hardcoded to ATOM (INF-208).
type NativeAsset struct {
	Denom    string // base denom, e.g. "uatom", "uusdc"
	Decimals int
	Symbol   string // e.g. "ATOM", "USDC"
}

// DefaultNativeAsset is ATOM/uatom/6 — cosmoshub's asset, the default so
// existing mainnet/testnet deployments need no new env vars.
var DefaultNativeAsset = NativeAsset{Denom: apiUatom, Decimals: 6, Symbol: apiSymbolATOM}

type Server struct {
	db     *gorm.DB
	oracle *Oracle
	fx     *FXOracle
	native NativeAsset
	// Private trace readers may derive fee outcomes but never persist ledger data.
	readOnlyLedger bool
	// Optional chain-specific staking clock for settlement prefixes.
	settlementClock *stakingClock
	// appendStoredBefore, set only on a dry run's reader replaying a day
	// the build covers, plans the append as if no row were stored in that
	// day yet: those rows are what the dry run compares the plan with.
	appendStoredBefore bool
	// pinnedScan, set only on a dry run's reader replaying a built day, is
	// the ledger scan every read takes, so each wallet is walked from the
	// replay's tip and not the live one.
	pinnedScan *LedgerScan
	// pinnedTip, set with pinnedScan, is the tip every rebuild through this
	// reader walks back from.
	pinnedTip *heightTime
	// ledgerAbsent holds the proved heights at which a validator did not exist.
	ledgerAbsent map[AbsentAt]bool
	// deferredWriteWait is how long the deferred build waits for appends to
	// finish before it writes; zero waits an hour.
	deferredWriteWait time.Duration
	// reportRowCap is the largest wallet history a report reads on request;
	// zero reads every row.
	reportRowCap int64
	// builds is the report build queue, and reads what holds the other heavy
	// history reads until there is room for them.
	builds reportBuilds
	reads  readGate
	// rowBudget is, on a read snapshot's reader, the rows the report being
	// read may still hold.
	rowBudget *reportRowBudget
	// reviewWindowsTimeoutOverride, when set, replaces
	// reportReviewWindowsTimeout.
	reviewWindowsTimeoutOverride time.Duration
	// reviewWindowsRunning is set while a review over the cap is read.
	reviewWindowsRunning        atomic.Bool
	privateReadSnapshotTimeout  time.Duration
	readSnapshotStarted         time.Time
	commissionPrivateProfile    *CommissionPrivateProfile
	privateProjectionSnapshot   string
	privateProjectionReceipts   *commissionProjectionJournal
	commissionSourceCorrections *CommissionSourceCorrections
	sourceCorrectionReceipts    *commissionCorrectionJournal

	// consensus caches the validator consensus-key accounts whose stored
	// days are refused; nil reads them on every check.
	consensus *consensusAccounts
	// supplyRollup has the daily append store the per-day supply rollup.
	supplyRollup bool
	// stale, when set, replaces DefaultStaleOptions.
	stale *StaleOptions

	attestOnce sync.Once
	attest     *attestationCache

	indexCovMu      sync.RWMutex
	coverageScanner *indexCoverageScanner
	stmtCache       statementCache

	ledgerCov ledgerCoverage
	// backBuildHook, set only by tests, runs after each wallet a backward
	// balance build stores; an error stops the build there.
	backBuildHook func(addr string) error
	// backWalletLimit bounds one wallet's walk in a backward build's main
	// pass (SetBackwardWalletLimit).
	backWalletLimit time.Duration
	// backFeedAhead is how many addresses a backward build lists past its
	// saved cursor (SetBackwardFeedAhead).
	backFeedAhead int
	// ledgerCovShared, when set, is the coverage memory of the Server this
	// facade was made from (see ledgerCoverageMemory).
	ledgerCovShared *ledgerCoverage
	// ledgerCovSince is when this facade's read snapshot began (zero outside
	// one); remembered spans verified later are not used (see windowIndexed).
	ledgerCovSince time.Time

	flowExpMu sync.Mutex
	flowExp   map[string]*flowExpected

	// flowSources overrides the versioned commission collections served, for tests.
	flowSources map[string][]commissionServingSource
	flowVerMu   sync.Mutex
	flowVer     map[string]flowVersionCache
	// flowVerDenied records that the denied-read notice was logged once.
	flowVerDenied atomic.Bool
	// flowPayloadFailed records that the unreadable-payload notice was logged once.
	flowPayloadFailed atomic.Bool

	statementMaxRows    int64
	statementTimeout    time.Duration
	statementSummaryOff bool

	// legacy holds the earlier Hub chains' era state; legacySchema overrides
	// the schema they are read from, for tests.
	legacy       *legacyEraCache
	legacySchema string

	// covRollup reads the coverage rollup on the root database handle;
	// nil counts /coverage live and leaves scan counts off statements.
	covRollup *coverageRollup
	// staking serves the staking views from the staking tables once they
	// cover the embedded files; nil serves the embedded files.
	staking *stakingTables
	// unbonding reads the unbonding calendar from our node; nil answers 503.
	unbonding *unbondingCalendar
	// earlyHub turns on the balance rebuild across the Hub's earlier event
	// shapes; off, those dates are refused.
	earlyHub earlyHubLedger

	// rebuildStrict, set only on a balance rebuild's reader, fails an
	// address's walk on a node read that failed in transport, so the walk is
	// repeated rather than a fee outcome left unknown, and holds the highest
	// tip the rebuild has walked from.
	rebuildStrict *rebuildStrict

	// preview, set only on a repair run's own Server, stands in for the
	// inclusion and clearance tables.
	preview *inclusionPreview
	// feeMovesOff reads every fee at its stored payer, ignoring
	// tax_fee_payer_moves (commission flows); feeMovePreview, set only by a
	// read-only check, stands in for that table.
	feeMovesOff bool
	// nftCoinsOff reads every NFT trade at its stored price, for the
	// commission flows, which read its coins themselves.
	nftCoinsOff bool
	// slashRowsOff leaves the slash_loss rows out of a wallet's reads, for
	// the commission flows, which burn slashed stake themselves. Deciding
	// them takes a stored balance day for every slash not fully scanned.
	slashRowsOff   bool
	feeMovePreview []FeePayerMove
	// feeMovesSeen, shared with the readers made from s, records that
	// tax_fee_payer_moves exists, so its presence is checked only until then.
	feeMovesSeen *atomic.Bool
	// flowNew, when set, is which rows each wallet has in the one period it
	// covers, so a read of that period begins with them.
	flowNew *flowNewDays
	// blockReads, set only on a repair run's own Server, reads a wallet's
	// events from the blocks of a window a few blocks wide instead of from
	// the wallet's attribute index, which module accounts fill with millions
	// of rows.
	blockReads bool
	// segmentReaders is how many segments the segmented walk reads at once;
	// 0 or 1 reads one at a time.
	segmentReaders int
	// earlyMessages, when set, is the first early-stop window's message
	// count in place of earlyStopMessages.
	earlyMessages int
	// stakeChunk, when set, is how many messages attributeStakeRows reads at
	// a time, in place of stakeRowsChunk; tests set it.
	stakeChunk int

	// flowShared, when set, shares commission trace index reads across the
	// traces of one process.
	flowShared *CommissionSharedHistory

	// flowAnswers, when set, serves commission trace index reads from what
	// earlier runs read, where that is proven unchanged.
	flowAnswers *flowAnswers

	// poolPayoutTreatment is how reports treat the Gaia v11 pool payout.
	poolPayoutTreatment tax.PoolPayoutTreatment
}

// SetPoolPayoutTreatment sets how reports treat the coins the Gaia v11 upgrade
// paid for pool coins. Unset is tax.PoolPayoutTaxableSwap. Another treatment
// changes what cached reports say, so it must also enter their report keys.
func (s *Server) SetPoolPayoutTreatment(t tax.PoolPayoutTreatment) { s.poolPayoutTreatment = t }

func NewServer(db *gorm.DB, oracle *Oracle, native NativeAsset) *Server {
	return &Server{db: db, oracle: oracle, native: native, consensus: &consensusAccounts{}, covRollup: newCoverageRollup(db), staking: newStakingTables(db), unbonding: newUnbondingCalendarFromEnv(), earlyHub: earlyHubLedgerFromEnv(), feeMovesSeen: new(atomic.Bool)}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		writeArchiveMetrics(w)
		writeStrideMetrics(w)
		s.writeReportMetrics(w)
	})
	mux.HandleFunc("GET /events", s.gated(s.withPeriodCoverage(s.handleEvents)))
	mux.HandleFunc("GET /report-job", s.withPeriodCoverage(s.handleReportJob))
	mux.HandleFunc("GET /asset-review", s.gated(s.withPeriodCoverage(s.handleAssetReview)))
	mux.HandleFunc("GET /8949", s.gated(s.withPeriodCoverage(s.handle8949)))
	mux.HandleFunc("GET /schedule-d", s.gated(s.withPeriodCoverage(s.handleScheduleD)))
	mux.HandleFunc("GET /slash-losses", s.gated(s.withPeriodCoverage(s.handleSlashLosses)))
	mux.HandleFunc("GET /gifts-given", s.gated(s.withPeriodCoverage(s.handleGiftsGiven)))
	mux.HandleFunc("GET /income", s.gated(s.withPeriodCoverage(s.handleIncome)))
	mux.HandleFunc("GET /990t", s.gated(s.withPeriodCoverage(s.handle990T)))
	mux.HandleFunc("GET /coverage", s.handleCoverage)
	mux.HandleFunc("GET /index-coverage", s.handleIndexCoverage)
	mux.HandleFunc("GET /coverage-statement", s.handleCoverageStatement)
	mux.HandleFunc("GET /balance", s.handleBalance)
	mux.HandleFunc("GET /balance-statement", s.handleBalanceStatement)
	mux.HandleFunc("GET /reconciliation-statement", s.gated(s.withPeriodCoverage(s.handleReconciliation)))
	mux.HandleFunc("GET /price-series", s.handlePriceSeries)
	mux.HandleFunc("GET /fx-series", s.handleFXSeries)
	mux.HandleFunc("GET /methodology", s.handleMethodology)
	mux.HandleFunc("GET /recognition-policy", s.handleRecognitionPolicy)
	mux.HandleFunc("GET /catalog", s.handleCatalog)
	mux.HandleFunc("GET /tags/vocabulary", handleTagVocabulary)
	mux.HandleFunc("POST /tags/migrate", s.handleTagMigrate)
	mux.HandleFunc("GET /journal", s.gated(s.withPeriodCoverage(s.handleJournal)))
	mux.HandleFunc("GET /positions", s.gated(s.withPeriodCoverage(s.handlePositions)))
	mux.HandleFunc("GET /validator-statement", s.withPeriodCoverage(s.handleValidatorStatement))
	mux.HandleFunc("GET /validator-commission-flows", s.handleValidatorCommissionFlows)
	mux.HandleFunc("GET /commission-flows", s.handleCommissionFlowsHub)
	mux.HandleFunc("GET /staking/inflation", s.handleStakingInflation)
	mux.HandleFunc("GET /staking/validator-income", s.handleValidatorIncome)
	mux.HandleFunc("GET /staking/validator-income/break-even", s.handleValidatorBreakEven)
	mux.HandleFunc("GET /staking/where-atom-goes", s.handleWhereAtomGoes)
	mux.HandleFunc("GET /staking/unbonding", s.handleStakingUnbonding)
	mux.HandleFunc("GET /staking/my-staking", s.gated(s.withPeriodCoverage(s.handleMyStaking)))
	mux.HandleFunc("GET /address-labels", s.handleAddressLabels)
	mux.HandleFunc("GET /sanctions-screen", s.handleSanctionsScreen)
	mux.HandleFunc("GET /validators", s.handleValidatorList)
	mux.HandleFunc("GET /validators/jurisdictions", s.handleValidatorJurisdictions)
	mux.HandleFunc("GET /validators/attest/check", s.handleAttestationCheck)
	mux.HandleFunc("GET /chain/releases", s.handleChainReleases)
	mux.HandleFunc("GET /wasm/coverage", s.handleWasmCoverage)
	mux.HandleFunc("POST /wasm/submissions", s.handleCreateWasmSubmission)
	mux.HandleFunc("GET /wasm/submissions", s.handleListWasmSubmissions)
	mux.HandleFunc("GET /wasm/submissions/status", s.handleWasmSubmissionStatus)
	mux.HandleFunc("PATCH /wasm/submissions/{id}", s.handleUpdateWasmSubmission)
	mux.HandleFunc("GET /delegator-report", s.gated(s.withPeriodCoverage(s.handleDelegatorReport)))
	mux.HandleFunc("POST /admin/validator-keys", s.handleCreateValidatorKey)
	mux.HandleFunc("GET /admin/validator-keys", s.handleListValidatorKeys)
	return withCORS(withProblems(mux))
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	fx, ok := s.reportingFX(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	q := r.URL.Query()
	addr := q.Get(apiAddress)
	if addr == "" {
		http.Error(w, apiAddressRequired, http.StatusBadRequest)
		return
	}
	chain := chainParam(q.Get(apiChain))
	format := def(q.Get(apiFormat), apiSumm)
	rows, joint, err := s.walletRowsForRequest(r, chain, addr, dateParam(q.Get(apiStart), time.Time{}), dateParam(q.Get(apiEnd), nowUTC().AddDate(0, 0, 1)))
	if err != nil {
		writeTaxError(w, err)
		return
	}
	ownColumn, orderColumn, unpairedColumn := hasOwnTransfer(rows), hasOrderUnconfirmed(rows), hasOwnTransferUnpaired(rows)
	if joint {
		rows = rowsOfWallet(rows, addr)
	}
	preview := q.Get("preview") == "1" && format == apiCryptotaxcalculator
	// The Generic CSV and the preview carry each row's key, which a price:
	// decision for one row names; it needs the message index.
	if (preview || format == apiGeneric) && !messageIndexesLoaded(rows) {
		if err := s.loadMessageIndexes(rows); err != nil {
			writeTaxError(w, err)
			return
		}
	}
	if fx.enabled() {
		records, err := fx.eventsCSV(format, rows, preview, ownColumn, orderColumn, unpairedColumn)
		if err != nil {
			writeFXError(w, err)
			return
		}
		w.Header().Set(apiContentType, apiCSVContentType)
		w.Header().Set(apiContentDisposition, "attachment; filename=cosmos-tax-"+format+".csv")
		_ = writeCSVRecords(w, records)
		return
	}
	w.Header().Set(apiContentType, apiCSVContentType)
	w.Header().Set(apiContentDisposition, "attachment; filename=cosmos-tax-"+format+".csv")
	// preview=1 is the same transport the report job uses: every row kept,
	// with the category, taxable flag, detail and user tag appended, for the
	// site's public JSON API rather than a tax-software import.
	if preview {
		_ = writePreviewCSV(w, format, rows, ownColumn, orderColumn, unpairedColumn)
		return
	}
	_ = WriteCSV(w, format, rows)
}

func (s *Server) handle8949(w http.ResponseWriter, r *http.Request) {
	d, ok := s.disposalsForRequest(w, r)
	if !ok {
		return
	}
	// A nonzero count means this wallet isn't "pure on-chain" (INF-205): some
	// lots arrived from outside our view, so the 8949 alone understates true
	// completeness. Exposed as a header (the body is a CSV) so the web UI can
	// gate the confident-download path without re-parsing the CSV.
	w.Header().Set("X-Basis-Unknown-Count", strconv.Itoa(CountUnknownBasis(d.form)))
	w.Header().Set("X-Proceeds-Unknown-Count", strconv.Itoa(CountUnknownProceeds(d.form)))
	if len(d.slashes) > 0 && !d.onForm {
		w.Header().Set(headerSlashLossesLeft, strconv.Itoa(len(d.slashes)))
	}
	if len(d.gifts) > 0 {
		w.Header().Set(headerGiftsLeft, strconv.Itoa(len(d.gifts)))
	}
	setLotMethodHeaders(w, d.sel)
	w.Header().Set(apiContentType, apiCSVContentType)
	w.Header().Set(apiContentDisposition, "attachment; filename=form-8949.csv")
	_ = Write8949CSV(w, d.form)
}

func (s *Server) handleScheduleD(w http.ResponseWriter, r *http.Request) {
	d, ok := s.disposalsForRequest(w, r)
	if !ok {
		return
	}
	sched := BuildScheduleD(d.form)
	sched.LotMethod, sched.LotMethodSince = d.sel.fields()[apiLotMethod], d.sel.fields()[apiLotMethodSince]
	sched.Address = d.addr
	sched.WalletByWallet = true
	sched.UnknownBasisLines = CountUnknownBasis(d.form)
	sched.UnknownProceedsLines = CountUnknownProceeds(d.form)
	sched.SlashLosses = slashLossSummary(d.slashes, d.onForm)
	sched.GiftsGiven = giftsGivenSummary(d.gifts)
	setLotMethodHeaders(w, d.sel)
	w.Header().Set(apiContentType, apiJSONContentType)
	_ = json.NewEncoder(w).Encode(sched)
}

// handleIncome returns an ordinary-income report (staking rewards + validator
// commission, valued in USD at receipt) for Schedule 1 / Form 990-T. These are
// income at the time received, distinct from the 8949's capital dispositions.
func (s *Server) handleIncome(w http.ResponseWriter, r *http.Request) {
	fx, ok := s.reportingFX(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	addr := q.Get(apiAddress)
	if addr == "" {
		http.Error(w, apiAddressRequired, http.StatusBadRequest)
		return
	}
	withPack, err := validatorPackFromQuery(q)
	if err != nil {
		writeTaxError(w, err)
		return
	}
	// Recognition policy is a documented, explicit parameter (INF-206), not a
	// hardcode: "at-claim" is the only implemented policy today. A future
	// "at-sale" needs no reindex (every reward's claim date/amount is already
	// stored), but isn't built yet, so it's rejected rather than silently
	// falling back.
	recognition := def(q.Get("recognition"), RecognitionPolicyDefault)
	if recognition != RecognitionPolicyDefault {
		http.Error(w, fmt.Sprintf("recognition policy %q is not implemented yet; only %q is available today", recognition, RecognitionPolicyDefault), http.StatusNotImplemented)
		return
	}
	chain := chainParam(q.Get(apiChain))
	rows, joint, err := s.walletRowsForRequest(r, chain, addr, dateParam(q.Get(apiStart), time.Time{}), dateParam(q.Get(apiEnd), nowUTC().AddDate(0, 0, 1)))
	if err != nil {
		writeTaxError(w, err)
		return
	}
	if joint {
		rows = rowsOfWallet(rows, addr)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if q.Get(apiFormat) == "json" {
		income := make([]Row, 0)
		for _, row := range rows {
			if !row.Excluded && isIncomeRow(row) {
				income = append(income, row)
			}
		}
		w.Header().Set(apiContentType, apiJSONContentType)
		writeJSON(w, map[string]any{apiAddress: addr, apiChain: publicChain(chain), "recognition_policy": recognition, apiMethodologyVersion: MethodologyVersion, "rows": income, "validator_income": validatorIncomeSummaries(income)})
		return
	}
	csvText := buildIncomeCSV(rows, addr, recognition, s.jurisdictionFunc(chain))
	if withPack || hasReportLabels(rows) {
		csvText, err = incomeCSVAnnotations(csvText, rows, withPack)
		if err != nil {
			writeTaxError(w, err)
			return
		}
	}
	if fx.enabled() {
		records, err := fx.annotatedIncomeCSV(rows, addr, recognition, s.jurisdictionFunc(chain), withPack)
		if err != nil {
			writeFXError(w, err)
			return
		}
		w.Header().Set(apiContentType, apiCSVContentType)
		w.Header().Set(apiContentDisposition, "attachment; filename=income-schedule1-990t.csv")
		_ = writeCSVRecords(w, records)
		return
	}
	w.Header().Set(apiContentType, apiCSVContentType)
	w.Header().Set(apiContentDisposition, "attachment; filename=income-schedule1-990t.csv")
	_, _ = w.Write([]byte(csvText))
}

// buildIncomeCSV renders the reward/commission rows as the income-report CSV:
// header, one line per row, a TOTAL, and (INF-201) an explicit WARNING line
// when any included row had no known price, since TOTAL then excludes that
// row's value (0, not a real zero) rather than fabricating one. address is
// stamped on every row and the TOTAL/WARNING lines so a multi-address report
// (several of these concatenated) reads as per-wallet subtotals, never a
// pooled figure (Rev. Proc. 2024-28, see INF-204). recognition is printed on
// the report so the policy behind these numbers is never implicit (INF-206).
// TOTAL and each SUBTOTAL add the value_usd cells as printed, so a filer
// adding the rows gets the printed total, as Form 8949 lines tie to Schedule D.
func buildIncomeCSV(rows []Row, address, recognition string, jurisdiction JurisdictionFunc) string {
	var buf strings.Builder
	cw := csv.NewWriter(&buf)
	_ = cw.Write([]string{apiAddress, apiDateUTC, apiType, apiSymbol, apiDenom, apiAmount, apiUnitPriceUSD, apiValueUSD, apiTxHash, apiValidatorAddress, apiValidatorMoniker, apiRewardTrigger, "validator_jurisdiction", "source"})
	total := decimal.Zero
	byJurisdiction := map[string]decimal.Decimal{}
	missingDenoms := map[string]bool{}
	for _, row := range rows {
		if row.Excluded {
			continue
		}
		if !isIncomeRow(row) {
			continue
		}
		total = total.Add(printedUSD(row))
		if row.PriceMissing {
			missingDenoms[row.exportSymbol()] = true
		}
		jur := ""
		if row.Category == apiReward || row.Category == apiCommission {
			jur = jurisdiction(row.ValidatorAddress)
			byJurisdiction[jur] = byJurisdiction[jur].Add(printedUSD(row))
		}
		typ := row.Category
		if row.Category == TagIncome || row.UserTag != "" {
			typ = incomeType(row)
		}
		_ = cw.Write([]string{
			address, row.Time.UTC().Format(apiDateLayout), typ, row.exportSymbol(), row.Denom,
			row.Amount.String(), row.PriceUSD.String(), rowValueText(row), row.TxHash, row.ValidatorAddress, spreadsheetLabel(row.ValidatorMoniker), row.RewardTrigger, jur, incomeSource(row),
		})
	}
	_ = cw.Write([]string{address, "", apiTotalLabel, "", "", "", "", total.String(), "", "", "", "", "", ""})
	jurs := make([]string, 0, len(byJurisdiction))
	for j := range byJurisdiction {
		jurs = append(jurs, j)
	}
	sort.Strings(jurs)
	for _, j := range jurs {
		_ = cw.Write([]string{address, "", "SUBTOTAL staking by validator jurisdiction", "", "", "", "", byJurisdiction[j].String(), "", "", "", "", j, ""})
	}
	_ = cw.Write([]string{address, "", "RECOGNITION POLICY", "", "", "", "", recognition, "", "", "", "", "", ""})
	if len(missingDenoms) > 0 {
		denoms := make([]string, 0, len(missingDenoms))
		for sym := range missingDenoms {
			denoms = append(denoms, sym)
		}
		sort.Strings(denoms)
		_ = cw.Write([]string{
			address, "", apiWarningLabel, "", "", "", "",
			fmt.Sprintf("no price found for: %s -- TOTAL above excludes their value, actual income is higher", strings.Join(denoms, ", ")),
			"", "", "", "", "", "",
		})
	}
	cw.Flush()
	return buf.String()
}

// handle990T computes the Form 990-T / UBIT estimate from an address's staking
// income (for retirement-account wallets): gross UBTI, the $1,000 specific
// deduction, taxable UBTI, and estimated tax at trust rates.
func (s *Server) handle990T(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	addr := q.Get(apiAddress)
	if addr == "" {
		http.Error(w, apiAddressRequired, http.StatusBadRequest)
		return
	}
	recognition := def(q.Get("recognition"), RecognitionPolicyDefault)
	if recognition != RecognitionPolicyDefault {
		http.Error(w, fmt.Sprintf("recognition policy %q is not implemented yet; only %q is available today", recognition, RecognitionPolicyDefault), http.StatusNotImplemented)
		return
	}
	chain := chainParam(q.Get(apiChain))
	start := dateParam(q.Get(apiStart), time.Time{})
	end := dateParam(q.Get(apiEnd), nowUTC().AddDate(0, 0, 1))
	// An entity may hold several wallets; the $1,000 deduction is per return, so
	// sum staking income across all of them, then compute one 990-T.
	rows, err := s.rowsForRequest(r, chain, strings.Split(addr, ","), start, end)
	if err != nil {
		writeTaxError(w, err)
		return
	}
	ubti, priceMissingRows := sumUBTI(rows)
	w.Header().Set(apiContentType, apiJSONContentType)
	_ = json.NewEncoder(w).Encode(compute990T(ubti, priceMissingRows, recognition))
}

// printedUSD is a row's USD value as its report row prints it: cents for a
// priced row, the user's own exact figure for a user-valued row, zero for an
// unpriced row. Report totals add these, never the unrounded values.
func printedUSD(r Row) decimal.Decimal {
	d, err := decimal.NewFromString(rowValueText(r))
	if err != nil {
		return decimal.Zero
	}
	return d
}

// sumUBTI totals the printed reward/commission values across one address's rows for the
// 990-T, and counts how many of those rows had no known price (INF-201) — that
// count feeds compute990T's note, since the total below excludes their value.
func sumUBTI(rows []Row) (ubti decimal.Decimal, priceMissingRows int) {
	ubti = decimal.Zero
	for _, row := range rows {
		if row.Excluded {
			continue
		}
		if row.Category != apiReward && row.Category != apiCommission {
			continue
		}
		ubti = ubti.Add(printedUSD(row))
		if row.PriceMissing {
			priceMissingRows++
		}
	}
	return ubti, priceMissingRows
}

func (s *Server) handleCoverage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rep, err := s.coverage(chainParam(q.Get(apiChain)), dateParam(q.Get(apiStart), time.Time{}), dateParam(q.Get(apiEnd), nowUTC().AddDate(0, 0, 1)))
	if errors.Is(err, errCoverageRollupUnavailable) {
		start, end := dateParam(q.Get(apiStart), time.Time{}), dateParam(q.Get(apiEnd), nowUTC().AddDate(0, 0, 1))
		rep, err = pendingCoverage(start, end), nil
		w.Header().Set("Retry-After", "600")
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set(apiContentType, apiJSONContentType)
	_ = json.NewEncoder(w).Encode(rep)
}

// feeRec is one payer-side fee row from the generic SDK Fee table, joined
// against its address/denom/tx/block. Named at package scope (not local to
// rowsFor) so prewarmPrices can share the type.
type feeRec struct {
	Amount string
	Denom  string
	Ts     time.Time
	Hash   string
	// ChainID is set on fees read from an earlier Hub chain.
	ChainID string
	// OutcomeUnknown marks a failed transaction's declared fee whose charge
	// is not recorded (walletFees).
	OutcomeUnknown bool
	commissionKey  *flowKey
}

// rowsFor loads classified taxable events + fees for an address in [start,end),
// resolves denoms + USD prices, and returns normalized Rows.
// replayedMessageTypes are the messages whose reward rows the methodology
// replay rewrites. A reward row from one of these with an empty trigger is a
// legacy row the replay has not reached.
var replayedMessageTypes = []string{
	apiDelegateMessageType, "/cosmos.staking.v1beta1.MsgUndelegate",
	"/cosmos.staking.v1beta1.MsgBeginRedelegate", "/cosmos.distribution.v1beta1.MsgWithdrawDelegatorReward",
	"/cosmos.authz.v1beta1.MsgExec",
}

func (s *Server) rowsFor(chain, addr string, start, end time.Time) ([]Row, error) {
	input, err := s.readReportInput(chain, []string{addr}, start, end, false)
	if err != nil {
		return nil, err
	}
	return s.priceWalletRows(chain, addr, input.Wallets[0]), nil
}

// loadWalletRows performs database work only. Pricing and shared Server caches
// are deliberately used only after the read snapshot has been released.
func (s *Server) loadWalletRows(chain, addr string, start, end time.Time, refundPairs map[uint]string) (result walletRows, err error) {
	phases := s.privateReadPhases([]string{addr}, start, end, "tax_events")
	defer func() { err = phases.wrap(err) }()
	var events []tax.TaxableEvent
	if s.readOnlyLedger {
		// Fence the indexed address set before applying the period. Otherwise
		// PostgreSQL can build a bitmap over the entire multi-year time index
		// and intersect it with the wallet, exhausting the snapshot deadline.
		events = make([]tax.TaxableEvent, 0)
		query, args := privateWalletTaxEventsSQL, []any{addr, addr, start, end, chainIDs(chain)}
		if s.flowNew.covers(start, end) {
			query, args = privateWalletNewEventsSQL, append([]any{flowIDs(s.flowNew.tax[addr])}, args...)
		}
		if err := s.db.Raw(query, args...).Scan(&events).Error; err != nil {
			return walletRows{}, err
		}
	} else if err := s.scopedTaxEvents(chain).Select("taxable_events.*").
		Where("(from_addr = ? OR to_addr = ?)", addr, addr).
		Where("timestamp >= ? AND timestamp < ?", start, end).
		Order("timestamp asc, taxable_events.id asc").
		Find(&events).Error; err != nil {
		return walletRows{}, err
	}
	phases.next("legacy_correction")
	reconcileIBCRefunds(events, refundPairs)
	phases.next("ibc_receipt_denoms")
	if events, err = s.ibcReceiptDenomRows(chain, events); err != nil {
		return walletRows{}, err
	}
	phases.next("ibc_send_denoms")
	if events, err = s.ibcSendDenomRows(chain, events); err != nil {
		return walletRows{}, err
	}
	phases.next("nft_coins")
	if events, err = s.nftCoinRows(chain, addr, events); err != nil {
		return walletRows{}, err
	}
	phases.next("stream_lots")
	if events, err = s.withStreamExitLegs(chain, addr, events); err != nil {
		return walletRows{}, err
	}
	phases.next("limit_lots")
	if events, err = s.withLimitMakerLegs(chain, addr, events); err != nil {
		return walletRows{}, err
	}

	// Do not publish old inflated classifications for wallets not yet repaired.
	// LSM reward rows have a different parser and are not part of this repair.
	var legacyIDs []uint
	legacySeen := map[uint]bool{}
	for _, event := range events {
		if event.Category == apiReward && event.RewardTrigger == "" && !legacySeen[event.MessageID] {
			legacySeen[event.MessageID] = true
			legacyIDs = append(legacyIDs, event.MessageID)
		}
	}
	var legacyCount int64
	if err := inChunks(legacyIDs, func(chunk []uint) error {
		if legacyCount > 0 {
			return nil
		}
		return s.db.Table("messages m").Joins("JOIN message_types mt ON mt.id=m.message_type_id").
			Where("m.id IN ? AND mt.message_type IN ?", chunk, replayedMessageTypes).Count(&legacyCount).Error
	}); err != nil {
		return walletRows{}, err
	}
	if legacyCount > 0 {
		return walletRows{}, errAwaitingCorrection
	}

	phases.next("fees")
	if err := s.rowBudget.take(len(events)); err != nil {
		return walletRows{}, err
	}
	fees, err := s.walletFees(chain, addr, start, end)
	if err != nil {
		return walletRows{}, err
	}
	phases.next("memos")
	memos, err := s.eventMemos(events)
	if err != nil {
		return walletRows{}, err
	}
	// Coins the chain moved at the start or end of a block, with no
	// transaction: unbonding completions, deposit refunds and burns,
	// community pool payouts.
	phases.next("block_events")
	blockRows, err := s.blockEventRows(chain, addr, start, end)
	if err != nil {
		return walletRows{}, err
	}
	if len(blockRows) > 0 {
		events = append(events, blockRows...)
		sort.SliceStable(events, func(i, j int) bool { return events[i].Timestamp.Before(events[j].Timestamp) })
	}
	return walletRows{Events: events, Fees: fees, Memos: memos}, nil
}

func (s *Server) priceWalletRows(chain, addr string, input walletRows) []Row {
	events, fees, memos := input.Events, input.Fees, input.Memos
	meta := s.oracle.Denoms(chain)
	// A busy wallet can have thousands of rows, almost all on distinct dates, and
	// buildRow's price lookup is a network call to the oracle on a cache miss —
	// done one row at a time this made a large report take tens of seconds.
	// Resolve every row's base denom up front and warm the oracle's price cache
	// for all of them CONCURRENTLY first, so the sequential build below is pure
	// in-memory cache hits.
	s.prewarmPrices(chain, events, fees)

	var validatorNames map[string]string
	for _, event := range events {
		if event.ValidatorAddress != "" {
			validatorNames = s.oracle.ValidatorMonikers()
			break
		}
	}
	out := make([]Row, 0, len(events)+len(fees))
	semanticSeen := map[string]int{}
	for _, e := range events {
		dir := eventDirection(e, addr)
		denom, amount := e.Denom, e.Amount
		bonded, bondedAmount, isShare := lsmUnderlying(e.Category, e.Denom, e.Detail)
		if isShare {
			denom, amount = bonded, bondedAmount
		}
		var row Row
		if e.Category == genesisAllocation {
			row = Row{Time: e.Timestamp, Category: genesisAllocation, Direction: "in", Symbol: apiSymbolATOM,
				Denom: apiUatom, Amount: decimal.RequireFromString(e.Amount).Shift(-6), To: e.ToAddr}
		} else {
			row = s.buildRow(chain, meta, e.Timestamp, e.TxHash, e.Category, dir, denom, amount, e.FromAddr, e.ToAddr)
		}
		row.Asset = e.Asset
		if isShare {
			row.Asset = e.Denom
		}
		row.ValidatorAddress = e.ValidatorAddress
		row.ValidatorMoniker = validatorNames[e.ValidatorAddress]
		row.RewardTrigger = e.RewardTrigger
		row.Detail = e.Detail
		markGenesisRow(&row)
		row.MessageID = e.MessageID
		row.SubIndex = e.SubIndex
		if e.ChainID == "" {
			row.txSeq, row.hasTxSeq = input.Exec.txSeq[e.TxHash]
			if mi, ok := input.Exec.msgIndex[e.MessageID]; ok && e.MessageID != 0 {
				row.MessageIndex, row.hasMessageIndex = mi, true
			}
		}
		if e.Category == apiSlashLoss && detailValue(e.Detail, "status") == slashIncomplete {
			row.markSlashIncomplete(detailValue(e.Detail, "slash_note"))
		}
		attachSpamEvidence(&row, e, chain, addr, memos[e.TxHash])
		assignSemanticRecordID(&row, e, chain, addr, semanticSeen)
		row.ChainID = rowChainID(input.stampChain, e.ChainID)
		out = append(out, row)
	}
	implySwapPrices(out)
	for _, f := range fees {
		row := s.buildRow(chain, meta, f.Ts, f.Hash, apiFee, apiOut, f.Denom, f.Amount, addr, "")
		row.ChainID = rowChainID(input.stampChain, f.ChainID)
		if f.ChainID == "" {
			row.txSeq, row.hasTxSeq = input.Exec.txSeq[f.Hash]
		}
		if f.OutcomeUnknown {
			row.markFeeOutcomeUnknown()
		}
		out = append(out, row)
	}
	markOrderUnconfirmed(out)
	return out
}

const priceWarmConcurrency = 16

// prewarmPrices resolves the base denom for every event/fee and fetches their
// USD prices concurrently, populating Oracle.PriceAt's cache before the
// sequential row-building loop reads it. Denom resolution itself (DenomTrace)
// is left sequential: it's a rare path (only unresolved "ibc/<hash>" vouchers
// hit it) with its own cache, so it isn't the bottleneck a busy wallet has.
func (s *Server) prewarmPrices(chain string, events []tax.TaxableEvent, fees []feeRec) {
	type dateKey struct{ denom, date string }
	seen := make(map[dateKey]struct{})
	add := func(denom string, ts time.Time) {
		base, _ := s.resolveBaseDenom(denom)
		seen[dateKey{base, ts.UTC().Format(apiDateLayout)}] = struct{}{}
	}
	for _, e := range events {
		if e.Category == genesisAllocation {
			continue
		}
		if bonded, _, ok := lsmUnderlying(e.Category, e.Denom, e.Detail); ok {
			add(bonded, e.Timestamp)
			continue
		}
		add(e.Denom, e.Timestamp)
	}
	for _, f := range fees {
		add(f.Denom, f.Ts)
	}
	if len(seen) == 0 {
		return
	}

	keys := make(chan dateKey, len(seen))
	for k := range seen {
		keys <- k
	}
	close(keys)

	workers := priceWarmConcurrency
	if len(seen) < workers {
		workers = len(seen)
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for k := range keys {
				s.oracle.PriceAt(chain, k.denom, k.date)
			}
		}()
	}
	wg.Wait()
}

// resolveBaseDenom strips IBC trace prefixes and, for an already-hashed
// voucher the oracle hasn't scraped yet, resolves it via the chain's own IBC
// transfer module (cross-chain IBC, INF-208). Split out of buildRow so a
// pre-pass can resolve every row's base denom once, up front, before
// concurrently pre-warming the price cache (see rowsFor).
func (s *Server) resolveBaseDenom(denom string) (base string, isIBC bool) {
	base, isIBC = ibcBaseDenom(denom)
	if !isIBC && strings.HasPrefix(base, "ibc/") {
		if path, ok := s.oracle.DenomTrace(strings.TrimPrefix(base, "ibc/")); ok {
			if resolved, resolvedIsIBC := ibcBaseDenom(path); resolvedIsIBC {
				base, isIBC = resolved, true
			}
		}
	}
	return base, isIBC
}

// denomLabel is how a report reads a denom: its resolved base, label and
// decimals, and whether that label is an ATOM mismatch or a listed lookalike.
type denomLabel struct {
	base, symbol                                    string
	decimals                                        int
	isIBC, assumed, unverifiedFactory, atomMismatch bool
	lookalike                                       string
	official                                        officialIndex
	// reported is the label the voucher itself carries when that label, not
	// the resolved base's, is what flags it. knownSuspect marks the known spam
	// vouchers, which get no reference price either.
	reported     string
	knownSuspect bool
}

// flagged reports whether a row in this denom carries an asset identity and
// so gets no reference price.
func (l denomLabel) flagged() bool { return l.atomMismatch || l.lookalike != "" || l.knownSuspect }

func (s *Server) labelDenom(chain string, meta map[string]DenomMeta, denom string) denomLabel {
	return s.labelDenomUsing(chain, meta, denom, s.oracle.BankMetaFallback)
}

// labelDenomUsing is labelDenom with a caller-chosen bank metadata fallback.
// Balance warming uses the completed bank listing without a point request for
// every unregistered IBC dust denom, while report rows keep the point fallback.
func (s *Server) labelDenomUsing(chain string, meta map[string]DenomMeta, denom string, bankMeta func(string) (DenomMeta, bool)) denomLabel {
	// IBC voucher denoms arrive as trace paths (e.g. "transfer/channel-0/uatom").
	// Resolve to the underlying base asset so symbol, decimals and price match the
	// native token (uatom that round-trips is still ATOM); keep the raw path.
	var l denomLabel
	l.base, l.isIBC = s.resolveBaseDenom(denom)

	// Decimals resolution: the oracle first, then the chain's own bank module,
	// and only if both miss do we assume 6 (and flag it) rather than silently
	// corrupting the amount (INF-200).
	if m, ok := meta[l.base]; ok {
		l.decimals, l.symbol = m.Decimals, m.Symbol
	} else if m, ok := bankMeta(l.base); ok {
		l.decimals, l.symbol = m.Decimals, m.Symbol
	} else {
		l.decimals, l.symbol, l.assumed = 6, l.base, true
	}
	if l.symbol == "" {
		l.symbol = l.base
	}
	l.unverifiedFactory = isUnverifiedJunoFactoryUatom(chain, denom, l.base)
	l.atomMismatch = chain == apiMainnet && denom != apiUatom && (l.unverifiedFactory || strings.EqualFold(l.symbol, apiSymbolATOM) || l.base == apiUatom)
	l.official = s.officialIndexFor(chain, meta)
	l.lookalike = l.official.lookalikeOf(meta, denom, l.base, l.symbol)
	// A resolved trace labels the voucher by its base. The voucher's own
	// listed label is judged too, so a resolved trace never turns a flagged
	// voucher into an unflagged one.
	l.reported = l.symbol
	if exact, ok := meta[denom]; ok && l.base != denom && exact.Symbol != "" && !strings.EqualFold(exact.Symbol, l.symbol) {
		if !l.atomMismatch && chain == apiMainnet && denom != apiUatom && strings.EqualFold(exact.Symbol, apiSymbolATOM) {
			l.atomMismatch, l.reported = true, exact.Symbol
		}
		if l.lookalike == "" {
			if l.lookalike = l.official.lookalikeOf(meta, denom, l.base, exact.Symbol); l.lookalike != "" && !l.atomMismatch {
				l.reported = exact.Symbol
			}
		}
	}
	l.knownSuspect = chain == apiMainnet && (denom == junoFactoryUatomVoucher || denom == airdrop67Voucher)
	if l.unverifiedFactory && l.lookalike == "" {
		l.lookalike = apiSymbolATOM
	}
	return l
}

func (s *Server) buildRow(chain string, meta map[string]DenomMeta, ts time.Time, hash, category, dir, denom, amountBase, from, to string) Row {
	return s.buildLabelledRow(chain, meta, s.labelDenom(chain, meta, denom), ts, hash, category, dir, denom, amountBase, from, to)
}

// buildLabelledRow is buildRow with the denom's label already made.
func (s *Server) buildLabelledRow(chain string, meta map[string]DenomMeta, l denomLabel, ts time.Time, hash, category, dir, denom, amountBase, from, to string) Row {
	base, isIBC := l.base, l.isIBC
	decimals, symbol, assumed := l.decimals, l.symbol, l.assumed
	unverifiedFactory, atomMismatch := l.unverifiedFactory, l.atomMismatch
	official, lookalike := l.official, l.lookalike
	var identity *AssetIdentity
	if atomMismatch {
		identity = &AssetIdentity{
			ReportedLabel: l.reported, RawDenom: denom, RawAmount: amountBase,
			BaseToken: base, Treatment: apiUnreviewed, Note: "Did not match the official Cosmos Hub ATOM denom. Native ATOM pricing is disabled; user treatment has not been selected.",
		}
	} else if lookalike != "" {
		identity = &AssetIdentity{
			ReportedLabel: l.reported, RawDenom: denom, RawAmount: amountBase,
			BaseToken: lookalikeBase(meta, denom, base), Treatment: apiUnreviewed, Note: "Labelled " + lookalike + " but did not match any listed " + lookalike + " denomination or base. Pricing as " + lookalike + " is disabled; user treatment has not been selected.",
		}
	}
	if unverifiedFactory {
		// Source-chain metadata verifies ATOMREWARDS and its display exponent.
		decimals, assumed, isIBC = 6, false, true
		identity.TokenName = junoFactoryUatomSymbol
		identity.SourceChain = apiJunoChainID
		identity.ChannelPath = "transfer/channel-141/transfer/channel-42"
		identity.BaseToken = junoFactoryUatomBase
	}
	if identity != nil && lookalike != "" {
		identity.ListedLookalike = lookalike
		identity.ExportLabel = official.lookalikeExportLabel(identity.TokenName, denom)
	}
	mismatch := atomMismatch || lookalike != ""
	amt, err := decimal.NewFromString(amountBase)
	if err != nil {
		amt = decimal.Zero
	}
	amt = amt.Shift(int32(-decimals))

	price := decimal.Zero
	priceMissing := false
	oracleSource := ""
	date := ts.UTC().Format(apiDateLayout)
	// ReferencePrice retries the exact voucher when denom-trace resolution
	// changed the lookup key: the oracle may know a price or pinned stablecoin
	// policy for that on-chain denom even when it has no entry for the trace's
	// base denom. A listed Stride voucher then gets the Stride check.
	usdF, source, found, stride := s.oracle.ReferencePrice(chain, base, denom, date)
	if found && !mismatch {
		price = decimal.NewFromFloat(usdF)
		oracleSource = source
	} else {
		priceMissing = true
	}
	return Row{
		Time: ts, Category: category, Direction: dir,
		Symbol: symbol, Denom: denom, Amount: amt,
		PriceUSD: price, ValueUSD: amt.Mul(price),
		From: from, To: to, TxHash: hash, IsIBC: isIBC,
		DecimalsAssumed:         assumed,
		PriceMissing:            priceMissing,
		PriceOracleSource:       oracleSource,
		PriceMarketRejected:     stride.rejected() && !mismatch,
		PriceMarketFlagged:      stride == strideMarketFlagged && !mismatch,
		PriceRedemptionUnproven: stride == strideUnprovenNoMarket && !mismatch,
		AssetIdentity:           identity,
	}
}

// ibcBaseDenom strips leading IBC trace prefixes ("transfer/channel-N/" and
// "<wasm-port>/channel/" pairs) from a voucher denom, returning the underlying
// base denom and whether a prefix was stripped. "transfer/channel-0/uatom" ->
// ("uatom", true); "ibc/HASH" and "uatom" pass through unchanged (false).
func ibcBaseDenom(denom string) (string, bool) {
	// A denom whose first segment is not a transfer port is not a trace path;
	// returning early skips the split for every plain or factory denom.
	if first, _, ok := strings.Cut(denom, "/"); !ok || (first != apiTransfer && !strings.HasPrefix(first, "08-wasm-")) {
		return denom, false
	}
	parts := strings.Split(denom, "/")
	i := 0
	for i+1 < len(parts) && (parts[i] == apiTransfer || strings.HasPrefix(parts[i], "08-wasm-")) {
		i += 2
	}
	if i == 0 {
		return denom, false
	}
	return strings.Join(parts[i:], "/"), true
}

// chainParam maps the chain names a caller may send to the oracle's key.
// The website and the registry name Cosmos Hub "cosmoshub" (chain id
// "cosmoshub-4"); the oracle and the price cache key it "mainnet". Before this
// normaliser a request with chain=cosmoshub priced every row as missing.
func chainParam(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", apiMainnet, apiCosmoshub, apiHubChainID, "cosmos-hub", "cosmos":
		return apiMainnet
	case apiTestnet, apiThetaTestnet001, apiProvider, "provider-testnet", "cosmoshub-testnet":
		return apiTestnet
	}
	return strings.TrimSpace(v)
}

// publicChain is the chain name a response reports. The oracle's key for
// Cosmos Hub is "mainnet"; callers and the website name it "cosmoshub", so
// every JSON body says "cosmoshub" and keeps the oracle key internal. Other
// keys are reported as they are.
func publicChain(chain string) string {
	if chain == apiMainnet {
		return apiCosmoshub
	}
	return chain
}

func def(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func dateParam(v string, fallback time.Time) time.Time {
	if v == "" {
		return fallback
	}
	if t, err := time.Parse(apiDateLayout, v); err == nil {
		return t
	}
	return fallback
}

func withCORS(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}
