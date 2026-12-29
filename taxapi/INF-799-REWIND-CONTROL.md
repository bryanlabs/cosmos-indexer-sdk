# INF-799: depth-ten changed-stop rewind control

This private synthetic increment changes no production behavior. Entry point:
`TestFlowDepth10ChangedStopRewindControl` in
`commissionflows_rewind_control_test.go`.

## Deterministic fixture

One receiver receives 100 units on day zero. On day two the entire amount
passes down a ten-hop chain. Hop ten sends to hop eleven on day three, so the
unchanged full trace must actually exercise the depth-ten limit and emit
`beyond_hops`, not just set a configuration value. The unchanged ledger saves
checkpoints at days one and four; the target run ends at day six.

Three controls run without a database or network:

1. Unchanged decisions: the state store discovers and uses day four, and its
   resumed output equals the same-state full trace.
2. Changed hop-ten stop: the same final ledger now classifies hop ten as a wide
   distributor. The day-four checkpoint is discovered but must be refused,
   never silently reused. Its output differs from the full trace. A fresh full
   fallback matches the full reference. Separately, explicitly restoring the
   fixture-proven day-one checkpoint before first use and replaying it gives
   the same output as that full reference.
3. No earlier checkpoint: with only day four retained, the changed decision
   still refuses resume. Fresh full fallback matches the reference. No missing
   or unverified state is treated as a clean checkpoint.

All target comparisons use the same events, final stop inputs, start, end,
validator and depth ten. The comparator checks positive fate keys and exact
amount strings (the inputs to persisted CommissionFlow rows), stop evidence,
commission/stops/wallet simulation summaries, wallet discovery order,
opening-known flags and sources, unresolved entries, window and hop settings.
It does not execute the DB-backed report builder or prove full persisted
RunJSON/RowsJSON/loader evidence equivalence, archive balances or production
performance. The fallback branch is exercised through a fresh engine as the
existing caller does, not through the DB-backed caller itself.

## Why the rewind candidate remains test-only

`commissionflows_state.go: resumeTrace` discovers `latest`, validates that
state, then invokes `flowTrace.resume`. A changed stop returns
`errFlowResumeRefused`, which becomes a nil trace and refusal evidence.
`commissionflows.go` then restores loader evidence and runs the fresh full
trace. That fail-closed behavior is unchanged.

The candidate in this test explicitly restores a fixture-supplied clean state
and calls the existing guarded `resume`. It is not automatic checkpoint
selection. The fixture knows the changed address's first use and has no
indirect rule dependencies. Its assertions verify that the older state ends
before first use and contains no target wallet, stop or source decision.

Production state v4 keeps header Stops, Sources, Probes and StopFacts and each
wallet's Since, but not a complete ordered first-use record for every decision
and dependency. Since is a wallet discovery day, not a first stop-use key. A
stopped wallet may never be loaded; a receiver probe or source decision may be
used earlier than a traced wallet's Since. Therefore neither an absent wallet
nor an earlier filename proves a clean rewind boundary. Resume rechecks must
also retain history/build/rule/receiver/opening/slash/evidence checks.

Before enabling an automatic selector, retain or otherwise prove:

- The changed decision identity and old/new value, plus its first influence
  on any output, keyed by full ordered flow key, not just wallet day.
- First-use provenance for terminal and no-stop decisions, source/distributor
  decisions and receiver probes, including indirect dependencies and evidence
  they generated. Missing provenance must force full fallback.
- Each candidate's immutable state digest/schema, validator/window/hops,
  accepted build/rule identity and history/label/correction provenance checked
  against the same final input state.
- A strict checkpoint-before-earliest-affected-use bound, and revalidation of
  all resumed decisions. Unsafe latest state must not win on recency alone.
- Isolation or restoration of evidence, seeded facts, receipts and cached
  decisions between rejected attempts, plus bounded candidate search and a
  fresh full fallback whenever cleanliness cannot be established.

A production algorithm cannot safely be inferred merely from this fixture's
known first-use timestamp. No automatic rewind, schema, public API, runtime,
rollout or scheduler changes are included.

## Bounded offline test

From this owned worktree, with Go dependencies already cached:

    GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOTMPDIR=/tmp timeout 90s go test -vet=off ./taxapi -run '^(TestFlowDepth10ChangedStopRewindControl|TestFlowResumeDailyChain|TestFlowResumeRefusesChangedDecisions|TestFlowStateStoreResumesLatestAcceptedTrace)$' -count=3 -timeout=15s -v

Verification on 2026-12-29: the four selected tests, including all three new
subtests, passed on three repetitions (package-reported runtime 0.289 seconds).
The first fixture attempt correctly failed the private-state-directory check;
the fixture now explicitly creates its state directory with mode 0700. The
bounded build used cached dependencies and package compilation, not an image
or deployment build.

Only those in-memory/local-file tests are selected. The package has no
TestMain. Network dependency downloads are disabled; no live test environment
is required. Test state files use a private directory under the system temp
area, not a new volume. The implementation worktree was made from local
commit 1aba5cc without fetching. There are no production, database, Kubernetes,
media, rollout, push or Linear operations in this increment.
