package taxapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func dailyBaseFixture(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	profile, err := json.Marshal(map[string]any{"schema": "commission-readonly-authz-projection-v1", "source_sha256": privateSourceSealSHA, "parser_sha256": privateParserSourceSHA, "economic_proof_sha256": privateEconomicProofSHA, "from": "2024-03-21T00:00:00Z", "as_of": "2026-11-13T00:00:00Z"})
	require.NoError(t, err)
	corrections, err := json.Marshal(correctionTestManifest(t))
	require.NoError(t, err)
	p, c := filepath.Join(dir, "profile.json"), filepath.Join(dir, "corrections.json")
	require.NoError(t, os.WriteFile(p, profile, 0o600))
	require.NoError(t, os.WriteFile(c, corrections, 0o600))
	oldP, oldC := flowDailyBaseProfile, flowDailyBaseCorrections
	flowDailyBaseProfile, flowDailyBaseCorrections = privateSHA(profile), privateSHA(corrections)
	t.Cleanup(func() { flowDailyBaseProfile, flowDailyBaseCorrections = oldP, oldC })
	return p, c
}

func TestDeriveCommissionDailyInputs(t *testing.T) {
	baseP, baseC := dailyBaseFixture(t)
	out := filepath.Join(t.TempDir(), "daily")
	require.NoError(t, os.Mkdir(out, 0o700))
	asOf := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	d, err := DeriveCommissionDailyInputs(baseP, baseC, asOf, out)
	require.NoError(t, err)
	require.True(t, d.Profile.AsOf.Equal(asOf))
	require.True(t, d.Corrections.AsOf.Equal(asOf))
	require.Equal(t, d.Profile.digest, d.Corrections.BaseProfileSHA256)
	require.Equal(t, commissionDailyVersion(asOf, d.Profile.digest, d.Corrections.digest), d.Version)
	day, ok := dailyVersionDay(d.Version)
	require.True(t, ok)
	require.True(t, day.Equal(asOf))

	// The options a daily run builds pass the version checks, and the rules
	// its saved trace carries match every other day's.
	o := CommissionFlowBuildOptions{Version: d.Version, Build: "sha256:x", AsOf: asOf, PrivateProfile: d.Profile, SourceCorrections: d.Corrections, MaxHops: flowDailyHops, StateDir: t.TempDir()}
	require.NoError(t, o.validate())
	// The daily prefix is refused without a kept trace, or for inputs loaded
	// by hand rather than derived, even with the same bytes.
	noState := o
	noState.StateDir = ""
	require.Error(t, noState.validate())
	// A dry run of the daily generation is measured with its state read
	// but not kept; without a state directory it is refused alike.
	dry := o
	dry.DryRunDir = t.TempDir()
	require.NoError(t, dry.validate())
	// A proof's own prior keeps its state, only as a dry run with a state
	// directory.
	keep := dry
	keep.DryRunKeepState = true
	require.NoError(t, keep.validate())
	keep.DryRunDir = ""
	require.Error(t, keep.validate())
	dry.StateDir = ""
	require.Error(t, dry.validate())
	manual := o
	manual.PrivateProfile, err = LoadCommissionPrivateProfile(filepath.Join(out, "profile-2026-12-03.json"), d.Profile.digest)
	require.NoError(t, err)
	manual.SourceCorrections, err = LoadCommissionSourceCorrections(filepath.Join(out, "source-corrections-2026-12-03.json"), d.Corrections.digest)
	require.NoError(t, err)
	require.Error(t, manual.validate())
	d2, err := DeriveCommissionDailyInputs(baseP, baseC, asOf.AddDate(0, 0, 1), out)
	require.NoError(t, err)
	o2 := o
	o2.PrivateProfile, o2.SourceCorrections, o2.AsOf = d2.Profile, d2.Corrections, asOf.AddDate(0, 0, 1)
	require.Equal(t, commissionStateRules(o, d.Profile.From), commissionStateRules(o2, d.Profile.From))

	// Only fields named change; everything else keeps its bytes.
	var base, got map[string]json.RawMessage
	b, _ := os.ReadFile(baseC)
	require.NoError(t, json.Unmarshal(b, &base))
	b, _ = os.ReadFile(filepath.Join(out, "source-corrections-2026-12-03.json"))
	require.NoError(t, json.Unmarshal(b, &got))
	for k, v := range base {
		if k != "as_of" && k != "base_profile_sha256" {
			require.JSONEq(t, string(v), string(got[k]), k)
		}
	}

	// A rerun of the same day reuses its files; other base files, an earlier
	// day or a shared directory are refused.
	again, err := DeriveCommissionDailyInputs(baseP, baseC, asOf, out)
	require.NoError(t, err)
	require.Equal(t, d.Version, again.Version)
	_, err = DeriveCommissionDailyInputs(baseP, baseC, time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC), out)
	require.Error(t, err)
	good := flowDailyBaseCorrections
	flowDailyBaseCorrections = strings.Repeat("0", 64)
	_, err = DeriveCommissionDailyInputs(baseP, baseC, asOf, out)
	require.Error(t, err)
	flowDailyBaseCorrections = good
	shared := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.Mkdir(shared, 0o755))
	_, err = DeriveCommissionDailyInputs(baseP, baseC, asOf, shared)
	require.ErrorContains(t, err, "must exist and be private")
	require.NoError(t, os.Chmod(shared, 0o700))
	_, err = DeriveCommissionDailyInputs(baseP, baseC, asOf, shared)
	require.NoError(t, err)
}

func TestDailyInputsConcurrentWriters(t *testing.T) {
	baseP, baseC := dailyBaseFixture(t)
	out := filepath.Join(t.TempDir(), "daily")
	require.NoError(t, os.Mkdir(out, 0o700))
	asOf := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	errs := make(chan error, 16)
	for i := 0; i < cap(errs); i++ {
		go func() {
			_, err := DeriveCommissionDailyInputs(baseP, baseC, asOf, out)
			errs <- err
		}()
	}
	for i := 0; i < cap(errs); i++ {
		require.NoError(t, <-errs)
	}
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Len(t, entries, 2, "no temporary files are left")
}

func TestDailyVersionDayExact(t *testing.T) {
	asOf := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	v := commissionDailyVersion(asOf, strings.Repeat("a", 64), strings.Repeat("b", 64))
	require.Equal(t, "ops818-daily-20261203-profileaaaaaaaaaaaa-sourcesbbbbbbbbbbbb-hops10", v)
	for _, bad := range []string{v + "-x", strings.Replace(v, "hops10", "hops7", 1), strings.Replace(v, "20261203", "20261112", 1), strings.Replace(v, "20261203", "2026120x", 1), "ops818-daily-", "ops847-rerun-cd2864b-" + flowOps847Suffix} {
		_, ok := dailyVersionDay(bad)
		require.False(t, ok, bad)
	}
}

func TestDailySourcesNewestFirst(t *testing.T) {
	type row = struct {
		Version              string
		Build                string
		PrivateProfileSHA256 string
	}
	ver := func(day int) string {
		return commissionDailyVersion(time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC).AddDate(0, 0, day), strings.Repeat("c", 64), strings.Repeat("b", 64))
	}
	profile := strings.Repeat("c", 64)
	var rows []row
	for d := 0; d < 20; d++ {
		rows = append(rows, row{ver(d), flowDailyBuilds[0], profile})
	}
	// A version stored under two profiles is not served, nor one with a
	// malformed profile beside its good one; a malformed version is skipped.
	rows = append(rows, row{ver(19), flowDailyBuilds[0], profile[:12] + strings.Repeat("d", 52)}, row{ver(17), flowDailyBuilds[0], strings.Repeat("d", 64)}, row{ver(16), flowDailyBuilds[0], ""}, row{"ops818-daily-junk", flowDailyBuilds[0], profile})
	all := dailySources(rows)
	require.Len(t, all, 17)
	got, older := splitOlderDaily(all)
	require.Len(t, got, flowDailyServed)
	require.Len(t, older, 3)
	require.Equal(t, ver(18), got[0].Version)
	require.Equal(t, "2026-11-30", got[0].AsOf)
	require.Equal(t, ver(15), got[1].Version)
	require.Equal(t, ver(3), got[len(got)-1].Version)
	require.Equal(t, ver(2), older[0].Version, "older generations stay for validators no recent one serves")
	for _, s := range all {
		require.True(t, s.Daily && s.Ops847 && s.HotWallet)
		require.Equal(t, flowServedHops, s.Hops)
		require.Equal(t, profile, s.Profile)
		require.Equal(t, flowCorrectedFrom, s.FromDay)
	}
}

// The 2026-12-04 daily version is written by the INF-777 full trace and later
// days by the sharded CronJob build: each is served under its own build,
// newest first. A version naming an unlisted build (the dead first 712ef71
// image, the unproven 9ae78a1 resume) or two builds is not served.
func TestDailySourcesAcrossCollectorBuilds(t *testing.T) {
	type row = struct {
		Version              string
		Build                string
		PrivateProfileSHA256 string
	}
	const (
		fulltrace = "sha256:2deef8a4dd88f6a911b26b340ba5b25ef8657625fa54c351b60e095a0569d3b2"
		sharded   = "sha256:9cd23655d606a2b1ec7cf53c55f8c9c1d910237663e01679fefa802a93a49868"
		hardened  = "sha256:47c6c5b21ee34ff1e6d1cb4ab6456c67f8c9e0f4a74913ef9943c864f1c5a636"
		dead      = "sha256:4b23a76884c887eac3f3fa7eab61a93017754501af59e3b3d63b2445eb957d9b"
	)
	require.True(t, flowDailyBuild(fulltrace) && flowDailyBuild(sharded) && flowDailyBuild(hardened))
	for _, never := range []string{
		"sha256:6a497e5acf0175a577c944f9ed4488cbee6eae717f9511c72b0d7f0a546273fc",
		"sha256:d34effb8f5e61b029f12715cda1cea74b02ba9decfdea1e9bceef11d1ab8c707",
		"sha256:796551388f8341ce4b0d3036d7dd150f13591649a6de9a45921fd6dbe9783d6e",
		"sha256:e0f54c248bb4f800c96a9f137333c6f39974d5c79a17b424d1cf6d432f9bb988",
	} {
		require.False(t, flowDailyBuild(never), never)
	}
	require.False(t, flowDailyBuild(dead))
	// The collector stores the digest of the profile and the corrections
	// together (profileSHA), not the profile digest the version names.
	named, corrections := strings.Repeat("c", 64), strings.Repeat("b", 64)
	both, err := json.Marshal([]string{named, corrections})
	require.NoError(t, err)
	profile := privateSHA(both)
	require.NotEqual(t, named[:12], profile[:12])
	ver := func(day int) string {
		return commissionDailyVersion(time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC), named, corrections)
	}
	got := dailySources([]row{{ver(4), fulltrace, profile}, {ver(5), sharded, profile}, {ver(6), sharded, profile}, {ver(7), hardened, profile}})
	require.Len(t, got, 4)
	require.Equal(t, []string{ver(7), ver(6), ver(5), ver(4)}, []string{got[0].Version, got[1].Version, got[2].Version, got[3].Version})
	require.Equal(t, []string{hardened, sharded, sharded, fulltrace}, []string{got[0].Build, got[1].Build, got[2].Build, got[3].Build})

	for name, rows := range map[string][]row{
		"unknown build":        {{ver(5), dead, profile}},
		"placeholder build":    {{ver(5), "sha256:b", profile}},
		"two listed builds":    {{ver(5), fulltrace, profile}, {ver(5), sharded, profile}},
		"listed and unlisted":  {{ver(5), sharded, profile}, {ver(5), dead, profile}},
		"unlisted then listed": {{ver(5), dead, profile}, {ver(5), sharded, profile}},
		"listed and malformed": {{ver(5), sharded, profile}, {ver(5), dead, ""}},
		"malformed profile":    {{ver(5), sharded, "x"}},
	} {
		require.Empty(t, dailySources(rows), name)
	}

	// A row is served only from its own version's build.
	run, rows := acceptedDailyFixture()
	run.FromDay, run.AsOf = time.Date(2024, 3, 21, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	src := dailySources([]row{{ver(5), sharded, profile}})[0]
	r, _ := json.Marshal(run)
	f, _ := json.Marshal(rows)
	stored := flowVersionRow{Version: ver(5), Chain: apiMainnet, Validator: "v", Build: sharded, PrivateProfileSHA256: profile, RunJSON: string(r), RowsJSON: string(f)}
	_, ok := acceptFlowVersion(src, stored, apiMainnet)
	require.True(t, ok)
	stored.Build = fulltrace
	_, ok = acceptFlowVersion(src, stored, apiMainnet)
	require.False(t, ok, "a row stored by another build is not served under this version")

	// A cached result is keyed by the older generations too.
	recent := []string{ver(6)}
	require.NotEqual(t, flowServingKey(recent, got[1:]), flowServingKey(recent, got[2:]))
	require.NotEqual(t, flowServingKey(recent, nil), flowServingKey(append(recent, ver(5)), nil))
}

func acceptedDailyFixture() (CommissionFlowRun, []CommissionFlow) {
	run := CommissionFlowRun{Chain: apiMainnet, Validator: "v", Status: flowStatusReconciled, Wallets: 3, DriftBase: "2000000", Overdraw: `{"fifo":"0","pro_rata":"3000000"}`, Commission: `{"2026-11":"100","2026-12":"50"}`}
	rows := []CommissionFlow{
		{Chain: apiMainnet, Validator: "v", Rule: "fifo", Month: "2026-11", AmountBase: "60"},
		{Chain: apiMainnet, Validator: "v", Rule: "fifo", Month: "2026-11", AmountBase: "40"},
		{Chain: apiMainnet, Validator: "v", Rule: "fifo", Month: "2026-12", AmountBase: "51"},
		{Chain: apiMainnet, Validator: "v", Rule: "pro_rata", Month: "2026-11", AmountBase: "100"},
		{Chain: apiMainnet, Validator: "v", Rule: "pro_rata", Month: "2026-12", AmountBase: "50"},
	}
	return run, rows
}

func TestFlowReleaseAccepted(t *testing.T) {
	run, rows := acceptedDailyFixture()
	require.True(t, flowReleaseAccepted(run, rows))
	for name, change := range map[string]func(*CommissionFlowRun, *[]CommissionFlow){
		"reason":     func(r *CommissionFlowRun, _ *[]CommissionFlow) { r.Reason = "x" },
		"unresolved": func(r *CommissionFlowRun, _ *[]CommissionFlow) { r.Unresolved = 1 },
		"opening":    func(r *CommissionFlowRun, _ *[]CommissionFlow) { r.OpeningUnknown = 1 },
		"drift":      func(r *CommissionFlowRun, _ *[]CommissionFlow) { r.DriftBase = "3000001" },
		"overdraw":   func(r *CommissionFlowRun, _ *[]CommissionFlow) { r.Overdraw = `{"fifo":"3000001","pro_rata":"0"}` },
		"fates off":  func(_ *CommissionFlowRun, f *[]CommissionFlow) { (*f)[0].AmountBase = "57" },
		"missing month": func(_ *CommissionFlowRun, f *[]CommissionFlow) {
			*f = (*f)[:4]
		},
		"extra month": func(_ *CommissionFlowRun, f *[]CommissionFlow) {
			*f = append(*f, CommissionFlow{Rule: "pro_rata", Month: "2026-10", AmountBase: "5"})
		},
		"bad amount": func(_ *CommissionFlowRun, f *[]CommissionFlow) { (*f)[0].AmountBase = "x" },
		// December's exact sum lends November no rounding allowance.
		"two units in one month": func(_ *CommissionFlowRun, f *[]CommissionFlow) {
			(*f)[0].AmountBase, (*f)[2].AmountBase = "62", "50"
		},
	} {
		r := run
		f := append([]CommissionFlow(nil), rows...)
		change(&r, &f)
		require.False(t, flowReleaseAccepted(r, f), name)
	}
}

func TestAcceptFlowVersionDaily(t *testing.T) {
	run, rows := acceptedDailyFixture()
	asOf := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	run.FromDay, run.AsOf = time.Date(2024, 3, 21, 0, 0, 0, 0, time.UTC), asOf.AddDate(0, 0, -1)
	v := commissionDailyVersion(asOf, strings.Repeat("c", 64), strings.Repeat("b", 64))
	src := dailySources([]struct {
		Version              string
		Build                string
		PrivateProfileSHA256 string
	}{{v, flowDailyBuilds[0], strings.Repeat("c", 64)}})[0]
	row := func(run CommissionFlowRun) flowVersionRow {
		r, _ := json.Marshal(run)
		f, _ := json.Marshal(rows)
		return flowVersionRow{Version: v, Chain: apiMainnet, Validator: "v", Build: flowDailyBuilds[0], PrivateProfileSHA256: strings.Repeat("c", 64), RunJSON: string(r), RowsJSON: string(f)}
	}
	served, ok := acceptFlowVersion(src, row(run), apiMainnet)
	require.True(t, ok)
	require.Equal(t, flowServedRules, served.rules())
	drifted := run
	drifted.Status = flowStatusDrift
	_, ok = acceptFlowVersion(src, row(drifted), apiMainnet)
	require.False(t, ok, "a daily row in drift is not served")
	over := run
	over.Overdraw = `{"fifo":"9000000","pro_rata":"0"}`
	_, ok = acceptFlowVersion(src, row(over), apiMainnet)
	require.False(t, ok, "a daily row failing acceptance is not served")
	// The same row in a standing source is served as before.
	standing := src
	standing.Daily = false
	_, ok = acceptFlowVersion(standing, row(over), apiMainnet)
	require.True(t, ok)
}

func TestCompareCommissionMonths(t *testing.T) {
	type m = struct {
		Month  string
		Amount decimal.Decimal
	}
	traced := map[string]decimal.Decimal{"2026-11": decimal.NewFromInt(100), "2026-12": decimal.NewFromInt(50)}
	require.NoError(t, compareCommissionMonths(traced, []m{{"2026-11", decimal.NewFromInt(100)}, {"2026-12", decimal.NewFromInt(50)}}))
	require.Error(t, compareCommissionMonths(traced, []m{{"2026-11", decimal.NewFromInt(100)}, {"2026-12", decimal.NewFromInt(51)}}))
	require.Error(t, compareCommissionMonths(traced, []m{{"2026-11", decimal.NewFromInt(100)}}))
	require.Error(t, compareCommissionMonths(traced, []m{{"2026-11", decimal.NewFromInt(100)}, {"2026-12", decimal.NewFromInt(50)}, {"2026-10", decimal.NewFromInt(1)}}))
}

// A private run's evidence stamps the labels it made with its as-of, so two
// runs of the same inputs keep the same bytes; labels read from the index
// keep their own time.
func TestFlowEvidenceLabelTimes(t *testing.T) {
	since := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	stored := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	l := &dbFlowLoader{s: &Server{}, mu: &sync.Mutex{}, labelsSince: since, labelsAt: asOf,
		labels: map[string]AddressLabel{"a": {Address: "a", CreatedAt: stored}, "b": {Address: "b", CreatedAt: since.Add(time.Hour)}},
		wide:   map[string]AddressLabel{"c": {Address: "c", CreatedAt: since}}}
	got := map[string]time.Time{}
	for _, lab := range l.evidence().Labels {
		got[lab.Address] = lab.CreatedAt
	}
	require.Equal(t, map[string]time.Time{"a": stored, "b": asOf, "c": asOf}, got)
	l.labelsAt = time.Time{}
	for _, lab := range l.evidence().Labels {
		if lab.Address == "b" {
			require.Equal(t, since.Add(time.Hour), lab.CreatedAt, "a public run keeps the time")
		}
	}
}
