# Offline daily bank-supply check (OPS-809)

`Check(Input)` is a pure offline check. It has no database, node, API, CLI or
production integration, and its tests use synthetic values only. It does not
finish OPS-809's daily supply acceptance requirement: the private exporter
that would fill `Input` from a database copy and a node does not exist, and no
check has been run on real data.

## What it decides

For one chain, denomination and UTC day it sums each account's stored liquid
balance and compares the total to the chain's bank total supply. Which rows
count, and how they decode, come from `taxapi` (`taxapi/balancesupply.go`),
the code that serves them, not from a copy:

- Row selection is the API's `storedBalanceDay`: the latest row from the
  built span's first day through the target day. Rows before the span are
  ignored, as the API ignores them, and an account with none is
  `missing_stored_row`. A missing row is never zero.
- A row counts only when its status is empty. `reindex_pending` is
  `reindex_pending`; `incomplete` and `not_reached` are
  `incomplete_stored_row`; any other status is `unknown_row_status`. A status
  stays in force until a later exact row on or before the day replaces it.
- Holdings decode with the API's decoder (`taxapi.StoredLiquid`). The build
  writes no `liquid` key for a wallet with no liquid balance (`{}` or
  `{"delegations":...}`); the API serves that as zero, and so does this check.
  Holdings the API cannot decode, and `null`, are `holdings_undecodable`,
  never zero. Amounts must be the canonical non-negative integers the build
  writes; the API would serve `-1` or `+1`, this check reports
  `invalid_liquid_amount` instead.
- Only the liquid map is summed. Delegations, unbonding and rewards are never
  added: their bank tokens already sit in module accounts.
- The filtered module accounts (`taxapi.FilteredModules`, today mint,
  fee_collector, distribution, bonded_tokens_pool and consumer_rewards_pool on
  cosmoshub-4) are never served from stored rows, whatever their status, so
  their stored rows are never summed. Each needs a `ModuleBalance` of bank
  coins read from chain state at the closing block. One that is absent is
  `module_balance_missing`; a module outside that list is
  `module_balance_unexpected`, since its balance already comes from its
  stored rows.

## Provenance

`Input` names the stored chain key and chain id, the day, the closing block
(height, hash, its time and the next block's time) and the
`tax_balance_builds` row. The supply and every module balance carry their own
chain id, height, block hash and source label. The result echoes the chain
id, day, height, hash and every source; it never contains addresses or
amounts, and errors do not echo supplied values. Labels must not hold private
data.

Every independent figure must be read at the closing block: a different
chain id is `chain_id_mismatch`, height `height_mismatch`, hash
`block_hash_mismatch`, and a blank field `source_incomplete`. The closing
block must be the last before the next UTC midnight
(`close_block_not_day_end`) and have a 32-byte hex hash
(`close_block_invalid`). A row dated the target day must close at that height
and no selected row may close after it (`row_height_mismatch`).

Only cosmoshub-4 (`mainnet`) is supported; any other chain is
`chain_unsupported`, because no reviewed module filter exists for it here.

## Issue codes

Every one makes the result `incomplete`, which is never passing. `mismatch`
needs a complete input; `matched` means the supplied rows and figures
reconcile, under the inventory assertion below.

| Code | Cause |
| --- | --- |
| `account_inventory_unproven` | `InventoryComplete` is false |
| `missing_accounts` | no accounts supplied |
| `chain_unsupported` | the chain has no stored chain id here |
| `chain_id_mismatch` | stored or source chain id differs |
| `close_block_invalid` | closing height, hash or times missing or malformed |
| `close_block_not_day_end` | the closing block is not the day's last |
| `source_incomplete` | a source lacks chain id, height, hash or label |
| `height_mismatch` | a source was read at another height |
| `block_hash_mismatch` | a source was read at another block |
| `built_span_missing` | no built span |
| `day_outside_built_span` | the day is outside the built span |
| `build_unsettled` | a build or append is in progress |
| `row_after_built_span` | a supplied row is dated after the built span |
| `account_address_invalid` | the address is not bech32 |
| `account_address_noncanonical` | not the lower-case account-prefix encoding |
| `duplicate_account` | the same address twice |
| `duplicate_account_encoding` | the same account bytes under another encoding |
| `missing_stored_row` | no row from the span's start through the day |
| `reindex_pending` | the row in force is a reindex fence |
| `incomplete_stored_row` | the row in force is `incomplete` or `not_reached` |
| `unknown_row_status` | any other non-empty status |
| `row_height_mismatch` | the row's height disagrees with the closing block |
| `holdings_undecodable` | the API could not decode the holdings, or `null` |
| `invalid_liquid_amount` | a liquid amount or denomination is not canonical |
| `module_balance_missing` | a filtered module has no chain bank balance |
| `module_balance_unexpected` | a module balance for an unfiltered module |
| `module_balance_duplicate` | a module balance supplied twice |
| `module_address_mismatch` | a module balance names another address |
| `invalid_bank_amount` | a module bank amount is not canonical |

Malformed input (target day, denomination, supply amount, built span or row
day unparseable, or one account with two rows on a day) returns an error.

## What it does not prove

- That `Accounts` lists every bank account. `InventoryComplete` is the
  caller's assertion; the check cannot know an omitted wallet, a deferred
  wallet with no rows, or an unfiltered module account (for example
  not_bonded_tokens_pool or gov) that is missing from the export.
- That a stored exact row is right. It trusts the walk-back that wrote it.
- That the supply and module figures are bank state, or really from the
  named height and block. It checks only that their stated provenance agrees.
- That the closing block is the copy's indexed day-end block. It checks the
  times supplied, not the `blocks` table.
- Duplicates beyond encoding. Two different account byte strings are two
  accounts; the same bytes under another prefix or case are caught, but an
  account the export lists under bytes that are not its own is not.
- That cosmoshub-4's filtered module list is current. It is the list the API
  uses (`hubFilteredModules`); a new block filter needs a change there.

Still missing: the private exporter, independently established account
inventory, same-height supply and module bank reads, and any real evidence.

## Tests

```
go test -race ./taxsupply/... -count=1
go vet ./taxsupply/...
```

Fixtures build holdings with the production encoder
(`taxapi.EncodeStoredHoldings`), and `TestProductionRowShapes` pins the
shapes it writes.
