package taxapi

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DefiantLabs/cosmos-indexer/tax"
)

// Stored slash losses reach the report as slash_loss rows: an exact loss
// takes the wallet's lots on Form 8949 for no proceeds, a slash the scan
// could not settle gives an incomplete row only to a wallet the stored
// holdings or its own staking show was exposed, and a wallet with no stake
// gets nothing. Writes go only to a new schema on a loopback server.
func TestSlashEventRowsPostgres(t *testing.T) {
	s, wallet, val := fxHTTPFixture(t)
	db := s.db
	require.NoError(t, SlashLossesMigrate(db))
	other, val2, val3 := testAddress(t, 72), flowPGValoper(72), flowPGValoper(73)
	at := time.Date(2026, 5, 21, 6, 0, 0, 0, time.UTC)
	require.NoError(t, db.Create(&[]SlashScan{
		{Chain: apiMainnet, Height: 101, Validator: val, BlockTime: at, Reason: "missing_signature", Infraction: 99, Burned: "100uatom", Status: slashExact, Revision: slashScanRevision, ScannedAt: at},
		{Chain: apiMainnet, Height: 101, Validator: val2, BlockTime: at, Reason: "missing_signature", Burned: "100uatom", Status: slashIncomplete, Detail: "the node no longer holds the state before the slash; scan it from an archive node", Revision: slashScanRevision, ScannedAt: at},
		{Chain: apiMainnet, Height: 101, Validator: val3, BlockTime: at, Reason: "missing_signature", Burned: "100uatom", Status: slashIncomplete, Detail: "not read", Revision: slashScanRevision, ScannedAt: at},
	}).Error)
	require.NoError(t, db.Create(&SlashLoss{Chain: apiMainnet, Height: 101, Validator: val, Address: wallet, BlockTime: at, Bonded: "1000", Unbonding: "0", Redelegation: "7", Status: slashExact}).Error)
	// The wallet held a delegation to val2 at the end of the day before; it
	// never staked with val3.
	require.NoError(t, db.Model(&BalanceDay{}).Where("address = ?", wallet).
		Update("holdings", `{"liquid":{"uatom":"1003000"},"delegations":{"`+val2+`":"5000"}}`).Error)

	rows, err := s.slashEventRows(apiMainnet, wallet, time.Time{}, time.Time{})
	require.NoError(t, err)
	got := map[string]tax.TaxableEvent{}
	for _, r := range rows {
		got[r.ValidatorAddress+" "+detailValue(r.Detail, "component")+" "+detailValue(r.Detail, "status")] = r
	}
	require.Len(t, rows, 3)
	require.Equal(t, "1000", got[val+" bonded exact"].Amount)
	require.Equal(t, "7", got[val+" redelegation exact"].Amount)
	inc, ok := got[val2+"  incomplete"]
	require.True(t, ok)
	require.Equal(t, "0", inc.Amount)
	require.Contains(t, detailValue(inc.Detail, "slash_note"), "archive node")
	for _, r := range rows {
		require.Equal(t, apiSlashLoss, r.Category)
		require.Equal(t, wallet, r.FromAddr)
		require.Equal(t, "out", eventDirection(r, wallet))
	}

	none, err := s.slashEventRows(apiMainnet, other, time.Time{}, time.Time{})
	require.NoError(t, err)
	require.Empty(t, none, "a wallet with no stake gets no slash rows")
	// With no stored day, the wallet's own delegation to the validator
	// before the slash is exposure.
	stake := tax.TaxableEvent{MessageID: 1, SubIndex: 9, Category: apiDelegate, FromAddr: other, Amount: "5000", Denom: apiUatom, BlockHeight: 100, Timestamp: at.Add(-time.Hour), TxHash: "FXA", ValidatorAddress: val3}
	require.NoError(t, db.Omit(apiMessage).Create(&stake).Error)
	exposed, err := s.slashEventRows(apiMainnet, other, time.Time{}, time.Time{})
	require.NoError(t, err)
	require.Len(t, exposed, 1)
	require.Equal(t, val3, exposed[0].ValidatorAddress)
	require.Equal(t, slashIncomplete, detailValue(exposed[0].Detail, "status"))
	later, err := s.slashEventRows(apiMainnet, wallet, at.Add(time.Hour), time.Time{})
	require.NoError(t, err)
	require.Empty(t, later, "slashes outside the period give no rows")

	// Through the API: the exact parts take the wallet's reward lots for no
	// proceeds, and the incomplete row is shown and counted, not disposed.
	q := url.Values{apiAddress: {wallet}, apiStart: {"2026-05-20"}, apiEnd: {"2026-05-22"}, apiFormat: {apiGeneric}, "api_key": {"fx-fixture-only"}}
	events := fxHTTPCall(t, s, apiEvents, q).Body.String()
	require.Equal(t, 3, strings.Count(events, apiSlashLoss))
	// By default Form 8949 leaves the slashed units out and says so, and
	// their lots are lines of their own.
	res := fxHTTPCall(t, s, api8949Path, q)
	require.NotContains(t, res.Body.String(), "slashed by the chain")
	require.Equal(t, "2", res.Header().Get(headerSlashLossesLeft))
	own := fxHTTPCall(t, s, apiSlashLossesPath, q).Body.String()
	require.Contains(t, own, `"0.001 ATOM (slashed by the chain, no proceeds)",05/20/2026,05/21/2026,0.00,short-term,false`)
	require.Contains(t, own, `"0.000007 ATOM (slashed by the chain, no proceeds)",05/20/2026,05/21/2026,0.00,short-term,false`)
	var sd ScheduleD
	require.NoError(t, json.Unmarshal(fxHTTPCall(t, s, apiScheduleD, q).Body.Bytes(), &sd))
	require.NotNil(t, sd.SlashLosses)
	require.Equal(t, 2, sd.SlashLosses.Lines)
	require.False(t, sd.SlashLosses.OnForm8949)

	// A filer who asks for it gets the same lines on the form.
	q.Set(apiSlashLosses, slashLossesForm8949)
	res = fxHTTPCall(t, s, api8949Path, q)
	form := res.Body.String()
	require.Empty(t, res.Header().Get(headerSlashLossesLeft))
	require.Equal(t, 2, strings.Count(form, "slashed by the chain, no proceeds"), form)
	require.Contains(t, form, `"0.001 ATOM (slashed by the chain, no proceeds)",05/20/2026,05/21/2026,0.00,0.00,0.00,false,false`)
	require.Contains(t, form, `"0.000007 ATOM (slashed by the chain, no proceeds)",05/20/2026,05/21/2026,0.00,0.00,0.00,false,false`)
}
