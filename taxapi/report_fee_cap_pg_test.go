package taxapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Fees count against twice the row cap, over all the report's wallets.
func TestReportRowCapCountsFeesPostgres(t *testing.T) {
	s := NewServer(feeGrantReportDB(t), nil, DefaultNativeAsset)
	start, mid, end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	fees := func(rowCap int64, from, to time.Time, addrs ...string) (int, error) {
		s.SetReportRowCap(rowCap)
		in, err := s.readReportInput(apiMainnet, addrs, from, to, false)
		n := 0
		for _, w := range in.Wallets {
			n += len(w.Fees)
		}
		return n, err
	}
	// The granter has four fees in the year and the signer one.
	for _, c := range []struct {
		rowCap int64
		addrs  []string
		want   int
	}{
		{0, []string{grantGranter, grantSigner}, 5},
		{1, []string{grantGranter}, -1},
		{2, []string{grantGranter}, 4},
		{2, []string{grantGranter, grantSigner}, -1},
		{2, []string{grantSigner, grantGranter}, -1},
		{3, []string{grantGranter, grantSigner}, 5},
		{1, []string{grantSigner, grantBystand}, 2},
	} {
		got, err := fees(c.rowCap, start, end, c.addrs...)
		if c.want < 0 {
			require.Equal(t, reportTooLarge{Limit: c.rowCap * reportRowsPerCap}, err, "%+v", c)
			continue
		}
		require.NoError(t, err, "%+v", c)
		require.Equal(t, c.want, got, "%+v", c)
	}
	// The same wallet over a shorter period is under the cap.
	all, err := fees(0, start, end, grantGranter)
	require.NoError(t, err)
	early, err := fees(0, start, mid, grantGranter)
	require.NoError(t, err)
	require.Less(t, early, all)
	_, err = fees(1, start, mid, grantGranter)
	require.NoError(t, err)

	// Commission flows are read outside the API's reports and stay whole.
	s.SetReportRowCap(1)
	in, err := s.readCurrentChainInput(apiMainnet, []string{grantSigner}, start, end)
	require.NoError(t, err)
	require.Len(t, in.Wallets[0].Fees, 6)
}

// Running out of time on a wallet with more fees than the budget is its size.
// On any other wallet it stays a timeout.
func TestReportFeeDeadlineOverTheCapIsTooLargePostgres(t *testing.T) {
	start, end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for rowCap, tooLarge := range map[int64]bool{0: false, 1: true, 100: false} {
		// A cancelled read drops the connection, and the temporary tables with it.
		db := feeGrantReportDB(t)
		for _, q := range []string{
			`CREATE FUNCTION pg_temp.slow_fee(numeric) RETURNS numeric LANGUAGE plpgsql STABLE AS 'BEGIN PERFORM pg_sleep(10); RETURN $1; END'`,
			"ALTER TABLE fees RENAME TO fees_fast",
			"CREATE TEMP VIEW fees AS SELECT id, tx_id, pg_temp.slow_fee(amount) AS amount, denomination_id, payer_address_id FROM fees_fast",
		} {
			require.NoError(t, db.Exec(q).Error, q)
		}
		s := NewServer(db, nil, DefaultNativeAsset)
		s.SetReportRowCap(rowCap)
		_, err := s.readWalletInput(apiMainnet, []string{grantGranter}, start, end, false, nil, 3*time.Second, false)
		if tooLarge {
			require.Equal(t, reportTooLarge{Limit: rowCap * reportRowsPerCap}, err)
		} else {
			require.True(t, isReadDeadline(err), "cap %d: %v", rowCap, err)
		}
	}
}

// Every way to ask for a report answers a wallet whose events are under the
// cap and whose fees are not with the same too large answer, the events count
// beside the fees, and a review of it says so too.
func TestReportsOverTheFeeCapAreTooLarge(t *testing.T) {
	s, db, wallet, _ := assetReviewFixture(t)
	require.NoError(t, db.Exec("INSERT INTO denoms(id,base) VALUES (1,'uatom')").Error)
	for i := 2; i <= 4; i++ {
		require.NoError(t, db.Exec(fmt.Sprintf("INSERT INTO txes(id,block_id,hash,code) VALUES(%d,1,'FEE%d',0)", i, i)).Error)
		require.NoError(t, db.Exec(fmt.Sprintf("INSERT INTO fees(id,tx_id,amount,denomination_id,payer_address_id) VALUES(%d,%d,100,1,1)", i, i)).Error)
	}
	job := func() ReportJob {
		callAsset(t, s, apiReportJob, wallet, nil)
		var job ReportJob
		require.Eventually(t, func() bool {
			job = ReportJob{}
			return db.First(&job).Error == nil && job.Status != ReportJobPending
		}, 20*time.Second, 50*time.Millisecond)
		require.NoError(t, db.Exec("DELETE FROM report_jobs").Error)
		return job
	}
	paths := []string{apiEvents, apiAssetReviewPath}
	whole := map[string]string{}
	for _, path := range paths {
		rr := callAsset(t, s, path, wallet, nil)
		require.NotEqual(t, http.StatusUnprocessableEntity, rr.Code)
		whole[path] = rr.Body.String()
	}
	// One event and three fees: four rows fit twice a cap of two, not of one.
	s.SetReportRowCap(2)
	for _, path := range paths {
		require.Equal(t, whole[path], callAsset(t, s, path, wallet, nil).Body.String(), path)
	}
	require.Equal(t, ReportJobReady, job().Status)
	s.SetReportRowCap(1)
	message := reportTooLarge{Limit: 2}.Error()
	for _, path := range paths {
		rr := callAsset(t, s, path, wallet, nil)
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, path)
		require.Contains(t, rr.Body.String(), message, path)
	}
	failed := job()
	require.Equal(t, ReportJobFailed, failed.Status)
	require.Equal(t, message, failed.Error)
	require.Empty(t, failed.CSV)
}
