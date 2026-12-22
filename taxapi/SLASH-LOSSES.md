# Slash losses (OPS-897)

A validator slash burns part of the ATOM staked with it. The stored daily
balances already show the drop; this change makes the report show it too.
Each slash becomes a `slash_loss` row per wallet: a disposal for zero
proceeds that takes the wallet's lots by the report's lot method and goes on
Form 8949. A slash the scan cannot settle exactly gives an incomplete row
with no amount, flagged in readiness (`slash_loss_incomplete`), never a
guess. Methodology v39 on its branch, after v38 (Stride prices). The
returning-ATOM read took v40, so the merged release is v41.

Code: `slashloss.go` (the SDK's Keeper.Slash arithmetic), `slashscan.go`
(the scan, tables `tax_slash_scans` and `tax_slash_losses`), `slashabci.go`
(the same reads over abci_query for an archive with no REST API),
`slashrows.go` (report rows and exposure).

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

A slash is exact when the chain's slash formula, applied to the state read
at h-1, gives exactly the event's `burned_coins`. That formula covers bonded
tokens, unbonding entries started at or after the infraction, and
redelegations. When it does not match, the scan is incomplete. The sum of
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
- A run with no new slash costs one index read (0.48 s over 100,000 blocks,
  measured), one node status read, and one read of the settled scans. Heights
  that are already settled read nothing from the node.
- A new slash costs about 4 fixed node reads, plus one page per 1,000
  delegations, plus 2 per redelegation holder, plus one validator set read
  per height. That is a few seconds on our own node.
- Rows added: one `tax_slash_scans` row per slash. In 2026 there were 271
  slashes in 5.74 M blocks, about 0.75 a day. Plus one `tax_slash_losses` row
  per wallet with a loss, 298 to 5,872 per slash in the measured cases.
- Our node holds about 4 days of state, so an hourly scan always reaches a
  new slash. A slash it misses is stored incomplete and goes to (b).
- Watch the first run with the flag: the `slash at height ... exact` lines
  and the total time against the 60 minutes.

### (b) 2026 backfill from an archive

- Archive: Solva cosmoshub-4. Its origin is a credential, kept in Secret
  `apps/cosmos-tax-sdk-2025-archive` (`probe.toml`, `rpc`). It serves RPC
  only, so the scan uses `slashabci.go`. The budget is 10 calls a second, in
  total, shared with the other archive readers. The Job runs at
  `SLASH_SCAN_ARCHIVE_RPS=2.5`.
- Requests: about 12 per slash, plus one validator set read per height. For
  2026 (267 slashes at 169 heights) that is about 3,400 to 5,000 calls, 25
  to 35 minutes at 2.5 a second.
- Rungs: first a height with 1 slash, then a range holding 5, then all of
  2026. Each rung is checked with the exactness rule above.
- Manifest: bare-metal
  `cluster/apps/cosmos-tax-sdk-backfill/slash-scan-2026-<date>.yaml`.
  - A Job in `apps` on this branch's image, with `backoffLimit: 0` and a
    2 hour deadline.
  - Arguments: `--slash-scan --slash-scan-from=<h> --slash-scan-to=<h>`.
  - Secrets: the runtime database role from `cosmos-tax-runtime-pg-v2`.
    `ARCHIVE_RPC` is read from the archive Secret by a shell step that never
    echoes it, and is never put on the command line.
  - Egress to the archive, as the existing archive Jobs have.
  - Shipped with `scripts/cluster-apply`.

### (c) Between the API deploy and the end of the backfill

- Run the pending pass first: `taxledger --slash-scan
  --slash-scan-from=<last height of 2025>` against our own node, with no
  archive. It creates the tables. For every slash below the node's floor it
  stores an incomplete scan row ("the node no longer holds the state before
  the slash"). It makes one validator set read and runs in seconds. All 271
  of 2026's slashes map to a recorded validator (0 unmapped).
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
  methodology version, so v41 recomputes them.

### (d) Earlier years

- Next, 2025 back to the cosmoshub-4 start (5200791), one Job per year with
  the same rungs. The source is the Solva hub-4 archive, or the public
  Citizen Web3 hub-4 archive (20 calls a second, no key). Count each year's
  slashes with the index read first.
- Then cosmoshub-1 to 3 (2019 to 2021-02-18). Wallet W16 in the retail proof
  shows this matters. Its validator was slashed 0.01% twice on cosmoshub-3,
  at heights 1,126,591 (2020-03-13) and 3,612,462 (2020-10-06). The wallet
  was delegated both times and its shares did not change. Its lots carry the
  delegation at one token per share, from the earlier chains' rows. Its lot
  excess equals its shares minus its tokens exactly.
- That needs three things:
  - the legacy importer's slash events, checked to be present;
  - the slash rules of SDK 0.37 and 0.38, checked against the arithmetic
    here;
  - the Solva hub-1 to hub-3 archives (150 calls a second with our key) or
    Citizen Web3.
- Until that is done, these wallets keep the excess, and the proof tool
  flags them F3.
