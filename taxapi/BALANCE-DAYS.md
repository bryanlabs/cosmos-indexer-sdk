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
the new window. Unreadable shares/holdings, a later named index hole or a
disagreement keeps the wallet selected. A 32-byte account (share record,
interchain account, contract) is kept only when the window reaches below
`shareRecordsNamedFrom` (19639600 on cosmoshub-4): above it every message that
moves a share record names the record, so its rebuild reads only events the
planner's named query already reads, as a 20-byte wallet's does
(`stakerKeptWhy`). The plan line adds the 32-byte count to the skipped
stakers, and the dry run writes them to `skipped-32byte.txt`.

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

## Share record rewards paid without a receipt

Before Gaia v15 `MsgWithdrawAllTokenizeShareRecordReward` emitted only
`withdraw_tokenize_share_reward`, with no `coin_received`. The walk-back, the
segmented rebuild and the reconciliation credit that amount when the message
has no receipt of it (`settleShareRewards`), so a message with both is counted
once. Days stored before this change stay wrong before each such withdrawal
until those wallets are rebuilt from their first day.

## Coins of a refused IBC receive

Between Gaia v6 and Gaia v15 a `MsgRecvPacket` the chain refused could keep
the coin events of the transfer it undid. The walk-back, the segmented
rebuild and the reconciliation leave them out (`committedEvents`): the message
holds the packet's `recv_packet` and an error `write_acknowledgement` for it.
Refunds of failed or timed out sends have no `recv_packet` and still count.
Stored days before such a receive stay wrong until the accounts it names are
rebuilt from their first day.

## Changes to days already stored

The selection above looks at the heights of the days being added. A row
written later at an older height (an index hole filled, a late message, a
corrected failed-transaction charge, a grant or payer found later) is outside
it, so every run also follows changes by when they were written.

- `tax_balance_stale_cursors` keeps the database snapshot of the last read.
  The next run takes every change that snapshot could not see: blocks and
  addresses from `report_evidence_log` and `report_evidence_link`, and, by the
  row's own transaction id (any from the oldest transaction then running on,
  so rows written inside a savepoint count), rows of `tax_failed_tx_fees`, `tax_fee_grants`,
  `tax_fee_payer_moves`, `tax_tx_inclusions`, `tax_index_hole_addresses` and
  `tax_index_hole_clearances`.
- A change counts when its height is above the end of the first stored day and
  at or below the end of the last. Days are walked back from a newer block, so
  a change up to the last walk counts too, unless it is the block's own first
  index (within 5 minutes of its time). While a build is unfinished there is
  no upper limit. The accounts it names, plus those it was
  taken off, go to `tax_balance_stale`; the queue and the cursor move in one
  transaction.
- New days are appended first. The run only notes the snapshot and the stored
  heights before that; the changes are read after it, so neither the read nor
  a rebuild can delay or stop a new day. A run that dies between the two
  leaves its note, and the next one reads from there.
- After the append, queued accounts are walked over the whole span, fewest
  failures first, then oldest mark, while the run is younger than `-days-stale-budget` (50m).
  At that moment a walk still going is cut off, its database and node reads
  included, and nothing of it is stored; walks already finished are.
  The Job's own retries of a failed run count from that run's start
  (`budget_from`, up to 55 minutes back), so together they take one budget. Only
  days that differ are written, the supply rollup is corrected in the same
  transaction, and an account with no stored day gets one only if it held
  something. The rest waits for the next run.
- An account is held, its days untouched and the reason in `held`, when it
  names more than `-days-stale-rows` (20,000) event rows, is deferred, has
  days fenced or pending a reindex, is a validator's consensus account, failed
  three times by its own data, would turn an exact day incomplete, or would
  replace an exact stored figure with a rounded one. A person decides these:
  use `-days-rebuild`, or `-days-append -days-stale-held` with a higher
  `-days-stale-rows`; a new change also retries it.
- A walk cut off (`cuts`) goes first in the next run. After the second cut,
  once the walk had half the budget or more, the account is held as too long
  for the hourly run. Every later run skips and counts it, also with
  `-days-stale-held` and whatever changes for it; its stored days stay.
  Rebuild those accounts with a separate Job of `-days-stale-long`, started
  after the day's append with `--days-stale-budget=0` on the CronJob. It
  appends nothing, walks only them, with no time or row limit, stores each as
  it is done and takes it off the list. One that fails, waits for a gap or
  changed again meanwhile stays listed. An append of a new day stops the Job;
  start it again for the rest.
- Two causes hold nobody for good. A gap in the index (a block not indexed,
  or a hole that may name the account) above an exact stored day makes the
  account wait, unwalked and untouched; every run looks again and rebuilds it
  once the gap is repaired. A missing block ends when it is indexed. A
  recorded hole does not end by itself: an operator indexes the block and
  clears the hole with `taxledger -recheck-holes -apply -backup=<file>`. A node that cannot be read counts a try,
  also when the run ends first, which only moves the account back in the queue.
- A node that refuses the run itself (its newest block cannot be read, or lies
  below the stored days) fails the run, and the Job tries again. New days are
  committed before that, so a run that fails after its append has stored them.
- The last line of every run, also one that fails, stops early or has nothing
  queued, counts the accounts that wait and those held, by cause, and the
  permanent holds below. The error of a run that failed is the line before.
- A walk starts at the newest block, so an undelegation made since a day was
  stored gives that day's stake a rounding bound it was stored without. Where
  the walk agrees with the stored figure within that bound, the stored figure
  and its own bound (or none) stay, whatever else of the day changes. Where a
  figure stored without a bound is contradicted by a rounded one, the account
  is held.
- The events `taxpoolpayout` loads into the Gaia v11 upgrade block
  (`tax.ReconstructedBlocks`) reach no journal table, so loading them queues
  nobody. A later change of that block queues only the accounts its
  transactions and the events the chain returned name, never everyone the
  rebuilt events paid: those have their own rebuild and holds.
- `tax_balance_holds` keeps an account out of this rebuild for good, whatever
  changes later and also with `-days-stale-held`:
  `-days-hold-add=<file> -days-hold-reason=<why> -days-hold-by=<who>`, with
  one address per line and each account already stored. It takes the whole
  list or nothing and prints counts and line numbers, never addresses.
  `-days-hold-release=<file>` lets the days be rebuilt again. An explicit
  `-days-rebuild` does not read the holds: check its list against them.
- `-days-stale-dry-run` prints, read only, the queue the next run would work
  from and how many accounts it would walk or hold, by reason. How many days
  differ is known only from the walk.
- While `-days-supply-backfill-write` runs the queue waits, and a one-off
  correction of stored days refuses to write. An append of a new day still
  goes first and still voids the backfill, so start one after the day's append.
- While a backward build is unfinished the queue waits.
- The first run only records where to start. Changes before it are not looked
  for. Load the permanent holds before it: the Job retries a failed run, and
  the retry already rebuilds what changed since that start.
- A run exits with an error, after appending, when changes were lost to it
  (journal missing, untrusted, reinstalled or pruned past the cursor, a
  restored database). A change that names no block, or a journal whose
  definition changed since the last run, is counted and warned about
  every run. Both end with `-days-stale-baseline`, once the accounts changed
  meanwhile are rebuilt.
- Not followed: a deleted row names its block but not its own accounts, unless
  the block still names them; the former granter or payer when a recorded one
  is replaced; a change of recorded validator rates.
- A `-days-rebuild` prepared before a run that rewrote days refuses to write.
  Do not suspend the CronJob for a one-off job: set `--days-stale-budget=0` on
  it while the job runs. It then appends new days and queues changes but
  rebuilds nothing; the queue is worked once the setting is removed. Only a
  run that appends a day still makes a prepared rebuild refuse; rerun it then.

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
  wallet, slash day and rate-change day still needs retained evidence. A
  2026-12-21 attempt to replay the 2026-12-02 slash and rate-change day against
  the pruned fullnode stopped at `validator set: service HTTP status 500`
  before any wallet walk, because that day is below the node's retained state
  and the archive is unavailable. The held slash/rate fixtures and scratch
  Postgres tests cover the code path, but production copy evidence remains open.
- `taxledger -days-verify` is **not implemented** in this checkout. The safe
  existing production sampler is `-days-append-dry-run` (including a past-day
  replay). On **2026-12-21** the read-only production replay of **2026-12-18**
  completed in **6m42s** with **500 skipped** and **500 selected** wallets:
  all **500 skipped** rows were identical; **499 of 500 selected** matched on
  the first pass, and the one wallet that hit the 60-second statement timeout
  matched identically when rerun alone with a 300-second limit. Zero rows
  differed and zero remained failed. Logs and result files are retained under
  `~/.cache/cosmos-tax-check/ops809-dryrun-{small,500,named}-20261221*`; raw
  wallet lists are private and not in git. The temporary Jobs and manifests
  were removed after the run.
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

Before wallet diagnostics, opt in to `-days-append-dry-run-plan-only` with
`-days-append-dry-run=<new directory>` and a past
`-days-append-dry-run-day=YYYY-MM-DD` plus positive tip blocks. This terminal
preview pins the day as the replay does, plans the full append and verifies
that every mapped slash-affected staker is selected. It writes only aggregate
`preview.json` (0600 in the new 0700 directory), never selected/skipped address
files or wallet results, and never schedules or walks wallets. It requires a
day within the finished historical span. A concurrent extension does not make
that finished span ineligible. Failed cohort reads, missing mapped stakers,
and full-build fallback are errors and produce no preview file.

The counts include selected/skipped sizes, distinct slash unbonding/delegating
cohorts (unbonding takes precedence), missing selected stakers, and would-run
jobs per group and in total. Total is min(sample, skipped) +
min(sample, selected) + named entries + all slash unbonders +
min(sample, slash delegators). Cross-group duplicates remain separate jobs.
**Sample zero still includes every slash unbonder and every named entry.**
The preview does not sample or cap archive planning itself: full validator and
staker pagination still runs, so an independently bounded archive gateway and
an approved isolated input copy remain necessary. It proves planning only,
not wallet rebuild correctness or archive wallet-route compatibility. Without
the opt-in flag existing diagnostic execution and files are unchanged.

The following non-preview command uses an existing built day and one sampled
wallet per group, plus every slash unbonder and named entry;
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

## Stored response enrichment speed (ops809-balance-speed)

This branch optimizes enrichment after the stored holdings lookup. Selection,
persisted holdings, reconstruction, identity rules, user choices, pricing
policy, response fields and holding counts are unchanged. No deployment,
push, merge, production write or Linear change was made for this work.

### Implementation

- Bank metadata uses the configured node's paginated
  `/cosmos/bank/v1beta1/denoms_metadata` listing (`pagination.limit=1000`,
  `pagination.key=next_key`). Only complete listings are published, refreshed
  hourly with concurrent loads coalesced. Failed or looping pagination retains
  the previous map and retries in five minutes. Both endpoints share the
  original symbol fallback and maximum-exponent rules, including treating
  exponent-zero-only metadata as unknown. Successful point lookups remain
  permanent. Point misses/failures retry after five minutes; a refreshed bulk
  hit takes precedence over a cached miss.
- Distinct balance denoms prewarm with 32 workers, also limited to 32 warming
  operations across concurrent requests sharing an Oracle. Workers use
  `labelDenomUsing` with the completed paginated bank listing for the original
  trace/base resolution, recording listing misses without per-denom point
  lookups, then warm the base price and, on a miss, the exact voucher price as
  `buildRow` does. A listing miss is a confirmed missing metadata answer and is
  not retried as a point request during prewarm. When neither the base nor the
  raw denom appears in oracle metadata and the denom is not a fixed USD
  stablecoin, missing-price prewarm seeds the confirmed miss instead of issuing
  an oracle price request. Flagged lookalikes are not seeded. Aliases share
  price results within a request. Price, point metadata and trace network
  reads coalesce by key across requests. Price sources, the exact USDC peg,
  miss/settlement TTLs and mismatch rules are unchanged. Final lines still use
  `buildRow` and deterministic ordering, which retain the original point
  fallback if the listing and prewarm disagree; no user-specific row or
  decision is cached. Amounts-only reads do not prewarm.
- The Oracle transport retains enough idle connections for this pool rather
  than churning connections with the default two idle connections per host.
  Holding slices reserve final capacity. JSON keeps the existing compact
  standard encoder, without omission, truncation or new compression behavior.

### Verification and performance evidence

`go test ./taxapi -run 'Balance|Price|Meta|Label' -count=1`, using a new
loopback-only Postgres 16 scratch instance: **110 tests/subtests passed**, no
failures, one intentional skip for the opt-in live proof. The live proof passed
separately. Focused `-race` tests, `go vet ./taxapi`, `gofmt` and
`git diff --check` passed. Tests cover pagination, refresh/retry, negative
caching, coalescing, aggregate concurrency bounds and amounts-only bypass.
A frozen sequential filling loop from `55e61e6` pins mixed priced, unknown,
metadata-only, traced, alias, pegged and flagged assets, staking bounds,
provenance and downstream user overrides to identical enriched output.

One read-only production SQL statement (`default_transaction_read_only=on`,
`statement_timeout=60000`) privately saved the largest stored holdings object
on 2026-12-19: **29,112 holdings**, **2,167,140 textual JSON bytes** (the roughly
337 KB stored blob is compressed). No wallet identifier or holding value was
printed. Local `TestBalanceStoredLiveReadOnlySpeed` used this input and only
GET requests to real oracle/node endpoints through bounded loopback
port-forwards. No code was installed in production.

| Local real-data enrichment and JSON encoding | Elapsed | JSON bytes |
| --- | ---: | ---: |
| Frozen sequential filling, cold point-lookup client | 126.409 s | 8,295,950 |
| First optimized pass, cold client | 8.979 s | 8,295,950 |
| First optimized pass, warm, three repeats | 0.229 / 0.270 / 0.273 s | 8,295,950 |
| Follow-up optimized pass, cold point-lookup reference | 128.555 s | 8,295,950 |
| Follow-up optimized pass, cold client | 0.481 s | 8,295,950 |
| Follow-up optimized pass, warm, three repeats | 0.218 / 0.250 / 0.257 s | 8,295,950 |

All responses were byte-identical. The follow-up cold client made **2** metadata
listing requests, **0** point metadata queries, **188** price queries and
**195** trace queries, then the same three warm repeats made zero additional
metadata, trace or price requests. The sequential reference made **28,912**
point metadata queries and **29,111** price queries. The oracle supplied
**1,787** metadata entries. Timings include oracle metadata loading,
enrichment and JSON encoding, but exclude SQL, actual `/balance` handler
overhead and client transfer. Port-forwards add latency: the sequential
128.555 s does not replace the previously measured 55-to-73-second production
HTTP baseline, and the 0.481 s cold result is in-process, not yet a deployed
end-to-end HTTP measurement.

Isolated fake-server benchmarks, 29,112 distinct unknown denoms, three
one-iteration runs: sequential cold **7.53-7.82 s**, concurrent cold
**0.695-0.716 s**, concurrent warm **0.221-0.264 s**, including compact JSON.
Encoder-only: **24.5-32.1 ms**, **4,687,602 JSON bytes**, **164,905 gzip bytes**.
That highly repetitive synthetic compression ratio is not a measurement of
the real response. Encoding is not the dominant cold cost; a new encoder was
not justified. Real uncompressed output remains 8,295,950 bytes.

The follow-up closes the in-process cold gap: **0.481 s** for the heaviest
stored wallet with **0** point metadata lookups and **188** price requests,
because a completed bank listing is a confirmed missing metadata answer for
unregistered IBC dust and the oracle listing already confirms which base denoms
have no price. Final `buildRow` still preserves point fallback semantics, so
the response remains byte-identical to the point-lookup reference. Deployed
end-to-end HTTP performance, including SQL and the 8.3 MB response transfer,
must be measured after rollout and is not inferred from this local result.

The independent Opus reproduce-review could not run: its subscription reported
a monthly spend limit. No findings were produced; this is not a completed
review. Private logs/input are under `/tmp/ops809-speed-*` on worker-1. The
scratch database and port-forwards were stopped after verification.

## First nonempty production append, 2026-12-20

The 00:25 UTC CronJob on 2026-12-21 planned the first nonempty daily append
after the deploy. The CronJob manifest now runs `--days-workers=48` (bare-metal
commit `a6cca3fc`) because the original 12-worker run saturated only 50 milliwatts
of pod CPU while the production Postgres pod reached 32 CPU cores. The first
12-worker attempt rebuilt 3,627 addresses in 27 minutes, then I deleted that Job
after the worker increase as a maintenance step. The resumed Job rebuilt 10,000
of 11,752 remaining addresses in 31 minutes 22 seconds, about 319 addresses a
minute, before the overlapping 01:25 scheduled Job and manual Job competed and
one duplicate-key failure occurred. The scheduled Job completed at 01:38:05 UTC
with `appended 2026-12-20 to 2026-12-20, 15436 addresses rebuilt, 213 rows
stored`; its plan selected 15,436 addresses and skipped 530,201 unchanged
stakers. The overlapping manual retry was deleted when the scheduled Job
completed. The duplicate key was the expected primary-key conflict from two
append processes writing the same wallet-day concurrently, not a corrupted row.

The final state is `tax_balance_builds.to_day = 2026-12-20`, `appending_to`
null, `tax_balance_appended` empty, `tax_balance_days` **19,275,231** rows,
**3,606,316** distinct addresses, **19 GB**, and **4,641** rows for 2026-12-20
with no incomplete row on that day. The wall time across the first attempt and
the overlap was 73 minutes, so this run does not establish the under-one-hour
acceptance. The clean 48-worker rate projects about 50 minutes for a similar
15,400-wallet day; the next normal 00:25 UTC append will measure it with no
manual overlap.

The duplicate-key race also shows that `replaceWalletDays` should tolerate two
append processes if concurrencyPolicy is bypassed by a manual Job. This run was
completed by the scheduled Job; no data repair was needed.
