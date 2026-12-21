# Offline daily bank-supply primitive (OPS-809)

`Check(Input)` is an independent, pure scratch primitive. It has no database,
node, API, CLI or production integration. Its tests use synthetic inputs only.
It does not finish OPS-809's daily supply acceptance requirement.

A future private-export adapter must provide one chain, native denomination,
UTC day-end and consistent source height, the authoritative bank total supply
at that same height, all ordinary and module bank accounts, their stored
change-point rows including the prefix before the target day, and a reviewed
chain/version-specific module manifest. Neither the account list nor the module
manifest may be inferred solely from rows that happened to export successfully.
The adapter must independently establish both completeness assertions. Missing
or deferred wallets and unproven module coverage must leave them false.

The primitive selects the last stored row on or before the target date, even
when rows arrive unsorted. Missing rows are not zero. An incomplete row stays
in force until an exact replacement reaches the target date. It sums only
`holdings.liquid` integer base units using `big.Int`, not wallet net worth:
delegations, unbonding, rewards and commission claims must not be added to the
module bank tokens that already back them. A denomination absent from an exact
liquid map is zero, but a missing map is incomplete. Zero-balance module
accounts still require an exact row with an explicit empty map.

Required module accounts use the same account list and are counted once, not
added as a second set of balances. Account aliases must be resolved by the
adapter; duplicate IDs and duplicate dates are rejected. Filtered modules
(`taxapi/balancemodules.go`) cannot be made exact by clearing their status:
they need independent same-height bank-state evidence. Until that evidence is
available, this primitive must report incomplete, even if a partial sum equals
the supplied expected supply. The existing wallet walk-back/refusal behavior
is unchanged.

Results contain only status, issue codes and a checked-account count. Errors
do not echo supplied identifiers or amounts. `matched` is conditional on the
caller's exact inputs and coverage assertions, not independent proof that an
export really covers the chain. `mismatch` requires complete supplied evidence;
`incomplete` is never passing. No partial total is exposed as total supply.

Targeted offline checks:

```
go test ./taxsupply -count=1
go test -race ./taxsupply -count=1
go vet ./taxsupply
```

## First real-data check

1. Start with one denomination and one completed UTC day on an isolated
   database copy. Resolve the day-end height from the copy's indexed blocks,
   not from a carried-forward row's `Height` or the walk-back `AnchorHeight`.
   Verify chain ID and block identity against the independent state source.
   Treat a different or unknown height, chain, or block as incomplete.
2. Read the build span, reindex status and deferred-account inventory in the
   same read-only database snapshot as the row export. Reject a target outside
   the completed span or affected by an unfinished append or reindex. Export
   the latest row at or before the target for each independently established
   account; do not filter out nonempty statuses in SQL. A zero balance needs
   evidence, not absence from the export.
3. Pair the export with the same-height bank supply and a version-specific
   module manifest from verified chain state. The list of accounts omitted by
   indexer filters is not a complete module inventory. Those filtered accounts
   require independent exact bank state at that height, never a status override
   on stored rows. Replace a single account's evidence rather than adding it
   twice; establish that all other bank accounts are covered independently.
4. Run the checker off production. Keep raw input files private. Record the
   chain, target day and height, export/source provenance, checked account
   count and aggregate outcome. Expand to other days or denoms only after the
   first result is complete and matches. A known coverage gap is incomplete,
   not a supply deficit and not evidence that a report is exact.

The exporter, independently corroborated account inventory, and same-height
state inputs are not implemented or verified by this package.
