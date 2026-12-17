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
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}, &IndexHole{}, &IndexHoleAddress{}, &IndexHoleClearance{}, &ValidatorRateSample{}, &IBCChannel{}, &TxInclusion{}))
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
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}, &IndexHole{}, &IndexHoleAddress{}, &IndexHoleClearance{}, &ValidatorRateSample{}, &IBCChannel{}, &TxInclusion{}))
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

// The saved marks carry what the run saw of the inputs the journal does not
// cover and the journal's own metadata, so a later run refuses a removed or
// rewritten side row, any change to the holes or their clearances (at any
// height: an opening's ledger range runs past the as-of), and a journal
// trigger disabled and enabled again between runs.
func TestFlowResumeSideMarksPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}, &IndexHole{}, &IndexHoleAddress{}, &IndexHoleClearance{}, &ValidatorRateSample{}, &IBCChannel{}, &TxInclusion{}))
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
	h.exec(`INSERT INTO tax_fee_grants (tx_id, granter) VALUES (1, ?)`, evOther)
	h.exec(`INSERT INTO tax_failed_tx_fees (tx_id, charged) VALUES (2, '')`)
	h.exec(`INSERT INTO tax_validator_rates (chain, operator, height, tokens, shares) VALUES ('mainnet', ?, 200, 1, 1)`, evValoper)
	h.exec(`INSERT INTO tax_index_holes (chain, height, chain_txs) VALUES ('mainnet', 75, 1)`)
	h.exec(`INSERT INTO tax_ibc_channels (chain, port, channel, client_id, chain_id, fetched_at) VALUES ('mainnet', 'transfer', 'channel-0', '07-tendermint-0', 'osmosis-1', '2025-01-01T00:00:00Z')`)
	saved := store(prior)
	marks := saved.marks
	require.NotEmpty(t, marks.JournalMeta)
	require.Equal(t, int64(1), marks.Sides.FeeGrants)
	require.NotEmpty(t, marks.Sides.Holes)
	check := func() string {
		reason, err := store(asOf).historyChanged(marks, from, prior)
		require.NoError(t, err)
		return reason
	}
	require.Empty(t, check(), "nothing changed")

	h.exec(`DELETE FROM tax_fee_grants WHERE tx_id = 1`)
	require.Equal(t, "fee grants the saved trace read were removed or rewritten", check())
	h.exec(`INSERT INTO tax_fee_grants (tx_id, granter) VALUES (1, ?)`, evOther)
	require.Equal(t, "fee grants were added before the as-of", check(), "put back, it is a new row in the saved period")
	saved = store(prior)
	marks = saved.marks
	require.Empty(t, check())

	h.exec(`DELETE FROM tax_failed_tx_fees`)
	require.Equal(t, "failed transaction fees the saved trace read were removed or rewritten", check())
	h.exec(`INSERT INTO tax_failed_tx_fees (tx_id, charged) VALUES (2, '')`)
	marks = store(prior).marks
	h.exec(`UPDATE tax_validator_rates SET tokens = 2 WHERE height = 200`)
	require.Equal(t, "validator rates were added before the as-of", check())
	h.exec(`UPDATE tax_validator_rates SET height = 900 WHERE height = 200`)
	require.Equal(t, "validator rates the saved trace read were removed or rewritten", check(), "moved past the as-of")
	h.exec(`UPDATE tax_validator_rates SET height = 200, tokens = 1 WHERE height = 900`)
	marks = store(prior).marks
	require.Empty(t, check())

	// A hole recorded past the as-of, and a hole cleared, change the
	// openings a full trace reads; their contents put back, nothing did.
	h.exec(`INSERT INTO tax_index_holes (chain, height, chain_txs) VALUES ('mainnet', 400, 1)`)
	require.Equal(t, "index holes, their addresses or clearances changed", check())
	h.exec(`DELETE FROM tax_index_holes WHERE height = 400`)
	require.Empty(t, check())
	h.exec(`INSERT INTO tax_index_hole_clearances VALUES ('mainnet', 75, 1, 1, 1, '2025-05-01T00:00:00Z')`)
	require.Equal(t, "index holes, their addresses or clearances changed", check())
	h.exec(`DELETE FROM tax_index_hole_clearances`)
	h.exec(`DELETE FROM tax_index_holes WHERE height = 75`)
	require.Equal(t, "index holes, their addresses or clearances changed", check(), "a removed hole")
	h.exec(`INSERT INTO tax_index_holes (chain, height, chain_txs) VALUES ('mainnet', 75, 1)`)
	require.Equal(t, "index holes were recorded before the as-of", check(), "put back, it is a new row in the saved period")
	marks = store(prior).marks
	require.Empty(t, check())
	// A rewritten channel is a newly recorded one; a removed channel only
	// the digest sees.
	h.exec(`UPDATE tax_ibc_channels SET chain_id = 'other-1'`)
	require.Equal(t, "an IBC channel's chain was recorded", check())
	h.exec(`UPDATE tax_ibc_channels SET chain_id = 'osmosis-1'`)
	marks = store(prior).marks
	require.Empty(t, check())
	h.exec(`DELETE FROM tax_ibc_channels`)
	require.Equal(t, "the IBC channels changed", check())
	h.exec(`INSERT INTO tax_ibc_channels (chain, port, channel, client_id, chain_id, fetched_at) VALUES ('mainnet', 'transfer', 'channel-0', '07-tendermint-0', 'osmosis-1', '2025-01-01T00:00:00Z')`)
	marks = store(prior).marks
	require.Empty(t, check())

	// A side table gone refuses the resume; it does not fail the run.
	h.exec(`ALTER TABLE tax_ibc_channels RENAME TO tax_ibc_channels_away`)
	require.Equal(t, "a side table the saved trace read is missing", check())
	h.exec(`ALTER TABLE tax_ibc_channels_away RENAME TO tax_ibc_channels`)
	require.Empty(t, check())

	// A trace saved before the side marks existed is traced in full.
	old := marks
	old.Sides = flowSideMarks{}
	reason, err := store(asOf).historyChanged(old, from, prior)
	require.NoError(t, err)
	require.Equal(t, "saved trace has no side-table marks", reason)

	// A trigger disabled, a row rewritten unjournaled, the trigger enabled
	// again: the journal is trusted again, but not the one the saved run saw.
	h.exec(`ALTER TABLE taxable_events DISABLE TRIGGER report_evidence_upd`)
	h.exec(`UPDATE taxable_events SET to_addr = ? WHERE message_id = 1`, evWallet)
	h.exec(`ALTER TABLE taxable_events ENABLE ALWAYS TRIGGER report_evidence_upd`)
	now := store(asOf)
	require.True(t, now.journal.trusted)
	require.Equal(t, "the change journal's tables or triggers changed since the saved trace", check())
	old = marks
	old.JournalMeta = ""
	reason, err = now.historyChanged(old, from, prior)
	require.NoError(t, err)
	require.Equal(t, "saved trace has no journal metadata", reason)
}

// A fee the INF-781 correction rewrites in place, a block event or attribute
// the indexer upserts again, a block event type, attribute key or transaction
// inclusion changed: each refuses a resume from marks saved before it, and the
// run's own recheck refuses one made while it went on.
func TestFlowResumeInPlaceRewritesPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}, &IndexHole{}, &IndexHoleAddress{}, &IndexHoleClearance{}, &ValidatorRateSample{}, &IBCChannel{}, &TxInclusion{}))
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
	h.exec(`INSERT INTO tax_failed_tx_fees (tx_id, charged) VALUES (2, '4000uatom')`)
	h.exec(`INSERT INTO block_events (id, index, lifecycle_position, block_id, block_event_type_id) VALUES (1, 0, 1, 1, 1), (2, 0, 1, 3, 1)`)
	h.exec(`INSERT INTO block_event_attributes (id, block_event_id, value, index, block_event_attribute_key_id) VALUES
	 (1, 1, ?, 0, 1), (2, 1, '7uatom', 1, 2), (3, 2, ?, 0, 1)`, evWallet, evOther)
	h.exec(`INSERT INTO tax_tx_inclusions (chain, height, tx_index, hash, tx_id, block_id, code, effective, recorded_at) VALUES ('mainnet', 200, 0, 'AA02', 2, 2, 0, true, '2025-04-01T00:00:00Z')`)
	marks := store(prior).marks
	// Only the rows of blocks before the as-of block (height 300) count.
	require.Equal(t, int64(1), marks.Sides.BlockEvents)
	require.Equal(t, int64(2), marks.Sides.BlockEventAttrs)
	require.NotEmpty(t, marks.Sides.Kinds)
	check := func() string {
		reason, err := store(asOf).historyChanged(marks, from, prior)
		require.NoError(t, err)
		return reason
	}
	require.Empty(t, check(), "nothing changed")
	again := func() {
		marks = store(prior).marks
		require.Empty(t, check())
	}

	// The fee correction rewrites what a failed transaction charged, in place.
	h.exec(`UPDATE tax_failed_tx_fees SET charged = '2500uatom' WHERE tx_id = 2`)
	require.Equal(t, "failed transaction fees were added before the as-of", check())
	again()
	// The same rewrite of a fee past the as-of only lowers the count.
	h.exec(`INSERT INTO blocks (id, time_stamp, height, chain_id, tx_indexed, block_events_indexed) VALUES (4, '2025-05-20T00:00:00Z', 350, 1, true, true)`)
	h.exec(`INSERT INTO txes (id, hash, code, block_id, memo) VALUES (9, 'CC09', 5, 4, '')`)
	again()
	h.exec(`INSERT INTO tax_failed_tx_fees (tx_id, charged) VALUES (9, '1uatom')`)
	require.Empty(t, check(), "a fee past the as-of")
	again()
	h.exec(`UPDATE tax_failed_tx_fees SET charged = '2uatom' WHERE tx_id = 9`)
	require.Equal(t, "failed transaction fees the saved trace read were removed or rewritten", check())
	again()

	// The indexer's upsert rewrites an attribute's value in place.
	h.exec(`UPDATE block_event_attributes SET value = '8uatom' WHERE id = 2`)
	require.Equal(t, "block event attributes the saved trace read were removed or rewritten", check())
	again()
	// Even with the same value: the row is new, and a full trace reads it.
	h.exec(`UPDATE block_event_attributes SET value = value WHERE id = 2`)
	require.Equal(t, "block event attributes the saved trace read were removed or rewritten", check())
	again()
	h.exec(`DELETE FROM block_event_attributes WHERE id = 2`)
	require.Equal(t, "block event attributes the saved trace read were removed or rewritten", check())
	again()
	h.exec(`INSERT INTO block_event_attributes (id, block_event_id, value, index, block_event_attribute_key_id) VALUES (2, 1, '7uatom', 1, 2)`)
	require.Equal(t, "block event attributes were added before the as-of", check())
	again()
	// Block 3 is the as-of block itself: its events are the new period's,
	// which a resume reads again, so rewriting them refuses nothing.
	h.exec(`DELETE FROM block_event_attributes WHERE id = 3`)
	require.Empty(t, check(), "an attribute removed at the as-of block")
	h.exec(`INSERT INTO block_event_attributes (id, block_event_id, value, index, block_event_attribute_key_id) VALUES (3, 2, ?, 0, 1)`, evOther)
	require.Empty(t, check(), "an attribute added at the as-of block")
	h.exec(`UPDATE block_events SET block_event_type_id = 1 WHERE id = 2`)
	require.Empty(t, check(), "an event rewritten at the as-of block")
	h.exec(`INSERT INTO block_event_attributes (id, block_event_id, value, index, block_event_attribute_key_id) VALUES (5, 1, '1', 2, 3)`)
	require.Equal(t, "block event attributes were added before the as-of", check())
	again()
	h.exec(`UPDATE block_events SET block_event_type_id = 1 WHERE id = 1`)
	require.Equal(t, "block events the saved trace read were removed or rewritten", check())
	again()
	// Events added for a block before the as-of, and past it.
	h.exec(`INSERT INTO block_events (id, index, lifecycle_position, block_id, block_event_type_id) VALUES (3, 1, 1, 2, 1)`)
	require.Equal(t, "block events were added before the as-of", check())
	again()
	h.exec(`INSERT INTO block_events (id, index, lifecycle_position, block_id, block_event_type_id) VALUES (4, 0, 1, 4, 1)`)
	h.exec(`INSERT INTO block_event_attributes (id, block_event_id, value, index, block_event_attribute_key_id) VALUES (4, 4, ?, 0, 1)`, evWallet)
	require.Empty(t, check(), "events past the as-of")
	// Another chain's heights say nothing about the as-of: the busy-wallet
	// read takes every chain's attributes by time, so its rows count at any
	// height.
	h.exec(`INSERT INTO chains (id, chain_id) VALUES (2, 'other-1')`)
	h.exec(`INSERT INTO blocks (id, time_stamp, height, chain_id, tx_indexed, block_events_indexed) VALUES (5, '2025-03-01T00:00:00Z', 900, 2, true, true)`)
	h.exec(`INSERT INTO block_events (id, index, lifecycle_position, block_id, block_event_type_id) VALUES (5, 0, 1, 5, 1)`)
	h.exec(`INSERT INTO block_event_attributes (id, block_event_id, value, index, block_event_attribute_key_id) VALUES (6, 5, ?, 0, 1)`, evWallet)
	require.Equal(t, "the index changed rows before the saved as-of", check(), "the journal sees the new block")
	again()
	h.exec(`INSERT INTO block_event_attributes (id, block_event_id, value, index, block_event_attribute_key_id) VALUES (7, 5, '3uatom', 1, 2)`)
	require.Equal(t, "block event attributes were added before the as-of", check())
	again()
	h.exec(`UPDATE block_event_attributes SET value = ? WHERE id = 6`, evOther)
	require.Equal(t, "block event attributes the saved trace read were removed or rewritten", check())
	again()

	// Types, keys and inclusions are digested whole.
	h.exec(`UPDATE block_event_attribute_keys SET key = 'delegator2' WHERE id = 1`)
	require.Equal(t, "block event types, attribute keys or transaction inclusions changed", check())
	h.exec(`UPDATE block_event_attribute_keys SET key = 'delegator' WHERE id = 1`)
	require.Empty(t, check(), "the same contents")
	h.exec(`UPDATE tax_tx_inclusions SET effective = false`)
	require.Equal(t, "block event types, attribute keys or transaction inclusions changed", check())
	h.exec(`UPDATE tax_tx_inclusions SET effective = true`)
	h.exec(`INSERT INTO block_event_types (id, type) VALUES (2, 'slash')`)
	require.Equal(t, "block event types, attribute keys or transaction inclusions changed", check())
	again()

	// A trace saved before these marks existed is traced in full.
	old := marks
	old.Sides.Kinds = ""
	reason, err := store(asOf).historyChanged(old, from, prior)
	require.NoError(t, err)
	require.Equal(t, "saved trace has no side-table marks", reason)

	// The run's own recheck sees a rewrite made while it went on.
	run := store(prior)
	since := func() string {
		reason, err := run.sinceStart(prior)
		require.NoError(t, err)
		return reason
	}
	require.Empty(t, since())
	h.exec(`UPDATE tax_failed_tx_fees SET charged = '3000uatom' WHERE tx_id = 2`)
	require.Equal(t, "failed transaction fees were added before the as-of", since())
	run = store(prior)
	require.Empty(t, since())
	h.exec(`UPDATE block_event_attributes SET value = '9uatom' WHERE id = 2`)
	require.Equal(t, "block event attributes the saved trace read were removed or rewritten", since())
}

// A run's recheck refuses when the journal was pruned past the run's own
// snapshot, or a side row it read was removed, while it went on.
func TestFlowSinceStartSideMarksPostgres(t *testing.T) {
	h := newEvidenceHarness(t)
	require.NoError(t, h.db.AutoMigrate(&FeeGrantUse{}, &IndexHole{}, &IndexHoleAddress{}, &IndexHoleClearance{}, &ValidatorRateSample{}, &IBCChannel{}, &TxInclusion{}))
	asOf := time.Date(2025, 4, 15, 0, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	newStore := func() *flowStateStore {
		st, err := newFlowStateStore(h.server, apiMainnet, dir, "sha256:b", "rules", nil, asOf)
		require.NoError(t, err)
		return st
	}
	since := func(st *flowStateStore) string {
		reason, err := st.sinceStart(asOf)
		require.NoError(t, err)
		return reason
	}
	h.exec(`INSERT INTO tax_fee_grants (tx_id, granter) VALUES (1, ?)`, evOther)
	run := newStore()
	require.Empty(t, since(run))
	h.exec(`DELETE FROM tax_fee_grants`)
	require.Equal(t, "fee grants the saved trace read were removed or rewritten", since(run))

	run = newStore()
	h.exec(`INSERT INTO tax_index_holes (chain, height, chain_txs) VALUES ('mainnet', 900, 1)`)
	require.Equal(t, "index holes, their addresses or clearances changed", since(run), "a hole past the as-of")
	h.exec(`DELETE FROM tax_index_holes`)

	run = newStore()
	require.Empty(t, since(run))
	// Entries from this run's own snapshot horizon on are all it needs; a
	// prune up to that horizon loses none of them, one past it does.
	h.exec(`UPDATE report_evidence_pruned SET below = pg_current_xact_id()`)
	if snap, _ := parsePgSnapshot(run.marks.Journal); snap.xmin == pgCurrentBelow(t, h) {
		require.Empty(t, since(run))
	}
	run.since = flowSinceStart{}
	h.exec(`UPDATE report_evidence_pruned SET below = (pg_current_xact_id()::text::bigint + 1)::text::xid8`)
	require.Equal(t, "the change journal was pruned past this run's start", since(run))
}

func pgCurrentBelow(t *testing.T, h *evidenceHarness) uint64 {
	var below uint64
	require.NoError(t, h.db.Raw(`SELECT below::text::bigint FROM report_evidence_pruned`).Row().Scan(&below))
	return below
}
