# Stored balance days: selection, corrections and acceptance

Owner: OPS-809. Incremental selection: INF-782. Code is on `tax-layer`.
This note records read-only production observations on 2026-12-20 and the
undeployed reindex-correction command. No production write was made.

## Exact daily selection

`taxledger -days-append` extends the finished span only when the index, ledger
scan and validator day-end rate samples cover each new UTC day. It retains the
ordinary event/account/operator, fee payer, grant payer, effective inclusion,
known-hole and in-force status-row rules. Event names cover two blocks before
the window through the resolved tip, catching downtime-slash entries and
stakers who left after the window. An unbounded window, including unknown-hole
addresses, an unmapped slash or double signing, falls back to a full build.

For a changed-rate validator, `appendStakes` compares the tokens shown by each
unchanged delegation's shares at the previous and every new day end. It calls
the same `rateBook.shown`/`chainTokens` logic as the walk-back, including decimal
precision and integer truncation. It does not use a relative-rate tolerance:
a one-uatom difference selects the wallet. An unchanged amount skips the wallet
only if its prior stored row exists, has no status or error bound, agrees with
every checked stake (including zero/no delegation), and has no row already in
the new window. A 32-byte account, unreadable shares/holdings, a later named
index hole or a disagreement keeps the wallet selected.

Every delegating and unbonding wallet of a validator slashed in the window is
selected. Slashes after the window also disable stake narrowing for that
validator and retain wallets holding its delegations or unbondings, since the
walk crosses that slash. An incomplete later index, unknown later hole,
unattributable later slash or double sign disables narrowing conservatively.
Missing tip validators, unit-rate tip validators, missing day-end rates, zero
shares and proved validator absences also keep all of that validator's stakers.

The rebuild is unchanged. Skipping means its full rebuild would store zero
new change rows, not that a small difference is rounded away. Wallet rows and
append resume markers commit together. A below-day-end node cannot record a
completed wallet. Old `not_reached` rows are redone despite resume markers.

## Correct a reindexed range

The indexer supports `base.reindex`, a height-input file and
`base.reindex-message-type`; it has no universal, complete touched-wallet
collector. Use the explicit reviewed list below, not an automatic guess from
only the replacement index. Include the union of old and new recipients,
operators converted to accounts, fee payers, grant payers and affected stakers
and unbondings. Expand the list conservatively if a slash cannot be bounded.
New event-only accounts without stored rows are accepted by invalidation.

1. Finish any existing balance build/append. Deploy the updated API and every
   balance writer before using the new fence. Older API images would fall back
   to a live walk on an unknown status, so mixed versions are not safe.
2. Before changing indexed history, preview then apply invalidation from the
   earliest affected UTC day. A height must first be resolved to its indexed
   block's UTC date. An earlier-than-built day clamps to the built start; an
   after-built day is refused. Review that a correction cannot affect the
   retained prefix. If that cannot be established, use the full built start.
3. Invalidation atomically replaces each touched suffix with a
   `reindex_pending` row, clears its append markers and transfers any deferred
   wallet out of the ordinary deferred queue. The prefix and other wallets and
   chains are untouched. Later invalidation cannot move an earlier fence
   forward. Repeat of the same boundary is safe.
4. The API returns `incomplete`, with no balance lines, on fenced days, even
   beyond the built end. It never falls back to a walk over partially replaced
   history. Ordinary builds and appends refuse while a fence exists. An older
   deferred build cannot overwrite a wallet removed from its queue.
5. Finish and verify the range reindex and any ledger/fee/rate corrections.
   Then preview and apply the same list's suffix rebuild. It walks every day,
   including the first corrected day, against the preserved preceding row.
   Equal holdings need no new row: carry-forward remains lossless. Already
   built heavy wallets use the segmented walk, not a lifetime-sized read.
6. Every replacement wallet commits together under the build lock, or none
   does. Failed walks, changed build/fence generations, failed evidence writes
   and digest mismatches leave the fence intact. The command must be rerun
   after such a failure. Resuming normal appends does not clear it.

Both operations require the exact touched-file SHA256 and a new private output
directory, writing `before.jsonl`, `after.jsonl` and `rollback.sql` before commit.
The rollback is a private row-restoration aid, not permission to restore stale
balances after index changes. It intentionally does not reinstate old resume
markers or deferred ownership. Rebuild normally after a reindex instead.

### Prepared commands, not executed on production

Run in an approved maintenance Job using the newly built image, mounted
private evidence storage and the existing DB/node/absence-proof configuration.
`TOUCHED_FILE`, `TOUCHED_SHA`, `FROM_DAY`, `EVIDENCE_ROOT`, `ABSENT_FILE` and
`ABSENT_SHA` must identify the reviewed inputs. No cluster Job was created.
The first command previews without database writes; the second applies the
fence and therefore requires separate production approval.

```sh
taxledger -chain=mainnet -days-rebuild="$TOUCHED_FILE" \
  -days-rebuild-sha256="$TOUCHED_SHA" -days-invalidate-from="$FROM_DAY" \
  -days-rebuild-statement-timeout=60s \
  -days-rebuild-out="$EVIDENCE_ROOT/invalidate-preview"

taxledger -chain=mainnet -days-rebuild="$TOUCHED_FILE" \
  -days-rebuild-sha256="$TOUCHED_SHA" -days-invalidate-from="$FROM_DAY" \
  -days-rebuild-statement-timeout=60s -days-rebuild-write \
  -days-rebuild-out="$EVIDENCE_ROOT/invalidate-apply"
```

After reindexing and ledger/rate verification, the following previews the
complete replacement through the current built end. The final command needs
approval and the digests from that reviewed preview (`AFTER_SHA` hashes the
JSONL with top-level `anchor_height` fields removed, as `RebuildExpect` does).
Each directory must be new.

```sh
taxledger -chain=mainnet -days-rebuild="$TOUCHED_FILE" \
  -days-rebuild-sha256="$TOUCHED_SHA" -days-rebuild-from="$FROM_DAY" \
  -days-rebuild-statement-timeout=60s -days-workers=1 \
  -absent-proofs="$ABSENT_FILE" -absent-proofs-sha256="$ABSENT_SHA" \
  -days-rebuild-out="$EVIDENCE_ROOT/rebuild-preview"

taxledger -chain=mainnet -days-rebuild="$TOUCHED_FILE" \
  -days-rebuild-sha256="$TOUCHED_SHA" -days-rebuild-from="$FROM_DAY" \
  -days-rebuild-statement-timeout=60s -days-workers=1 -days-rebuild-write \
  -absent-proofs="$ABSENT_FILE" -absent-proofs-sha256="$ABSENT_SHA" \
  -days-rebuild-expect-before-sha256="$BEFORE_SHA" \
  -days-rebuild-expect-after-sha256="$AFTER_SHA" \
  -days-rebuild-out="$EVIDENCE_ROOT/rebuild-apply"
```

The dry paths set read-only and the statement timeout as driver connection
parameters. The Go driver does not apply `PGOPTIONS` by itself.

## Local verification of this change

Scratch Postgres 16 on loopback, using only connection-local temporary test
tables: **60 targeted tests/subtests passed, 0 failed, 0 skipped** across
`taxapi` and `taxledger`. The full `taxledger` suite separately passed
**20 tests/subtests, 0 failed, 0 skipped**, including its runtime-parameter PG test.
`go vet ./taxapi ./taxledger`, `gofmt` and `git diff --check` passed. Logs are
in `/tmp/ops809-invalidate-pg/` on worker-1. The first full CLI run used a
key/value DSN that its existing runtime test parses as a URL; rerunning with a
Postgres URL passed without changing that test.

An independent Opus reproduce-review was attempted with a four-minute bound,
but timed out without producing findings. Do not count that as a completed
cross-review. No production deployment, push, merge or ticket edit was made.

## Production observations and acceptance gaps

Read-only SQL sessions explicitly forced `default_transaction_read_only=on`
and `statement_timeout=60000`. No wallet identifiers or amounts were emitted.

- At **2026-12-20 18:25:32 UTC**, the mainnet built span was **2025-01-01 through
  2026-12-19**. No build/append was active; `updated_at` was
  `2026-12-20 02:13:10.329844+00`. Deferred count: **0**. Actual stored row count:
  **19,270,590**. Total relation size, indexes included: **20,102,176,768 bytes**
  (`pg_size_pretty`: **19 GB**). This is the current two-year span, not acceptance
  of a complete 2021-onward Hub 4 build.
- At **18:26:47 UTC**, the first three distinct stored accounts in index order
  were looked up on **2025-01-01, 2026-12-18 and 2026-12-19**. All **9 of 9**
  wallet-days found an exact status-free JSON object at or before the target.
  This verifies tiny carry-forward reads, not independent balance equality.
- The active CronJob is hourly at `:25`, unsuspended, on
  `4c2d3ab-appendnarrow` (digest
  `sha256:c6c284331783166a9336c94fbe15eefaae213907f323a3b61b8acbe761773399`).
  Retained Jobs at **17:25:00 to 17:25:04** and **18:25:00 to 18:25:04 UTC**
  both logged `nothing to append after 2026-12-19 yet`.
  Four-second no-op Jobs do **not** prove a normal daily top-up under one hour.
  The build timestamp proves completion by 02:13, but does not establish its
  start, selected-wallet count or elapsed rebuild time. A retained nonempty
  append log/timing is still required.
- INF-782's Dec 17 ticket comment reports the measured baseline: **560,687**
  selected, **555,296** stakers, **550,961** stakers-only; transaction attributes
  **8,952**, block attributes **457**, fee payers **6,475**, status rows **5**,
  other listed rules **0**, non-staker union **9,195**. These rule totals overlap.
  Of the first **90,477** rebuilt, **1,265** stored rows; **14** were stakers-only
  with 1 to 2 uatom movement. These are prior ticket evidence, not a fresh
  whole-production remeasurement or the full pairwise overlap matrix.
- Existing tests pin truncation (`TestStakeShown`, including a one-uatom move
  and non-binary-exact rates), conservative validator/stored-row fallbacks,
  mapped and unmapped slashes, after-window slashes and unbonding. The new
  `TestNarrowedAppendMatchesFullRebuildPostgres` runs actual wallet walks:
  one skipped unchanged staker yields **zero rows** and a one-uatom boundary
  staker is selected with the same row as the full rebuild. These are scratch
  fixtures, not 500 skipped plus 500 selected production-wallet evidence.
- `TestSegmentedHoldingsMatchesWalkBackPostgres` independently exercises
  segmented versus eager walks over synthetic transfers, fees, staking,
  slashes, redelegation, unbonding and pruned state. Reindex tests compare the
  ordinary and heavy corrected suffix to a fresh full walk, preserving every
  prefix row, and check fences, rollback, generation changes and no live
  fallback. A real test-copy matrix for the heaviest ordinary wallet, ordinary
  wallet, slash day and rate-change day still needs retained evidence.
- `taxledger -days-verify` is **not implemented** in this checkout. The safe
  existing production sampler is `-days-append-dry-run` (including a past-day
  replay). No retained completed 500/500 narrowing dry-run result was found
  in the bounded local artifact/Job search. Its code is not proof of a run.
- Daily total-supply reconciliation and one archive date per built month were
  **not run**. No daily supply verifier exists in the checked Go tooling;
  implementing one needs careful module-account accounting to avoid counting
  pooled staking tokens twice. Zero deferred wallets alone does not prove it.
  The separate forward builder in the original proposal was not built: actual
  stored days use walk-back. Do not label shared-core equality an independent
  forward-state proof.
- Existing `tools/balanceexpect` fetches archive holdings;
  `tools/balancecheck -heights ... -expect ... -out ... -no-migrate` compares
  them while printing counts only. A fresh heaviest-wallet HTTP speed test
  and the full monthly archive matrix remain. The nine SQL lookups are not
  evidence of the subsecond API requirement.
- At **18:28 UTC**, live `alert-agent` had desired/available replicas **0/0**,
  and the live Alertmanager config had no active alert-agent route. Repository
  routing documents the INF-757 hold. Definitions for
  `CosmosTaxBalanceDaysStalled` and `CosmosTaxBalanceDaysBehind` exist, but
  delivery to alert-agent cannot currently pass. No alert was fired.

### Prepared read-only narrowing replay

This command uses an existing built day and one sampled wallet per group;
it still enumerates validators/stakers to plan and is not a trivial node read.
Run only in an approved bounded maintenance Job with private output and memory
monitoring, not beside a busy collection job. Increase to 500 only after the
small proof passes. It was deliberately not launched during this task.

```sh
taxledger -chain=mainnet -days-append-dry-run="$EVIDENCE_ROOT/replay-small" \
  -days-append-dry-run-day=2026-12-18 -days-append-dry-run-tip-blocks=600 \
  -days-append-dry-run-sample=1 -days-append-dry-run-seed=1 \
  -days-append-dry-run-statement-timeout=60s -days-workers=1 \
  -absent-proofs="$ABSENT_FILE" -absent-proofs-sha256="$ABSENT_SHA"
```

For an archive spot check, `WALLET_FILE` contains only the approved 1 to 3
wallets and `HEIGHTS` the reviewed UTC day-end heights. `ARCHIVE_REST` must be
our documented archive origin. Run these in a bounded maintenance process with
a private new output directory. `balancecheck` must connect as a preconfigured
read-only DB role whose server-side statement timeout is 60000 ms; these tools
do not install those connection settings from `PGOPTIONS`.

```sh
balanceexpect -archive-rest="$ARCHIVE_REST" -heights="$HEIGHTS" -rps=1 \
  -out="$EVIDENCE_ROOT/archive.jsonl" < "$WALLET_FILE"
balancecheck -no-migrate -heights="$HEIGHTS" \
  -expect="$EVIDENCE_ROOT/archive.jsonl" -out="$EVIDENCE_ROOT/walk.jsonl" \
  < "$WALLET_FILE"
```

These compare the live walk with archive state, not necessarily the stored row.
Retain the day-replay stored-row comparison alongside them. Do not infer supply
closure, all-month coverage or a heaviest-wallet speed result from this sample.
