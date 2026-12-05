package taxapi

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The resume checks against the installed change journal: a saved trace's
// marks name its snapshot and as-of height, so a later run refuses a change
// to the saved period whether the journal records it (a block's time
// corrected, a row rewritten) or not (a ledger scan's rows, a channel), and
// a run refuses a resume when such a change lands while it goes on.
func TestFlowJournalResumeChecksPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}, &IndexHole{}, &IndexHoleAddress{}, &ValidatorRateSample{}, &IBCChannel{}))
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	prior := time.Date(2025, 4, 15, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	store := func(at time.Time) *flowStateStore {
		st, err := newFlowStateStore(h.server, apiMainnet, dir, "sha256:b", "rules", nil, at)
		require.NoError(t, err)
		return st
	}
	saved := store(prior)
	require.NotNil(t, saved.journal)
	require.True(t, saved.journal.trusted, "the installed journal is trusted")
	require.Equal(t, int64(300), saved.marks.AsOfHeight, "the first block at or after the saved as-of")
	marks := saved.marks
	check := func() string {
		st := store(asOf)
		reason, err := st.historyChanged(marks, from, prior)
		require.NoError(t, err)
		return reason
	}
	require.Empty(t, check(), "nothing changed")

	// Rows the ledger scans add for blocks after the saved as-of are new
	// days; for a block before it, saved history.
	h.exec(`INSERT INTO tax_fee_grants (tx_id, granter) VALUES (3, ?)`, evOther)
	h.exec(`INSERT INTO tax_validator_rates (chain, operator, height, tokens, shares) VALUES ('mainnet', ?, 300, 1, 1)`, evValoper)
	require.Empty(t, check(), "rows at the as-of height are new days")
	h.exec(`INSERT INTO tax_fee_grants (tx_id, granter) VALUES (1, ?)`, evOther)
	require.Equal(t, "fee grants were added before the as-of", check())
	h.exec(`DELETE FROM tax_fee_grants WHERE tx_id = 1`)
	h.exec(`INSERT INTO tax_failed_tx_fees (tx_id, charged) VALUES (2, '')`)
	require.Equal(t, "failed transaction fees were added before the as-of", check())
	h.exec(`DELETE FROM tax_failed_tx_fees`)
	h.exec(`INSERT INTO tax_index_holes (chain, height, chain_txs) VALUES ('mainnet', 150, 1)`)
	require.Equal(t, "index holes were recorded before the as-of", check())
	h.exec(`DELETE FROM tax_index_holes`)
	h.exec(`INSERT INTO tax_validator_rates (chain, operator, height, tokens, shares) VALUES ('mainnet', ?, 200, 1, 1)`, evValoper)
	require.Equal(t, "validator rates were added before the as-of", check())
	h.exec(`DELETE FROM tax_validator_rates WHERE height = 200`)
	h.exec(`INSERT INTO tax_ibc_channels (chain, port, channel, client_id, chain_id, fetched_at) VALUES ('mainnet', 'transfer', 'channel-0', '07-tendermint-0', 'osmosis-1', now())`)
	require.Equal(t, "an IBC channel's chain was recorded", check())
	h.exec(`DELETE FROM tax_ibc_channels`)
	require.Empty(t, check(), "deleted side rows leave nothing new")

	// A write in the new days makes its addresses active for the resume.
	h.exec(`INSERT INTO blocks (id, time_stamp, height, chain_id, tx_indexed, block_events_indexed) VALUES (4, '2025-05-10T00:00:00Z', 350, 1, true, true)`)
	h.exec(`INSERT INTO txes (id, hash, code, block_id, memo) VALUES (4, 'CC04', 0, 4, '')`)
	h.exec(`INSERT INTO messages (id, tx_id, message_type_id, message_index, message_bytes) VALUES (4, 4, 1, 0, '\x04')`)
	h.exec(`INSERT INTO taxable_events (message_id, sub_index, category, amount, denom, from_addr, to_addr, block_height, "timestamp", tx_hash) VALUES (4, 0, 'transfer', '1', 'uatom', ?, ?, 350, '2025-05-10T00:00:00Z', 'CC04')`, evOther, evWallet)
	st := store(asOf)
	reason, err := st.historyChanged(marks, from, prior)
	require.NoError(t, err)
	require.Empty(t, reason)
	active := st.journalActive(marks, from, prior)
	require.True(t, active[evOther])
	require.True(t, active[evWallet])

	// Correcting an old block's time past the saved as-of still places it
	// before: its height is below the saved as-of height.
	h.exec(`UPDATE blocks SET time_stamp = '2025-05-20T00:00:00Z' WHERE id = 1`)
	require.Equal(t, "the index changed rows before the saved as-of", check())

	// A trace saved without the as-of height or the snapshot is not resumed.
	marks = saved.marks
	marks.AsOfHeight = 0
	require.Equal(t, "saved trace has no as-of height", check())
	marks = saved.marks
	marks.Journal = ""
	require.Equal(t, "saved trace has no journal snapshot", check())
}

func TestFlowSinceStartPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}, &IndexHole{}, &IndexHoleAddress{}, &ValidatorRateSample{}, &IBCChannel{}))
	asOf := time.Date(2025, 4, 15, 0, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	newStore := func() *flowStateStore {
		st, err := newFlowStateStore(h.server, apiMainnet, dir, "sha256:b", "rules", nil, asOf)
		require.NoError(t, err)
		return st
	}
	run := newStore()
	reason, err := run.sinceStart(asOf)
	require.NoError(t, err)
	require.Empty(t, reason, "nothing changed while the run went on")

	// The index writes the new days: still nothing before the as-of.
	h.exec(`INSERT INTO blocks (id, time_stamp, height, chain_id, tx_indexed, block_events_indexed) VALUES (4, '2025-06-01T00:00:00Z', 400, 1, true, true)`)
	h.exec(`INSERT INTO txes (id, hash, code, block_id, memo) VALUES (4, 'CC04', 0, 4, '')`)
	reason, err = run.sinceStart(asOf)
	require.NoError(t, err)
	require.Empty(t, reason)

	// A rewrite of an old row under its id while the run goes on.
	h.exec(`UPDATE taxable_events SET to_addr = ? WHERE message_id = 1`, evWallet)
	reason, err = run.sinceStart(asOf)
	require.NoError(t, err)
	require.Equal(t, "the index changed rows before the as-of during the run", reason)

	// An unjournaled row for the saved period while the run goes on.
	run = newStore()
	h.exec(`INSERT INTO tax_fee_grants (tx_id, granter) VALUES (1, ?)`, evOther)
	reason, err = run.sinceStart(asOf)
	require.NoError(t, err)
	require.Equal(t, "fee grants were added before the as-of", reason)
	h.exec(`DELETE FROM tax_fee_grants`)

	// A trigger disabled while the run goes on: the journal is no longer
	// trusted, for this run's recheck and for the next run.
	run = newStore()
	require.True(t, run.journal.trusted)
	h.exec(`ALTER TABLE taxable_events DISABLE TRIGGER report_evidence_upd`)
	reason, err = run.sinceStart(asOf)
	require.NoError(t, err)
	require.Equal(t, "the change journal is not trusted", reason)
	require.False(t, newStore().journal.trusted)
	require.Equal(t, "the change journal is not trusted", newStore().journal.check(run.marks, asOf).reason)
}

// The new days' active addresses include every signer and fee granter, so
// a wallet a full trace would read there is read on resume too.
func TestFlowActiveAddressesSignersAndGrantersPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}))
	const signer = "cosmos1evidencesignerqqqqqqqqqqqqqqqqqqqqqqqq"
	const granter = "cosmos1evidencegranterqqqqqqqqqqqqqqqqqqqqqqq"
	h.exec(`INSERT INTO addresses (id, address) VALUES (3, ?)`, signer)
	h.exec(`INSERT INTO tx_signer_addresses VALUES (2, 3)`)
	h.exec(`INSERT INTO tax_fee_grants (tx_id, granter) VALUES (2, ?)`, granter)
	got, err := h.server.flowActiveAddresses(apiMainnet, time.Date(2025, 3, 15, 0, 0, 0, 0, time.UTC), time.Date(2025, 4, 15, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.True(t, got[signer], "a signer of a transaction in the window")
	require.True(t, got[granter], "the granter that paid a fee in the window")
	got, err = h.server.flowActiveAddresses(apiMainnet, time.Date(2025, 4, 15, 0, 0, 0, 0, time.UTC), time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.False(t, got[signer])
	require.False(t, got[granter])
}
