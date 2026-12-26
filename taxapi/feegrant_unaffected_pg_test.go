package taxapi

import (
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// feesBeforeGrants is the read walletFees made before it knew fee grants: every
// fee at its stored payer, or at its true payer when a move names one.
func feesBeforeGrants(t *testing.T, db *gorm.DB, addr string, start, end time.Time) []feeRec {
	t.Helper()
	const projection = `SELECT fees.id AS fee_id, fees.amount::text AS amount, denoms.base AS denom, blocks.time_stamp AS ts, txes.hash AS hash, ` + feeOutcomeUnknownColumn
	const joins = `
 JOIN denoms ON denoms.id = fees.denomination_id
 JOIN txes ON txes.id = fees.tx_id
 JOIN blocks ON blocks.id = txes.block_id
 JOIN chains ON chains.id = blocks.chain_id
 WHERE chains.chain_id IN @chains AND blocks.time_stamp >= @start AND blocks.time_stamp < @end AND ` + feeChargedCondition
	fees := []feeRec{}
	require.NoError(t, db.Raw(`SELECT * FROM (`+projection+` FROM fees`+joins+`
 AND fees.payer_address_id = (SELECT id FROM addresses WHERE address = @addr)
 AND NOT EXISTS (SELECT 1 FROM tax_fee_payer_moves mx WHERE mx.tx_id = fees.tx_id AND mx.indexed_payer_id = fees.payer_address_id)
 UNION ALL `+projection+` FROM tax_fee_payer_moves mv
 JOIN fees ON fees.tx_id = mv.tx_id AND fees.payer_address_id = mv.indexed_payer_id`+joins+`
 AND mv.payer_id = (SELECT id FROM addresses WHERE address = @addr)
 ) attributed ORDER BY ts, fee_id`,
		map[string]any{evChains: chainIDs(apiMainnet), qpAddr: addr, apiStart: start, apiEnd: end}).Scan(&fees).Error)
	return fees
}

// A wallet no fee grant moved a fee to or from has the report and the digest it
// had before reports read grants. Wallets 1 to 7 have no granted fee, and
// wallet 8 granted only fees already stored under it. Wallets 9 to 12 trade
// granted fees around them.
func TestReportsWithoutMovedGrantsAreUnchangedPostgres(t *testing.T) {
	db := feeGrantReportDB(t)
	wallet := func(i int) string { return fmt.Sprintf("cosmos1unaffected%02d", i) }
	insert := func(into string, rows []string) {
		require.NoError(t, db.Exec("INSERT INTO "+into+" VALUES "+strings.Join(rows, ",")).Error, into)
	}
	var addresses, blocks, txes, fees, outcomes, messages, grants, moves []string
	for i := 1; i <= 12; i++ {
		addresses = append(addresses, fmt.Sprintf("(%d,'%s')", 100+i, wallet(i)))
	}
	r := rand.New(rand.NewSource(809))
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for b := 0; b < 800; b++ {
		// Pairs of blocks share a time, so fees tie on it.
		at := base.Add(time.Duration(b/2) * 36 * time.Hour).Format(time.RFC3339)
		blocks = append(blocks, fmt.Sprintf("(%d,1,1,%d,'%s',true)", 1000+b, 1000+b, at))
	}
	for tx := 1000; tx < 5000; tx++ {
		payer, code := 1+r.Intn(12), 0
		if r.Intn(4) == 0 {
			code = 5
			if r.Intn(3) > 0 {
				outcomes = append(outcomes, fmt.Sprintf("(%d,'%s')", tx, []string{"", "6uatom"}[r.Intn(2)]))
			}
			if r.Intn(4) == 0 {
				messages = append(messages, fmt.Sprintf("(%d,%d,1,0,%t)", tx, tx, r.Intn(2) == 0))
			}
		}
		txes = append(txes, fmt.Sprintf("(%d,%d,'H%d',%d)", tx, 1000+r.Intn(800), tx, code))
		fees = append(fees, fmt.Sprintf("(%d,%d,%d,%d)", tx, 1+r.Intn(1000), 1+r.Intn(2), 100+payer))
		switch {
		case payer == 8 && r.Intn(2) == 0:
			grants = append(grants, fmt.Sprintf("(%d,'%s')", tx, wallet(8)))
		case payer > 8 && r.Intn(2) == 0:
			grants = append(grants, fmt.Sprintf("(%d,'%s')", tx, wallet(9+r.Intn(4))))
		case payer < 8 && r.Intn(10) == 0:
			moves = append(moves, fmt.Sprintf("(%d,%d,%d)", tx, 100+payer, 101+r.Intn(7)))
		}
	}
	require.NoError(t, db.Exec("INSERT INTO denoms(id,base) VALUES (2,'uother')").Error)
	require.NoError(t, db.Exec("INSERT INTO message_types(id,message_type) VALUES (1,'/cosmos.bank.v1beta1.MsgSend')").Error)
	insert("addresses(id,address)", addresses)
	insert("blocks(id,chain_id,proposer_cons_address_id,height,time_stamp,tx_indexed)", blocks)
	insert("txes(id,block_id,hash,code)", txes)
	insert("fees(tx_id,amount,denomination_id,payer_address_id)", fees)
	insert("tax_failed_tx_fees(tx_id,charged)", outcomes)
	insert("messages(id,tx_id,message_type_id,message_index,opaque)", messages)
	insert("tax_fee_grants(tx_id,granter)", grants)
	insert("tax_fee_payer_moves(tx_id,indexed_payer_id,payer_id)", moves)
	require.NoError(t, db.Exec("ANALYZE").Error)

	oracle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(apiContentType, apiJSONContentType)
		if r.URL.Path == statementPGDenomsPath {
			_, _ = w.Write([]byte(`{"denoms":{"uatom":{"symbol":"ATOM","decimals":6},"uother":{"symbol":"OTHER","decimals":6}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"usd":2,"found":true}`))
	}))
	t.Cleanup(oracle.Close)
	s := NewServer(db, NewOracle(oracle.URL, ""), DefaultNativeAsset)
	report := func(addr string, input reportInput) string {
		rows, err := s.reviewedInputRows(apiMainnet, []string{addr}, input, nil, true)
		require.NoError(t, err)
		var csv strings.Builder
		require.NoError(t, WritePreviewCSV(&csv, apiCryptotaxcalculator, rows))
		return csv.String()
	}
	digest := func(addr string) string {
		d, err := s.currentReviewFingerprint(apiMainnet, []string{addr}, time.Time{}, time.Time{})
		require.NoError(t, err)
		return d
	}
	day := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }
	periods := [][2]time.Time{
		{day(2025, 1, 1, 0), day(2027, 1, 1, 0)},
		{day(2025, 3, 1, 0), day(2025, 4, 1, 0)},
		{day(2025, 3, 1, 5), day(2025, 9, 1, 7)},
	}
	was := indexedFees
	t.Cleanup(func() { indexedFees = was })
	digests := map[string]string{}
	for i := 1; i <= 12; i++ {
		addr := wallet(i)
		digests[addr] = digest(addr)
		same := true
		for _, p := range periods {
			before := feesBeforeGrants(t, db, addr, p[0], p[1])
			require.NotEmpty(t, before)
			// Both ways of reading the fees: from the wallet and from the period.
			for _, most := range []int64{was, -1} {
				indexedFees = most
				input, err := s.readReportInput(apiMainnet, []string{addr}, p[0], p[1], false)
				require.NoError(t, err)
				now := report(addr, input)
				if i <= 8 {
					require.Equal(t, before, input.Wallets[0].Fees, addr)
				}
				input.Wallets[0].Fees = before
				same = same && report(addr, input) == now
			}
		}
		require.Equal(t, i <= 8, same, addr)
	}
	require.NoError(t, db.Exec("DELETE FROM tax_fee_grants").Error)
	for i := 1; i <= 12; i++ {
		require.Equal(t, i <= 8, digests[wallet(i)] == digest(wallet(i)), wallet(i))
	}
}
