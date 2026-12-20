# Hub 1 genesis allocation contract (OPS-827, methodology v37)

This is the backend contract for the site's optional opening-lot review. It
requires cosmoshub-1 to be in reports, meaning Hub 1, 2 and 3 are all published
and placed by the existing era gate. It does not publish history, migrate tables,
write chain data, or infer who participated in a fundraiser.

## Source and quantity

For each requested wallet, read its non-module cosmoshub-1 row from
`legacy.genesis_accounts`. A positive `liquid + delegated + unbonding` in integer
uatom becomes exactly one `genesis_allocation`. Zero and absent allocations emit
no row. Missing, negative or non-integer source components fail the read instead
of fabricating holdings. The source has a `(chain_id,address)` primary key; a
duplicate is an error as well.

These are the legacy genesis loader's already-normalized components:

- `liquid` is `file_coins` after subtracting a delegation made by a genesis
  transaction. Add `delegated`, not the original file balance a second time.
- `delegated` is the loader's summed token value of delegator shares at the
  genesis validators' rates, including genesis-transaction self-delegations.
- `unbonding` is the balance of open unbonding entries, not their initial balance.
- Vesting constrains those same coins. `original_vesting`, `delegated_free` and
  `delegated_vesting` are NOT additional holdings. Locked liquid coins are already
  in `liquid`. `file_coins` is evidence, not a fourth component.

Derivation reference: the early-Hub importer, `legacy/genesis/genesis.go`
(`Account`, `TokensFromShares`, genesis-transaction normalization) and
`legacy/genesis/load.go`. API fixture: 6 liquid + 3 delegated + 1 unbonding = 10
ATOM, with 9 file coins, 8 original vesting and 3 delegated vesting still totaling
10, not 30. No on-chain source column is updated by the API.

The synthetic opening replaces Hub 1 phase-0 taxable-event rows. Hub 2 and 3
phase-0 restatements remain excluded once an earlier era is in reports. Reading
Hub 2 or 3 alone preserves its existing earliest-era behavior, but does not
expose a Hub 1 allocation or accept genesis decisions.

## Decision request

Use the ordinary `asset_decisions` JSON query parameter. The site may persist it
in its existing `assetDecisions` map. The key is `genesis:` followed by a requested
Cosmos Hub account address (checksum-valid cosmos HRP, 20 bytes). Input account
text is trimmed and lowercased; canonicalized duplicate keys are rejected.

Custom total basis, including explicit zero:

```json
{"genesis:<requested-wallet>":{"mode":"override","acquired_date":"2018-01-01","cost_basis_usd":"12.50"}}
```

Public fundraiser preset:

```json
{"genesis:<requested-wallet>":{"mode":"override","acquired_date":"2017-04-06","unit_value_usd":"0.10"}}
```

Exactly one of `cost_basis_usd` (TOTAL USD for the whole original allocation) or
`unit_value_usd` (USD per display ATOM) is required, along with `mode:"override"`
and a valid `acquired_date` from 0001-01-01 through 2019-03-13. A zero-cost choice
still requires a date. Delete the entry to return both cost and date to unknown.
No `preset` field, exclusion, token, quantity, value, classification, or
client-supplied `applied_from` is accepted. Do not send a materialized response
back unchanged: it includes server-only provenance.

USD fields follow the existing finite nonnegative plain-decimal limits: 38
digits, at most 18 fractional digits, no exponent or sign. Genesis keys share the
500 identity-decision cap; the whole map is bounded to 4 MiB. Foreign wallets,
non-mainnet chains, unavailable Hub 1 history, missing/zero/module allocations,
and malformed instructions return HTTP 400. They are not silently ignored.
A legitimate key can be idle for a period before launch; `/asset-review` lists
it in `unmatched_decision_keys`. Later-year review still discovers the original
allocation and marks its key used, even though the opening is outside the
period's preview/export.

When an override is applied, `unit_value_usd` is converted to total basis. The
materialized `AssetDecision` is:

```json
{"mode":"override","acquired_date":"2017-04-06","cost_basis_usd":"1","applied_from":"genesis:<requested-wallet>"}
```

This example corresponds to 10 ATOM. Basis stays user-supplied, not chain-verified
or an oracle value. An exact 2017-04-06 / 0.10-per-ATOM choice is labelled
`preset:"public_fundraiser"` in detail, including an equivalent total-basis choice.
The preset is an explicit option, never automatic attribution of a wallet.

## Asset review response

`/asset-review` adds the following fields without altering identity `reviews`,
identity `groups`, or semantic-review obligations:

- `genesis_allocations`: one item per positive original wallet allocation.
- `genesis_groups`: zero or one ATOM group, with `denom:"uatom"`, `symbol:"ATOM"`,
  `total_quantity` (decimal ATOM string), `pending` (optional undecided items),
  and `items` (the same allocation item shape).
- `genesis_presets.public_fundraiser`: the request-shaped preset above, without
  a key, so the site applies it separately to each chosen wallet.

An allocation item has `decision_key`, `address`, `chain_id:"cosmoshub-1"`,
`quantity` (decimal ATOM string), `allocation_date` (first indexed Hub 1 block's
UTC date), `category:"genesis_allocation"`, `treatment:"opening_lot"`, `pending`,
`basis_unknown`, `acquisition_date_unknown`, `detail` (a JSON-encoded string), and
optional `decision` (the materialized AssetDecision with `applied_from`).
`pending` here means optional basis/date input, not a download blocker. Top-level
`pending` and readiness counts exclude genesis choices. An undecided allocation
alone returns HTTP 200 and `readiness.export_ready:true`. While Hub 1 is in
reports, the review includes earlier acquisition history through the requested
end, so a basis-affecting identity or classification review from a prior year is
visible and resolvable, not a hidden blocker on the year's gains. Submitting its
decision on a later-period request is valid. Preview rows remain period-local;
their readiness includes this same prior history. No unresolved historical
classification is silently ignored to make a gains download appear ready.

## Event / preview / Generic row contract

The opening appears only when its Hub 1 block time is inside the requested
`[start,end)` period. It is a synthetic record, not a transaction:

| Field | Contract |
| --- | --- |
| Category | `genesis_allocation` |
| Chain ID | `cosmoshub-1` |
| Time | first Hub 1 block timestamp, not the off-chain acquisition date |
| Direction / recipient | `in`, the wallet |
| Symbol / denom | `ATOM` / `uatom` |
| Amount | `(liquid+delegated+unbonding)/1000000`, exact display ATOM |
| Tx hash, sender, message ID, row key | empty, empty, zero, empty |
| Taxable | `false` |
| Value USD | `0`, not income or proceeds |
| Internal price USD / price missing | zero / false, no market lookup |
| CSV unit/reference price | empty, not a launch-day FMV |
| Price source | `opening_lot` |
| Manual cost basis / acquired date | only from a genesis decision |

Both `/events?format=cryptotaxcalculator&preview=1` and the `/report-job` preview
use the existing columns `Category`, `Taxable`, `Detail`, `Denom`, `Chain ID`,
`Price Source`, and an empty `Row Key`. `Asset Identity Metadata` is empty. Parse
`Detail` as JSON to discover `decision_key`, `source:"legacy.genesis_accounts"`,
`quantity_rule:"liquid+delegated+unbonding"`, `treatment:"opening_lot"`, and
`basis:"unknown"` or `basis:"user_supplied"`. A decided detail also supplies
`applied_from`, `acquired_date`, `cost_basis_usd` and, where applicable, `preset`.
An absent acquired date is unknown, never the row's launch timestamp.

Generic CSV keeps the opening and its exact `manual_cost_basis_usd`,
`manual_acquired_date`, `user_treatment:"override"` and detail provenance.
Tax-software imports omit the record even when decided, because their receipt
rows can fabricate taxable income or market-valued acquisitions. Retain the
Generic CSV/review audit for opening basis entry into external software; this
feature does not invent a portable opening-balance import format.

## Financial behavior

- The opening itself is never income or a disposal, with or without a decision.
  It cannot be reclassified through transaction tags or a `price:` decision.
- FIFO and positions book one opening lot. Explicit total/unit basis and date
  survive partial consumption and own-wallet lot transfers. A 2017 fundraiser
  lot sold in 2020 is long-term; a 2019 custom date can be short-term. Genesis
  holding terms compare calendar anniversaries, not 365 elapsed days. This change
  does not alter the existing holding-term calculation of non-genesis lots.
- Without a decision, the lot's cost and acquisition date are unknown. Its
  internal launch timestamp orders replay only. A disposal says `Various`, has
  `Basis unknown=true` and zero provisional basis. Launch is the latest possible
  acquisition date, so a sale after its first calendar anniversary is provably
  long-term even though its exact acquisition date stays `Various`. Earlier sales
  use the provisional short-term bucket because their term cannot be established.
  Positions count its remaining quantity as basis unknown and omit `oldest_lot`
  if any remaining date is unknown.
- `/8949` and `/schedule-d`, while Hub 1 is in reports, replay full prior history
  through the requested end, then emit only disposals inside the requested
  period. This consumes prior spends, rather than recreating the full opening
  every year. Existing review/row-cap gates still apply to that history. Asset
  review exposes that same history, and events/preview decision matching accepts
  those prior decisions while emitting only the requested period.
- The journal emits a quantity-only opening with an unknown-basis memo when
  undecided. A decided opening debits digital assets and credits
  `Opening Equity: Genesis Allocation` at historical cost, with acquired-date
  and applied-key provenance. It never credits income. Explicit zero remains
  known zero, not unknown.
- `/income` and other income calculations never include the opening.
- `/balance-statement` validates genesis instructions but still reports physical
  chain holdings at daily market prices. A cost-basis choice changes neither
  quantities, staking buckets, reference prices nor market values.

## Cache, audit and limitations

Canonical decisions already participate in report-job keys. Methodology v37 and
an additional `genesis-allocation-v1` Hub 1 era-key generation prevent reuse of
older calculations. Full report evidence now hashes the legacy wallet events,
fees, era key and exact Hub 1 account facts from the read snapshot, including
out-of-period lot sources. A same-stamp source correction changes the digest.
The public evidence journal does not track legacy tables, so legacy reports do
not use its fast path; they use the full evidence check before serving a ready
preview and compare before/after computation as usual.

No deployed site implementation, production comparison, publication, migration,
release, or rollout is implied by these backend tests. The site must expose and
persist the optional decision UI and preserve the existing readiness and
unknown-basis warnings. A single date/cost for the wallet's entire original
allocation is the supported model; multiple distinct pre-launch purchase lots
and split gift/vesting acquisition policies are not modeled here.

## Local verification

Run `go test ./taxapi ./tax`, and `go vet ./taxapi ./tax`. Native PostgreSQL
fixtures use `COSMOS_TAX_TEST_DSN`; migration/MVCC fixtures use
`COSMOS_TAX_TEST_ISOLATED_DSN` with an explicit loopback PostgreSQL URL. Both must
point at a disposable test database, never production. Genesis tests cover
validation and bounds, source-component derivation, fundraiser/custom/zero and
unknown FIFO, positions, journal, exports, routes, multi-year consumption,
optional review groups, exact source invalidation and no restart double count.

Verified locally on 2026-12-20 with a disposable loopback PostgreSQL fixture:

- Full `go test ./taxapi ./tax -count=1 -timeout=14m`: 1,183 top-level tests
  passed (1,660 including subtests), 28 opt-in integration/proof/live-data tests
  skipped, no failures. Native genesis PostgreSQL tests ran, not skipped.
- `go vet ./taxapi ./tax ./taxapid` and `go test ./taxapid -run '^$'` passed.
- Independent review reproduced three issues, all fixed and regression-tested:
  discoverable prior-year basis reviews with consistent period readiness;
  provable long-term treatment of undecided lots after launch's anniversary;
  valid comma-separated and repeated multi-wallet staking decision scopes.
- Own-transfer regression checks pass with existing non-genesis holding-term
  behavior unchanged. Genesis lot-state keys include unknown-date and origin
  flags. Calendar-anniversary tests include leap years and February 29.
- Tests and review used synthetic records only. No production comparison,
  frontend integration, push, merge, publication or deployment was performed.
