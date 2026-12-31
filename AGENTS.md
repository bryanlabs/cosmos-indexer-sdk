# cosmos-indexer-sdk — agent guide

Fork of DefiantLabs `cosmos-indexer` (+ `probe`). The BryanLabs work lives on the
**`tax-layer`** branch, which is what ships — `main` tracks upstream.

Every release is built from the tip of `origin/tax-layer`. Merge a feature or
security branch into it first, then run `scripts/release-check` before
`pod-build`: it refuses when the checkout lacks a commit that is already live.
A December 2026 security release built from a side branch dropped the
month's other fixes from the live site; this check exists for that.

## What this is
A Go app that indexes any Cosmos SDK chain into a generalized Transaction/Event
Postgres schema, plus a BryanLabs **tax layer** on top. It is the backend for the
website's **/tax** section and replaced the retired `cosmos-tax-cli`.

## What runs in production (built from this repo)
Image `ghcr.io/bryanlabs/cosmos-tax-sdk` (built from `Dockerfile.tax`), deployed in
k8s namespace `apps` as two trios (mainnet + a parallel `-testnet-*`):
- `cosmos-tax-sdk-indexer` — writes txs/events into Postgres (`taxindexer`).
- `cosmos-tax-sdk-api` — serves the tax HTTP API (Service `:8082`) (`taxapid`).
- `cosmos-tax-sdk-postgres` — the database.

## The BryanLabs tax layer (the part you'll usually touch)
- `taxapi/` — the HTTP API: `server.go` (routes), `assetreview_runtime.go`
  (`/asset-review` readiness/audit, decisions keyed by record ID,
  `denom:<raw>` or `policy:spam`, groups per token and the reason glossary in
  `reviewreasons.go`; see `taxapi/ASSET-REVIEW.md`), `balances.go` (`/balance` = live
  node read via `NODE_REST_API`, persisted to `balance_snapshots`), `form8949.go`,
  `form990t.go` (reports/forms), `stakinginflation.go` (`GET
  /staking/inflation`, INF-748: ATOM minted per day, month or year from every
  cosmoshub-4 block's mint event, where it went, supply, stated vs actual
  inflation and stated, paid, after-commission and real APR; serves the
  embedded `stakingdata/inflation_daily.json`, built from raw block results by
  `scripts/staking-inflation/` (extract, merge with its checks, export; README
  there); replace the file and rebuild to extend it until the daily job writes
  a table). `mystaking.go` (`GET /staking/my-staking`, INF-749): one
  holder's wallets per validator for a period. Rewards are the `/income`
  rows (same filter, `reconciliation` proves the sum), commission paid is an
  estimate from `tax_staking_validator_days`, yield from those days over
  `tax_validator_rates` tokens, votes from `proposal_vote` events (two reads,
  the second with seqscan and hashjoin off) against the node's proposal
  list, commission changes from create and edit validator messages.
  Slashing stays null until the ledger records it. Private: no cache.
- Packet-form IBC receipts (OPS-894, methodology v40, 2026-12-22): Hub ibc_in
  rows indexed before 00c810e (heights about 29.1M to 33.74M) store the
  packet denom, not the credited coin: `transfer/channel-N/uatom` for ATOM
  coming home, plain `uatom` for another chain's ATOM, sender-side names for
  other tokens. `taxapi/ibc_receipt_denoms.go` reads each as the one ICS-20
  local denom (`tax.IBCReceiveDenoms`, v1 channels or v2 `transfer/<client>`)
  the chain credited the receiver in that amount; drops a row whose receiver
  was credited nothing while the events say what was credited (bank events,
  `ibccallbackerror-*`, or an error acknowledgement); leaves the rest
  flagged. The chain's credit decides, never the symbol. Stored rows are
  unchanged; a reindex of that span would retire the read-time rule.
- Slash losses (OPS-897, methodology v44, 2026-12-30): `taxapi/slashloss.go`
  computes each delegator's exact loss from a slash with the SDK's Keeper.Slash
  arithmetic on the state before the slash block, `slashscan.go` stores it in
  `tax_slash_scans` and `tax_slash_losses` (`taxledger -slash-scan`, and after
  `-days-append` with `-days-append-slash-scan`), and `slashrows.go` reads it into reports as
  `slash_loss` rows that take the lots by the lot method. `slashreport.go`
  lists the basis apart from Form 8949 (`GET /slash-losses`) unless the request
  says `slash_losses=form_8949`. A slash the
  scan cannot settle gives an incomplete row with no amount, never a guess.
  Older slashes are scanned from an archive over RPC alone (`slashabci.go`).
  Release ladder, proofs and the exactness rule: `taxapi/SLASH-LOSSES.md`.
- Gifts given (OPS-897, methodology v45, 2026-12-30): a transfer, IBC transfer
  or NFT transfer sent and tagged gift takes its lots by the lot method but is
  no sale: `taxapi/giftreport.go` keeps its lines off Form 8949 and out of
  Schedule D and lists amount, date given, basis and acquisition date for the
  recipient (`GET /gifts-given`). The tag on a fee, swap leg, expense or NFT
  sale changes no figure, and a report without a sent gift is as in v44. The
  lost tag is unchanged: a disposal at market value.
- Coins of an NFT trade (OPS-894, methodology v46, 2026-12-31): stored
  `nft_sale` and `nft_mint` rows hold the price, not what the wallet paid or
  received. `taxapi/nft_coins.go` sets each row at read time to the coins the
  message's bank events moved for it and records the exceptions in the detail
  key `nft_coin` (escrow, earlier_transfer, other_row, other_address, self,
  not_established). `nftCoinLeg` then gives Form 8949 and positions the coin
  side: a purchase disposes of the coins paid, a sale opens a lot of the coins
  received. Tax-software imports carry the coin side only. Commission flows
  switch it off (`nftCoinsOff`) and keep their own netting of sales.
- A plain transfer a wallet sends to itself (`Row.selfTransfer`, v46) is a
  record: no lot, no disposal, no import row, a memo in the journal.
- Reporting currencies (OPS-761, methodology v37, 2026-12-20): `taxapi/fx.go`
  reads the public ECB EUR-base archive, caches a cross-rate per currency and
  UTC day in memory, and serves `GET /fx-series`. `reporting_currency` defaults
  to USD on events, journal, positions, income, delegator-report,
  validator-statement, balance-statement and past-date balance. USD remains
  authoritative; a non-USD request adds adjacent reporting columns and FX
  provenance without changing USD cells. Flow totals convert unrounded daily
  values before rounding; positions and balance snapshots translate unrounded
  USD source values at the snapshot date, not a local-jurisdiction cost basis.
  Weekend/holiday carry is limited to seven calendar days so a retired or
  suspended currency cannot silently reuse a years-old fixing. The journal rounds each reporting cell on its own, as the income
  report's printed rows (OPS-894), then balances entries with explicit reporting-only rounding lines,
  never hidden USD changes. Missing FX is
  unavailable, not zero. No DB table, migration, credential or background job
  is needed. Exact site contract, currencies, CSV ordering, JSON fields,
  fallback and test commands: `taxapi/REPORTING-CURRENCY.md`. Keep that contract
  and the platform tax route documentation aligned when wiring the site.
- Methodology v8 surfaces (2026-10-15): `tax/catalog.go` (everything the
  indexer watches, served as `GET /catalog`; the website renders it as
  `/tax/coverage`, so a new category, contract or tag belongs here first),
  `taxapi/attestation.go` (validator jurisdictions, on-chain only: the
  scanner reads successful `txes` whose memo starts with
  `bryanlabs-tax:jurisdiction v1 country=XX [entity="..."] [source=https://...]`
  and records one when the signer is the operator account behind a
  cosmosvaloper address; latest block wins, `country=none` revokes, the tx
  hash is the source; `GET /validators/jurisdictions` lists them with the
  validator's current status, `GET /validators/attest/check` validates a memo
  and names the signer; reports take a `JurisdictionFunc` and everything
  without an attestation is `undisclosed`; nothing is ever seeded or matched
  by moniker), `tax/gaia_versions.go` (the reviewed Gaia releases and upcoming changes) with
  `taxapi/chainreleases.go` (the daily watcher that records
  `chain_release_checks` and flags unreviewed releases; `GET /chain/releases`),
  `taxapi/assetreview_runtime.go` `applyUserPrices` (user-entered USD for
  price-missing rows through `price:<denom>@<day>` and `price:<row key>`
  asset decisions, labelled `price_source=user` in every output; see
  `taxapi/ASSET-REVIEW.md`),
  `taxapi/tags.go` (the `tags` query parameter on every export and report,
  vocabulary in `tax/catalog.go`), `taxapi/journal.go` (double-entry USD ledger
  in date order with `price_usd`, `counterparty`, `validator`,
  `validator_country` and `methodology_version` per line; every entry
  balances in whole cents, a swap's difference line closing its rounded
  legs, and `BuildJournal` refuses an entry that does not, answered 500),
  `taxapi/positions.go` (open lots, USD rounded to cents, loads the whole
  history so out-of-window `asset_decisions` are accepted),
  `taxapi/owntransfers.go` (OPS-827 own transfers: `own_transfers=auto` on
  `/report-job` pairs plain transfers between the report's wallets; on
  `/8949`, `/schedule-d`, `/positions`, `/journal` and `/events` it also
  needs `wallets=a,b`, the report's set, and returns the address's part.
  Both legs get `internal_transfer` and the sender's FIFO lots move to the
  receiver with their dates and basis; fees stay fee disposals; a manual tag
  other than `internal_transfer` wins. Off by default, so every existing
  caller and every single-wallet report is unchanged; the cache key gains
  `|own:auto` only when it is on for two or more wallets. The preview adds
  an `Own Transfer` column only when a row is paired. The site turns it on
  for an entity report of two or more wallets),
  `taxapi/lotselection.go` (OPS-893 lot method, `taxapi/LOT-SELECTION.md`:
  `lot_method=hifo` with `lot_method_since=YYYY-MM-DD` on `/8949`,
  `/schedule-d`, `/positions`, `/report-job` and every own-transfer route
  takes the highest cost lot in the wallet for disposals from that date;
  earlier disposals stay FIFO, unknown-basis lots go last and stay flagged,
  own transfers still carry FIFO. FIFO, the default, is byte-identical and
  its cache key, columns and fields are unchanged; `TestLotMethodFIFOGolden`
  holds it),
  OPS-827 backend contracts: `taxapi/OPS-827-BACKEND.md` is the site integration
  contract. `reportmappings.go` validates stateless `counterparty_labels` for
  row/preview/income/journal responses and `account_mapping` for journal posting
  classes (stable existing account names or documented category aliases).
  The site owns persistence and forwards these on every request; report-job
  labels overlay only the response CSV, never cached financial data. No new API
  tables, migrations or writes. Optional CSV columns do not alter defaults.
  `validatorpack.go` adds `validator_pack` monthly commission, self-stake and
  external reward breakdowns to validator-statement JSON, with
  `validator_pack=1` for appended statement/income CSV columns. Self stake is
  the reward delegator matching the operator account, never the withdrawal
  address. `/income?format=json` adds priced income rows and per-denom monthly
  validator-income summaries. `reconciliation.go` serves
  `GET /reconciliation-statement?address=...&start=...&end=...` (or `addresses`,
  up to 10 wallets): native liquid bank balances and flows, integer base units,
  computed closing, chain-state reconstructed closing and residual, with
  exact/approximate/unavailable status. It uses existing historical balance-day,
  legacy, event and fee readers in a read-only snapshot; unavailable amounts are
  null, never zero. This is bank activity, not bonded net worth. Cross-era
  periods are unavailable and legacy classified flows are always approximate.
  `taxapi/validatorstatement.go` (monthly commission and delegator rewards over
  the `idx_tax_validator` partial index; `coverage` reports the index bounds
  and the replay cursor, which skips LSM reward rows the replay never
  rewrites; months that intersect a block gap are `incomplete` too).
  `taxapi/indexcoverage.go` (`GET /index-coverage`: per UTC year block
  range, indexed and expected counts, fully covered dates, gaps; a
  background scanner reads `blocks` in 100k-height buckets with a
  gaps-and-islands query and serves a cached snapshot, 503 until the first
  one; never count `blocks` per request. A bucket with both flags on every
  height is never read again; one settled for `tx_indexed` only rereads its
  event runs (every pass when events are the criterion, hourly otherwise).
  Snapshots publish every 25 bucket reads, so a pass cut off by its timeout
  still publishes; until every bucket has been read the status is `scanning`
  and a period it cannot vouch for is `unknown`. A period that starts before
  genesis and runs past it is judged from genesis and adds `note` /
  `X-Index-Coverage-Note`; a period entirely before genesis is `incomplete`
  with a warning (earlier Hub chains are not in reports yet). Year start
  heights for cosmoshub-4 are hard-coded in `hubYearStarts`; later years are
  found by binary search on indexed blocks. A block counts when
  `tx_indexed`; `TAX_COVERAGE_REQUIRE_BLOCK_EVENTS=true` also requires
  `block_events_indexed`. Report and export routes are wrapped in
  `withPeriodCoverage`, which sets `X-Index-Coverage`
  (`complete|incomplete|unknown`), `X-Index-Coverage-Warning`,
  `X-Index-Coverage-Incomplete-Years` and `X-Index-Coverage-Note`; `/report-job`, `/positions` and
  `/validator-statement` also return `index_coverage` in the body, evaluated
  per response so cached jobs pick up backfill progress. No route clamps
  dates to the index start).
  Genesis allocation decisions (OPS-827, methodology v37):
  `taxapi/genesisallocations.go` synthesizes one non-module wallet opening lot
  from Hub 1 `legacy.genesis_accounts` only while Hub 1 is in reports. Amount is
  liquid + delegated + unbonding, not file_coins or vesting added again.
  `genesis:<address>` is an optional AssetDecision override: acquired_date and
  exactly one of total cost_basis_usd or unit_value_usd per ATOM; public
  fundraiser preset 2017-04-06 at 0.10 USD per ATOM, custom and explicit zero.
  Scope, existence, dates, fields and bounds are validated (400 for stale or
  foreign); optional unknown basis/date never blocks a download. The opening
  is record-only, never income or a disposal, but feeds FIFO and positions;
  unknown acquired dates stay Various, not assumed launch dates. Launch is an
  upper bound, so sales after its first anniversary are provably long-term.
  Gains/forms replay prior history while Hub 1 is in reports, then filter period
  disposals. Asset review exposes prior basis reviews; preview/event readiness
  and decision matching share that history while emitting only period rows.
  Preview/Generic keep the opening with provenance; tax imports omit it.
  `/asset-review` adds genesis_allocations, genesis_groups/items and presets.
  Legacy facts enter the evidence digest and bypass the public-only journal's
  fast cache check. Exact backend/site contract and local test setup:
  `taxapi/GENESIS-ALLOCATIONS.md`. Site UI/persistence adoption is a separate
  platform change, not a release or deployment implied by this backend work.
  Earlier Hub chains (cosmoshub-1 to 3, `taxapi/legacyeras.go`): the API
  reads the `legacy` schema (`eras`, `import_ranges`, `reconciliation`,
  `taxable_events`, `tx_inclusions`, `blocks`, `balance_days`) every 5
  minutes (`TAX_LEGACY_ERAS_INTERVAL`, `TAX_LEGACY_ERAS=off` turns it off).
  An era joins reports only when it and every later era have
  `published = true`, so the set in reports is always cosmoshub-3, then 2
  and 3, then 1 to 3. While none is in reports every response is
  byte-for-byte what it was before eras existed, apart from `eras[]` on
  `/index-coverage` (`TestLegacyErasUnpublishedChangeNothingPostgres`).
  Once one is: legacy rows are read with SQL (heights restart on every
  chain, so order is always era, height, phase, tx_index, msg_index,
  sub_index, never height alone), a genesis row is read only on the
  earliest era in reports, rows past an era's export height are dropped,
  events, 8949, journal, previews and balance statements gain a chain id
  column, years and the date floor move to the earliest era, and past-date
  balances on those chains come from `legacy.balance_days` (refused for a
  wallet whose `reconciliation` row is not `closed*`). Commission flows and
  the validator statement stay cosmoshub-4 only. A missing or unreadable
  schema (no USAGE grant) leaves reports as they are and logs once.
  Every handler normalises `chain` through `chainParam` in
  `taxapi/server.go` (`cosmoshub`, `cosmoshub-4` and `mainnet` are the same
  oracle key); never read `q.Get("chain")` raw. `/events?preview=1` emits the preview
  columns the website parses. A Gaia release that changes event shapes gets a
  review entry in `tax/gaia_versions.go`, not a silent parser change.
- `taxapi/striderate.go`: 2026 Stride voucher prices (OPS-895). The
  embedded `pricedata/stride_redemption_rates.csv` (built by bare-metal
  `cluster/apps/wasm-indexer/ops895-stride-prices/build_stride_rates.py`)
  lists only evidenced days. A market price outside 0.80 to 1.10 of rate x
  underlying is set aside only as a feed error (0.98 to 1.02 of the
  underlying's own price, or more than 10x off), and an evidenced day is then
  priced as rate x underlying with source `stride-redemption-rate` (also the
  label of oracle rows a data correction stores). Any other out-of-band price
  is kept and flagged (`PriceMarketFlagged`, outcome `market_flagged`), and
  so is any stored market price after the 2026-10-12 freeze and before the
  zone's `strideRedemptionProvenFrom` date (stATOM 2026-11-11, stOSMO
  2026-11-08, other zones never); in that window a day with no market price
  stays unpriced (`PriceRedemptionUnproven`, outcome `unproven_no_market`).
  An in-band price is market whatever its oracle source. `TAX_STRIDE_PRICES` is `on` (default),
  `off`, or a canary list such as `stATOM:2026-01,stOSMO`. Days before 2026
  and every other denom are untouched (`TestStrideRuleLeavesOtherPricesUnchanged`).
  Counts per zone and outcome: `tax_stride_price_days_total` on `/metrics`.
- **Report builds queue** (`taxapi/reportqueue.go`). A `/report-job` build
  takes a row in `report_builds` first. Large ones (over 5,000 rows) build
  two at a time (`TAX_REPORT_BUILDS`), small ones four, each in the order
  asked. A pending answer adds `state` (`queued` or `building`) and
  `queue_ahead`. The builder touches its row every 10 s; a row not touched for
  60 s is taken up again by the next poll or by a sweep, and after three
  attempts the report is marked failed. On SIGTERM running builds stop and
  give their row back. The queue decides only when a build runs: the
  fingerprint and snapshot checks on the result are unchanged.
- **Heavy reads take turns** (`taxapi/readgate.go`): requests that load a
  whole wallet share a budget of 500,000 rows (`TAX_REPORT_READ_ROWS`), in
  order, and get a 503 with `Retry-After` after 150 s of waiting. Metrics for
  both: `tax_report_builds_*`, `tax_heavy_read*`. `interrupted` also counts
  ordinary deploys, so alert on `failed` only.
- The public API's database role cannot create tables. A new table is created
  and granted by a Job before the image that needs it
  (bare-metal `cluster/apps/cosmos-tax-sdk-backfill/ops896-report-builds-table-20261230.yaml`).
- `taxapi/validatorstatement.go`: `/validator-statement` reads the validator's
  reward and commission rows once (`readStatementAggregates`, a bitmap scan
  with read-ahead, one snapshot) for the day sums and the distinct
  recipients. No index holds the amount or the recipient, so cost grows with
  the rows read, about 4 seconds per million on production. A period the
  planner sizes above `TAX_STATEMENT_MAX_ROWS` (default 12 million) is
  refused with 422 before any row is read; the database work is cancelled at
  `TAX_STATEMENT_TIMEOUT` (default 90s, under the 120s edge) or when the
  caller goes away, answering 504. At most three statements are read at a
  time. `validatorstatement_pg_test.go` keeps the three former queries word
  for word and pins the single read to them. Stage 2
  (`taxapi/statementsummary*.go`, `taxstatement/`) requires explicit production
  approval: a Job installs/fills derived day totals and monthly
  recipient sets with statement-level invalidation triggers. The API never
  installs or writes them; it mixes trusted, unmarked whole months with live
  rows in one snapshot and counts unique recipients across their union.
  `TAX_STATEMENT_SUMMARY=off` forces live-only reads without deleting anything.
  Preserve the 12M live-row default and all coverage gates. Real-copy proofs
  are opt-in, use newly retained schemas and never rewrite the preserved base.
  DELETE-shaped fixture proofs must roll back.
- `taxapi/coveragerollup.go`, `taxcoverage/` - `GET /coverage` sums a
  rollup instead of counting every message in the period (the old query took
  4 to 7 minutes and up to 10 GB of temp over all history). Three additive
  tables (`tax_coverage_rollup*`, DDL in `CoverageRollupDDL`, created once by
  the owner) hold message counts and classified counts by UTC day, chain,
  type and id chunk, plus transaction counts by day. Only the `taxcoverage`
  CronJob writes them: it extends to the frontier, rebuilds chunks touched by
  new or changed taxable events, recounts the recent chunks, fingerprints
  every chunk's classified count to catch deletes, and rebuilds the oldest
  chunk each run. The API reads them in one read-only snapshot, recounts
  partial days and the unbuilt tail live, caches by frontier and shares one
  query among identical requests. It falls back to the original live query
  only when the rollup is missing, unreadable or more than 1.5M ids behind.
  The coverage statement adds "Transactions scanned" from the same rollup
  (rollup only, 10 s cap, "not counted" otherwise).
  `coveragerollup_pg_test.go` pins rolled counts to the live query.
- `taxapi/stakingtables.go`, `taxstaking/` - the /tax/staking pages
  (INF-748: inflation, staking income, validator income, unbonding) read per
  UTC day staking sums. Four additive tables (`tax_staking_*`, DDL in
  `StakingTablesDDL`, created once by the owner) hold them. `taxstaking
  -seed-merged -seed-byval` loads the archive extraction once (one
  transaction, refuses incomplete or failing input and non-empty tables);
  the daily CronJob runs `taxstaking -refresh`, which adds whole UTC days from
  our node, one transaction per day, and refuses any day with a missing,
  unreadable or mint-less block or a community tax change without a passed
  proposal. Sums are exact (big.Int at 1e18, the extraction's 60 digit
  rounding); the per-block community tax comes from distribution params at
  h-1. `-check FROM TO` recomputes days from the node and compares every
  column. The API reads the tables only when the state row exists, reaches
  the embedded file's last day and every day from the embedded first day is
  present; otherwise it serves the embedded files, so output is identical
  either way (`stakingtables_pg_test.go`). It never writes them. Bare-metal:
  `cluster/apps/cosmos-tax-staking-daily/`.
- `taxapi/stakingunbonding.go` - `GET /staking/unbonding`, the 21 day
  unbonding calendar (INF-748): ATOM completing on each UTC day from today.
  It reads live from our node (NODE_RPC_API, else the NODE_REST_API host on
  26657), not from Postgres: every unbonding record from the staking store
  subspace (prefix 0x32) in one pass at the latest height, never per listed
  validator (that missed a removed validator's 480.95 ATOM record). A read is
  served only when the not-bonded pool equals every unbonding entry plus the
  tokens of every validator that is not bonded, to the uatom, at the same
  height; three tries, then the last balanced read for up to two hours, then
  503. Kept in memory ten minutes; totals per day only, no addresses.
  `TAX_UNBONDING_LIVE_RPC=<rpc> go test ./taxapi/ -run UnbondingLive -v`
  runs the balance check against a real node.
- `taxapid/main.go` — the API daemon entrypoint.
- `taxindexer/` — the indexing entrypoint; `tax/` — tax computation logic.
- `tax/gaialiquid.go`, `tax/ibcv2.go`, `tax/tokenfactory.go` — hand-written message
  types for modules newer than this build's SDK. See below.
- Upstream machinery (rarely touched): `cmd/`, `core/`, `cosmos/`, `db/`, `indexer/`,
  `parsers/`, `probe/`, `rpc/`, `filter/`.

## Message types the codec does not have

This build links cosmos-sdk v0.47 and ibc-go v7. Cosmos Hub runs modules newer
than both, so their messages are absent from the codec and cannot be decoded.
Upgrading the SDK is not viable, so those messages are declared by hand and
registered under their real type URLs via `RegisterCustomMsgTypesByTypeURLs`
(probe's registry is the same object the decoder uses, so this works).

Covered today: Gaia `x/liquid` and pre-v24 SDK-fork LSM namespaces
(tokenized-share reward income), IBC channel v2 (inbound bridge transfers), and tokenfactory (minted balances, STARS on the
Hub). Field numbers come from each project's own `.proto`; nested Coins that no
taxable event depends on are kept as raw bytes.

Three rules if you add another:

1. **Implement `Marshal`/`Size` returning the bytes you decoded from.** The
   interface registry re-marshals everything it unpacks to cache it back into the
   Any, and gogoproto's reflection marshaller *panics* on hand-written types. The
   `rawMsg` embed in `tax/gaialiquid.go` does this. Round trips also preserve
   fields you chose not to model.
2. **Prefer events over payloads for amounts.** IBC v2 payloads on the Hub arrive
   solidity-ABI encoded from the Ethereum bridge; the `fungible_token_packet`
   event already carries sender/receiver/denom/amount. LSM reward amounts are not
   on the message at all and come from `withdraw_tokenize_share_reward`. Do not
   attribute the internal module-account withdrawal to the owner or count both
   sides of LSM's module-account hop.
   Before Gaia v15 (SDK 0.47) `MsgWithdrawAllTokenizeShareRecordReward` emitted
   that event alone: the payment ran in a cached context whose events were
   dropped. Balance walks credit it from the reward event only when the same
   message has no receipt of it (`taxapi/sharerewards.go`).
3. **Do not treat `ibccallbackerror-` events as committed credits.** Core
   ibc-go v8/v10 re-emits discarded application receive caches with that prefix
   on the type *and* every attribute key. A lower app's `success=true` can precede
   an enclosing middleware error acknowledgement. Require unprefixed app success
   and bank evidence. A separately failed optional callback may leave a transfer
   committed, but that is version/middleware dependent, not guaranteed by the
   prefix. Unreconciled successful receives persist a classification error.
   Before Gaia v15 (cosmoshub-4 block 19639600) the discarded events carry no
   prefix, so a refused `MsgRecvPacket` shows coin and transfer events for
   coins that never moved. Balance walks leave them out by the message's own
   `recv_packet` and error `write_acknowledgement`
   (`taxapi/undonereceives.go`). Never key on the error text alone: an
   acknowledgement or timeout of a forwarded packet writes the same error, has
   no `recv_packet`, and its refund is real.

An undecodable message is retained as opaque evidence (`core/opaque.go` and
`core/tx.go`): original type URL, index, bytes and ordered events. It is not
classified by guessing, and does not silently disappear from an indexed block.
A nonzero fee with no resolvable payer defers its block rather than inventing
an address. A signer public key type this build's SDK cannot read (SDK
0.54 bls12_381, 0.55 mldsa65 and secp256k1eth; `core/signer_keys.go`) keeps
the transaction with every message opaque, signers taken from the decoded
messages, and the fee charged to the first signer only when the message
order or a readable first key names it. Both the block path and the tx_search
path (`ProcessRPCTXs`) do this. A registered key type whose bytes do not decode
is corrupt, not unreadable, and still fails. Raw-disabled upserts must not
erase existing raw bytes.

Some `ibc.core.client`, `interchain_security` provider and
`interchain_accounts` controller messages remain opaque. Historical provider
allocation is not a second wallet income event; actual consumer-denominated
reward withdrawals still matter. Governance v1 and v1beta1 deposits are
classified as principal records, not income.

## Who consumes it
The platform mono-app `/tax` section. The web app calls this API via `TAX_SDK_API_URL`
(mainnet events/forms, `cosmos-tax-sdk-api:8082`), `TAX_API_URL` (balances) and
`TAX_API_URL_TESTNET` (`cosmos-tax-sdk-testnet-api:8082`), surfaced to the browser as
`/api/tax/v1/{events,balances}` + `/api/tax/{report,forms,export}`. See
`platform/apps/web/app/tax/AGENTS.md` and `platform/ARCHITECTURE.md` ("The Cosmos SDK
indexer (tax)").

## Backfilling history

The in-cluster Hub fullnode is pruned, so history before the live indexer's
`start-block` needs an archive node. Jobs, the failed-block re-attempt pass, the
gap re-index tool and a completeness verifier live in
`bare-metal/cluster/apps/cosmos-tax-sdk-backfill/` — read that README before
running anything against an archive. Historical 2025 version changes, contract
candidates and acceptance gates are documented in `tax/HISTORICAL-2025.md`.
The optional archive HTTP guard requires bounded input, hard request pacing,
a timeout, budget and zero RPC retries; a 403/429 stops the run. Historical
`tx_search` can omit transactions present in blocks. Prefer block bytes plus
execution results (`skip-block-by-height-rpc-request=true`) and independently
verify their counts before claiming completeness.

## Hourly balance-day append (INF-782)

`taxledger -days-append` (CronJob `balance-append` in bare-metal
`cosmos-tax-sdk-backfill/`) extends `tax_balance_days` past the built span.
Code: `taxapi/balanceappend.go`, dry run in `balanceappenddry.go`.
Canonical selection details, reindex procedure, prepared commands and dated
acceptance evidence: `taxapi/BALANCE-DAYS.md`.

- Which wallets: a day is appended only once its blocks are indexed and the
  ledger scan and validator rates cover it. Rebuilt are the wallets an event
  of the window names (as account or operator), fee payers and grant
  covers, wallets an index hole names, stakers of a validator whose tokens
  per share changed when the tokens their shares show move at a day end or
  their stored row cannot be trusted (`appendStakes`), wallets with
  unbonding entries a slash reaches, wallets whose last stored row has a
  status, and wallets whose
  window reads as `not_reached` (a stored row in the window, or the latest
  row before it, which stays in force while no row follows). Every other
  wallet keeps its last row. A window it cannot bound (a hole with unknown
  addresses, a slash of an unknown validator, a double sign) falls back to a
  full build of the window.
- Exact stake narrowing: use the walk's `rateBook.shown` / `chainTokens`
  rounding for shares times the rate at the preceding and every new day end,
  never a rate tolerance. A one-uatom movement selects the wallet. Skip only
  when the prior stored row is exact and unbounded, matches every checked
  delegation and has no row already in the window. Keep unreadable shares or
  holdings, named later holes and mismatched rows. A 32-byte account (share
  record, interchain account, contract) is checked like any other staker
  unless the window reaches below `shareRecordsNamedFrom` (block 19639600 on
  cosmoshub-4, where redemptions began naming the record); the plan line
  counts the 32-byte stakers skipped and the dry run lists them in
  `skipped-32byte.txt`. Slashes
  in the window keep every delegator and unbonding wallet; later slashes keep
  their affected holdings too. An incomplete later index, unknown later hole
  or unattributable slash prevents narrowing. Missing tip validators, unit
  tip rates, absent/missing day-end rates or zero shares keep all of that
  validator's stakers rather than guessing.
- Node behind: every rebuild path (append, full build, `-days-deferred`,
  `-days-rebuild`) refuses a walk anchored below the last day end it builds
  (`reachedEnds`, `belowEnd`, retried as a transient read), and finishing an
  unfinished build refuses while the node or the scan is below its last day
  (`finishReached`). So no path stores a `not_reached` row any more; older
  ones are rebuilt when an append or a full build resumes.
- Atomic marker: each wallet's rows and its `tax_balance_appended` record
  commit in one transaction, so a run killed part way resumes with every
  recorded wallet fully written. A resume skips recorded wallets except
  those whose window reads as `not_reached`.
- Late changes (`balancestale.go`, `balancestalerebuild.go`): each run first
  reads what changed in the index since the last run at heights already
  stored (the evidence journal, plus the fee, grant, payer-move, inclusion
  and hole tables by row transaction id), queues the accounts named in
  `tax_balance_stale`, and after the append rebuilds them over the whole span
  while `-days-stale-budget` lasts, writing only days that differ. Every
  writer of index rows must name its blocks in `report_evidence_log`; the
  indexer does. Accounts in `tax_balance_holds` are never rebuilt this way.
  A walk the budget's end cuts off twice leaves its account to a separate
  Job of `-days-stale-long`.
  Set `-days-stale-budget=0` on the hourly job while a one-off job writes;
  do not suspend it. Detail: `BALANCE-DAYS.md`.
- Dry run, read only: `-days-append-dry-run=<new dir>` plans the next
  append, writes `plan.txt`, `selected.txt`, `skipped.txt` and
  `results.jsonl`, and rebuilds `-days-append-dry-run-sample` wallets of
  each kind (seed `-days-append-dry-run-seed`, extra wallets from
  `-days-append-dry-run-wallets`) against the stored rows. A skipped staker
  whose rebuild would store a row is an error. Per-statement limit:
  `-days-append-dry-run-statement-timeout`.
- Diagnostic plan preview: add `-days-append-dry-run-plan-only` with a
  pinned past day. It verifies slash cohort selection and writes only
  aggregate `preview.json`, no wallet address files, schedule or wallet walks.
  Counts include every slash unbonder even with sample zero and named jobs;
  groups may overlap. Missing slash selection or full-build fallback fails.
  This does not cap archive planning, validator pagination or node requests.
  Without this opt-in the diagnostic behavior is unchanged.
- Replay a past day: add `-days-append-dry-run-day=YYYY-MM-DD` (a built
  day) and `-days-append-dry-run-tip-blocks=N` (default 600). The replay
  pins the ledger scan and resolves its tip once, N blocks past that day's
  end, so every rebuild walks back from the same block; a node below the
  pin fails the rebuild. It also checks every staker of each validator
  slashed from that day to the tip (unbonding ones first). Pass
  `-absent-proofs` and `-absent-proofs-sha256` as the CronJob does, and run
  it against a read-only role with a memory watch (about 1.4 GiB peak for
  a mainnet day).

## Balance days after a range reindex (OPS-809)

Before reindexing, `taxledger -days-rebuild=<reviewed touched-wallet file>
-days-rebuild-sha256=<digest> -days-invalidate-from=YYYY-MM-DD` previews an
invalidation; `-days-rebuild-write` applies it. It requires a new
`-days-rebuild-out` directory and uses a 60s per-statement limit (adjustable
with `-days-rebuild-statement-timeout`). The list must include old and new
recipients, operators, fee/grant payers and slash-affected wallets, not only
addresses left in the corrected index. A raw new account need not have stored
rows yet. No automatic complete touched-wallet detector exists.

The invalidation atomically replaces each suffix with a `reindex_pending`
row and removes its append markers and deferred-queue entry. Earlier rows
and other wallets/chains stay untouched. Updated APIs return `incomplete`
with no balances on fenced and later unbuilt days, never a live fallback
through half-reindexed history. Ordinary balance writers refuse while a fence
exists. Deploy the updated API and writers together before using this command.

After the range, ledger scan and rates are verified, use the same file with
`-days-rebuild-from=YYYY-MM-DD` instead of `-days-invalidate-from`. Preview,
review the private evidence, then apply with the checked before/after digests.
The complete suffix commits atomically, including heavy wallets via segmented
walks, preserving exact carry-forward from the prefix. A later correction
cannot move an earlier fence forward. Failed or obsolete walks leave the
fence intact, so retry the explicit rebuild rather than resuming the append.
See `taxapi/BALANCE-DAYS.md` for the full operational order and open proofs.

## Gotchas
- Token names and suffixes are not asset identity. The Juno tokenfactory `uatom`
  voucher in `taxapi/assetidentity.go` is not native ATOM. Retain its reported
  label and original evidence with a suspected-spam flag. Require an explicit
  per-record exclusion or user-supplied token/value/basis before tax downloads.
  Never infer native ATOM equivalence or a zero value from its label.
- ibc-go v10 serves traces at `/ibc/apps/transfer/v1/denoms/{hash}` with
  `denom.base` and ordered `denom.trace`. The old `denom_traces` route can return
  501. Confirm the route's counterparty chain IDs before trusting token origin.
- Delegator income comes only from `withdraw_rewards` events, never summed
  `coin_received` events (staking pools receive delegated principal). A
  redelegation may auto-withdraw rewards from both source and destination
  validators; preserve each event's validator, denomination, and amount.
- Reclassification must remove stale tax rows even when the new output is empty.
  Use the backed-up, dry-run-first `taxrepair/` CLI for historical correction,
  and bump the report methodology version to avoid reusing stale report caches.
- Validator monikers are current chain REST display labels, not historical
  identities or proof of jurisdiction. The event's operator address is canonical,
  and a jurisdiction exists only as an attestation signed by that operator's
  account (`taxapi/attestation.go`).
- The top-level `README.md` is the **upstream** (generic) doc; the BryanLabs-specific
  code is the `tax*` dirs + `Dockerfile.tax`, on the `tax-layer` branch.
- Build the deployed image from `Dockerfile.tax`, not the plain `Dockerfile`.
- `taxledger --recheck-holes` is read-only by default. Run it as a separate
  Job, review its plan, then use `--apply --backup=/backup/<new-file>.jsonl`
  on the repair-backup PVC to write. The backup is private, contains wallet
  addresses, and records before/after plans durably before each commit.
  Never overwrite an earlier backup. Verify each affected wallet before and
  after; a backup plan alone does not prove its transaction committed.
- Before trusting query results, confirm the indexer is caught up
  (`cosmos-tax-sdk-indexer` logs) *and* that the range you care about is actually
  covered: `cosmos-tax-coverage` reports how many days of the tax year are not
  fully indexed, and the `cosmos-tax` Grafana dashboard shows it.
- `throttling` is a float used as `time.Duration(f)`, so anything below 1
  truncates to zero. Configs that look throttled are not; `rpc-workers` is the
  practical legacy rate control. Guarded archive runs additionally pace every
  actual HTTP call through one shared transport.
- `index-message-events` is read from the `[flags]` section, not `[base]`. Every
  config in the fleet sets it under `[base]`, where it is silently ignored, which
  is why `message_event_attributes` is the largest table in the database.
- Upstream docs: `docs/quickstart.md`, `docs/reference`, `docs/usage`.

## Keep this current
When you add/rename a tax API route or change how it's deployed, update this file and
`platform/apps/web/app/tax/AGENTS.md` in the same change.
