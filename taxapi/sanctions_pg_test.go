package taxapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/sanctions"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func sanctionsTestDB(t *testing.T) *gorm.DB {
	dsn := os.Getenv("COSMOS_TAX_TEST_DSN")
	if dsn == "" {
		t.Skip("set COSMOS_TAX_TEST_DSN to a throwaway Postgres for the sanctions screen test")
	}
	schema := fmt.Sprintf("sanctions_%d", time.Now().UnixNano())
	boot, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, boot.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() {
		boot.Exec("DROP SCHEMA " + schema + " CASCADE")
		if c, err := boot.DB(); err == nil {
			_ = c.Close()
		}
	})
	if strings.Contains(dsn, "://") {
		sep := "&"
		if !strings.Contains(dsn, "?") {
			sep = "?"
		}
		dsn += sep + "search_path=" + schema
	} else {
		dsn += " search_path=" + schema
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.Exec(SanctionsDDL).Error)
	for _, q := range []string{
		"CREATE TABLE taxable_events (id bigserial PRIMARY KEY, message_id bigint, category text, amount text, denom text, from_addr text, to_addr text, timestamp timestamptz, tx_hash text, detail text NOT NULL DEFAULT '')",
		"CREATE TABLE messages (id bigint PRIMARY KEY, message_bytes bytea)",
		"CREATE INDEX ON taxable_events (from_addr)",
		"CREATE INDEX ON taxable_events (to_addr)",
		"CREATE TABLE blocks (id bigint PRIMARY KEY, time_stamp timestamptz)",
		"CREATE TABLE txes (id bigserial PRIMARY KEY, hash text, block_id bigint, memo text NOT NULL DEFAULT '')",
		"CREATE TABLE addresses (id bigint PRIMARY KEY, address text)",
		"CREATE TABLE tx_signer_addresses (tx_id bigint, address_id bigint)",
		"CREATE TABLE tax_address_labels (chain text, address text, name text, kind text)",
	} {
		require.NoError(t, db.Exec(q).Error, q)
	}
	return db
}

func hubWallet(b byte) string { return sanctions.Bech32Encode("cosmos", sanctionsTestBytes(b)) }

func sanctionsTestBytes(b byte) []byte {
	p := make([]byte, 20)
	for i := range p {
		p[i] = b ^ byte(i*13)
	}
	return p
}

// sanctionsFixtures builds list files around synthetic addresses. extra
// adds OFAC features as coin, address pairs.
func sanctionsFixtures(evm, btc, entity string, listedOn [3]int, extra ...[2]string) map[string]string {
	types := `<FeatureType ID="1">Digital Currency Address - ETH</FeatureType><FeatureType ID="2">Digital Currency Address - XBT</FeatureType>`
	feats := fmt.Sprintf(`<Feature FeatureTypeID="1"><FeatureVersion><VersionDetail>%s</VersionDetail></FeatureVersion></Feature>`, evm)
	if btc != "" {
		feats += fmt.Sprintf(`<Feature FeatureTypeID="2"><FeatureVersion><VersionDetail>%s</VersionDetail></FeatureVersion></Feature>`, btc)
	}
	for i, e := range extra {
		types += fmt.Sprintf(`<FeatureType ID="%d">Digital Currency Address - %s</FeatureType>`, 10+i, e[0])
		feats += fmt.Sprintf(`<Feature FeatureTypeID="%d"><FeatureVersion><VersionDetail>%s</VersionDetail></FeatureVersion></Feature>`, 10+i, e[1])
	}
	ofac := fmt.Sprintf(`<Sanctions><DateOfIssue><Year>2026</Year><Month>12</Month><Day>2</Day></DateOfIssue>
<ReferenceValueSets><FeatureTypeValues>%s</FeatureTypeValues></ReferenceValueSets>
<DistinctParties><DistinctParty><Profile ID="7"><Identity><Alias Primary="true"><DocumentedName><DocumentedNamePart><NamePartValue>%s</NamePartValue></DocumentedNamePart></DocumentedName></Alias></Identity>
%s</Profile></DistinctParty></DistinctParties>
<SanctionsEntries><SanctionsEntry ProfileID="7"><EntryEvent><Date><Year>%d</Year><Month>%d</Month><Day>%d</Day></Date></EntryEvent><SanctionsMeasure SanctionsTypeID="1"><Comment>CYBER</Comment></SanctionsMeasure></SanctionsEntry></SanctionsEntries></Sanctions>`,
		types, entity, feats, listedOn[0], listedOn[1], listedOn[2])
	out := map[string]string{}
	for _, s := range sanctions.Sources {
		switch s.ID {
		case sanctions.SourceOFAC:
			out[s.URL] = ofac
		case sanctions.SourceEU:
			out[s.URL] = `<export generationDate="2026-11-27T00:00:00"><sanctionEntity><nameAlias wholeName="X"/></sanctionEntity></export>`
		case sanctions.SourceUK:
			out[s.URL] = `<Designations><DateGenerated>02/12/2026</DateGenerated><Designation/></Designations>`
		case sanctions.SourceUN:
			out[s.URL] = `<CONSOLIDATED_LIST dateGenerated="2026-12-03T00:00:00"><INDIVIDUALS><INDIVIDUAL/></INDIVIDUALS></CONSOLIDATED_LIST>`
		}
	}
	out[fmt.Sprintf(sanctions.CrossCheckURL, "ETH")] = strings.ToLower(evm) + "\n"
	return out
}

func TestSanctionsScreenPostgres(t *testing.T) {
	db := sanctionsTestDB(t)
	ctx := context.Background()
	logf := func(string, ...any) {}
	evmBytes := sanctionsTestBytes(0xA0)
	evm := eip55(sanctions.EVMKey(evmBytes))
	const btc = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
	const xrp = "rTestNoChecksumAddressForXrpListAB"
	hubListed := hubWallet(70)
	listedOn := [3]int{2024, 6, 1}
	files := sanctionsFixtures(evm, btc, "Test Entity", listedOn, [2]string{"ATOM", hubListed})
	fetch := func(_ context.Context, url string) ([]byte, error) {
		if f, ok := files[url]; ok {
			return []byte(f), nil
		}
		return nil, errors.New("HTTP 404")
	}
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	require.NoError(t, RefreshSanctionsLists(ctx, db, SanctionsListOptions{Day: day, Fetch: fetch, Logf: logf}))

	// cosmoshub-3 is in reports; cosmoshub-1 and 2 are not.
	srv := &Server{db: db}
	legacy := legacyTestSchema(t, srv)
	require.NoError(t, db.Exec(`UPDATE `+legacy+`.eras SET published = true WHERE chain_id = 'cosmoshub-3'`).Error)
	opts := func(d time.Time) SanctionsExposureOptions {
		return SanctionsExposureOptions{BusyLimit: 3, Day: d, PublicTable: "taxable_events", LegacySchema: legacy, Logf: logf}
	}

	A, B, C, D := hubWallet(1), hubWallet(2), hubWallet(3), hubWallet(4)
	E, F, G, H, L, X := hubWallet(5), hubWallet(6), hubWallet(7), hubWallet(8), hubWallet(9), hubWallet(10)
	E2, E3 := hubWallet(25), hubWallet(26)
	Y, Z, N, N2, P1, P2 := hubWallet(11), hubWallet(12), hubWallet(13), hubWallet(14), hubWallet(15), hubWallet(16)
	Q, S, O, R, G2, G3 := hubWallet(17), hubWallet(18), hubWallet(19), hubWallet(20), hubWallet(21), hubWallet(22)
	F2, F3 := hubWallet(23), hubWallet(24)
	ts := func(d int) time.Time { return time.Date(2024, 5, d, 12, 0, 0, 0, time.UTC) }
	evd := func(cat, from, to, denom string, at time.Time, tx string) {
		require.NoError(t, db.Exec(`INSERT INTO taxable_events (category, amount, denom, from_addr, to_addr, timestamp, tx_hash) VALUES (?, '1', ?, ?, ?, ?, ?)`,
			cat, denom, from, to, at, tx).Error)
	}
	ev := func(cat, from, to string, at time.Time, tx string) { evd(cat, from, to, "uatom", at, tx) }
	lev := func(chain string, height int, from, to string, tx string) {
		require.NoError(t, db.Exec(`INSERT INTO `+legacy+`.taxable_events (chain_id, height, phase, tx_index, msg_index, sub_index, category, amount, denom, from_addr, to_addr, "timestamp", tx_hash)
			VALUES (?, ?, 1, 0, 0, 0, 'transfer', '1', 'uatom', ?, ?, ?, ?)`, chain, height, from, to, ts(2), tx).Error)
	}
	// The listed 0x address reaches A over IBC (as Eureka records it).
	ev("ibc_in", evm, A, ts(10), "T1")
	ev("transfer", A, X, ts(9), "T0")            // before A received: not followed
	ev("transfer", A, Y, ts(10), "TY")           // in the same block: not followed
	evd("transfer", A, Z, "uosmo", ts(11), "TZ") // another asset: not followed
	ev("transfer", A, B, ts(11), "T2")
	ev("transfer", B, C, ts(12), "T3")
	ev("transfer", C, D, ts(13), "T4") // a fourth transfer: out of range
	// The same account on a chain with Ethereum-style keys.
	ev("ibc_in", sanctions.Bech32Encode("inj", evmBytes), E, ts(20), "T5")
	// The same 20 bytes on a Cosmos-key chain are another account; a listed
	// Cosmos key is the same account under another Cosmos prefix. Free text
	// in a party column is not a prefix.
	ev("ibc_in", sanctions.Bech32Encode("osmo", evmBytes), E2, ts(20), "T5b")
	ev("ibc_in", sanctions.Bech32Encode("osmo", sanctionsTestBytes(70)), E3, ts(20), "T5c")
	ev("ibc_in", "free text 1 not an address", E2, ts(20), "T5d")
	// F sent to the listed address on cosmoshub-3; F2 past its export
	// height and F3 on an unpublished era are left out.
	lev("cosmoshub-3", 5, F, strings.ToLower(evm), "T6")
	lev("cosmoshub-3", 11, F2, strings.ToLower(evm), "T6b")
	lev("cosmoshub-2", 5, F3, strings.ToLower(evm), "T6c")
	// H is busy: it is recorded but its transfers are not followed.
	ev("ibc_in", evm, H, ts(10), "T7")
	for i := 0; i < 5; i++ {
		ev("transfer", H, hubWallet(byte(40+i)), ts(15), fmt.Sprintf("TH%d", i))
	}
	// L is an exchange: recorded, not followed.
	ev("ibc_in", evm, L, ts(10), "T8")
	ev("transfer", L, hubWallet(50), ts(16), "T9")
	require.NoError(t, db.Exec(`INSERT INTO tax_address_labels VALUES ('mainnet', ?, 'Exchange', ?)`, L, labelExchangeLike).Error)
	// An NFT sale is recorded but is not a payment path.
	ev("nft_sale", evm, N, ts(10), "TN")
	ev("transfer", N, N2, ts(11), "TN2")
	// Q is reached twice; the later arrival's earlier onward transfer counts.
	ev("ibc_in", evm, P1, ts(3), "TP1")
	ev("transfer", P1, Q, ts(20), "TP1Q")
	ev("ibc_in", evm, P2, ts(10), "TP2")
	ev("transfer", P2, Q, ts(12), "TP2Q")
	ev("transfer", Q, S, ts(15), "TQS")
	// On the listing date.
	ev("ibc_in", evm, O, time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC), "TO")
	// R received an IBC transfer whose routing instructions, in the message
	// bytes only, named the listed bitcoin address.
	ev("ibc_in", sanctions.Bech32Encode("osmo", sanctionsTestBytes(90)), R, ts(10), "TR")
	require.NoError(t, db.Exec(`INSERT INTO messages VALUES (77, ?)`, []byte("\x0a\x032B"+btc+"\x12\x01")).Error)
	require.NoError(t, db.Exec(`UPDATE taxable_events SET message_id = 77 WHERE tx_hash = 'TR'`).Error)
	// Memos: G names the bitcoin address, G2 the listed Hub address, G3 an
	// XRP address not listed yet.
	require.NoError(t, db.Exec(`INSERT INTO blocks VALUES (1, ?)`, time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)).Error)
	require.NoError(t, db.Exec(`INSERT INTO txes (hash, block_id, memo) VALUES ('M1', 1, ?), ('M2', 1, 'nothing here'), ('M3', 1, ?), ('M4', 1, ?), ('M5', 1, ?)`,
		"withdraw to "+btc, "to "+hubWallet(60)+" and "+sanctions.Bech32Encode("osmo", sanctionsTestBytes(61)), "pay "+hubListed, "to "+xrp).Error)
	require.NoError(t, db.Exec(`INSERT INTO addresses VALUES (1, ?), (2, ?), (3, ?)`, G, G2, G3).Error)
	require.NoError(t, db.Exec(`INSERT INTO tx_signer_addresses VALUES (1, 1), (4, 2), (5, 3)`).Error)

	scan := func() {
		t.Helper()
		current, err := ScanSanctionsMentions(ctx, db, SanctionsScanOptions{Batch: 2, Logf: logf})
		require.NoError(t, err)
		require.True(t, current)
	}
	stored := func() int {
		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM tax_sanctions_mentions`).Scan(&n).Error)
		return n
	}
	scan()
	require.Equal(t, 3, stored(), "M1, M4 and R's routing; ordinary Cosmos addresses are not kept")

	res, err := ComputeSanctionsExposure(ctx, db, opts(day))
	require.NoError(t, err)
	require.Equal(t, 3, res.ListedKeys)
	require.Equal(t, 3, res.MatchedKeys)
	require.Equal(t, 2, res.NotFollowed)
	require.False(t, res.Capped)

	all := []string{A, B, C, D, E, E2, E3, F, F2, F3, G, G2, G3, H, L, X, Y, Z, N, N2, P1, P2, Q, S, O, R, hubListed, hubWallet(50), hubWallet(40)}
	screen, err := LoadSanctionsScreen(ctx, db, all)
	require.NoError(t, err)
	require.Equal(t, "screened", screen.Status)
	require.Len(t, screen.Lists, 4)
	require.Contains(t, screen.Lists[0].CrossCheck, "0 only there, 2 only in the OFAC file")
	firstSHA := screen.Lists[0].SHA256
	got := map[string]SanctionsMatch{}
	for _, m := range screen.Matches {
		got[m.Wallet] = m
	}
	for _, w := range []string{A, B, C, E, E3, F, G, G2, H, L, N, P1, P2, Q, S, O, R, hubListed} {
		_, found := got[w]
		require.True(t, found, w)
	}
	for _, w := range []string{D, E2, X, Y, Z, N2, F2, F3, G3, hubWallet(50), hubWallet(40)} {
		_, found := got[w]
		require.False(t, found, w)
	}
	require.Equal(t, 1, got[A].Hops)
	require.Equal(t, sanctionsReceived, got[A].Relation)
	require.Equal(t, 2, got[B].Hops)
	require.Equal(t, 3, got[C].Hops)
	require.Len(t, got[C].Path, 3)
	require.Equal(t, "2024-05-10", got[C].OriginAt)
	require.True(t, *got[C].BeforeListing)
	require.Equal(t, "before", got[C].ListingTiming)
	require.Equal(t, evm, got[C].ListedAddress)
	require.Equal(t, "Test Entity", got[C].Entity)
	require.Contains(t, got[C].Statement, "3 transfers away")
	require.Equal(t, 1, got[E].Hops)
	require.Equal(t, sanctionsSent, got[F].Relation)
	require.Equal(t, 3, got[S].Hops)
	require.Equal(t, 0, got[hubListed].Hops)
	require.Equal(t, sanctionsNamed, got[G].Relation)
	require.Equal(t, "after", got[G].ListingTiming)
	require.False(t, *got[G].BeforeListing)
	require.Contains(t, got[G].Statement, "a transaction memo sent by this wallet named an address on the OFAC SDN List (listed 2024-06-01)")
	require.Equal(t, sanctionsNamed, got[G2].Relation)
	require.Equal(t, "ibc_routing_received", got[R].OriginPlace)
	require.Contains(t, got[R].Statement, "an IBC transfer this wallet received carried routing instructions, written by its sender")
	require.Equal(t, "nft_sale", got[N].RecordedAs)
	require.Contains(t, got[N].Statement, "were the two parties of a recorded NFT sale")
	require.Empty(t, got[N].Path[0].Amount)
	require.Equal(t, "on", got[O].ListingTiming)
	require.False(t, *got[O].BeforeListing)
	require.Contains(t, got[O].Statement, "That was on the listing date.")
	require.Contains(t, screen.Summary, "3 memos or routing instructions naming a listed address")
	require.Contains(t, screen.Summary, "1 other recorded event with a listed address")
	require.NotContains(t, strings.ToLower(screen.Summary+screen.Notice), "taint")

	clean, err := LoadSanctionsScreen(ctx, db, []string{D})
	require.NoError(t, err)
	require.Empty(t, clean.Matches)
	require.Contains(t, clean.Summary, "No address on the OFAC, EU, UK or UN sanctions lists appears in this wallet's")

	// A second download the same day drops the bitcoin address and renames
	// the entity. Until the screen runs again, reports keep what it used.
	files = sanctionsFixtures(evm, "", "Renamed Entity", listedOn, [2]string{"ATOM", hubListed})
	require.NoError(t, RefreshSanctionsLists(ctx, db, SanctionsListOptions{Day: day, Fetch: fetch, Logf: logf}))
	kept, err := LoadSanctionsScreen(ctx, db, []string{C, G})
	require.NoError(t, err)
	require.Equal(t, firstSHA, kept.Lists[0].SHA256)
	require.Len(t, kept.Matches, 2)
	require.Equal(t, "Test Entity", kept.Matches[1].Entity)
	_, err = ComputeSanctionsExposure(ctx, db, opts(day))
	require.NoError(t, err)
	now, err := LoadSanctionsScreen(ctx, db, []string{C, G, R})
	require.NoError(t, err)
	require.Len(t, now.Matches, 1, "the delisted address no longer links G or R")
	require.Equal(t, "Renamed Entity", now.Matches[0].Entity)
	require.NotEqual(t, firstSHA, now.Lists[0].SHA256)

	// The XRP address is listed the next day: memos already read are read
	// again for it.
	files = sanctionsFixtures(evm, btc, "Test Entity", listedOn, [2]string{"ATOM", hubListed}, [2]string{"XRP", xrp})
	require.NoError(t, RefreshSanctionsLists(ctx, db, SanctionsListOptions{Day: day.AddDate(0, 0, 1), Fetch: fetch, Logf: logf}))
	scan()
	require.Equal(t, 4, stored())
	var reason string
	require.NoError(t, db.Raw(`SELECT recheck_reason FROM tax_sanctions_scan WHERE place = 'tx_memo'`).Scan(&reason).Error)
	require.Empty(t, reason)
	_, err = ComputeSanctionsExposure(ctx, db, opts(day.AddDate(0, 0, 1)))
	require.NoError(t, err)
	g3, err := LoadSanctionsScreen(ctx, db, []string{G3})
	require.NoError(t, err)
	require.Len(t, g3.Matches, 1)

	// A memo corrected in place loses its mention on the periodic reread.
	require.NoError(t, db.Exec(`UPDATE txes SET memo = 'corrected' WHERE hash = 'M1'`).Error)
	require.NoError(t, db.Exec(`UPDATE tax_sanctions_scan SET recheck_done_at = now() - interval '100 days'`).Error)
	scan()
	require.Equal(t, 3, stored())

	// A list that suddenly loses most of its addresses keeps the last copy.
	small := files[sanctions.Sources[0].URL]
	var many [][2]string
	for i := 0; i < 12; i++ {
		many = append(many, [2]string{"ETH", sanctions.EVMKey(sanctionsTestBytes(byte(100 + i)))})
	}
	files[sanctions.Sources[0].URL] = sanctionsFixtures(evm, btc, "Test Entity", listedOn, many...)[sanctions.Sources[0].URL]
	require.NoError(t, RefreshSanctionsLists(ctx, db, SanctionsListOptions{Day: day.AddDate(0, 0, 2), Fetch: fetch, Logf: logf}))
	files[sanctions.Sources[0].URL] = small
	err = RefreshSanctionsLists(ctx, db, SanctionsListOptions{Day: day.AddDate(0, 0, 3), Fetch: fetch, Logf: logf})
	require.ErrorContains(t, err, sanctions.SourceOFAC)

	// The screen after a missed download says which copy it used, and a
	// wallet with no match is not given an unqualified all-clear.
	_, err = ComputeSanctionsExposure(ctx, db, opts(day.AddDate(0, 0, 3)))
	require.NoError(t, err)
	later, err := LoadSanctionsScreen(ctx, db, []string{A})
	require.NoError(t, err)
	require.Contains(t, strings.Join(later.Incomplete, " "), "could not be downloaded on 2026-12-06")
	partial, err := LoadSanctionsScreen(ctx, db, []string{D})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(partial.Summary, "No match in the part screened."), partial.Summary)
	require.Contains(t, partial.Summary, "Not yet screened:")
}

func TestEIP55(t *testing.T) {
	require.Equal(t, "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", eip55("0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"))
	require.Equal(t, "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359", eip55("0xfb6916095ca1df60bb79ce92ce3ea74c37c5d359"))
}

func TestSanctionsStatementWording(t *testing.T) {
	before := true
	m := SanctionsMatch{Relation: sanctionsReceived, Hops: 2, List: sanctions.SourceUK, ListedOn: "2023-03-15", OriginAt: "2022-01-01", BeforeListing: &before, ListingTiming: "before"}
	s := sanctionsStatement(m)
	require.Equal(t, "Funds reached this wallet 2 transfers away from an address on the UK Sanctions List (listed 2023-03-15), through 1 other wallet. That activity of the listed address was on 2022-01-01, before the listing date.", s)
	for _, word := range []string{"taint", "flagged", "criminal", "launder", "suspicious"} {
		require.NotContains(t, strings.ToLower(s+sanctionsNotice+SanctionsMethodology), word)
	}
	require.NotContains(t, s, "risk")
}
