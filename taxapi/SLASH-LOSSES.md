# Slash losses (OPS-897)

A validator slash burns part of the ATOM staked with it. The stored daily
balances already show the drop; this change makes the report show it too.
Each slash becomes a `slash_loss` row per wallet that takes the wallet's
lots by the report's lot method. A slash the scan cannot settle exactly gives an incomplete row
with no amount, flagged in readiness (`slash_loss_incomplete`), never a
guess. The integrated methodology is v44 (2026-12-30), retaining the
shipped calendar-date holding periods and the deployed report rules.

Code: `slashloss.go` (the SDK's Keeper.Slash arithmetic), `slashscan.go`
(the scan, tables `tax_slash_scans` and `tax_slash_losses`), `slashabci.go`
(the same reads over abci_query for an archive with no REST API),
`slashrows.go` (report rows and exposure).

## How the loss is reported

The units leave the lots, always. Where their basis goes is a separate
question, and a burn on chain does not answer it.

- Default: the lots taken are their own lines, with basis, acquisition date
  and holding period: `GET /slash-losses` (CSV, or `format=json` for totals)
  and `slash_losses` beside the Schedule D totals. Form 8949 and the
  Schedule D totals leave them out, and `/8949` says how many it left out in
  `X-Slash-Loss-Lines`.
- `slash_losses=form_8949` on `/8949` and `/schedule-d`: the same lines are on
  the form for no proceeds, and the totals include them. This is the filer's
  own position.

Why the default is not a capital loss:

- 26 USC 1222 defines a capital loss as a loss from a sale or exchange. A
  slash destroys the units and pays nothing.
- Section 165(g), which treats worthlessness as a sale or exchange, covers
  securities only. CCA 202302011 reads it as not covering a cryptocurrency.
  That memo is not precedent, and is about a price decline, not a burn.
- Without that, an individual investor's loss under 165(c)(2) is generally a
  miscellaneous itemized deduction (the same memo), which section 67 disallows
  for years beginning after 2017. Public Law 119-21 removed the 2025 end date.
- A capital loss put on the form by default would lower a filer's tax on a
  position nobody chose. Left off, nothing is lost: the lines carry every
  column the form needs.

The first version (never released) put every slash on Form 8949.

Burned governance deposits (`gov_deposit_burn`) are still on Form 8949 for no
proceeds. The same question applies to them and is not settled here.

## Proofs so far (read-only, 2026-12-22)

- The 2026-12-21 downtime slash on our own node: 2,633 delegations, every
  loss exact. For 3 small and 3 median delegators, the stored balance drop
  across the slash equals the computed loss in base units.
- The archive path, through the RPC-only reads, on the 17-slash block
  32887820 from the Solva archive. Rung 1 and rung 5 passed. For all 5
  slashes, the slash formula on the state read reproduces the event's
  `burned_coins` exactly. For 3 sampled delegators of each, the archive's
  balance drop equals the computed loss. The 5 slashes had 443 to 23,286
  delegations and took 48.9 s at 2.5 calls a second.

## The exactness rule

A slash can be exact only when the chain's slash formula, applied to the
state read at h-1, gives exactly the event's `burned_coins`, and no
unmodeled attribution path applies. The aggregate burn is necessary, not
sufficient to prove each wallet's loss. The formula covers bonded tokens,
unbonding entries started at or after the infraction, and redelegations.
When it does not match, the scan is incomplete.

The scanner also reads each redelegation destination's unbonding entries.
An eligible positive entry for the redelegating wallet makes the scan
incomplete: modern SDKs burn destination unbondings before delegation
shares, which this engine does not yet model. No amount is booked for that
scan. An inferred double-sign height does not establish destination-entry
eligibility, so any active positive destination entry for that wallet is
conservatively held. Unrelated wallets, zero balances, matured unheld
entries, and entries before a known infraction do not trigger this hold.

Scan revision 1 records this validation. Older results, including earlier
`exact` rows, are rescanned rather than reused. Reports render them as
incomplete until then. A pruned reader never replaces existing operator-keyed
archive evidence with an empty state-unavailable result: known wallet rows,
amounts and reasons remain stored while obsolete results are rendered
incomplete. Resolving a `valcons:` placeholder records its consensus-to-operator
mapping and removes only that slash's placeholder and losses, in the same
transaction as its replacement; a rerun also removes a stale placeholder
beside an already-exact operator. The durable mapping prevents a later pruned
reader from recreating an alias for a removed validator. The sum of
the per-wallet bonded losses is not the bonded burn. Each delegator's shown
tokens are truncated, so the two differ by at most one base unit per
delegator: measured from -7 to +278 base units, with 443 to 23,286
delegations. Each wallet's loss is its own shown drop, which is what its
balance does. Every rung is checked like this:

1. every scan row in the rung is `exact`;
2. |bonded losses - bonded burn| <= delegations, per slash;
3. for 3 sampled delegators per slash, the archive balance drop equals the
   stored loss.

The first failure stops the ladder.

## Release ladder

### (a) Hourly top-up (`balance-append` CronJob, 60 minute target)

- The image can ship with the scan off. The scan runs only with
  `--days-append-slash-scan`. Add that flag only after the 00:25 UTC top-up
  of 2026-12-23 has proved its timing on the old image.
- Selection covers all indexed slash history, not only the node's current
  state window, so a missed run cannot silently hide older slashes. Current
  revision exact scans are durable checkpoints and need no validator/state
  reread. Incomplete scans remain eligible for archive retry. Earlier timing
  measurements over a 100,000-block window do not measure this full-history
  selection.
- A new slash costs about 4 fixed node reads, plus one page per 1,000
  delegations, plus 2 per redelegation holder, destination-unbonding pages, and one validator set read
  per height. That is a few seconds on our own node.
- Rows added: one `tax_slash_scans` row per slash. In 2026 there were 271
  slashes in 5.74 M blocks, about 0.75 a day. Plus one `tax_slash_losses` row
  per wallet with a loss, 298 to 5,872 per slash in the measured cases.
- Our node holds about 4 days of state. Even after an outage longer than
  that, the next scan selects missed older slashes and stores them
  incomplete for (b), instead of starting selection at the moving floor.
- Watch the first run with the flag: the `slash at height ... exact` lines
  and the total time against the 60 minutes.

### (b) 2026 backfill from an archive

- Archive: Solva cosmoshub-4. Its origin is a credential, kept in Secret
  `apps/cosmos-tax-sdk-2025-archive` (`probe.toml`, `rpc`). It serves RPC
  only, so the scan uses `slashabci.go`. The budget is 10 calls a second, in
  total, shared with the other archive readers. The Job runs at
  `SLASH_SCAN_ARCHIVE_RPS=2.5`.
- Requests: about 12 per slash, plus one validator set read per height. For
  2026 (269 slashes at 171 heights on 2026-12-30) that is about 3,400 to 5,000 calls. The
  17 slashes at height 32887820 took 4 min 10 s on 2026-12-30 with the
  archive's allowance in full use by other readers, about 15 s a slash, so
  allow 65 to 90 minutes for the year.
- A read the archive turns away (429, 5xx or no answer) is repeated for up to
  10 minutes before the Job stops. Settled slashes are stored as they finish,
  so running the same Job again continues from there.
- Rungs: first a height with 1 slash, then a range holding 5, then all of
  2026. Each rung is checked with the exactness rule above.
- Manifest: bare-metal
  `cluster/apps/cosmos-tax-sdk-backfill/slash-scan-2026-<date>.yaml`.
  - A Job in `apps` on this branch's image, with `backoffLimit: 0` and a
    4 hour deadline.
  - Arguments: `--slash-scan --slash-scan-from=<h> --slash-scan-to=<h>`.
  - Secrets: the runtime database role from `cosmos-tax-runtime-pg-v2`.
    `ARCHIVE_RPC` is read from the archive Secret by a shell step that never
    echoes it, and is never put on the command line.
  - Egress to the archive, as the existing archive Jobs have.
  - Shipped with `scripts/cluster-apply`.

### (c) Between the API deploy and the end of the backfill

- Run the pending pass first: `taxledger --slash-scan` over all heights
  against our own node, with no archive. It creates the tables. For every
  slash below the node's floor it stores an incomplete scan row ("the node no
  longer holds the state before the slash"). Starting it at 2026 would leave
  the 525 slashes of 2021 to 2025 with no row at all, which reads as no loss.
  It makes one validator set read and runs in seconds. All of 2026's slashes
  map to a recorded validator (0 unmapped); earlier years were not checked,
  and one that does not map is stored under its consensus address.
- Before the API deploy, check that the API role and the read-only check role
  can SELECT both tables.
- Then deploy the API. A wallet staked to a slashed validator then gets an
  incomplete `slash_loss` row with no amount, counted in readiness. "Staked"
  means stake in its stored day before the slash, or delegation rows to or
  from the validator. Each backfill rung turns its scans exact, and the real
  loss replaces the incomplete row.
- Deploying the API before the pending pass would show no slash row at all
  (the tables would not exist yet), so the pass goes first.
- Wallets with no slash exposure are byte-identical (the golden test).
  Finalized stored reports are not changed. Cached reports are keyed by the
  methodology version, so v44 recomputes them.

### (d) Earlier years

- Next, 2025 back to the cosmoshub-4 start (5200791), one Job per year with
  the same rungs: 133 slashes in 2025, 72 in 2024, 53 in 2023, 105 in 2022
  and 162 in 2021. The source is the Solva hub-4 archive, or the public
  Citizen Web3 hub-4 archive (20 calls a second, no key).
- `burned_coins` is on the slash event only from block 19649101 (March 2024).
  The 333 older slashes have nothing on the event to check the formula
  against, and a downtime one is still marked exact. Before those years run,
  check them against the validator's own token drop, or keep them incomplete.
- Then cosmoshub-1 to 3 (2019 to 2021-02-18). Wallet W16 in the retail proof
  shows this matters. Its validator was slashed 0.01% twice on cosmoshub-3,
  at heights 1,126,591 (2020-03-13) and 3,612,462 (2020-10-06). The wallet
  was delegated both times and its shares did not change. With the state the
  cosmoshub-3 archive holds the block before each, the arithmetic here gives
  the chain's own burn and the chain's own drop in the delegation at both
  heights. The two losses are 2 base units more than the wallet's lot excess
  (checked 2026-12-30).
- The scan cannot read those chains yet: the slashes are not in the index as
  block events, and SDK 0.37 and 0.38 answer `custom/staking/...` queries,
  not the gRPC paths the scan uses.
- That needs three things:
  - the legacy importer's slash events, checked to be present;
  - the slash rules of SDK 0.37 and 0.38 checked for unbonding and
    redelegation entries (W16's two slashes had neither);
  - the Solva hub-1 to hub-3 archives (150 calls a second with our key) or
    Citizen Web3.
- Until that is done, these wallets keep the excess, and the proof tool
  flags them F3.
