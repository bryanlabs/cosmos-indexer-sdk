# OPS-827 backend contracts

These are stateless annotations and read-only statements. No new tables,
DDL migrations, credentials, background jobs or production writes are needed.
The site owns entity/report persistence and authorization. It must forward the
saved mappings on every request, including every `/report-job` poll. None of
these parameters creates or looks up an entity on the backend.

All existing chain aliases pass through `chainParam`. Existing report readiness,
asset review, coverage and statement limits remain in force. Examples below
use field names only, not real wallets.

## Validator pack

`GET /validator-statement?validator=...&chain=...&start=...&end=...`

Dates retain the existing inclusive-start, exclusive-end behavior. JSON retains
all original `months[]` and `total` fields and adds:

```
validator_pack: {
  months: [ {
    month,
    commission_amount, commission_usd,
    self_stake_rewards_amount, self_stake_rewards_usd,
    operator_income_amount, operator_income_usd,
    external_delegator_rewards_amount, external_delegator_rewards_usd,
    self_stake_reward_events, external_unique_delegators
  } ],
  total: { same fields, month: "TOTAL" }
}
```

Amounts are decimal strings in native display units. USD strings have two
decimal places, summed before rounding. USD includes non-native reward denoms;
amount columns are native-only. Price-missing values contribute no USD, exactly
as the old statement does. Use the original month's `price_missing_days`,
`price_missing_events`, `incomplete`, and the response's coverage when displaying
the pack. It is not an independent completeness assertion.

Self stake means the reward's **delegator** (`to_addr` on a reward row) equals
the account obtained by re-encoding the operator's bytes with the account
prefix. A configured withdrawal address, moniker match, reward paid by another
validator, or commission is not a self-stake reward. Operator income is
commission plus this self-stake subset. Legacy `delegator_rewards_*`,
`reward_events`, and `unique_delegators` still include self stake. External
rewards and distinct withdrawing-delegator counts exclude it. Counts are
withdrawers during the period, not the validator's current active delegations.
The period's count is distinct over the whole period, not monthly counts added.

CSV remains the original 13 columns unless `validator_pack=1` is supplied.
Then append, in this order:

```
self_stake_rewards_amount,self_stake_rewards_usd,operator_income_amount,operator_income_usd,external_delegator_rewards_amount,external_delegator_rewards_usd,self_stake_reward_events,external_unique_delegators
```

`validator_pack` must occur once and be `0` or `1`. Invalid input returns 400.
Self-stake day groups are read in the same read-only snapshot as the ordinary
statement, including when the ordinary statement uses existing summaries. There
is no summary schema change. The extra read is planner-sized against the same
combined live-row allowance and runs inside the existing time limit and slots.

### Wallet income

`GET /income` retains its default CSV and recognition policy. With
`validator_pack=1`, it appends `validator_income_kind` to every CSV record,
including empty cells on totals, subtotals, policy and warnings. Values are
`commission`, `self_stake_reward`, `delegator_reward`, or empty for other income.
The legacy `type` column and all amounts are unchanged.

`GET /income?...&format=json` returns:

```
{ address, chain, recognition_policy, methodology_version,
  rows: [ Row ],
  validator_income: [ { denom, income: {
    validator, month, commission_amount, commission_usd,
    self_stake_rewards_amount, self_stake_rewards_usd, price_missing_events
  } } ] }
```

`Row` retains its existing Go field-name JSON contract (for example `Category`,
`Amount`, `ValueUSD`, `ValidatorAddress`, `To`) and adds the optional lowercase
`validator_income_kind`. Rows are income only, not excluded rows. Summary
amounts and USD are unrounded decimal strings grouped by validator, UTC month
and raw denom, so unlike assets are never added together. Unpriced rows are
counted in `price_missing_events`; their USD is not a confirmed zero.

## Counterparty labels

URL-encode a JSON object in the single `counterparty_labels` query parameter:

```
{ account_address: { "name": "Treasury cold storage", "type": "own_cold_wallet" } }
```

Accepted types: `exchange_deposit`, `payroll`, `vendor`, `own_cold_wallet`,
`own_wallet`, `customer`, `exchange`, `contract`, `other`.

Validation: at most 256 entries and 65,536 bytes (decoded parameter); lowercase
checksummed Bech32 account keys with 20 or 32 payload bytes, at most 128 bytes
per address, no validator operator or consensus addresses. Names are 1 through
120 UTF-8 bytes, no surrounding whitespace, control/format characters or Unicode
line separators. Fields must be exactly `name` and `type`, both required.
Duplicate keys at any JSON depth, nulls, arrays, repeated parameters, unknown
fields (including incorrectly cased field names), malformed UTF-8 or unpaired
Unicode surrogates, trailing JSON and invalid values return 400. Error
messages do not echo the address or mapping contents. Unused valid keys are
allowed, because an entity mapping can span several wallets and periods.

Surfaces:

* `/events` Generic CSV appends `from_label,from_type,to_label,to_type` when
  annotated rows are present. Existing default columns do not change.
* `/events?format=cryptotaxcalculator&preview=1` and `/report-job`'s `csv`
  preview append `From Label,From Type,To Label,To Type`. `/report-job`
  overlays only the response copy. Its cached CSV and cache key never contain
  labels. Supply labels on each poll, not just when starting the report.
* Row JSON (`/income?format=json`) adds optional `from_label` and `to_label`
  objects with `name` and `type`. Fields are absent without a match.
* `/income` CSV appends `from_label,from_type,to_label,to_type` when annotated
  rows are present, after `validator_income_kind` if requested.
* `/journal?format=json` adds `counterparty_label` and `counterparty_type` to
  matching lines. With a nonempty mapping, journal CSV appends those columns,
  even when no address matches or there are no journal lines. The canonical
  counterparty address stays unchanged. Rewards, commission and fees have no
  transfer counterparty, so a label on the recipient does not pretend otherwise.
* Description-capable tax import formats carry matched from/to labels as JSON
  in their description. Strict formats without a note field (CoinTracker) keep
  their fixed schema and cannot carry labels.

CSV user-controlled label/code/name cells are spreadsheet-formula escaped.
JSON contains original validated text. Labels are annotations, not verified
identities, tax tags, sanctions overrides or financial classification changes.
They do not affect income, FIFO, own-transfer matching, totals or readiness.
The affected HTTP response surfaces are private/no-store. The site must render
label text as text, not HTML.

## Ledger chart of accounts

`GET /journal?...&account_mapping=<URL-encoded JSON>` accepts:

```
{ "reward": { "code": "4100", "name": "Staking Revenue" },
  "Digital Assets": { "code": "1200", "name": "Crypto Assets" } }
```

At most 64 entries, 65,536 decoded bytes. Required fields are exactly `code`
(1 through 40 UTF-8 bytes) and `name` (1 through 120), with the same text and
strict-JSON rules as labels. Unknown categories/classes and conflicting aliases
for the same class return 400. Code is text, so leading zeros are preserved.

Category aliases map to existing stable journal classes:

| Category | Existing class |
| --- | --- |
| reward | Income: Staking Rewards |
| commission | Income: Validator Commission |
| fee | Expense: Transaction Fees |
| transfer_in | Transfers In Clearing |
| transfer_out | Transfers Out Clearing |
| internal_transfer | Internal Transfers Clearing |
| protocol_income | Income: Protocol |
| protocol_expense | Expense: Protocol Fees |
| other_income | Income: Other |
| other_expense | Expense: Other |
| delegate | Digital Assets Staked |
| undelegate | Digital Assets Unbonding |
| gov_deposit | Governance Deposits Receivable |
| gift | Gifts |
| lost | Losses: Lost or Stolen |
| swap_difference | Swap Valuation Difference |

Keys can also be any existing journal class name: all names in the table plus
`Digital Assets`, `Digital Assets Unbonding`, `Liquid Staking Tokens`,
`Digital Assets in Protocol`, `Digital Collectibles`,
`Losses: Burned Governance Deposits`, `Spam Receipts (memo only)`.
A class matches itself and dynamic children such as `Digital Assets: ATOM`.
The longest matching class wins, independent of map iteration order. A category
maps the named posting class, not both sides of its balanced entry.

JSON lines add `account_code` and `account_name` only on mapped classes. The
existing `account` is never replaced. Unmapped lines retain their original
posting account and omit the new JSON fields. With a nonempty mapping, CSV
appends `account_code,account_name`, blank on unmapped lines and the trial-balance
footer. They follow any legacy `chain_id` and counterparty-label columns. All
original columns, posting amounts and the trial balance are preserved. Without
mapping/labels the CSV is byte-for-byte the previous journal output.

## Reconciliation statement

`GET /reconciliation-statement?address=...&chain=...&start=YYYY-MM-DD&end=YYYY-MM-DD`

Alternatively use `addresses=a,b,...` for up to 10 distinct lowercase account
addresses, never both parameters. Dates are required, exact UTC calendar dates,
start inclusive and end exclusive, a positive range of at most 3,660 days,
starting in 2019 or later. Parameters `address`, `addresses`, `chain`, `start`,
`end`, `format` must occur at most once. `format=json` (default) or `csv`.
Invalid input returns 400. A database/node failure returns 503, not partial
financial totals. The request is bounded to 90 seconds and uses one read-only
repeatable-read database transaction. No live `/balance` snapshot is written.

JSON:

```
{ chain, methodology_version, note,
  wallets: [ {
    address, start, end, denom, scope: "native_liquid",
    opening_base, inflows_base, outflows_base, closing_base,
    on_chain_closing_base, residual_base,
    status, reason?, opening_balance, closing_balance
  } ] }
```

Every amount is a string of integer native base units, or **null** when it
cannot be established. `opening_balance` and `closing_balance` contain only
provenance: `date,status,reason?,height?,anchor_height?,chain_id?`.

Opening is the bank balance at the end of the day before `start`; on-chain
closing is the existing historical reader's bank balance at the end of the day
before `end`. Existing balance-day reads are used where built; otherwise the
reader reconstructs from node state and indexed history. Published legacy
balance days are supported with their existing reconciliation gates.
This is an anchor-based chain-state reconstruction, not a new cryptographic
proof or an independently fetched archive balance at every boundary.

`closing_base = opening_base + inflows_base - outflows_base`.
`residual_base = on_chain_closing_base - closing_base`.
No residual is plugged into inflows or outflows. Status:

* `exact`: both balances and movements are exact, residual is zero.
* `approximate`: a source balance is approximate, legacy classified events are
  used, or the residual is nonzero. Nonzero residuals are explicitly explained.
* `unavailable`: a balance or movement window is unavailable. Computed closing
  and residual are null; any established boundary balance remains available.
  An absent holding is zero only after a successful exact/approximate balance
  reconstruction, never because the source could not be read.

Current-chain flows come from the existing bank-event and actual-fee readers,
with effective transaction inclusions, block events, fee grants and failed-fee
outcomes respected. Index gaps, wallet holes and unscanned fee attribution stop
an exact statement. Rewards are not counted twice as reward and bank receipt.
Earlier pre-bank-event shapes use the existing early-transfer and strict
staking-attribution readers. Both `TAX_BALANCE_PRE_V6_TRANSFERS=on` and
`TAX_BALANCE_UNNAMED_STAKING=on` must be enabled for that period; otherwise its
flows are unavailable. Delegation and validator self-bond are counted as
outflows, and completed unbonding as an inflow before bank events exist. Unknown failed-fee outcomes produce unavailable status without writing
outcomes or issuing a fee RPC from the flow reader.

CSV columns, exactly:

```
address,start,end,denom,scope,opening_base,inflows_base,outflows_base,closing_base,on_chain_closing_base,residual_base,status,reason,opening_height,closing_height,opening_chain_id,closing_chain_id
```

One row per wallet. Null amounts are empty CSV cells, never `0`. Wallets are not
pooled or deduplicated across reports. JSON and CSV include the same amounts.

### Explicit scope and remaining gaps

* Reconciliation is **native liquid bank activity**, not all-denom net worth.
  Delegation is a bank outflow; completed unbonding is an inflow. Bonded and
  unbonding balances, accrued rewards, slash-driven bonded valuation changes,
  token prices and fiat values are not included in this identity.
* Legacy flows use classified events and actual fees, hence always approximate,
  even if their residual is zero. Unsupported native legacy movements return
  unavailable. Cross-era periods return unavailable; split at the restart.
* Active delegator counts and accrued-but-unwithdrawn validator rewards are not
  provided by the validator pack. Withdrawn rewards are the accounting source.
* No site persistence/UI is implemented here. The site must forward mappings,
  adopt the new JSON fields/optional CSV headers, and honor status and coverage.
* No push, merge or deployment is part of this backend change.

## Tests

`reportmappings_test.go`, `reportmappings_http_test.go`, `validatorpack_test.go`,
`reconciliation_test.go` cover
strict parsing, isolation of response overlays, formula-safe CSVs, original
journal posting/CSV compatibility, income CSV compatibility, live/summary
self-stake equality, real statement handlers, identity/residual/missing-state
cases, large integers, historical balance-day reads, native bank flows including
fees and completion events, early-Hub delegation/self-bond and completed
unbonding, per-wallet holes, and legacy balance-day tie-outs.
Postgres tests require `COSMOS_TAX_TEST_DSN` pointing only at a disposable local
scratch database. The reconciliation handler tests run with default database
transactions read-only after fixture setup and do not need a node.

Verification for this change:

* Focused taxapi compatibility/integration selection: 58 test cases passed,
  including real scratch Postgres and the isolated loopback fixture mode.
* New-feature selection with `-race`: 38 cases passed.
* Full `./tax`: 439 cases passed.
* `./taxapid`, `./taxstatement`, `./taxledger` compiled with an empty test
  selection; `go vet ./taxapi` passed.
* Full `./taxapi` was attempted, not certified: the first run lacked the
  isolated-fixture DSN and had Docker-fixture failures before its eight-minute
  timeout. After enabling the supported loopback isolated-fixture mode, a
  four-minute full run passed 926 cases with 87 optional skips before timing
  out, without a failed assertion. The focused selection reran the relevant
  earlier failing fixtures successfully. A complete all-feature taxapi run
  remains unverified; neither timed-out run is counted as a pass.
* Cross-review found the missing early-Hub staking movements and a weak
  second-wallet test. The former now uses the existing strict staking reader
  with a dedicated pre-v6 regression; the latter now exercises a two-wallet
  HTTP response with a wallet-specific unresolved hole.

All fixture writes were to a new private loopback scratch Postgres instance.
The API handlers tested with read-only transactions required no schema changes.
The scratch instance was stopped after verification. Nothing was pushed,
merged or deployed.
