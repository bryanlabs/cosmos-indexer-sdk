package taxapi

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// CommissionFlowVersion is an immutable result and its provenance. Separate
// storage leaves all prior published runs and flow rows untouched while a new
// build is being proved. Serving endpoints do not read this table implicitly.
type CommissionFlowVersion struct {
	Version              string `gorm:"primaryKey"`
	Chain                string `gorm:"primaryKey"`
	Validator            string `gorm:"primaryKey"`
	Build                string `gorm:"not null"`
	PrivateProfileSHA256 string
	ComputedAt           time.Time
	RunJSON              string `gorm:"type:jsonb;not null"`
	RowsJSON             string `gorm:"type:jsonb;not null"`
	EvidenceJSON         string `gorm:"type:jsonb;not null"`
}

func (CommissionFlowVersion) TableName() string { return "tax_commission_flow_versions" }

// CommissionFlowGeneration prevents slices with mismatched builds or windows
// from being accepted under the same version name.
type CommissionFlowGeneration struct {
	Version              string `gorm:"primaryKey"`
	Chain                string `gorm:"primaryKey"`
	Build                string `gorm:"not null"`
	PrivateProfileSHA256 string
	FromDay              time.Time `gorm:"type:date;not null"`
	AsOf                 time.Time `gorm:"type:date;not null"`
}

func (CommissionFlowGeneration) TableName() string { return "tax_commission_flow_generations" }

// CommissionFlowBuildOptions pins a whole trace generation to one build and
// one exclusive end date. Versioned saves only INSERT, never UPDATE or DELETE.
type CommissionFlowBuildOptions struct {
	Version    string
	Build      string
	AsOf       time.Time
	ArchiveRPC string
	// ReadSnapshotTimeout overrides only private versioned reads. Zero keeps 30s.
	ReadSnapshotTimeout time.Duration
	PrivateProfile      *CommissionPrivateProfile
	SourceCorrections   *CommissionSourceCorrections
	// MaxHops overrides flowMaxHops. A version traced at another limit names
	// it ("-hops5"), so its rows are never mixed with another limit's.
	MaxHops int
	// Labels adds a private label file's labels for this run. A version that
	// uses one names its digest ("-labels<first 12>").
	Labels *CommissionLabelFile
	// WalletPrefetch is how many wallets one trace may read from the index
	// ahead of its queue. Zero reads each wallet only when the trace asks.
	// Results do not depend on it.
	WalletPrefetch int
	// SharedHistory, when set, shares index reads with every other trace
	// given the same one, in this run or another run of the same process.
	// Results do not depend on it.
	SharedHistory *CommissionSharedHistory
	// DryRunDir, when set, writes each trace's run, rows and evidence to
	// <DryRunDir>/<validator>.json.gz instead of saving the version, so a
	// rule change can be measured on a read-only connection first.
	DryRunDir string
	// StateDir, when set, keeps each passing trace on this private
	// directory and resumes the next run from the latest earlier one, so a
	// daily run reads only the new days. Results do not depend on it.
	StateDir string
	// DryRunKeepState, with DryRunDir and StateDir, keeps each passing
	// trace's state as a stored run would, so a resume proof can make its
	// own prior trace. The dry run still writes nothing to the database.
	DryRunKeepState bool
	// StateAcceptBuilds are earlier builds whose saved traces this build may
	// resume: builds whose rules are the same as this one's.
	StateAcceptBuilds []string
	// AnswersDir, when set, keeps the index answers each trace read on this
	// private directory, one folder per as-of, and reads the unchanged ones
	// of the newest earlier runs there instead of the index. Every trace is
	// still made from From. Results do not depend on it.
	AnswersDir string
	// AnswersVerify reads every reused answer from the index too and fails
	// the trace on the first difference.
	AnswersVerify bool
	// Archive tunes how archive requests are sent. Results do not depend on
	// it.
	Archive CommissionArchiveOptions
}

func (o CommissionFlowBuildOptions) profileSHA() string {
	if o.SourceCorrections != nil {
		b, _ := json.Marshal([]string{o.PrivateProfile.digest, o.SourceCorrections.digest})
		return privateSHA(b)
	}
	if o.PrivateProfile != nil {
		return o.PrivateProfile.digest
	}
	return ""
}

const maxCommissionWalletPrefetch = 64

func (o CommissionFlowBuildOptions) validate() error {
	if o.ReadSnapshotTimeout < 0 {
		return fmt.Errorf("commission read snapshot timeout must not be negative")
	}
	if o.DryRunKeepState && (o.DryRunDir == "" || (o.StateDir == "" && o.AnswersDir == "")) {
		return fmt.Errorf("keeping a dry run's trace state needs a dry-run directory and a state or answers directory")
	}
	if o.AnswersDir != "" && (o.StateDir != "" || o.PrivateProfile == nil) {
		return fmt.Errorf("saved commission answers require a private profile and no trace state directory")
	}
	if o.AnswersVerify && o.AnswersDir == "" {
		return fmt.Errorf("verifying saved commission answers needs their directory")
	}
	if o.WalletPrefetch < 0 || o.WalletPrefetch > maxCommissionWalletPrefetch {
		return fmt.Errorf("commission wallet prefetch must be 0 to %d", maxCommissionWalletPrefetch)
	}
	if err := o.Archive.validate(); err != nil {
		return err
	}
	if (o.Archive != CommissionArchiveOptions{}) && o.ArchiveRPC == "" {
		return fmt.Errorf("commission archive tuning requires an archive")
	}
	if strings.TrimSpace(o.Version) == "" || strings.TrimSpace(o.Build) == "" || o.AsOf.IsZero() {
		return fmt.Errorf("versioned commission output requires version, build and exclusive as-of date")
	}
	if o.PrivateProfile == nil && strings.Contains(o.Version, "-profile") {
		return fmt.Errorf("profile-named generation requires exact private profile")
	}
	if o.PrivateProfile != nil && (!correctionHash(o.PrivateProfile.digest) || !o.AsOf.Equal(o.PrivateProfile.AsOf) || !strings.Contains(o.Version, "-profile"+o.PrivateProfile.digest[:12])) {
		return fmt.Errorf("private profile requires its own immutable version and window")
	}
	if o.SourceCorrections == nil && strings.Contains(o.Version, "-sources") {
		return fmt.Errorf("source-correction generation requires its exact private manifest")
	}
	if p := o.SourceCorrections; p != nil {
		if o.PrivateProfile == nil || !correctionHash(p.digest) || p.BaseProfileSHA256 != o.PrivateProfile.digest || !p.From.Equal(o.PrivateProfile.From) || !p.AsOf.Equal(o.AsOf) || !strings.Contains(o.Version, "-sources"+p.digest[:12]) {
			return fmt.Errorf("native source corrections require an exact separate private generation and window")
		}
	}
	if !o.AsOf.Equal(flowDay(o.AsOf)) {
		return fmt.Errorf("commission as-of must be midnight UTC")
	}
	// The daily prefix is the API's to serve on release acceptance, so only a
	// run on inputs derived from the served ones, keeping its trace and so
	// checking its commission against the withdrawals, may write it. A dry
	// run writes no version and keeps no trace, so it may take the daily
	// name to measure a run exactly as the daily job makes it.
	if strings.HasPrefix(o.Version, flowDailyPrefix) {
		day, ok := dailyVersionDay(o.Version)
		if !ok || !day.Equal(o.AsOf) || (o.StateDir == "" && o.AnswersDir == "") || o.Labels != nil || o.MaxHops != flowDailyHops ||
			o.PrivateProfile == nil || !o.PrivateProfile.daily || o.SourceCorrections == nil || !o.SourceCorrections.daily {
			return fmt.Errorf("a daily commission generation is written only from derived daily inputs with its trace or answers kept")
		}
	}
	if o.MaxHops < 0 || o.MaxHops > flowMaxHopsCeiling {
		return fmt.Errorf("commission hop limit must be between 1 and %d", flowMaxHopsCeiling)
	}
	if o.Labels == nil && strings.Contains(o.Version, "-labels") {
		return fmt.Errorf("label-named generation requires its exact label file")
	}
	if o.Labels != nil && (o.PrivateProfile == nil || !correctionHash(o.Labels.digest) || !strings.Contains(o.Version, "-labels"+o.Labels.digest[:12])) {
		return fmt.Errorf("a label file requires a private generation whose version names it")
	}
	if o.MaxHops == 0 && strings.Contains(o.Version, "-hops") {
		return fmt.Errorf("hop-named generation requires its hop limit")
	}
	if o.MaxHops != 0 && !strings.Contains(o.Version, fmt.Sprintf("-hops%d", o.MaxHops)+"-") && !strings.HasSuffix(o.Version, fmt.Sprintf("-hops%d", o.MaxHops)) {
		return fmt.Errorf("a hop limit other than the default requires its own version naming it")
	}
	return nil
}

// CommissionFlowHoldingSource identifies the exact holding read. Archive hashes
// link to retained response bytes for this wallet at the recorded height.
type CommissionFlowHoldingSource struct {
	Kind          string
	Height        int64
	ReceiptHashes []string `json:",omitempty"`
}

// CommissionFlowWalletEvidence preserves the closing comparison for each
// private traced wallet so source gaps can be investigated without retracing.
// These records never become serving balances or repair the source ledger.
type CommissionFlowWalletEvidence struct {
	Address             string
	Hop                 int
	Since               time.Time
	OpeningKnown        bool
	OpeningSource       CommissionFlowHoldingSource
	ClosingSource       CommissionFlowHoldingSource
	ClosingDay          time.Time
	ActualLiquidBase    string
	ActualStakedBase    map[string]string
	ActualUnbondingBase map[string]string
	SimulatedBase       string
	DriftBase           string
	Overdraw            map[string]string
}

func commissionFlowWalletEvidence(w *flowWallet, actual flowHoldings, day time.Time) CommissionFlowWalletEvidence {
	e := CommissionFlowWalletEvidence{
		Address: w.Addr, Hop: w.Hop, Since: w.Since, OpeningKnown: w.Known,
		ClosingDay: day, ActualLiquidBase: actual.Liquid.String(),
		ActualStakedBase: map[string]string{}, ActualUnbondingBase: map[string]string{},
		SimulatedBase: w.simulated().String(), DriftBase: w.simulated().Sub(actual.total()).String(),
		Overdraw: map[string]string{},
	}
	for k, v := range actual.Staked {
		e.ActualStakedBase[k] = v.String()
	}
	for k, v := range actual.Unbonding {
		e.ActualUnbondingBase[k] = v.String()
	}
	for r, name := range flowRuleNames {
		e.Overdraw[name] = w.Overdraw[r].String()
	}
	return e
}

// CommissionFlowReadPrefix records discovery order, not completed financial proof.
type CommissionFlowReadPrefix struct {
	Address string
	Since   time.Time
	Hop     int
}

type CommissionFlowEvidence struct {
	ReadFailure             *CommissionReadFailure         `json:",omitempty"`
	ReadPrefix              []CommissionFlowReadPrefix     `json:",omitempty"`
	Wallets                 []CommissionFlowWalletEvidence `json:",omitempty"`
	Labels                  []AddressLabel
	Channels                map[string]string
	Archive                 []FlowArchiveReceipt
	PrivateProjections      []CommissionPrivateProjectionReceipt       `json:",omitempty"`
	PrivateProfile          *CommissionPrivateProfileEvidence          `json:",omitempty"`
	SourceCorrectionReads   []CommissionSourceCorrectionReceipt        `json:",omitempty"`
	SourceCorrectionProfile *CommissionSourceCorrectionProfileEvidence `json:",omitempty"`
	// MaxHops is the hop limit the trace ran at, when not the default.
	MaxHops int `json:",omitempty"`
	// LabelFile is the digest of the private label file the run added.
	LabelFile string `json:",omitempty"`
	// Resume says whether the trace resumed a saved one, and the digest of
	// the trace it saved for the next run.
	Resume *CommissionFlowResumeEvidence `json:",omitempty"`
	// Stops names, for every amount that left the traced wallets to a stop,
	// the wallet it stopped at, its class and the hop it left from.
	Stops []CommissionFlowStopEvidence `json:",omitempty"`
}

// CommissionFlowStopEvidence is one FlowStopKey of a private trace.
type CommissionFlowStopEvidence struct {
	Rule       string
	Class      string
	Detail     string `json:",omitempty"`
	From       string
	To         string
	Hop        int
	AmountBase string
}

func commissionFlowStopEvidence(stops map[FlowStopKey]decimal.Decimal) []CommissionFlowStopEvidence {
	out := make([]CommissionFlowStopEvidence, 0, len(stops))
	for k, v := range stops {
		if v.IsPositive() {
			out = append(out, CommissionFlowStopEvidence{Rule: flowRuleNames[k.Rule], Class: k.Class, Detail: k.Detail, From: k.From, To: k.To, Hop: k.Hop, AmountBase: v.String()})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Rule != b.Rule {
			return a.Rule < b.Rule
		}
		if a.Class != b.Class {
			return a.Class < b.Class
		}
		if a.To != b.To {
			return a.To < b.To
		}
		if a.From != b.From {
			return a.From < b.From
		}
		if a.Detail != b.Detail {
			return a.Detail < b.Detail
		}
		return a.Hop < b.Hop
	})
	return out
}

func (e *CommissionFlowEvidence) retainReadFailure(err error, order []*flowWallet) {
	if !errors.As(err, &e.ReadFailure) {
		return
	}
	for _, w := range order {
		e.ReadPrefix = append(e.ReadPrefix, CommissionFlowReadPrefix{Address: w.Addr, Since: w.Since, Hop: w.Hop})
	}
}

// evidenceLabel is label as a private run's evidence keeps it: one this run
// made carries the run's as-of, so two runs of the same inputs keep the same
// evidence.
func (l *dbFlowLoader) evidenceLabel(label AddressLabel) AddressLabel {
	if !l.labelsAt.IsZero() && !label.CreatedAt.Before(l.labelsSince) {
		label.CreatedAt = l.labelsAt
	}
	return label
}

func (l *dbFlowLoader) evidence() CommissionFlowEvidence {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := CommissionFlowEvidence{Channels: map[string]string{}}
	if l.s.privateProjectionReceipts != nil {
		e.PrivateProjections = l.s.privateProjectionReceipts.receipts()
	}
	if l.s.sourceCorrectionReceipts != nil {
		e.SourceCorrectionReads = l.s.sourceCorrectionReceipts.receipts()
	}
	for _, label := range l.labels {
		e.Labels = append(e.Labels, l.evidenceLabel(label))
	}
	for _, label := range l.wide {
		e.Labels = append(e.Labels, l.evidenceLabel(label))
	}
	for key, chain := range l.chans {
		e.Channels[key] = chain
	}
	sort.Slice(e.Labels, func(i, j int) bool {
		if e.Labels[i].Address != e.Labels[j].Address {
			return e.Labels[i].Address < e.Labels[j].Address
		}
		return e.Labels[i].Kind < e.Labels[j].Kind
	})
	return e
}

func (s *Server) saveCommissionFlowVersion(o CommissionFlowBuildOptions, run CommissionFlowRun, rows []CommissionFlow, evidence ...CommissionFlowEvidence) error {
	if err := o.validate(); err != nil {
		return err
	}
	if !run.AsOf.Equal(o.AsOf.AddDate(0, 0, -1)) {
		return fmt.Errorf("commission result date differs from version date")
	}
	if rows == nil {
		rows = []CommissionFlow{}
	}
	r, err := json.Marshal(run)
	if err != nil {
		return err
	}
	f, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	e := CommissionFlowEvidence{}
	if len(evidence) == 1 {
		e = evidence[0]
	}
	if len(evidence) > 1 {
		return fmt.Errorf("only one evidence set is allowed")
	}
	if o.PrivateProfile != nil {
		p := o.PrivateProfile
		guard := &Server{db: s.db, readOnlyLedger: true, privateReadSnapshotTimeout: o.ReadSnapshotTimeout, commissionPrivateProfile: p}
		if err := guard.withReadSnapshot(func(*Server) error { return nil }); err != nil {
			return err
		}
		e.PrivateProfile = &CommissionPrivateProfileEvidence{ProfileSHA256: p.digest, SourceSHA256: p.SourceSHA256, ParserSHA256: p.ParserSHA256, EconomicProofSHA256: p.EconomicProofSHA256}
	}
	if p := o.SourceCorrections; p != nil {
		for _, r := range e.SourceCorrectionReads {
			if r.ProfileSHA256 != p.digest {
				return fmt.Errorf("native correction receipt belongs to another profile")
			}
		}
		e.SourceCorrectionProfile = &CommissionSourceCorrectionProfileEvidence{ProfileSHA256: p.digest, BaseProfileSHA256: p.BaseProfileSHA256, FiveAuthoritySHA256: p.FiveAuthoritySHA256, SevenAuthoritySHA256: p.SevenAuthoritySHA256, SixAuthoritySHA256: p.SixAuthoritySHA256, NormalizerSHA256: p.NormalizerSHA256}
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	snapshot := CommissionFlowVersion{Version: o.Version, Chain: run.Chain, Validator: run.Validator, Build: o.Build, PrivateProfileSHA256: o.profileSHA(), ComputedAt: run.ComputedAt, RunJSON: string(r), RowsJSON: string(f), EvidenceJSON: string(b)}
	if err := captureCommissionFlowPayload(os.Getenv("COSMOS_TAX_COMMISSION_CAPTURE_DIR"), snapshot); err != nil {
		return err
	}
	// Create is intentionally not an upsert: even a retry must not change
	// evidence already stored under this version and validator.
	return s.db.Session(&gorm.Session{Logger: logger.Discard}).Transaction(func(tx *gorm.DB) error {
		generation := CommissionFlowGeneration{Version: o.Version, Chain: run.Chain, Build: o.Build, PrivateProfileSHA256: o.profileSHA(), FromDay: run.FromDay, AsOf: run.AsOf}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&generation).Error; err != nil {
			return err
		}
		var stored CommissionFlowGeneration
		if err := tx.Where("version = ? AND chain = ?", o.Version, run.Chain).First(&stored).Error; err != nil {
			return err
		}
		if stored.PrivateProfileSHA256 != generation.PrivateProfileSHA256 || stored.Build != generation.Build || !stored.FromDay.Equal(generation.FromDay) || !stored.AsOf.Equal(generation.AsOf) {
			return fmt.Errorf("commission output version already belongs to a different build or window")
		}
		if err := storeCommissionFlowPayloads(tx, &snapshot); err != nil {
			return err
		}
		return tx.Create(&snapshot).Error
	})
}

// reuseCommissionFlowVersion makes interrupted batches resumable without
// replacing a snapshot. Failed snapshots require a new version, not an upsert.
func (s *Server) reuseCommissionFlowVersion(o CommissionFlowBuildOptions, chain, validator string, from time.Time) (bool, error) {
	var snapshot CommissionFlowVersion
	err := s.db.Where("version = ? AND chain = ? AND validator = ?", o.Version, chain, validator).Take(&snapshot).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if isPayloadMarker(snapshot.RunJSON) {
		var run bytes.Buffer
		if err := s.ReadCommissionFlowPayload(snapshot, "run", &run); err != nil {
			return false, err
		}
		snapshot.RunJSON = run.String()
	}
	if err := reusableCommissionFlowVersion(snapshot, o, chain, validator, from); err != nil {
		return false, err
	}
	for _, field := range []string{"rows", "evidence"} {
		value, _ := payloadField(&snapshot, field)
		if isPayloadMarker(*value) {
			if err := s.ReadCommissionFlowPayload(snapshot, field, io.Discard); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func reusableCommissionFlowVersion(snapshot CommissionFlowVersion, o CommissionFlowBuildOptions, chain, validator string, from time.Time) error {
	var run CommissionFlowRun
	if err := json.Unmarshal([]byte(snapshot.RunJSON), &run); err != nil {
		return fmt.Errorf("invalid immutable commission result")
	}
	if snapshot.PrivateProfileSHA256 != o.profileSHA() || snapshot.Build != o.Build || snapshot.Version != o.Version || snapshot.Chain != chain || snapshot.Validator != validator || run.Chain != chain || run.Validator != validator || !run.FromDay.Equal(from) || !run.AsOf.Equal(o.AsOf.AddDate(0, 0, -1)) {
		return fmt.Errorf("immutable commission result has a different build or window")
	}
	switch run.Status {
	case flowStatusOK, flowStatusReconciled, flowStatusDrift:
		return nil
	default:
		return fmt.Errorf("immutable failed commission result requires a new output version")
	}
}

func CommissionFlowVersionsMigrate(db *gorm.DB) error {
	return db.AutoMigrate(&CommissionFlowGeneration{}, &CommissionFlowVersion{}, &CommissionFlowPayload{}, &CommissionFlowPayloadChunk{})
}

// writeCommissionFlowDryRun writes one dry-run trace as gzip JSON, readable
// only by the run's user. It never touches the database.
func writeCommissionFlowDryRun(dir string, run CommissionFlowRun, rows []CommissionFlow, evidence CommissionFlowEvidence) error {
	path := filepath.Join(dir, run.Validator+".json.gz")
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("dry-run output %s already exists; use a new directory", path)
	}
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	z := gzip.NewWriter(f)
	err = json.NewEncoder(z).Encode(struct {
		Run      CommissionFlowRun
		Rows     []CommissionFlow
		Evidence CommissionFlowEvidence
	}{run, rows, evidence})
	if cerr := z.Close(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
