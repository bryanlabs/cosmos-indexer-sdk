# INF-799: offline rejected-resume fact isolation

## Result

The reported missing rollback is not reproduced at signed baseline
`2393d78fb4c3128fc5625ae2c37652cbe8ba9813` (Git signature status `G`).
No production fix is justified or retained. The only retained additions are a
regression test and this source/runtime record. No selector is implemented.

## Source path inspected

- `commissionflows_state.go`, `resumeTrace`: seeds `flowFactLoader` over the
  saved window before calling `flowTrace.resume`; rechecks can refuse it.
- `commissionflows.go`, private flow builder: initializes `dbFlowLoader.facts`
  with `newFlowFactBook`; before attempting resume, takes
  `loader.evidenceSnapshot()`. On a nil resumed trace it restores receipt
  journals and calls that restore closure, then runs the original fresh trace.
- `commissionflows_resume_evidence.go`, `dbFlowLoader.evidenceSnapshot`:
  captures `l.facts.snapshot()` and invokes its restore closure along with
  restoring labels, channels, targets, probes and slash evidence.
- `commissionflows_stop_facts.go`, `flowFactBook.snapshot`: copies both facts
  and sender-dependency memoization, restoring them on the same book object.
  `dbFlowLoader.seedFacts` and `factMemo` use that book.

Thus seeded facts are included in the real caller's existing rollback. Direct
`resumeTrace` callers must still arrange their own rollback when sharing a
loader with fallback; `resumeTrace` alone is not a transaction. This increment
does not change that contract or make claims about arbitrary callers.

## Small deterministic test

`TestFlowRefusedResumeRestoresSeededFacts` uses one commission and one send,
with a saved day-three state and a day-four target. The synthetic decision's
memo input changes from 1 to 2, forcing a changed-stop refusal after seeding.
It uses actual `resumeTrace`, state serialization/discovery, `dbFlowLoader`
`seedFacts`, `factsOver`, `factMemo`, `evidenceSnapshot`, and `flowFactBook`
methods. A small adapter supplies in-memory ledger operations and the changed
stop input. No Server or DB connection exists in that adapter.

The test proves that:

1. The refused attempt really seeded saved-window memo 1 and cached target-
   window memo 2. Before rollback, querying the saved window returns stale 1
   without invoking the supplied live reader. This is a sensitivity control,
   not a claim that the real caller skips rollback.
2. Invoking the real evidence restore removes both attempted windows, retains
   an unrelated pre-attempt fact and sender memo, and preserves the shared book
   pointer. The sender memo is preserved, not newly populated by SQL here.
3. A saved-window fact read after restore returns live 2 and invokes the reader.
   Full fallback on the original fresh engine also rereads the target-window
   fact instead of reusing the rejected attempt's answer.
4. Full fallback matches an independent full reference through
   `assertRewindControlOutput`, plus `stopFacts` equality. This covers positive
   fate keys and exact amounts, stop evidence, stops/sources, unresolved entries,
   wallet order/opening flags/sources, window/hops and trace summaries.

## Runtime verification

Only bounded offline Go tests were run in the owned SDK worktree on agent-box.
The six existing selected baseline tests passed once before adding the test,
package runtime 0.265 seconds. The new test first passed alone, 0.054 seconds.

A temporary mutation replaced only the facts restore invocation inside the
real `evidenceSnapshot` closure with a no-op while leaving other evidence
restoration intact. The new test failed at exact fact-book restoration: three
entries remained where one pre-attempt entry was expected. This demonstrates
the regression test detects the specific reported omission. The mutation was
reverted immediately; `git diff --exit-code` confirms no retained change to
`commissionflows_resume_evidence.go`.

Final command:

    GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOTMPDIR=/tmp timeout 90s go test -vet=off ./taxapi -run '^(TestFlowRefusedResumeRestoresSeededFacts|TestFlowDepth10ChangedStopRewindControl|TestFlowResumeDailyChain|TestFlowResumeRefusesChangedDecisions|TestFlowStateStoreResumesLatestAcceptedTrace|TestFlowRefusedResumeRestoresSlashEvidence|TestFlowStopFactsMerge)$' -count=3 -timeout=15s -v

All seven selected tests passed on three repetitions, package runtime 0.347
seconds. `git diff --check` passed. Dependencies/toolchain downloads were
disabled, existing caches were used, and the package has no TestMain.

## Exact limits

This is source inspection and local deterministic runtime evidence, not a live
production claim. The DB loader's fact machinery is executed, but its SQL stop
classification, sender query, active-address query and history query are not.
The DB-backed report builder is inspected, not executed. The test manually
follows its snapshot/attempt/restore/full-run sequence and does not compare
persisted RunJSON/RowsJSON, complete loader evidence, receipts or archive
balances. Concurrent restoration, error-return recovery, retrying multiple
checkpoint candidates and production performance are not proven. The existing
full fallback remains unchanged; automatic selection remains deferred.

No production, DB, Kubernetes, media, image, large build, push or deployment
operations were performed. The worktree helper created the branch from the
requested commit without reporting a fetch. Local state files are temporary;
no volume or dataset was provisioned. The supplied worker capacity figure,
1.232 TB against a 1.25 TB bound, was treated as a constraint, not remeasured or
presented as a live storage reading.
