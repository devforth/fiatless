# Guard-coverage audit of the four `internal/evmsweep` collapses

Date: 2026-08-14
Auditor: independent verifier (mutation testing only; no code changed, no git writes)
HEAD at audit time: `058d78f`
Scope: the four shared bodies produced by `860762b`, `58667ed`, `87f3612`, `e63b999`

**Verdict: SYSTEMIC.** The vacuity found in `chainSweepWorker.ProcessNext`'s namespace
check is not isolated. 18 of 30 mutated guards survived the suite with zero test failures,
including 11 of the 12 interior guards of `reserveLatestNativePlan` — every fence in the
money-moving transaction body except the one at its entrance.

---

## 1. Baseline

```
cd /home/rmalenko/devforth/fiatless/application/backend
go test -count=1 -p 4 -v ./internal/evmsweep
```

| run | PASS | FAIL | SKIP | verdict |
|---|---|---|---|---|
| baseline (start of audit) | 393 | 0 | 0 | `ok  fiatless/internal/evmsweep  8.976s` |
| baseline2 (mid-audit re-run) | 393 | 0 | 0 | `ok` |
| final (after every revert) | 393 | 0 | 0 | `ok` |

**Counting rule.** PASS = count of lines matching `--- PASS:`; FAIL = count of lines matching
`--- FAIL:`. Subtests are counted individually and so are their parents, which is why one
logical failure can show as several FAIL lines. A mutation counts as **detected (COVERED)**
if any of: FAIL > 0, a `panic:` line appears, or the package verdict is `FAIL`. It counts as
**UNCOVERED** only on an exact reproduction of the baseline: 393 / 0 / 0 and `ok`.

A panic aborts the test binary, so PASS is truncated on those runs (e.g. 335, 252, 119). The
truncation is itself the detection signal, not noise.

Method per guard: apply a compiling value mutation, `go vet ./internal/evmsweep` (all 30
mutations compiled), run the suite, then revert by writing the original text back. Never
`git checkout`. `git status --porcelain -- application/backend` was checked after every
single revert and was empty every time (one revert needed a manual fix — see §6).

**Positive control.** The already-fixed guard (`tron_worker.go:246`, covered by `c53ec49`)
was mutated first and produced `FAIL: TestAChainSweepWorkerRefusesALeaseFromAnotherFamily`.
The harness detects a covered guard.

---

## 2. Results

### Body A — `chainSweepWorker` (`internal/evmsweep/tron_worker.go`, commit `e63b999`)

| guard (file:line) | mutation applied | compiled | PASS/FAIL after | result |
|---|---|---|---|---|
| `tron_worker.go:246` namespace drift in `ProcessNext` **(control)** | `if false && lease.Namespace != w.lane.Namespace()` | yes | 335/1 (+panic) | **COVERED** |
| `tron_worker.go:243` `!validPreparationLease(*lease)` | `lease == nil \|\| (false && !validPreparationLease(*lease))` | yes | 393/0 | **UNCOVERED** |
| `tron_worker.go:262` `prepared == nil` | `if false && prepared == nil` | yes | 393/0 | **UNCOVERED** |
| `tron_worker.go:271` broadcast context detached from cancellation | `context.WithoutCancel(ctx)` → `ctx` | yes | 393/0 | **UNCOVERED** |
| `tron_worker.go:237` `ClaimPreparation` error swallow | `errors.Is(...)\|\|errors.Is(...)` → `err != nil` | yes | 393/0 | **UNCOVERED** |
| `tron_worker.go:234` claim scoped to `w.networkIDs` | `w.networkIDs` → `nil` | yes | 379/14 | COVERED |
| `tron_worker.go:164` `ClaimPlanningForNetworks` scope | `w.networkIDs` → `nil` | yes | 383/10 | COVERED |
| `tron_worker.go:221` `ErrAddressLaneBusy` swallow | `errors.Is(err, ErrAddressLaneBusy)` → `err != nil` | yes | 391/2 | COVERED |
| `tron_worker.go:144` `CompleteFinishedSessions` scope | `w.networkIDs` → `nil` | yes | 367/26 | COVERED |
| `tron_worker.go:148` `w.lane.Standards()` enrolment | `w.lane.Standards()` → `nil` | yes | 368/25 | COVERED |
| `tron_worker.go:191` lane namespace passed to `nextReservableSweepItem` | `w.lane.Namespace()` → `""` | yes | 252/1 (+panic) | COVERED |

### Body B — `reserveLatestNativePlan` (`internal/evmsweep/reservation.go`, commit `58667ed`)

| guard (file:line) | mutation applied | compiled | PASS/FAIL after | result |
|---|---|---|---|---|
| `reservation.go:444` `!validNetwork()` — **entry gate** | `if false && !validNetwork()` | yes | 389/4 | COVERED |
| `reservation.go:449` idempotent-replay fence `found` | `err != nil \|\| (false && found)` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:465` `plan.Outcome != Transfer` | `if false && plan.Outcome != ...` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:482` `session.Status != Planned` | `if false && session.Status != ...` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:491` `!sameNativeObservationSession(...)` | `(false && !sameNativeObservationSession(...))` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:494` `!sameNativePlanEvidence(*persisted, plan)` | `(false && !sameNativePlanEvidence(...))` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:495` `!samePlanningEvidenceTimes(...)` | `(false && !samePlanningEvidenceTimes(...))` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:501` `nativePlanQuoteFreshness` | `; false && err != nil` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:504` `!validate(*persisted, claim)` per-chain hook | `if false && !validate(...)` | yes | 393/0 (2 runs) | **UNCOVERED** |
| `reservation.go:537` `lockAndRequireFreeEVMLanes` — address-lane mutex | `; false && err != nil` | yes | 393/0 (2 runs) | **UNCOVERED** |
| `reservation.go:548` freshness revalidation (pre-write) | `; false && err != nil` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:565` `persistedReservation.Amount.Cmp(amount) != 0` | `!exists \|\| (false && ...Cmp(amount) != 0)` | yes | 393/0 | **UNCOVERED** |
| `reservation.go:571` freshness revalidation (post-write, "authoritative") | `; false && err != nil` | yes | 393/0 | **UNCOVERED** |

### Body C — `headBalanceIsConsistent` + observation networks (commit `87f3612`)

| guard (file:line) | mutation applied | compiled | PASS/FAIL after | result |
|---|---|---|---|---|
| `native_balance_observation.go:722` nil balance is inconsistent | `\|\|` → `&&` | yes | 119/2 (+panic) | COVERED |
| `native_balance_observation.go:725` negative balance refused | `if false && (head.Sign() < 0 \|\| ...)` | yes | 391/2 | COVERED |
| `native_balance_observation.go:728` one-sided `head >= confirmed` | `>= 0` → `>= -1` (always true) | yes | 390/3 | COVERED |
| `network_identity.go:362` reference matches the profile pattern | `if false && !matchesPOSIX(...)` | yes | 392/1 | COVERED |
| `network_identity.go:323` `chainID <= 0` | `(false && chainID <= 0)` | yes | 393/0 | **UNCOVERED** |

### Body D — `sweepTasks` (`internal/evmsweep/tasks.go`, commit `860762b`)

`sweepTasks` contains **no defensive guard** — it is a pure builder. What it can get wrong is
wiring, so wiring was mutated instead.

| item (file:line) | mutation applied | compiled | PASS/FAIL after | result |
|---|---|---|---|---|
| task names | — | — | — | COVERED by `TestCollapsedSweepTasksKeepEveryRegisteredName` |
| `tasks.go:261` broadcast task's `Do` | `Do: w.ProcessNext` → `Do: w.SettleNext` | yes | 393/0 | **UNCOVERED** |
| `tasks.go:243` `broadcastTimeout` budget | `cfg.LeaseDuration + cfg.BroadcastTimeout` → `cfg.BroadcastTimeout` | yes | 393/0 | **UNCOVERED** |

### Totals

30 mutations, all compiled. **12 COVERED, 18 UNCOVERED.**

| body | tested | covered | uncovered |
|---|---|---|---|
| A `chainSweepWorker` | 11 | 7 | 4 |
| B `reserveLatestNativePlan` | 13 | 1 | 12 |
| C `headBalanceIsConsistent` + networks | 5 | 4 | 1 |
| D `sweepTasks` | 2 | 0 | 2 |

---

## 3. What each uncovered guard protects, and what production failure looks like

### `reservation.go:501`, `:548`, `:571` — the three freshness fences (worst finding)

Together they are the entire guarantee that a fee hold is placed against a *current* quote.
`nativePlanQuoteFreshness` bounds the age of the fee quote; the two
`revalidateNativeReservationFreshness` calls re-check it under the row locks and then again
immediately before commit — the comment at `:568` says explicitly that the second one is the
only moment the age is authoritative. All three can be defeated independently with no test
noticing.

*Production failure:* a Tron/Solana/XRPL sweep reserves against a fee quote taken minutes or
hours earlier. On a chain whose fees moved upward in between, the hold is too small and the
signed transaction underpays — the leg sticks unconfirmed while the address lane stays locked,
so nothing at that address can ever be swept again until a human intervenes. The stale-quote
path is *silent*: the reservation commits normally and looks healthy in every table.

### `reservation.go:537` — the address-lane mutex

`lockAndRequireFreeEVMLanes` is the only thing stopping a sweep and a withdrawal (or two
sweeps) from spending the same address concurrently. Its error being swallowed compiles and
passes the suite.

*Production failure:* double-spend of a deposit address. Two signed transactions against the
same account, one of which fails on-chain after the fee hold is already consumed; on Solana/
XRPL, a sequence/blockhash collision that wedges both. This is the single most expensive
uncovered guard, and it sits under 24 lines of comment explaining how three separate
migrations were needed to make it work per family — comment density that reads as evidence
but is not evidence.

### `reservation.go:491`, `:494`, `:495` — the plan/observation evidence conjunction

These assert that the plan re-derived *inside* the transaction is the same plan, built from
the same observation and the same session, as the one costed outside it. Defeating any single
disjunct still returns a reservation.

*Production failure:* the fee hold is placed against plan A while the execution later signs
plan B — a different amount, a different destination, or a plan built from a balance
observation belonging to another session. The reservation amount and the transferred amount
diverge, and the ledger's own consistency checks are what would eventually notice, long after
the money moved.

### `reservation.go:465` — `plan.Outcome != Transfer`

The gate that says "this plan concluded do-not-sweep" (zero balance, or below threshold once
the fee is subtracted). It is the sole reason `ErrNoReservablePlan` is returned rather than a
reservation being attempted.

*Production failure:* a fee hold is taken for an address the planner already decided must not
be swept. The hold understates the customer's available balance and consumes outbound
solvency headroom for a transfer that will never be worth making.

### `reservation.go:482` — `session.Status != Planned`

*Production failure:* a reservation is written into a session that is queued, planning,
cancelled or already completed. On a cancelled session this re-opens a hold that
`CancelBeforeSign` just terminally released.

### `reservation.go:449` — the idempotent-replay fence

`found` short-circuits to the existing reservation. Defeated, a replayed request falls through
to build a second one.

*Production failure:* two workers racing the same item, or one worker retrying after a
timeout, produce a duplicate hold. The `ReservationToken` and the unique index are the
backstop, but the failure mode is then a 23505 surfaced as a conflict *after* the node calls
were spent, which is exactly the outcome `tronSweepReservationToken`'s comment says the design
exists to avoid.

### `reservation.go:565` — reserved amount equals computed amount

The read-back that proves what was persisted is what was computed.

*Production failure:* a hold whose amount silently differs from `MaximumFeeAtomic` — too small
and the transaction underpays, too large and project balance is over-reserved. No alarm either way.

### `reservation.go:504` — the per-chain `validate` hook

This is the generic's *only* per-chain extension point in the transaction. For XRPL it is
where the account-reserve check lives.

*Production failure:* chain-specific invariants stop being enforced for every chain at once —
the collapse means one defeated call disables Tron, Solana and XRPL simultaneously. On XRPL,
a sweep that drains below the account reserve, deleting the account.

### `tron_worker.go:243` — `!validPreparationLease(*lease)`

The structural fence on a claimed lease before signing: valid namespace, non-nil ids, an
address in the family's canonical form, a positive fencing token, attempt counts within
bounds, an expiry after acquisition.

*Production failure:* the worker signs against a malformed or expired lease — most seriously,
`FencingToken <= 0` or `ExpiresAt` not after `AcquiredAt`, which is precisely the shape of a
lease another worker already superseded. Two workers sign the same leg. This guard sits three
lines above the namespace check that was already found vacuous, in the same `if` cluster.

### `tron_worker.go:262` — `prepared == nil`

*Production failure:* nil dereference at `prepared.TxHash` inside `ProcessNext` — the sweep
broadcast task panics in a loop. Loud rather than silent, but it takes the lane down.

### `tron_worker.go:271` — `context.WithoutCancel(ctx)`

The broadcast context is deliberately detached from cancellation so that bytes which may have
reached a node always get their outcome recorded, even during shutdown.

*Production failure:* during a deploy or a supervisor restart, the send is cancelled
mid-flight and `BroadcastInitial` never records it. The transaction may be on-chain with no
local record — the exact ambiguity the whole execution lane exists to prevent, and the one it
cannot recover from because there is no row to reconcile against.

### `tron_worker.go:237` — the `ClaimPreparation` error swallow

Widening it to `err != nil` makes every real claim failure look like "nothing to do".

*Production failure:* the broadcast lane goes quiet on a database or policy fault and reports
success forever. This is the "silent lane failure" shape: a lane that claims no work is
indistinguishable from a lane with no work.

### `network_identity.go:323` — `chainID <= 0`

Lower severity: pure input validation in a constructor, and `resolveProfile`/`chainIDFrom`
re-derive the chain id on the read path. Recorded for completeness.

### `tasks.go:261` and `:243` — the task wiring

`TestCollapsedSweepTasksKeepEveryRegisteredName` asserts the six *names* and nothing else. The
`Do` function each name is bound to, and the two derived timeouts, are unverified.

*Production failure:* a task registered as `canonical-tron-sweep-broadcast` that runs
settlement instead. `task_health` shows the name ticking green; no sweep is ever broadcast on
that chain. This is the same failure the test's own comment describes ("renaming one silently
retires a lane") arriving through the field the test does not check. A too-short
`broadcastTimeout` (`:243`) makes a healthy slow node read as a hung task, so the supervisor
restarts work that was progressing.

---

## 4. Verdict on the concern

**SYSTEMIC**, with one clean exception.

The implementer's hypothesis was that the other three collapses were verified the way the
fourth was. That is confirmed, and the mechanism is precise: **each collapse's non-vacuity
proof mutated a guard at the body's entrance, which is genuinely covered, and no guard inside
the transaction.**

- `58667ed` (`reserveLatestNativePlan`) is the clearest case. Its entry gate `validNetwork()`
  at `:444` has a dedicated test (`TestCollapsedNativeReservationRefusesAnInvalidNetwork`,
  parameterised over tron/solana/xrpl). Every one of the **12 guards after it** survives. The
  ratio is 1 covered : 12 uncovered, and the covered one is the first branch in the function.
- `e63b999` (`chainSweepWorker`) proved the *constructor's* namespace check; `c53ec49` then
  closed the runtime namespace check. Four more interior guards in the same body remain open,
  one of them (`:243`) three lines above the one that was fixed. Closing `:246` alone was
  treating the symptom.
- `860762b` (`sweepTasks`) has no defensive guards at all, and its test asserts names only.
  Both non-name properties survive mutation.
- `87f3612` (`headBalanceIsConsistent`) is the **exception, and it is instructive**: 4 of 5
  guards covered, by two dedicated table tests (`TestHeadBalanceIsConsistent`,
  `TestHeadBalanceRuleIsOneSided`) that enumerate the refusal cases by name — nil head, nil
  confirmed, negative confirmed, head below confirmed. That collapse is well verified *because
  the shared body is a pure function someone wrote a table test for*, not because the
  mutation-proof procedure was different.

That last point is the actionable one. The distinction that predicts coverage here is not
which commit did the collapse, it is **whether the guard is reachable from a pure-function
unit test or only from inside a database transaction**. Every guard in group C is reachable
from a table test and 4 of 5 are covered. Every guard in group B requires standing up a
session, an observation, a plan and a lock to reach its refusal branch, and 0 of 12 are.
The happy-path integration tests that exercise these bodies never take a refusal branch, which
is why the suite stays at 393/0 through all of it.

Corollary for the controller: a "non-vacuity proof" that mutates one guard per collapse
establishes exactly one guard. It is not evidence about the body.

---

## 5. Ancillary finding: a flaky test that masquerades as a mutation detection

`TestATronAddressSweepsAgainAfterItsSessionCloses` fails intermittently with

```
tron_failed_settlement_test.go:615: seed failed: ERROR: duplicate key value violates
unique constraint "uq_chain_transactions_chain_hash" (SQLSTATE 23505)
```

It failed on the B6 and B7 runs and made both guards look COVERED. Re-running each mutation
produced a clean 393/0, and an unmutated baseline re-run also passed — so the FAIL was the
flake, not the mutation. **Both were reclassified UNCOVERED**, and one of them
(`lockAndRequireFreeEVMLanes`, the address-lane mutex) is the highest-severity finding in this
report. Without the re-run it would have been recorded as covered.

Any future mutation testing in this package must re-run a single-FAIL result before recording
it as a detection. A one-test failure in this suite is as likely to be this flake as a real
signal.

## 6. Process note

One revert (`ErrAddressLaneBusy` swallow) failed automatically because the replacement text
`if err != nil {` occurs 10 times in `tron_worker.go` and the harness refuses ambiguous
edits. It was reverted manually with an exact-context edit and `git status --porcelain`
confirmed clean immediately afterwards. No `git checkout` was used at any point; no commit,
stage, push or amend was performed. The only tree modifications at the end of the audit are
the pre-existing ones (`.gitignore`, `AGENTS.md`, `CLAUDE.md`, untracked `.serena/`,
`docs/superpowers/`).

---

## 7. What was not tested, and why

- **`ProcessNext`'s `w.lane.broadcast(sendContext, wire, prepared.TxHash)` hash rule.** The
  "always our own hash, never the network's reply" invariant lives in each chain's own
  `broadcast`, not in the shared body. Out of scope.
- **Guards in the per-chain lane implementations** (`TronSweepWorker.observeForStandard`'s
  standard-drift refusal, `broadcastTronSweep`'s refusal-is-ambiguous rule, the Solana and
  XRPL equivalents). Not part of the four collapsed shared bodies.
- **`newChainSweepWorker`'s config-bounds conjunction** (`tron_worker.go:97-106`, twelve
  clauses). Constructor input validation, and its namespace clause at `:113` was already
  mutation-proved by `e63b999`. Deprioritised per the brief in favour of interior fences.
- **`normalizeReservePlanRequest` at `reservation.go:438`** and `normalizeReservationError`'s
  individual error mappings. Entry validation and error translation respectively.
- **`lockReservationSessionForItem`, `reservationAddresses`, `lockNativeReservationAccount`,
  `markSweepItemReserved`, `insertNativeFeeReservation`** — their `if err != nil { return err }`
  plumbing was not individually mutated. Defeating those is closer to deleting a call than to
  defeating a guard, and the interesting fences around them were tested directly.
- **The ERC-20 twin of `reserveLatestNativePlan`** and the EVM-only `SweepWorker` lifecycle.
  Neither was part of the four collapses under audit, though `reservation.go` carries
  near-identical text for both — several of this audit's mutations had to be disambiguated
  against those copies, which is itself a hint that the same holes may exist there.
- **Cross-package effects.** Only `./internal/evmsweep` was run. A guard uncovered here could
  in principle be covered by a test in another package; none of the mutations changed an
  exported symbol's behaviour in a way another package's tests are likely to observe, but this
  was not verified.
