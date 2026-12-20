# Explicit suspected-spam asset review

Methodology v9 keeps suspected-spam and identity-mismatch receipts visible with
their reported labels, original denomination, amount, wallet, transaction memo,
and available source-chain trace. Suspicion is not a finding of fraud or a tax
classification. No token identity, valuation, or exclusion is preselected.

## Stable per-record decisions

A flagged preview row exposes `asset_identity.record_id`:

```
mainnet|<wallet>|<message_id>|<sub_index>:<source-fingerprint>
```

Copy the supplied ID; do not construct one from ticker names. The fingerprint
binds the decision to the original hash, denomination, amount, timestamp,
category, counterparties, memo, trace, and displayed source identity evidence,
so changed source facts invalidate an old decision rather than silently reusing it. Decisions apply only
to matching flagged records in the requested wallets and date range. Unknown IDs,
invalid fields and conflicting modes are rejected. Original indexed records are
never updated by this feature.

The optional `asset_decisions` query parameter is a JSON object. The web
application uses the camel-case `assetDecisions` request-body field and forwards
it to the SDK. Keys for flagged receipts come in three kinds, and the most
specific one wins for each receipt (user prices, below, have their own `price:`
keys):

| Key | Reaches | Override shape |
| --- | --- | --- |
| `<record_id>` | that one receipt | totals: `quantity`, `value_usd`, `cost_basis_usd`, `acquired_date` |
| `denom:<raw_denom>` | every flagged receipt of that token in the report | `token` and `unit_value_usd`; each receipt is priced quantity times unit, basis equals value, acquisition date is the receipt day |
| `policy:spam` | every receipt flagged with reason `spam_memo` and no more specific decision | exclude only |

`spam_policy=valueless` is query shorthand that inserts `policy:spam` as an
exclude decision; `spam_policy=ask` (the default) inserts nothing. A decision a
rule produced is materialized per receipt and carries `applied_from` with the
key that produced it, so the audit CSV and the preview show whether a person
decided the receipt or a rule did. `applied_from` is server-set and rejected on
input. An unknown record ID is rejected (400) because it is stale or foreign. An
idle `denom:` or `policy:` key is accepted and listed in
`unmatched_decision_keys` of `/asset-review`, so a remembered rule can be sent
with every report. Rows waiting on classification review have a fourth key
kind, `<record_id>:semantic:<hash>`, described under "Classifying rows held for
semantic review" below.

Each entry is one of:

```json
{"mode":"exclude"}
```

```json
{
  "mode":"override",
  "token":"MYTOKEN",
  "quantity":"2",
  "value_usd":"20",
  "cost_basis_usd":"6",
  "acquired_date":"2026-05-01"
}
```

```json
{"mode":"override","token":"MYTOKEN","unit_value_usd":"0.5"}
```

The override token is free text, not an ATOM/USDC preset or registry lookup.
Quantity is positive. USD value and basis are separate TOTAL amounts for the
record, both manually entered and nonnegative. Explicit zero is valid; omission
is not zero. The acquisition date must be valid and no later than the receipt.
Plain decimals are bounded to 38 digits and 18 decimal places. At most 500
non-price decisions, 25,000 `price:` keys and 4 MiB of decision JSON are
accepted, plus 10,000 semantic classification keys; narrow the report range
when necessary. No excess rows or decisions are silently discarded.

## Optional Hub 1 opening basis

When cosmoshub-1 is in reports, `/asset-review` exposes optional
`genesis_allocations`, `genesis_groups` with allocation `items`, and
`genesis_presets.public_fundraiser`. A `genesis:<address>` key accepts an
AssetDecision with `mode:"override"`, `acquired_date` no later than 2019-03-13,
and exactly one of total `cost_basis_usd` or `unit_value_usd` per ATOM. The
public fundraiser preset is 2017-04-06 at 0.10 USD per ATOM; custom and explicit
zero cost are supported. The applied response materializes total basis and
server-only `applied_from`. The wallet must be requested and have a positive,
non-module Hub 1 allocation; invalid, unavailable or stale instructions return
400. The existing 500 identity-key / 4 MiB / decimal bounds apply.

This is an opening lot, not income or a disposal. Quantity is liquid + delegated
+ unbonding from `legacy.genesis_accounts`; vesting and later-era restatements
are not additional coins. The optional review does not contribute to top-level
pending/readiness counts and never holds downloads. Undecided basis and date
stay unknown (`Various`), not launch-day FMV or an assumed acquisition date.
A sale after launch's first calendar anniversary is nevertheless provably
long-term, because the coins were already held at launch. Earlier sales keep a
provisional short-term classification. Earlier basis-affecting reviews are
included too, so the review endpoint exposes every review that the period's
forms need resolved; preview/export rows themselves remain period-local. Generic CSV and preview retain the record;
tax-software imports omit it. The journal, FIFO, positions and gains use explicit
basis/date consistently. Physical balance statements remain market-valued chain
holdings. See [GENESIS-ALLOCATIONS.md](GENESIS-ALLOCATIONS.md) for the exact
request, response, row, evidence-cache and site integration contract.

## User-entered prices for missing-price rows

A row the oracle, the exact USDC peg and the other swap leg could not price is
`price_missing`. A person can fill it with their own USD value through the same
`asset_decisions` map, using `mode: "override"` and the existing value fields:

| Key | Reaches | Shape |
| --- | --- | --- |
| `price:<raw_denom>@<YYYY-MM-DD>` | every price-missing row of that on-chain denom on that UTC day | `{"mode":"override","unit_value_usd":"0.42"}` |
| `price:<HASH>#<message_index>#<sub_index>` | that one row (the preview's `Row Key`, uppercase hash) | `{"mode":"override","value_usd":"12.50"}`, the row's total |

The row key wins over the denom and day key. A user price sets the value only:
the row keeps its token, quantity, date and category, and its basis follows the
methodology (the value for income, unknown for a transfer in), so `token`,
`quantity`, `cost_basis_usd` and `acquired_date` are rejected on a `price:` key.
It never replaces an oracle, pegged or implied price and never reaches a
flagged receipt, which is valued through its identity decision. Any denom
works, including `factory/...` and `cw20:...` tokens; the denom may not contain
`@`. Explicit zero is valid. An idle `price:` key is accepted and listed in
`unmatched_decision_keys`.

The value is user-supplied, not an oracle price, and is labelled that way in
every output: the preview and Generic CSV carry `Price Source`/`price_source`
`user` and the `User Price Key`/`user_price_key` that set it (both also carry
each row's key, `Row Key`/`row_key`, for building a row price), other CSV
descriptions add "(user-supplied price, not an oracle price)", the journal memo
adds "[user-supplied USD price]", and a Form 8949 line adds "(user-supplied sale
price)" or "(user-supplied receipt price)". The preview's `Price Source` is
otherwise `reference`, `implied`, `asset_review` or `missing`, and its `Denom`
and `Row Key` columns give the keys to use.

## Reason codes and groups

Every flagged receipt carries `asset_identity.reason_codes` next to the
human-readable `reasons`: `spam_memo`, `label_mismatch`, `unverified_factory`,
or the fallback `identity_mismatch` when none of the three specific signals
fired. The texts of the first three are part of the record fingerprint and
never change; a new signal gets a new code. `/asset-review` returns
`reason_glossary` (code, title, text, explainer, suggested treatment) so a site
or an agent can explain a flag without hardcoding it, and `groups`: one entry
per raw denomination with the reported label, token name, source chain,
receipt and pending counts, first and last date, total quantity, reason codes,
a sample memo, the record IDs, the `denom:` decision key, and the denom-level
decision when one is in force. A person decides per group; the API still
accepts per-receipt decisions for exceptions.

## Preview and export boundaries

- `/report-job` is an internal preview transport, restricted to `summ` or
  `cryptotaxcalculator`. Its JSON contains a preview CSV with dedicated metadata
  columns, not a tax-software download. Pending and user-excluded rows remain.
- `/asset-review` provides readiness and audit evidence for `addresses`, `chain`,
  `start`, `end`, and optional decisions. It returns HTTP 409 with the pending
  count until every flagged receipt is reviewed, and HTTP 200 when resolved.
- `/events`, `/income`, `/8949`, `/schedule-d`, `/990t` and delegator summaries
  validate the same decisions. Tax downloads return HTTP 409 while any required
  review is pending. Invalid decisions return HTTP 400.
- The web application gates export, forms, statements, evidence bundles and
  public events on this readiness check. Backend tax export functions also gate,
  so disabling a button is not the sole control.
- Report cache keys hash canonical decisions as well as the query/methodology.
  Cached previews also recheck a streamed fingerprint of exact persisted financial
  events, transaction memos and payer-side fees across the wallets' full history.
  Historical corrections, inserts, deletions and same-amount fee payer changes
  invalidate previews even when their blockchain timestamps are old. The digest
  is checked before and after computation; changes during computation fail closed.
  An override cannot contaminate the undecided report or another decision set.
  Failed jobs remain terminal until explicit regeneration/resync, not an endless
  automatic retry loop.

## IBC refund basis readiness

Timeout and error-ack refunds are principal returns, not new FMV acquisitions.
Packet-linked restoration of original FIFO lots is not implemented. Authoritative
calculations and cached previews therefore return HTTP 409 with
`readiness.review_required=["ibc_refund_basis_reconciliation_required"]` for
an affected wallet. No tax CSV, positions or phantom disposal result is returned.
Token identity, spam/value decisions and user tags cannot clear this blocker.

The gate reads full persisted chain/wallet IBC history, including refunds after
the requested end date, to block a matching earlier send and later inventory or
real spends. Packet identity uses source port/channel/sequence for v1 and source
and destination clients/sequence for v2. Known unrelated packets, wallets and
chains are not linked by amount, token or timestamp. Legacy outbound rows can use
exact retained `send_packet` evidence. Missing or ambiguous legacy identity in
a wallet with refunds adds `ibc_outbound_packet_identity_required` until replay
restores the evidence. The gate does not certify unindexed refunds or off-chain
basis and does not perform the missing lot reconciliation.

## Semantic and parser/decode readiness

Token identity and value review is separate from economic classification review.
Unknown contract claims retain observed transfer legs, `unknown_claim` as the
source trigger, and `review_required="true"` with
`review_reason="unknown_claim_semantics"` in detail. These rows are not certified
as income or returned principal. Asset exclusions, price overrides, denom rules,
spam policy and user tags do not resolve this semantic blocker. A person resolves
it row by row with a classification decision (next section), or a classifier
change and reindex resolves it for everyone; no tax-policy override is inferred.

### Classifying rows held for semantic review

Every row the parser held for classification review (an unknown claim, an
unnamed contract movement, an unsettled block movement or gov deposit outcome,
any detail with `review_required="true"`) carries a `SemanticRecordID` in
`semantic_reviews`. A flagged receipt that also waits on classification uses its
asset `RecordID` instead, so one decision carries both. The ID is the row's
`chain|wallet|message|sub` plus `:semantic:` and a hash of the row's own facts
(hash, denom, amount, time, category, direction, counterparties, trigger,
detail, review reason); identical rows of one wallet get `#2`, `#3`. A reindex
that changes any of those facts changes the ID, and the old decision is refused
as stale rather than applied to different evidence.

The decision rides in the same `asset_decisions` map:

```json
{"<SemanticRecordID>":{"classification":"income","value_usd":"12.50"}}
{"<SemanticRecordID>":{"classification":"transfer_in","cost_basis_usd":"8","acquired_date":"2025-01-02"}}
{"<asset RecordID>":{"mode":"exclude","classification":"exclude"}}
```

`/asset-review` lists the vocabulary in `classifications`:

| Classification | Row direction | Booked as |
| --- | --- | --- |
| `income` | in | income at the row's value |
| `payment` | in or out | transfer tagged `payment` (taxable disposal when out) |
| `transfer_in` | in | transfer in; may carry `cost_basis_usd` and `acquired_date` |
| `transfer_out` | out | transfer out |
| `swap` | in or out | swap leg |
| `expense` | out | expense |
| `protocol_deposit` | out | protocol_deposit (record only) |
| `protocol_withdrawal` | in | protocol_withdrawal (record only) |
| `exclude` | in or out | excluded, zero value and basis |

A classification whose direction does not fit the row is rejected (400). A
semantic key takes no `mode`, `token`, `quantity` or `unit_value_usd`;
`exclude` takes no value or basis; basis is accepted only on `transfer_in`, and
its date may not be after the receipt. On an asset record key the
classification sits beside the identity `mode` (`exclude` needs mode
`exclude`), and it is refused on a receipt that waits on no classification. A
`denom:`, `policy:` or `price:` key never takes a classification. An unknown
semantic key is refused like an unknown record ID.

`value_usd` fills only a missing price: a row with a reference, pegged or
implied price keeps it, and the decision's value is dropped. A filled value is
labelled user-supplied with the decision key as `user_price_key`, exactly like a
`price:` value. A classified row keeps the parser's category and detail beside
the user's: the Generic CSV `user_treatment` reads `classified:<class>` (after
the identity mode when both apply), its description adds
`user_classification=<class> parser_category=<category>`, and the journal memo
adds "[classified <class> by the user, parser booked <category>]".

Two reasons can never be classified away: an IBC refund waiting on its send's
basis, and a withdraw-address move with no stored message. They keep blocking
downloads until the data is fixed. Decisions do not change the evidence
fingerprint, so a cached report recomputes only when the decisions or the
indexed facts change.

`/asset-review` returns `semantic_reviews` plus a `readiness` object containing
`export_ready`, `parser_decode_complete`, `pending_asset_reviews`,
`pending_semantic_reviews`, `parser_errors`, `decode_errors` and `scope`. Its
`pending` count sums asset and semantic review obligations, so a row with both
issues counts twice. `/report-job` still reports `status="ready"` when its preview
CSV is computed, with `preview_only=true` and the separate readiness object.
The preview's `Taxable` column is `unknown` for unresolved semantic rows.

Retained message parser errors and failed-message/transaction decode evidence
block downloads and cached previews with HTTP 409 JSON, `status="blocked"`,
`readiness` and an explanatory `error`, never a stale prior CSV. Checks run before
cache reuse and again after background computation. Wallet attribution uses
retained signers, fee payers, classified legs, validator addresses or exact
message-event values, scoped to chain and period. Unattributable failed
transactions appear in `/coverage` parser/decode counts rather than blocking
every unrelated wallet. Counts represent affected transactions, not each nested
parser exception. Archive completeness, unsupported opaque payload coverage,
missing prices, basis and off-chain history require separate checks.

Cached report storage adds `readiness_json`, covered by the existing `ReportJob`
AutoMigrate. Methodology v9 and a readiness generation in the report key invalidate
old previews; semantic review markers also participate in current fingerprints,
including claims denominated in the native token.

## Effects of explicit choices

Exclusion sets an explicit user-supplied zero price, value, and basis while
preserving the original quantity and immutable source identity evidence. It keeps
`Excluded=true`, so the receipt is omitted from financial calculations, FIFO, and
native-asset totals. It remains in previews and the Generic CSV audit export with
its metadata and zero treatment. Other tax-software import formats continue to
omit it because they may auto-value unsupported assets. Exclusion does not delete
an on-chain record or erase an actual transaction fee.

Override applies the user's token, quantity and total USD value. Its separate
manual basis and acquisition date feed FIFO. The original asset evidence remains
attached, and basis derived from user input is labelled as user-supplied, not
chain-verified. An override does not change the original transaction category or
physical balance snapshots.

The Generic CSV has explicit manual value/basis/date/treatment columns and
retains excluded rows at explicit zero value and basis. For an explicitly excluded
identity mismatch only, its `asset` display uses the trimmed issuer token name
when it is not `ATOM` or `uatom`; an empty or ATOM-like unverified name becomes
`UNVERIFIED (denom: <full raw denom>)`. This is a Generic CSV display aid only:
issuer names are not unique asset identity and do not establish native-ATOM
equivalence. The original reported label, raw denomination, preview evidence,
and record ID remain unchanged. User override tickers remain authoritative,
including an intentional `ATOM` override. Manual source CSV values preserve
sub-cent precision; currency-formatted tax PDFs may round for presentation.
Other formats retain the decision in their existing description or note where
supported.
CoinTracker's fixed quantity-only import has no metadata/value/basis columns;
retain the review audit and enter basis in the destination software if necessary.
The evidence ZIP includes `asset-review-decisions.json`, and the preview can
separately download a review audit even while reviews remain pending.

Saved-report choices use owner-scoped JSONB storage. Saving a decision in a saved
report updates only that owner's report query, not a global asset registry. A new
unsaved report keeps decisions in its active query; use Save report to retain it.
Reset removes the explicit decision and blocks exports again until re-reviewed.

## Verification

`assetreview_http_test.go` runs a disposable PostgreSQL/HTTP fixture covering
pending gates, retained previews, explicit exclusion, arbitrary token overrides,
manual basis/date FIFO, exact zero values, source immutability, unknown-ID
rejection, cache separation, and (`TestDenomAndPolicyDecisionsFanOutToReceipts`)
denom and policy fan-out, precedence, `spam_policy` shorthand, groups, and the
reason glossary. `userprice_http_test.go` covers user prices through
`/report-job`, `/events` and `/asset-review`, the Noble USDC peg and the
unpegged Axelar USDC. Frontend Node/SSR tests verify no selected mode
or default token, escaped memos, metadata integrity, and explicit manual values.
