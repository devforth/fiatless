# Phase 0 checkpoint — "v1 slop to testnet"

Date: 2026-08-14. Branch `refactor`, never pushed.

This records what Phase 0 did, what it measured, and what it deliberately left
open. It follows the evidence protocol in `docs/V1-DEFINITION-OF-DONE.md`
section 7. **Every number below was re-measured while writing this file**, not
copied from the plan or from the run ledger; where a figure is inherited from a
prior agent's audit and could not be cheaply re-derived, it says so explicitly.

---

## Evidence block

```text
Evidence HEAD:  9af2079f01e16fbe74a0fd3e8258bf7cb3ccdb75
                (the gate below ran at this commit; the doc-drift fixes and
                 this checkpoint are committed on top and touch no Go code)
Phase range:    ab15757..9af2079 — 19 commits
Production path: unchanged. Phase 0 deleted a superseded generation, collapsed
                duplicates, closed one live route, and added tests. The
                canonical path App.New → chains.Init/Provision → scheduled
                canonical-* tasks → chainsync/canonical writer is byte-identical
                in behaviour; no canonical behaviour was intentionally changed.
Invariant restored: TRUTH. (1) Testnet now exercises the same ingestion
                generation mainnet runs — the superseded one was the DEFAULT.
                (2) A live route on all five chains that minted addresses whose
                deposits could never be credited is gone. (3) A Back Office
                screen for a table nothing can write is gone.
GitNexus impact: re-indexed at this HEAD (39,947 nodes / 79,715 edges).
                detect_changes reports risk "critical", 431 changed symbols,
                18 affected processes over the phase range — and is BLIND to
                every deletion in it. See "Owner decision (a)".
Tests:          74 packages ok / 49 no-test-files / 0 FAIL / 0 panic at -p=1.
                (That run is not a -race build, so it evidences no race claim.)
                Race matrix, separately: 15/15 ok, 0 data races.
Commands:       verbatim in "Gate result" below.
Mutation proof: per-task, recorded in the run ledger; the phase's own mutation
                discipline was itself found holed — see "What the audits got
                wrong".
Independent verifier: every task received an independent review agent; several
                reviews were run at the higher model tier for money-path work.
                Two implementers corrected their reviewers; the controller
                corrected its own ledger at least four times.
Remaining:      NOT NONE. See "Open items" — six of them, each with a reason.
```

---

## What the phase delivered

19 commits, `ab15757..9af2079`. Measured with `git diff --shortstat`:

| Scope | Files | Insertions | Deletions | Net |
|---|---:|---:|---:|---:|
| Whole phase | 132 | 3,186 | 9,131 | **−5,945** |
| `application/backend` only | 127 | 3,116 | 8,870 | −5,754 |
| Go production (excl. `*_test.go`) | 75 | 1,239 | 5,783 | **−4,544** |
| Go tests only | 52 | 1,877 | 3,087 | −1,210 |

Note the test row: it is negative overall (−1,210) because four test files went
with the packages they tested. It is not a coverage loss — across the four
collapse commits `git diff | grep '^-func Test'` returns **zero** deleted test
functions. Tests were removed only where their subject was removed.

The five things that actually mattered, in order of weight:

1. **A superseded ingestion generation was deleted, and it was the default.**
   `internal/walletsync` and `internal/tasks/{bitcoin,ethereum,solana,tron}`
   are gone (commits `5b6f605`, 3,315 deletions; `642b0a6`, 34 files,
   +395/−3,038). Because it was the default, testnet had been exercising code
   mainnet never ran. That is the single most valuable thing here: it makes
   every subsequent testnet result mean something.
2. **A P0 money-loss route was closed on all five chains** (`f9f1efb`, 22
   files, +111/−442). `POST /api/v1/{chain}/create-wallet` returned 200 with a
   real derived address, writing only a `wallets` row — no `deposit_wallets`,
   no `deposit_wallet_requested_assets`. Canonical ingestion resolves ownership
   with two INNER JOINs and returns `(nil, nil)` on no match: silent, fail-open.
   Deposits to those addresses were **never** credited, not credited late.
   The money-losing primitive `Manager.CreateWallet` itself was then deleted
   (`9fa809e`).
3. **Four sets of near-duplicate per-chain implementations were collapsed**
   (`860762b`, `58667ed`, `87f3612`, `e63b999`). See the next section — the
   value was far smaller than planned.
4. **Money guards that had no coverage got some** (`963be04`, `f2dfffc`,
   3 files +478/−3 then +191/−7, tests only). Most importantly the
   **address-lane mutex — the double-spend fence** — which could be defeated
   without a single test failing.
5. **A false Back Office capability was removed** (`a3ad0dd`): the
   `wallet_sync_cursors` AdminForth resource, a screen for a table nothing can
   write.

---

## The plan's estimates failed, and the reason is now unambiguous

The plan predicted **~2,820 removable production lines** from the four
collapses. Re-measured with `git diff --numstat <base>..<head> -- '*.go'
':(exclude)*_test.go'`:

| Collapse | Kind | In | Out | Net |
|---|---|---:|---:|---:|
| Task 5 — task builders | scaffolding / types | 150 | 119 | **+31** |
| Task 6 — reservation entrypoints | method bodies | 264 | 392 | **−128** |
| Task 7 — network types | scaffolding / types | 171 | 176 | **−5** |
| Task 8 — worker lifecycle | method bodies | 473 | 729 | **−256** |
| **All four** | | **1,019** | **1,377** | **−358** |

**−358 against a predicted ~2,820: off by roughly a factor of eight.**

The reason, consistent across all four: **the audit behind the estimate counted
textually identical lines, and identical lines are not removable lines when
each chain carries its own money-path state.** Every single collapse found
chain-specific fields the audit had not seen. Twice, flattening as the brief
described would have deleted a money check outright — Task 6 would have dropped
the XRPL account-reserve evidence by narrowing the claim type, and Task 7 would
have dropped Solana's `lamportsPerSignature` and XRPL's `feeDrops` fee state.

The split is clean and is the transferable lesson:

- **Method-body collapses (Tasks 6 + 8): 737 in / 1,121 out = −384.** Real.
- **Type/scaffolding collapses (Tasks 5 + 7): 321 in / 295 out = +26.** Adds lines.

Deduplicating a shared *body* pays. Deduplicating *types and scaffolding* costs
more in adapters than it saves, because the types differ for reasons.

---

## What the audits got wrong — in opposite directions

Two audits fed this phase. Both were wrong, and **not in the same direction**,
which is why no audit figure in this document is quoted without re-derivation.

**The guard-coverage audit OVERSTATED the problem.** It ran 30 compiling
mutations and reported 12 covered / 18 uncovered, verdict "SYSTEMIC". When Task
15 went to close the four worst, it found that **two of them were not uncovered
but unreachable from Go** — Go restatements of rules Postgres already enforces,
whose inputs are frozen by immutability triggers and CHECKs three fences
earlier. The implementer wrote a candidate test and deleted it after the
database refused its setup. So "18 uncovered" conflates *guards with no
coverage* with *belt-and-braces over a Postgres fence*, and the latter is what
the project's own Global Constraint 6 asks for. The genuinely exposed number is
smaller than 18; how much smaller is not established.

**The test-assertion audit UNDERSTATED the problem.** It claimed 15 identity-free
assertion sites and 45 SQLSTATE-class-only sites. Re-measured across all 473
test functions: **~40 and ~56**. Both categories were worse than reported.

And a third correction, which retires a heuristic this phase leaned on: the
audit's rule "a test inserting N fabricated FK values never reaches its stated
rule" is **unsound as a matter of Postgres semantics**. BEFORE ROW triggers run
before FK checks, so a BEFORE ROW `RAISE` preempts every FK check on the row.
The flagship example of the "identity-free assertions" finding was itself
misdiagnosed. Any other finding derived from that heuristic needs re-checking.

One further self-indictment worth recording: the phase's own non-vacuity
discipline had a hole. Each collapse proved non-vacuity by mutating an **entry
guard**; none mutated the guards **inside** the newly-shared body. Task 9's
prerequisite mutation of the shared `ProcessNext` namespace check left the suite
at 392 PASS / 0 FAIL — identical to baseline. One mutation per commit proves
that one guard and says nothing about the body.

---

## Gate result — DoD section 6

Run from `application/backend` at `9af2079`:

| Command | Result |
|---|---|
| `go build ./...` | **PASS** (exit 0) |
| `go vet -p=1 ./...` | **PASS** (exit 0) |
| `go test -count=1 -p=1 ./...` | **PASS** (exit 0) — 74 ok / 49 no-test-files / 0 FAIL / 0 panic. Every line in the log is `ok` or `?`. No flake; the run needed no re-run, despite the known testcontainer contention on this host. |
| `go test -race -count=1 -p=1` over the 14 named packages | **PASS** — 14/14 ok, 0 data races |
| `go test -race -count=1 -p=1 -run '^(…8 serialization tests…)$' ./internal/repositories` | **PASS** — ok, 0 data races. **But it ran 7 of the 8 named tests** — see Owner decision (c). |

The serialization regex was compared byte-for-byte against
`.github/workflows/ci.yml`. Extracted from both files and hashed: **identical**,
sha256 `e09054468a791a210f9945f7602f09b643cd3bdcdde31bd6ac105f94ccd58434`. The
spec's requirement that the two stay identical holds — they are identical, and
both are wrong in the same way.

From the repository root:

| Command | Result |
|---|---|
| `./scripts/release/verify-production-contract.sh` | **PASS** — PC1–PC7 all ok |
| `./scripts/release/verify-production-contract.sh --self-test` | **PASS** — all 19 mutations produced the expected failure |
| `docker compose -f application/deploy/local/compose.yml config` | **PASS** (exit 0) |
| production compose, `--profile rollback`, `--env-file fixture.env` | **PASS** (exit 0) |
| `git diff --check` | **PASS** (exit 0) |
| `test -z "$(git status --porcelain=v1)"` | **FAIL** — see below |

Migrations: untouched by every commit in `ab15757..9af2079`, and
`sha256sum -c CHECKSUMS.txt` passes **18/18 OK**.

### The one gate item that fails, and why it was not "fixed"

`test -z "$(git status --porcelain=v1)"` returns 1. The worktree holds:

```
 M .gitignore     ← controller added `.superpowers` at phase setup
 M AGENTS.md      ← GitNexus auto-generated stats banner
 M CLAUDE.md      ← GitNexus auto-generated stats banner
?? .serena/       ← local tool state, predates this phase
?? docs/superpowers/plans/2026-08-13-v1-slop-to-testnet.md  ← the phase plan
```

None of it is Phase 0's product, and **committing `AGENTS.md` or `CLAUDE.md` to
turn this green would be exactly the false green this phase spent itself
eliminating.** Both files were last committed at `733314c` (2026-07-28), before
the phase base, and no phase commit touches either.

Worth stating precisely, because it is sharper than "pre-existing dirt":
the `AGENTS.md` and `CLAUDE.md` diffs are **one line each**, and that line is
the GitNexus banner. `npx gitnexus analyze` **rewrites it**. The committed value
is `34368 symbols, 70435 relationships`; the working tree now reads
`39947 symbols, 79715 relationships`, which is exactly what this checkpoint's
own `analyze` run printed. So running the tooling this project mandates
*necessarily* dirties two tracked files. **DoD section 6 requires both a clean
worktree and `gitnexus_detect_changes()` evidence; those two items are in direct
conflict.** See Owner decision (a).

---

## Open items — what is NOT done, and why each was left

1. **Task 9's prepare/signing collapse — deferred to after Phase 2.** The
   largest remaining duplication (~250 lines realistic, not the briefed ~880).
   Deferred on four grounds: a P0 money-loss defect was queued behind it; the
   brief's design provably cannot work (`sidecarSpec.extraColumns []string`
   cannot express three sidecars differing in arity *and* type feeding
   differently-signed verifiers, and the shape is 3+1, not 4); it is the
   signing path in code no live-chain test has ever exercised, so refactoring
   it before Phase 2 inverts the order of evidence; and the phase's own
   mutation evidence had just been shown holed. Deferring loses nothing — the
   DoD's downgrade rule only bites once a unit is accepted, and none is.

2. **14 of the 18 audited guards remain uncovered.** Task 15 closed the four
   money-critical ones. The remaining fourteen were reported on, not required.
   Read this number with the caveat above: some of the fourteen are likely
   unreachable-from-Go restatements of DB-enforced rules rather than real gaps,
   and nobody has separated the two. **This figure is inherited from the audit
   and was not re-derived here.**

3. **`wallet_sync_cursors` (the table) is intentionally retained.** The Go
   repository, the model wiring and the AdminForth resource were removed; the
   17-column table stays. Dropping it needs a version-10 migration carrying all
   four obligations against a frozen, checksummed baseline plus a faithful
   reversible down — real risk for zero operational gain. The harm was the
   operator screen, and the screen is gone. Nothing reads the table now. If the
   owner wants it dropped it is one line in whichever migration Phase 1 adds
   next, when a down-path is being exercised anyway.

4. **The amount clause in `protect_evm_sweep_fee_settlement`'s posting guard is
   not isolated by any test.** That guard is one RAISE over five OR'd clauses,
   and the fixture violates two independently — so deleting the amount clause
   leaves the test passing. The two tests were **renamed to what they actually
   prove** and the gap recorded in-place, rather than left carrying names that
   over-claim. Isolating the clause needs a two-leg fixture where leg 1 has
   settled while the hold is still active; for a single-leg sweep a network-fee
   posting exists only after settlement, and settlement consumes the hold. That
   is its own task.

5. **The `scheduler` field on `ethereum.Handler` and `tron.Handler` is dead.**
   Confirmed here: `StartSweeping` is gone repo-wide and neither handler's
   `scheduler` is ever read (`routes/ethereum/routes.go:33`,
   `routes/tron/routes.go:35`; the `.scheduler` hits in `server/readiness.go`
   are a different field). Inert and write-only — a tidy-up, not a footgun.

6. **`TestDatabaseRoleBoundaryMatchesAdminForthResources` structurally cannot
   catch resource drift.** It compares grants against the static Go slice
   `databaseRoleAdminReads` (`database_role_boundary_test.go:74-91`) rather than
   the live TypeScript `resources[]`, so a resource added to or removed from the
   console will keep the test green. Left unfixed deliberately: remedying it
   means revoking a migration-8 grant, which needs the version-10 migration
   ruled out of scope.

---

## Two decisions for the owner

**(a) The mandated pre-commit gate is blind to deletions, and DoD section 6
lists it as acceptance evidence.**

`CLAUDE.md` says "**NEVER** commit changes without running
`gitnexus_detect_changes()`", and DoD section 6 lists "reports only intended
symbols and execution flows" as acceptance evidence. **Phase 0 was almost
entirely deletions.** Measured at this HEAD, over the full phase range:

- git reports **28 deleted files**; `detect_changes` names **zero** of those 28
  paths anywhere in its 118 KB of output.
- All **431** reported symbols carry `change_type: "touched"`. There is no
  deleted/removed change type in the output at all.
- It reports `changed_files: 111` where git reports **132**.

This extends earlier findings from whole-file to whole-symbol deletion: it
reported "No changes detected" for a staged deletion of six files / 3,315 lines
(Task 3), and missed all 25 symbol deletions in Task 10. A gate that certifies
nothing while reading as a green check is the same false-gate shape DoD G8 was
written to close. **Either the mandate should state what the tool does and does
not cover, or the blind spot should be fixed upstream.** It also, as noted
above, dirties two tracked files every time it runs, which fights the
clean-worktree gate item three bullets below it in the same spec section.
The load-bearing evidence for a deletion in this phase was the import graph
(`go list -deps ./cmd/...`), a clean `go build`/`go vet`, and a full green
suite — not this tool.

**(b) The XRPL above-reserve rule is a Go-owned money invariant, in a project
whose stated rule is that Postgres owns them.**

Verified first-hand for this checkpoint, not inherited. The schema trigger
`enforce_xrpl_sweep_native_plan_reserve`
(`8_functions_triggers_views_constraints_grants.up.sql:1644`) raises on exactly
one condition:

```sql
IF NEW.retain_amount_atomic < required_drops THEN
```

That is **below-reserve only**. There is no above-reserve check anywhere in the
schema. The rule that a consolidation may not retain *more* than the reserve
lives solely in `validXRPLNativePlan`
(`internal/evmsweep/xrpl_native_planning.go:406`), reached from three call
sites (`:163` replay outside the transaction, `:204` replay inside the plan
transaction, and `xrpl_reservation.go:72` as the reservation's validate hook).
On the create-in-this-call path, `buildXRPLNativePlan` hands its proposal to
`persistNativePlan` without ever calling the validator — so the hook is the
first and only validation there.

This phase added a pure-function table test covering retain +1 drop above the
ceiling, retain −1, a reserve grown past the plan's retain, amount +1, and the
builder's own plan. That is coverage, not ownership. **Global Constraint 6 says
Postgres owns money invariants; this one it does not.** Whether to move it into
the schema is an owner call, and it needs a migration.

**(c) The authoritative serialization regex names a test that no longer exists,
so CI silently runs 7 of the 8 cases it claims to run.**

Found while running this gate, by listing the regex's matches rather than
trusting its `ok`. The regex in DoD section 6 and in
`.github/workflows/ci.yml` names **eight** tests. `go test -list` against that
exact regex over `./internal/repositories` returns **seven**:

```
TestCanonicalWriterConvergesEVMTokenHistoryAndNodeInEitherOrder
TestConfirmationWorkerCountProgressSettlementAndReorgReversal
TestConfirmationWorkerRepeatedSameHashReorgMaintainsExactDepositPostingChain
TestEVMCrossFamilyNonceAllocatorsSerializeAcrossProductionRoles
TestEVMSweepMixedWithdrawalAndSweepReservationsSerializeSameAccount
TestEVMSweepReservationAndCancellationRacesRemainSingleOwner
TestOutboundReservationsSerializeConcurrentSpend
```

Missing: **`TestCanonicalityGenerationDownSerializesConcurrentTransition`**. It
does not exist anywhere in the tree. `git log -S` locates its removal at
`1536ded` (2026-07-30, "G0: the compact baseline is live — 162 migration files
become 16"), which is an **ancestor of the phase base `ab15757`**.

**This is NOT caused by Phase 0** — the test was already gone when the phase
started, and no phase commit touches the regex, CI, or that file.

The consequence is the point: `go test -run` silently ignores a name that
matches nothing and reports `ok`. So the CI step named "Race-test repository
serialization boundaries" has been passing while exercising seven of its eight
declared concurrency boundaries, with no signal of any kind. The spec's own
instruction — "the authoritative serialization regex and `.github/workflows/ci.yml`
must remain identical" — is satisfied, and satisfying it is what preserved the
error in both places.

**Deliberately not fixed here.** Editing the regex changes an acceptance spec
and CI; that is an owner call, not an acceptance run's. The two options are to
restore the missing serialization case or to strike the name from both files,
and only the owner knows which concurrency boundary was meant to be covered.
Whichever is chosen, the durable fix is a test asserting that every name in the
regex resolves to a real test — otherwise this recurs the next time a test is
renamed.

---

## What this checkpoint does NOT claim

Stated plainly, because the whole point of this phase was to stop documents
claiming more than they prove:

- **It does not accept any G-unit.** Not one of G0–G9 moves to `[x]` on the
  strength of anything here. Phase 0 was slop removal, not gap closure.
- **It does not make the system funded-soak ready.** The DoD's remaining units
  are untouched by design.
- **Nothing here has ever run against a real chain.** Every result in this
  document comes from unit and container-backed tests. The signing, broadcast
  and settlement paths this phase refactored have never moved a real coin.
- **It does not claim the collapses are behaviour-preserving on evidence
  stronger than tests plus review.** Four line-by-line reviews and a green
  suite are what stands behind them. That is not a live-chain proof.
- **It does not claim the guard coverage is now adequate.** Four guards were
  closed out of eighteen flagged, and the flagged count is itself unreliable.
- **It does not claim a clean worktree.** One gate item fails, on purpose,
  documented above.

The honest summary: Phase 0 removed a large amount of code that was lying about
what the system does, closed one real money-loss route, and found that its own
plan's central quantitative premise was wrong by a factor of eight, that both of
its input audits were unreliable in opposite directions, that its own
non-vacuity discipline had a hole, that the pre-commit gate the project mandates
is blind to the operation this phase mostly performed, and — on the last day, by
listing a regex instead of trusting its `ok` — that CI has been running seven of
its eight declared serialization boundaries. Every one of those is a gate that
read green while proving less than it claimed. That is the shape of the problem
this phase was written to attack, and finding four more instances of it inside
the phase's own machinery is the most useful thing here.

It leaves the system smaller, more truthful, and no closer to accepting a v1
unit.
