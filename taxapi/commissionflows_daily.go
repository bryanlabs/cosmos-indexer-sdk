package taxapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// A daily commission generation extends the served OPS-847 generation to a
// later as-of: the same authz projection and native source corrections, with
// only their as-of (and the corrections' link to the profile) moved. It is
// derived only from the served inputs pinned here, so a daily build's rows
// carry the served rules.
const (
	CommissionDailyBaseProfile     = "53da2904e3a6893e92745b1db9766b356da09042f52ec5384d0beb11a46aa913"
	CommissionDailyBaseCorrections = "ade534f8e5f78bd9dc9c52945d0116059e36496d3a4394f09143a3670c659f6b"
	flowDailyPrefix                = "ops818-daily-"
	flowDailyHops                  = 10
)

// The base digests a derivation checks; tests swap in their fixtures'.
var flowDailyBaseProfile, flowDailyBaseCorrections = CommissionDailyBaseProfile, CommissionDailyBaseCorrections

// CommissionDailyInputs are one day's derived private inputs.
type CommissionDailyInputs struct {
	Version     string
	Profile     *CommissionPrivateProfile
	Corrections *CommissionSourceCorrections
}

// DeriveCommissionDailyInputs writes the profile and corrections for asOf
// (exclusive) into outDir, derived from the served base files, and loads
// them back through the normal checks.
func DeriveCommissionDailyInputs(baseProfile, baseCorrections string, asOf time.Time, outDir string) (CommissionDailyInputs, error) {
	if !asOf.Equal(flowDay(asOf)) || asOf.Before(privateProfileFirstAsOf) {
		return CommissionDailyInputs{}, fmt.Errorf("daily commission as-of must be a midnight UTC on or after %s", privateProfileFirstAsOf.Format(time.DateOnly))
	}
	if st, err := os.Stat(outDir); err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return CommissionDailyInputs{}, fmt.Errorf("daily commission input directory must exist and be private")
	}
	base, err := LoadCommissionPrivateProfile(baseProfile, flowDailyBaseProfile)
	if err != nil {
		return CommissionDailyInputs{}, err
	}
	if _, err := LoadCommissionSourceCorrections(baseCorrections, flowDailyBaseCorrections); err != nil {
		return CommissionDailyInputs{}, err
	}
	at, _ := json.Marshal(asOf.UTC().Format(time.RFC3339))
	profile, err := withJSONFields(baseProfile, map[string]json.RawMessage{"as_of": at})
	if err != nil {
		return CommissionDailyInputs{}, err
	}
	profileSHA := privateSHA(profile)
	link, _ := json.Marshal(profileSHA)
	corrections, err := withJSONFields(baseCorrections, map[string]json.RawMessage{"as_of": at, "base_profile_sha256": link})
	if err != nil {
		return CommissionDailyInputs{}, err
	}
	correctionsSHA := privateSHA(corrections)
	day := asOf.Format(time.DateOnly)
	profilePath := filepath.Join(outDir, "profile-"+day+".json")
	correctionsPath := filepath.Join(outDir, "source-corrections-"+day+".json")
	for path, b := range map[string][]byte{profilePath: profile, correctionsPath: corrections} {
		if err := writePrivateFile(path, b); err != nil {
			return CommissionDailyInputs{}, err
		}
	}
	p, err := LoadCommissionPrivateProfile(profilePath, profileSHA)
	if err != nil {
		return CommissionDailyInputs{}, err
	}
	c, err := LoadCommissionSourceCorrections(correctionsPath, correctionsSHA)
	if err != nil {
		return CommissionDailyInputs{}, err
	}
	if !p.From.Equal(base.From) || !c.From.Equal(base.From) {
		return CommissionDailyInputs{}, fmt.Errorf("daily commission inputs start mismatch")
	}
	p.daily, c.daily = true, true
	return CommissionDailyInputs{Version: commissionDailyVersion(asOf, profileSHA, correctionsSHA), Profile: p, Corrections: c}, nil
}

func commissionDailyVersion(asOf time.Time, profileSHA, correctionsSHA string) string {
	return fmt.Sprintf("%s%s-profile%s-sources%s-hops%d", flowDailyPrefix, asOf.Format("20060102"), profileSHA[:12], correctionsSHA[:12], flowDailyHops)
}

// withJSONFields returns the JSON object in path with fields replaced; the
// other fields keep their exact bytes.
func withJSONFields(path string, fields map[string]json.RawMessage) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("daily commission base input decode failed")
	}
	for k, v := range fields {
		if _, ok := m[k]; !ok {
			return nil, fmt.Errorf("daily commission base input has no %s", k)
		}
		m[k] = v
	}
	return json.Marshal(m)
}

// writePrivateFile writes b to path, or checks that an earlier run of the same
// day wrote the same bytes.
func writePrivateFile(path string, b []byte) error {
	if old, err := os.ReadFile(path); err == nil {
		if privateSHA(old) != privateSHA(b) {
			return fmt.Errorf("daily commission input %s differs from the one already written", filepath.Base(path))
		}
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	// Link, not rename, so a concurrent run's file is never replaced; the
	// loser checks the winner wrote the same bytes.
	if err := os.Link(f.Name(), path); errors.Is(err, os.ErrExist) {
		old, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if privateSHA(old) != privateSHA(b) {
			return fmt.Errorf("daily commission input %s differs from the one already written", filepath.Base(path))
		}
		return nil
	} else if err != nil {
		return err
	}
	return nil
}

// flowDailyBuilds are the collector builds whose daily generations the API
// serves: 2deef8a4, the INF-777 sharded full trace that wrote the
// 2026-12-04 generation for every commission validator, and 9cd23655, the
// sharded full trace the cosmos-tax-sdk-flows-daily CronJob ran on
// 2026-12-05 and 2026-12-06, and 47c6c5b2, the hardened sharded full trace
// (3caf4bc) it runs from 2026-12-07, faed4a0a, the resume-ready build
// (e3850f0) it ran from 2026-12-11, and 2aef279b, the resume with stop
// facts kept in the trace state (10be414) it runs after. d4d6cd63 (d2da0f6)
// never ran: its resume proof failed and 2aef279b replaced it. The boot and resume builds are not listed: their 2026-12-03
// generation holds only an error row, and 9ae78a1 (6a497e5a) wrote a
// 2026-12-05 generation from an unproven resume that must never be served.
// Each daily version is written by exactly one build.
var flowDailyBuilds = []string{
	"sha256:2deef8a4dd88f6a911b26b340ba5b25ef8657625fa54c351b60e095a0569d3b2",
	"sha256:9cd23655d606a2b1ec7cf53c55f8c9c1d910237663e01679fefa802a93a49868",
	"sha256:47c6c5b21ee34ff1e6d1cb4ab6456c67f8c9e0f4a74913ef9943c864f1c5a636",
	"sha256:faed4a0a41627a41c9804de789dcfe4a82b8cc6656fd4dba2a7a196bf113a3b6",
	"sha256:2aef279b966a90ae32c6cdc68568a20a3b425eaaf74d6f56a8e2e7a5706f53fa",
}

// flowDailyBuild reports whether build is one whose daily generations are
// served.
func flowDailyBuild(build string) bool {
	for _, b := range flowDailyBuilds {
		if b == build {
			return true
		}
	}
	return false
}

// flowDailyServed is how many of the latest daily generations are read
// whole, newest first, so a validator whose latest day failed keeps its last
// accepted one. Older generations are read only for a validator none of
// these serves (acceptOlderDaily).
const flowDailyServed = 14

// splitOlderDaily keeps the newest flowDailyServed daily generations in
// sources and returns the older ones apart, newest first.
func splitOlderDaily(sources []commissionServingSource) ([]commissionServingSource, []commissionServingSource) {
	var keep, older []commissionServingSource
	n := 0
	for _, src := range sources {
		if src.Daily {
			if n++; n > flowDailyServed {
				older = append(older, src)
				continue
			}
		}
		keep = append(keep, src)
	}
	return keep, older
}

// acceptOlderDaily serves each validator with an older daily row and no
// accepted recent one from its newest accepted older daily generation, so a run of
// failed days never hands it back to a standing collection.
func (s *Server) acceptOlderDaily(chain, validator string, older []commissionServingSource, out map[string]servedCommissionFlow) error {
	if len(older) == 0 {
		return nil
	}
	rank := map[string]int{}
	versions := make([]string, len(older))
	for i, src := range older {
		versions[i] = src.Version
		rank[src.Version] = i
	}
	q := s.db.Table(flowVersionsTable).Distinct("validator").Where("version IN ? AND chain = ?", versions, chain)
	if validator != "" {
		q = q.Where("validator = ?", validator)
	}
	var names []string
	if err := q.Pluck("validator", &names).Error; err != nil {
		return err
	}
	sort.Strings(names)
	for _, v := range names {
		if _, done := out[v]; done {
			continue
		}
		var have []string
		if err := s.db.Table(flowVersionsTable).Where("version IN ? AND chain = ? AND validator = ?", versions, chain, v).Pluck("version", &have).Error; err != nil {
			return err
		}
		sort.Slice(have, func(i, j int) bool { return rank[have[i]] < rank[have[j]] })
		for _, ver := range have {
			var row flowVersionRow
			if err := s.db.Table(flowVersionsTable).Select(flowVersionColumns).Where("version = ? AND chain = ? AND validator = ?", ver, chain, v).Scan(&row).Error; err != nil {
				return err
			}
			s.inlineFlowPayloads(&row)
			if served, ok := acceptFlowVersion(older[rank[ver]], row, chain); ok {
				out[v] = served
				break
			}
		}
	}
	return nil
}

// dailyServingSources lists every daily generation, newest first.
// Each version is written by one listed build under one profile (the
// generation registry refuses another), read here from its rows. A version
// whose rows name an unlisted build, two builds or two profiles is not
// served.
func (s *Server) dailyServingSources(chain string) ([]commissionServingSource, error) {
	if len(flowDailyBuilds) == 0 {
		return nil, nil
	}
	var rows []struct {
		Version              string
		Build                string
		PrivateProfileSHA256 string
	}
	if err := s.db.Table(flowVersionsTable).Distinct("version", "build", "private_profile_sha256").
		Where("version >= ? AND version < ? AND chain = ?", flowDailyPrefix, strings.TrimSuffix(flowDailyPrefix, "-")+".", chain).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	return dailySources(rows), nil
}

func dailySources(rows []struct {
	Version              string
	Build                string
	PrivateProfileSHA256 string
}) []commissionServingSource {
	type gen struct {
		src    commissionServingSource
		day    time.Time
		seen   int
		usable bool
	}
	byVersion := map[string]*gen{}
	for _, r := range rows {
		day, ok := dailyVersionDay(r.Version)
		if !ok {
			continue
		}
		// Every (build, profile) a version's rows name counts, well formed
		// or not, so a stray tuple withholds the version rather than hiding
		// behind the good one. The stored profile digest covers the profile
		// and the source corrections together (profileSHA), so it is not
		// the profile digest the version name carries.
		g := byVersion[r.Version]
		if g == nil {
			g = &gen{day: day, src: commissionServingSource{Version: r.Version, Build: r.Build, Profile: r.PrivateProfileSHA256, FromDay: flowCorrectedFrom, AsOf: flowDateText(day.AddDate(0, 0, -1)), Hops: flowServedHops, Ops847: true, HotWallet: true, Daily: true}}
			byVersion[r.Version] = g
		}
		g.seen++
		g.usable = correctionHash(r.PrivateProfileSHA256) && flowDailyBuild(r.Build)
	}
	var gens []*gen
	for _, g := range byVersion {
		if g.seen == 1 && g.usable {
			gens = append(gens, g)
		}
	}
	sort.Slice(gens, func(i, j int) bool {
		if !gens[i].day.Equal(gens[j].day) {
			return gens[i].day.After(gens[j].day)
		}
		return gens[i].src.Version < gens[j].src.Version
	})
	out := make([]commissionServingSource, len(gens))
	for i, g := range gens {
		out[i] = g.src
	}
	return out
}

// dailyVersionDay is the exclusive as-of a daily version names; the version
// must be exactly what commissionDailyVersion makes.
func dailyVersionDay(v string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(v, flowDailyPrefix)
	if !ok || len(rest) < 8 {
		return time.Time{}, false
	}
	day, err := time.Parse("20060102", rest[:8])
	if err != nil || day.Before(privateProfileFirstAsOf) {
		return time.Time{}, false
	}
	var profile, sources string
	if _, err := fmt.Sscanf(rest[8:], "-profile%12s-sources%12s", &profile, &sources); err != nil || commissionDailyVersion(day, profile+strings.Repeat("0", 52), sources+strings.Repeat("0", 52)) != v {
		return time.Time{}, false
	}
	return day, true
}

// flowReleaseAccepted applies release acceptance to a stored run and its
// rows: no reason, nothing unresolved or opened unknown, drift and each
// rule's overdraw within the reconcile tolerance for its wallets, and each
// rule's fates summing to the commission of every month (within one base
// unit in each month, for rounding). The collector has already checked the commission
// against the indexed withdrawals before storing a daily run.
func flowReleaseAccepted(run CommissionFlowRun, rows []CommissionFlow) bool {
	if run.Reason != "" || run.Unresolved != 0 || run.OpeningUnknown != 0 {
		return false
	}
	tolerance := flowDriftTolerance.Mul(decimal.NewFromInt(int64(run.Wallets)))
	drift, err := decimal.NewFromString(run.DriftBase)
	if err != nil || drift.Abs().GreaterThan(tolerance) {
		return false
	}
	var overdraw map[string]string
	if json.Unmarshal([]byte(run.Overdraw), &overdraw) != nil {
		return false
	}
	for _, v := range overdraw {
		d, err := decimal.NewFromString(v)
		if err != nil || d.GreaterThan(tolerance) {
			return false
		}
	}
	var commission map[string]string
	if json.Unmarshal([]byte(run.Commission), &commission) != nil {
		return false
	}
	want := map[string]decimal.Decimal{}
	for m, v := range commission {
		d, err := decimal.NewFromString(v)
		if err != nil {
			return false
		}
		want[m] = d
	}
	got := map[[2]string]decimal.Decimal{}
	for _, f := range rows {
		d, err := decimal.NewFromString(f.AmountBase)
		if err != nil {
			return false
		}
		got[[2]string{f.Rule, f.Month}] = got[[2]string{f.Rule, f.Month}].Add(d)
	}
	for _, rule := range flowRuleNames {
		months := map[string]bool{}
		for m := range want {
			months[m] = true
		}
		for k := range got {
			if k[0] == rule {
				months[k[1]] = true
			}
		}
		for m := range months {
			if got[[2]string{rule, m}].Sub(want[m]).Abs().GreaterThan(decimal.NewFromInt(1)) {
				return false
			}
		}
	}
	return true
}
