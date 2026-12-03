package taxapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
		rows = append(rows, row{ver(d), "sha256:b", profile})
	}
	// A version stored under two profiles is not served; nor a malformed one.
	rows = append(rows, row{ver(19), "sha256:b", profile[:12] + strings.Repeat("d", 52)}, row{ver(17), "sha256:b", strings.Repeat("d", 64)}, row{"ops818-daily-junk", "sha256:b", profile})
	all := dailySources(rows)
	require.Len(t, all, 19)
	got, older := splitOlderDaily(all)
	require.Len(t, got, flowDailyServed)
	require.Len(t, older, 5)
	require.Equal(t, ver(18), got[0].Version)
	require.Equal(t, "2026-11-30", got[0].AsOf)
	require.Equal(t, ver(5), got[len(got)-1].Version)
	require.Equal(t, ver(4), older[0].Version, "older generations stay for validators no recent one serves")
	for _, s := range all {
		require.True(t, s.Daily && s.Ops847 && s.HotWallet)
		require.Equal(t, flowServedHops, s.Hops)
		require.Equal(t, profile, s.Profile)
		require.Equal(t, flowCorrectedFrom, s.FromDay)
	}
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
	}{{v, "sha256:b", strings.Repeat("c", 64)}})[0]
	row := func(run CommissionFlowRun) flowVersionRow {
		r, _ := json.Marshal(run)
		f, _ := json.Marshal(rows)
		return flowVersionRow{Version: v, Chain: apiMainnet, Validator: "v", Build: "sha256:b", PrivateProfileSHA256: strings.Repeat("c", 64), RunJSON: string(r), RowsJSON: string(f)}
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
