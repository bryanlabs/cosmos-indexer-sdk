package taxapi

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func genesisPGFixture(t *testing.T) (*Server, string, string) {
	t.Helper()
	s := refundCachePGFixture(t)
	schema := legacyTestSchema(t, s)
	addr := genesisTestWallet(1)
	// file_coins already includes coins delegated by a genesis transaction.
	// Vesting fields constrain the same holdings, they are not additive.
	legacyExec(t, s, schema,
		`ALTER TABLE L.genesis_accounts ADD COLUMN file_coins numeric, ADD COLUMN original_vesting numeric, ADD COLUMN delegated_free numeric, ADD COLUMN delegated_vesting numeric`,
		fmt.Sprintf(`INSERT INTO L.genesis_accounts VALUES ('cosmoshub-1','%s',6000000,3000000,1000000,'continuous_vesting',9000000,8000000,0,3000000), ('cosmoshub-2','%s',99000000,0,0,'base',99000000,0,0,0), ('cosmoshub-3','%s',99000000,0,0,'base',99000000,0,0,0)`, addr, addr, addr),
		fmt.Sprintf(`INSERT INTO L.taxable_events (chain_id,height,phase,tx_index,msg_index,sub_index,category,amount,denom,to_addr,from_addr,"timestamp",tx_hash) VALUES
   ('cosmoshub-1',0,0,0,0,0,'transfer','6000000','uatom','%s','','2019-03-13T23:00:00Z',''),
   ('cosmoshub-2',0,0,0,0,0,'transfer','99000000','uatom','%s','','2019-04-22T17:00:00Z',''),
   ('cosmoshub-3',0,0,0,0,0,'transfer','99000000','uatom','%s','','2019-12-11T16:11:34Z',''),
   ('cosmoshub-1',5,2,0,0,0,'transfer','2000000','uatom','merchant','%s','2019-04-05T00:00:00Z','AA05'),
   ('cosmoshub-3',4,2,0,0,0,'transfer','3000000','uatom','merchant','%s','2020-01-01T01:00:00Z','CC04')`, addr, addr, addr, addr, addr),
		`UPDATE L.eras SET published = true`,
	)
	for _, day := range []string{"2019-04-05", "2020-01-01", "2020-12-31"} {
		s.oracle.prices[apiMainnet+"|"+apiUatom+"|"+day] = priceCacheEntry{usd: 4, found: true, cached: nowUTC()}
	}
	return s, schema, addr
}

func genesisCSV(t *testing.T, body string) []map[string]string {
	t.Helper()
	records, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	require.NoError(t, err)
	require.NotEmpty(t, records)
	out := []map[string]string{}
	for _, values := range records[1:] {
		row := map[string]string{}
		for i, value := range values {
			row[records[0][i]] = value
		}
		out = append(out, row)
	}
	return out
}

func genesisRequest(address string, d AssetDecisions) string {
	q := url.Values{"address": {address}, "chain": {"mainnet"}, "start": {"2019-01-01"}, "end": {"2021-01-01"}}
	if d != nil {
		b, _ := json.Marshal(d)
		q.Set(apiAssetDecisions, string(b))
	}
	return q.Encode()
}

func TestGenesisSourceEligibilityPostgres(t *testing.T) {
	s, schema, addr := genesisPGFixture(t)
	for _, update := range []string{"kind='module'", "kind='base',liquid=0,delegated=0,unbonding=0"} {
		require.NoError(t, s.db.Exec(fmt.Sprintf(`UPDATE %s.genesis_accounts SET %s WHERE chain_id='cosmoshub-1'`, schema, update)).Error)
		e, err := s.legacyGenesisAllocation(s.legacyEras(apiMainnet), addr)
		require.NoError(t, err)
		require.Nil(t, e)
	}
	for _, update := range []string{"liquid=-1", "liquid=NULL", "liquid=1,delegated=NULL"} {
		require.NoError(t, s.db.Exec(fmt.Sprintf(`UPDATE %s.genesis_accounts SET kind='base',%s WHERE chain_id='cosmoshub-1'`, schema, update)).Error)
		_, err := s.legacyGenesisAllocation(s.legacyEras(apiMainnet), addr)
		require.Error(t, err, "corrupt source must fail closed")
	}
}

func TestGenesisDecisionExistenceUsesInputSnapshotPostgres(t *testing.T) {
	s, schema, addr := genesisPGFixture(t)
	d := genesisTestDecisions(t, addr, `{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"1"}`)
	end, _ := time.Parse(apiDateLayout, "2021-01-01")
	before, err := s.readReportInput(apiMainnet, []string{addr}, time.Time{}, end, false)
	require.NoError(t, err)
	require.NoError(t, s.db.Exec(fmt.Sprintf(`DELETE FROM %s.genesis_accounts WHERE chain_id='cosmoshub-1'`, schema)).Error)
	_, err = s.reviewedInputRows(apiMainnet, []string{addr}, before, d, false)
	require.NoError(t, err, "a materialized read retains its own snapshot facts")
	after, err := s.readReportInput(apiMainnet, []string{addr}, time.Time{}, end, false)
	require.NoError(t, err)
	_, err = s.reviewedInputRows(apiMainnet, []string{addr}, after, d, false)
	require.Error(t, err, "stale decisions cannot become idle after a source disappears before computation")
}

func TestGenesisRoutesPostgres(t *testing.T) {
	s, _, addr := genesisPGFixture(t)
	preset := genesisTestDecisions(t, addr, `{"mode":"override","acquired_date":"2017-04-06","unit_value_usd":"0.10"}`)
	for _, decided := range []bool{false, true} {
		t.Run(fmt.Sprint("decided=", decided), func(t *testing.T) {
			var d AssetDecisions
			if decided {
				d = preset
			}
			query := genesisRequest(addr, d)
			get := func(route, suffix string) string {
				rr := legacyGet(t, s, route+"?"+query+suffix)
				require.Equal(t, 200, rr.Code, "route %s", route)
				return rr.Body.String()
			}
			rows := genesisCSV(t, get("/events", "&format=generic"))
			require.Len(t, rows, 3, "one opening and two spends, no restart restatements")
			opening := rows[0]
			require.Equal(t, genesisAllocation, opening["category"])
			require.Equal(t, "10", opening["amount"])
			require.Equal(t, "false", opening["taxable"])
			require.Equal(t, "0", opening["value_usd"])
			if decided {
				require.Equal(t, "1", opening["manual_cost_basis_usd"])
				require.Equal(t, "2017-04-06", opening["manual_acquired_date"])
			} else {
				require.Empty(t, opening["manual_cost_basis_usd"])
			}
			preview := genesisCSV(t, get("/events", "&format=cryptotaxcalculator&preview=1"))
			require.Len(t, preview, 3)
			require.Equal(t, genesisAllocation, preview[0]["Category"])
			require.Equal(t, "false", preview[0]["Taxable"])
			require.Contains(t, preview[0]["Detail"], "opening_lot")
			for _, format := range []string{apiKoinly, apiCointracker, apiCoinledger, apiSumm, apiCryptotaxcalculator, apiCryptio} {
				exported := genesisCSV(t, get("/events", "&format="+format))
				require.Len(t, exported, 2, format)
			}
			form := genesisCSV(t, get("/8949", ""))
			require.Len(t, form, 2)
			if decided {
				require.Equal(t, "0.30", form[1]["Cost basis (USD)"])
				require.Equal(t, "II (long-term)", form[1]["Part"])
				require.Equal(t, "04/06/2017", form[1]["Date acquired"])
			} else {
				require.Equal(t, "true", form[1]["Basis unknown"])
				require.Equal(t, apiVariousDates, form[1]["Date acquired"])
			}
			// Reading a later tax year must replay the opening and the prior spend,
			// but must not emit the earlier disposal again.
			later := strings.Replace(query, "start=2019-01-01", "start=2020-01-01", 1)
			rr := legacyGet(t, s, "/8949?"+later)
			require.Equal(t, 200, rr.Code)
			laterForm := genesisCSV(t, rr.Body.String())
			require.Len(t, laterForm, 1)
			require.Equal(t, form[1]["Cost basis (USD)"], laterForm[0]["Cost basis (USD)"])
			require.NotContains(t, get("/income", ""), genesisAllocation)
			require.Contains(t, get("/income", ""), "TOTAL")
			var schedule map[string]any
			require.NoError(t, json.Unmarshal([]byte(get("/schedule-d", "")), &schedule))
			journal := get("/journal", "&format=csv")
			require.Contains(t, journal, "opening lot, not income")
			if decided {
				require.Contains(t, journal, "Opening Equity: Genesis Allocation")
				require.Contains(t, journal, "acquired_date=2017-04-06")
			} else {
				require.Contains(t, journal, "basis unknown")
			}
			var positions struct {
				Positions []Position `json:"positions"`
			}
			require.NoError(t, json.Unmarshal([]byte(get("/positions", "&date=2020-12-31")), &positions))
			require.Len(t, positions.Positions, 1)
			require.Equal(t, "5", positions.Positions[0].Quantity.String())
			if decided {
				require.Equal(t, "0.5", positions.Positions[0].CostBasisUSD.String())
				require.Equal(t, "2017-04-06", positions.Positions[0].OldestLot)
			} else {
				require.Equal(t, "5", positions.Positions[0].BasisUnknownQty.String())
				require.Empty(t, positions.Positions[0].OldestLot)
			}
			// Optional genesis review is discoverable for a later period, yet is not
			// an identity/semantic obligation and never prevents a download.
			reviewRR := legacyGet(t, s, "/asset-review?"+later)
			require.Equal(t, 200, reviewRR.Code)
			var review struct {
				Pending     int             `json:"pending"`
				Allocations []GenesisReview `json:"genesis_allocations"`
				Groups      []GenesisGroup  `json:"genesis_groups"`
				Unmatched   []string        `json:"unmatched_decision_keys"`
			}
			require.NoError(t, json.Unmarshal(reviewRR.Body.Bytes(), &review))
			require.Zero(t, review.Pending)
			require.Len(t, review.Allocations, 1)
			require.Equal(t, !decided, review.Allocations[0].Pending)
			require.Len(t, review.Groups, 1)
			require.Len(t, review.Groups[0].Items, 1)
			require.Empty(t, review.Unmatched)
			if decided {
				require.Equal(t, "1", review.Allocations[0].Decision.CostBasisUSD)
				require.True(t, review.Allocations[0].Decision.AppliedFrom == DecisionKeyGenesisPrefix+addr)
			}
		})
	}
}

func waitGenesisJob(t *testing.T, s *Server, addr string, d AssetDecisions) *ReportJob {
	t.Helper()
	start, _ := time.Parse(apiDateLayout, "2019-01-01")
	end, _ := time.Parse(apiDateLayout, "2021-01-01")
	var job *ReportJob
	require.Eventually(t, func() bool {
		var err error
		job, err = s.getOrStartReportJob(apiMainnet, []string{addr}, start, end, "2019-01-01", "2021-01-01", apiCryptotaxcalculator, false, d, nil)
		require.NoError(t, err)
		require.NotEqual(t, ReportJobFailed, job.Status)
		return job.Status == ReportJobReady
	}, 5*time.Second, 10*time.Millisecond)
	return job
}

func TestGenesisJobsEvidenceAndWindowsPostgres(t *testing.T) {
	s, schema, addr := genesisPGFixture(t)
	d := genesisTestDecisions(t, addr, `{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"1"}`)
	undecided := waitGenesisJob(t, s, addr, nil)
	decided := waitGenesisJob(t, s, addr, d)
	require.NotEqual(t, undecided.ID, decided.ID)
	require.NotEqual(t, undecided.CSV, decided.CSV)
	require.Contains(t, decided.CSV, "user_supplied")
	require.Contains(t, undecided.CSV, "unknown")
	require.Len(t, genesisCSV(t, decided.CSV), 3)
	rr := legacyGet(t, s, "/report-job?"+genesisRequest(addr, d)+"&format=cryptotaxcalculator")
	require.Equal(t, 200, rr.Code)
	var body struct {
		CSV    string `json:"csv"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Equal(t, ReportJobReady, body.Status)
	require.True(t, body.CSV == decided.CSV, "HTTP preview must use the same decisions and rows")
	again := waitGenesisJob(t, s, addr, nil)
	require.Equal(t, undecided.ID, again.ID)
	require.Equal(t, undecided.CSV, again.CSV)
	require.Empty(t, decided.EvidenceCheck, "legacy source tables are not journaled, always do a full check")
	start, _ := time.Parse(apiDateLayout, "2019-01-01")
	end, _ := time.Parse(apiDateLayout, "2021-01-01")
	review, err := s.readReviewWindows(apiMainnet, []string{addr}, start, end, d)
	require.NoError(t, err)
	require.Len(t, genesisReviews(review.Rows), 1)
	require.True(t, review.Used[DecisionKeyGenesisPrefix+addr])
	// The legacy stamp stays unchanged: exact account facts must still change
	// the fingerprint and the ready preview, not cross-contaminate its cache.
	before := decided.ReviewFingerprint
	require.NoError(t, s.db.Exec(fmt.Sprintf(`UPDATE %s.genesis_accounts SET liquid=7000000 WHERE chain_id='cosmoshub-1'`, schema)).Error)
	next := waitGenesisJob(t, s, addr, d)
	require.NotEqual(t, before, next.ReviewFingerprint)
	require.Equal(t, "11", genesisCSV(t, next.CSV)[0]["Base Amount"])
	// An out-of-period valid key is accepted and explicitly listed as idle.
	rows, _, unmatched, err := s.assetReviewRows(apiMainnet, []string{addr}, time.Time{}, start, d)
	require.NoError(t, err)
	require.Empty(t, genesisReviews(rows))
	require.Len(t, unmatched, 1)
	require.True(t, unmatched[0] == DecisionKeyGenesisPrefix+addr)
	require.NoError(t, s.RefreshLegacyEras(context.Background()))
}

func TestGenesisPriorBasisReviewsAreVisibleAndConsistentPostgres(t *testing.T) {
	s, schema, addr := genesisPGFixture(t)
	legacyExec(t, s, schema, fmt.Sprintf(`INSERT INTO L.taxable_events (chain_id,height,phase,tx_index,msg_index,sub_index,category,amount,denom,to_addr,reward_trigger,"timestamp") VALUES ('cosmoshub-1',6,2,0,0,0,'income','1000000','uatom','%s','unknown_claim','2019-04-10T00:00:00Z')`, addr))
	d := genesisTestDecisions(t, addr, `{"mode":"override","acquired_date":"2017-04-06","unit_value_usd":"0.10"}`)
	query := strings.Replace(genesisRequest(addr, d), "start=2019-01-01", "start=2020-01-01", 1)
	rr := legacyGet(t, s, "/asset-review?"+query)
	require.Equal(t, 409, rr.Code)
	var body struct {
		Semantic  []Row           `json:"semantic_reviews"`
		Readiness ReportReadiness `json:"readiness"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Len(t, body.Semantic, 1)
	require.Equal(t, 2019, body.Semantic[0].Time.Year(), "the older basis-affecting review must be discoverable")
	require.False(t, body.Readiness.ExportReady)
	for _, route := range []string{"/8949", "/schedule-d", "/events"} {
		rr := legacyGet(t, s, route+"?"+query+"&format=generic")
		require.Equal(t, 409, rr.Code, route)
	}
	start, _ := time.Parse(apiDateLayout, "2020-01-01")
	end, _ := time.Parse(apiDateLayout, "2021-01-01")
	var job *ReportJob
	require.Eventually(t, func() bool {
		var err error
		job, err = s.getOrStartReportJob(apiMainnet, []string{addr}, start, end, "2020-01-01", "2021-01-01", apiCryptotaxcalculator, false, d, nil)
		require.NoError(t, err)
		require.NotEqual(t, ReportJobFailed, job.Status)
		return job.Status == ReportJobReady
	}, 5*time.Second, 10*time.Millisecond)
	var ready ReportReadiness
	require.NoError(t, json.Unmarshal([]byte(job.ReadinessJSON), &ready))
	require.False(t, ready.ExportReady)
	require.Len(t, genesisCSV(t, job.CSV), 1, "preview rows stay period-local while readiness includes basis history")
	d[body.Semantic[0].SemanticRecordID] = AssetDecision{Classification: ClassExclude}
	query = strings.Replace(genesisRequest(addr, d), "start=2019-01-01", "start=2020-01-01", 1)
	for _, route := range []string{"/asset-review", "/8949", "/schedule-d", "/events"} {
		rr := legacyGet(t, s, route+"?"+query+"&format=generic")
		require.Equal(t, 200, rr.Code, route)
		if route == "/events" {
			require.Len(t, genesisCSV(t, rr.Body.String()), 1)
		}
	}
}

func TestGenesisMyStakingAcceptsRequestedWalletSetPostgres(t *testing.T) {
	s, schema, a := genesisPGFixture(t)
	b := genesisTestWallet(2)
	legacyExec(t, s, schema, fmt.Sprintf(`INSERT INTO L.genesis_accounts (chain_id,address,liquid,delegated,unbonding,kind) VALUES ('cosmoshub-1','%s',1000000,0,0,'base')`, b))
	d := AssetDecisions{}
	for _, addr := range []string{a, b} {
		d[DecisionKeyGenesisPrefix+addr] = AssetDecision{Mode: AssetDecisionOverride, AcquiredDate: "2017-04-06", CostBasisUSD: "0"}
	}
	q, err := url.ParseQuery(genesisRequest(a, d))
	require.NoError(t, err)
	for _, repeated := range []bool{false, true} {
		if repeated {
			q[apiAddress] = []string{a, b}
		} else {
			q.Set(apiAddress, a+","+b)
		}
		rr := legacyGet(t, s, "/staking/my-staking?"+q.Encode())
		require.Equal(t, 200, rr.Code, "all requested wallets must share decision validation")
	}
}

func TestGenesisBalancesRemainPhysicalPostgres(t *testing.T) {
	s, schema, addr := genesisPGFixture(t)
	legacyExec(t, s, schema, fmt.Sprintf(`INSERT INTO L.balance_days VALUES ('cosmoshub-3','%s','2020-12-31',6,'{"liquid":{"uatom":"5000000"}}')`, addr),
		fmt.Sprintf(`INSERT INTO L.reconciliation VALUES ('cosmoshub-3','%s','liquid','closed')`, addr))
	d := genesisTestDecisions(t, addr, `{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"1"}`)
	plain := legacyGet(t, s, "/balance-statement?"+genesisRequest(addr, nil)+"&dates=2020-12-31")
	decided := legacyGet(t, s, "/balance-statement?"+genesisRequest(addr, d)+"&dates=2020-12-31")
	require.Equal(t, 200, plain.Code)
	require.Equal(t, 200, decided.Code)
	require.True(t, plain.Body.String() == decided.Body.String(), "basis must not change physical balances or reference market values")
	require.Contains(t, plain.Body.String(), `"total":5`)
}

func TestGenesisInvalidScopeAndStaleRoutesPostgres(t *testing.T) {
	s, schema, addr := genesisPGFixture(t)
	good := AssetDecision{Mode: AssetDecisionOverride, AcquiredDate: "2017-04-06", CostBasisUSD: "0"}
	routes := []string{"/events", "/asset-review", "/report-job", "/positions", "/journal", "/8949", "/schedule-d", "/income", "/balance-statement"}
	check := func(d AssetDecisions) {
		t.Helper()
		for _, route := range routes {
			rr := legacyGet(t, s, route+"?"+genesisRequest(addr, d))
			require.Equal(t, 400, rr.Code, "route %s must reject invalid genesis instructions", route)
		}
	}
	check(AssetDecisions{DecisionKeyGenesisPrefix + genesisTestWallet(2): good})
	require.NoError(t, s.db.Exec(fmt.Sprintf(`DELETE FROM %s.genesis_accounts WHERE chain_id='cosmoshub-1'`, schema)).Error)
	check(AssetDecisions{DecisionKeyGenesisPrefix + addr: good})
	legacyExec(t, s, schema, `UPDATE L.eras SET published=false WHERE era=1`)
	check(AssetDecisions{DecisionKeyGenesisPrefix + addr: good})
	// Unpublished Hub 1 must not query or inject any opening allocation.
	require.NoError(t, s.db.Exec(fmt.Sprintf(`DROP TABLE %s.genesis_accounts`, schema)).Error)
	rr := legacyGet(t, s, "/events?"+genesisRequest(addr, nil)+"&format=generic")
	require.Equal(t, 200, rr.Code)
	require.NotContains(t, rr.Body.String(), genesisAllocation)
}
