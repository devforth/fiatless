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
GitNexus impact: re-indexed at this HEAD. Node/edge counts vary per run over an
                unchanged tree (39,947 / 39,947 / 39,934 nodes across three
                runs), so no single figure is quoted as authoritative.
                detect_changes reports risk "critical", 431 changed symbols,
                18 affected processes over the phase range — and is BLIND to
                every deletion in it. See "Owner decision (a)".
Tests:          74 packages ok / 49 no-test-files / 0 FAIL / 0 panic at -p=1.
                (That run is not a -race build, so it evidences no race claim.)
                Race matrix, separately: 15/15 ok, 0 data races.
                AdminForth: typecheck clean, 41/41 tests, bundle ok.
Commands:       all 18 of section 6 run; 15 pass, 3 fail. Verbatim in
                "Gate result" below. THREE FAIL: the admin image build, the
                Redocly zero-warning clause, and the clean worktree. None is
                caused by this phase.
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

Note the test row: it is negative overall (−1,210) because **ten** test files
went with the packages they tested (`git diff --name-status ab15757..9af2079 |
grep '^D' | grep _test.go` → 10).

It is still not a coverage loss, but the earlier evidence for that — "zero
deleted test functions across the four collapse commits" — was drawn from a
subset and cannot carry a phase-wide claim. Corrected, phase-wide:

| | count |
|---|---:|
| `func Test` removed, phase-wide | 75 |
| …of which sat inside the 10 deleted files | **66** |
| …removed from files that still exist | **9** |
| `func Test` added, phase-wide | 32 |
| **net change in surviving files** | **+23** |

All nine removed from surviving files are renames or replacements, verified
individually: seven are Task 4's default-flip amendments (e.g.
`TestBitcoinWithoutACanonicalRuntimePublishesNothing` →
`…IsRefusedAndPublishesNothing`; `TestCanonicalRuntimesAreOffByDefault` split
into `TestCanonicalEnabledIsAccepted` +
`TestADisabledCanonicalRuntimeComposesNothing`), and two are Task 11's renames
to what they actually prove. **No test function was silently dropped from a
surviving package, and surviving packages ended with 23 more than they started
with.**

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
   with three INNER JOINs (`wallet_meta`, `deposit_wallets`,
   `deposit_wallet_requested_assets`) and returns `(nil, nil)` on no match:
   silent, fail-open.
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

Two conventions give two slightly different totals; both are stated because the
difference is real and small.

**Per-commit** (each collapse commit alone):

| Collapse | Commit | Kind | In | Out | Net |
|---|---|---|---:|---:|---:|
| Task 5 — task builders | `860762b` | scaffolding / types | 150 | 119 | **+31** |
| Task 6 — reservation entrypoints | `58667ed` | method bodies | 252 | 386 | **−134** |
| Task 7 — network types | `87f3612` | scaffolding / types | 171 | 176 | **−5** |
| Task 8 — worker lifecycle | `e63b999` | method bodies | 473 | 729 | **−256** |
| **All four** | | | **1,046** | **1,410** | **−364** |

**By range** (`<prev>..<head>`, which folds the controller-ordered
`WorkerConfig`→`LaneTaskConfig` rename `2633bc9`, +6, into the Task 6 row):
Task 6 becomes 264/392 = −128, and the four total **−358**.

The +6 rename is the whole difference. Every other figure is identical under
both conventions.

**−358 to −364 against a predicted ~2,820: off by roughly a factor of eight.**

The reason, consistent across all four: **the audit behind the estimate counted
textually identical lines, and identical lines are not removable lines when
each chain carries its own money-path state.** Every single collapse found
chain-specific fields the audit had not seen. Twice, flattening as the brief
described would have deleted a money check outright — Task 6 would have dropped
the XRPL account-reserve evidence by narrowing the claim type, and Task 7 would
have dropped Solana's `lamportsPerSignature` and XRPL's `feeDrops` fee state.

The split is clean and is the transferable lesson:

- **Method-body collapses (Tasks 6 + 8): −390 per-commit (725/1,115),
  −384 by range (737/1,121).** Real either way.
- **Type/scaffolding collapses (Tasks 5 + 7): 321 in / 295 out = +26.**
  Identical under both conventions. Adds lines.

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
assertion sites and 45 SQLSTATE-class-only sites. Task 11 re-measured them at
**~40 and ~56**. Both categories were worse than reported.

**Those two figures are INHERITED from Task 11, not re-derived here** — the same
flag "14 of 18" carries below. Task 11's stated denominator of "473 test
functions" was true at its own HEAD; at this checkpoint's evidence HEAD
`internal/repositories` holds **471**. The `~40`/`~56` counts were not
recounted, so treat them as Task 11's measurement, not this document's.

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

**Correction, and it is the sharpest finding of the phase.** The first version
of this checkpoint headed the section below "The one gate item that fails" and
the accompanying report said the gate "passes on every item except the
clean-worktree check". **That was false. Seven of section 6's eighteen commands
had not been run at all** — the four AdminForth commands, the Redocly lint, and
both `docker build` commands — and neither document mentioned them. A document
cataloguing four false gates produced a fifth in its own summary line, which is
the most instructive thing in it. The seven have since been run; the results are
in the tables below, and **two of them fail**.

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

Run from `application/frontend/admin-app` (`node v22.22.2`, `npm 10.9.7`):

| Command | Result |
|---|---|
| `npm ci` | **PASS** (exit 0) — 450 packages. Reports 14 vulnerabilities (3 moderate, 11 high); section 6 explicitly records `npm audit` advisories as **not a gate**, per the owner's deferral. |
| `npm run typecheck` | **PASS** (exit 0) — `tsc --noEmit`, no output |
| `npm test` | **PASS** (exit 0) — **41/41 pass**, 0 fail, 0 skipped |
| `node --input-type=module --eval "await (await import('./node_modules/adminforth/commands/bundle.js')).default();"` | **PASS** (exit 0) — AdminForth v3.12.0, SPA bundled |

Run from the repository root:

| Command | Result |
|---|---|
| Redocly lint, `@redocly/cli@2.40.0 --extends=minimal` | exit 0, spec valid — but **1 warning**, and it is the one section 6 forbids by name. **FAILS the supplementary clause.** See below. |
| `docker build --target api-runtime --tag fiatless-api:v1` | **PASS** (exit 0) — image built, 61.8 MB |
| `docker build --target admin-runtime --tag fiatless-admin:v1` | **FAIL** (exit 1) — `npm run build` fails on six TypeScript errors. See below. |
| `./scripts/release/verify-production-contract.sh` | **PASS** — PC1–PC7 all ok |
| `./scripts/release/verify-production-contract.sh --self-test` | **PASS** — all 19 mutations produced the expected failure |
| `docker compose -f application/deploy/local/compose.yml config` | **PASS** (exit 0) |
| production compose, `--profile rollback`, `--env-file fixture.env` | **PASS** (exit 0) |
| `git diff --check` | **PASS** (exit 0) |
| `test -z "$(git status --porcelain=v1)"` | **FAIL** — see below |

Migrations: untouched by every commit in `ab15757..9af2079`, and
`sha256sum -c CHECKSUMS.txt` passes **18/18 OK**.

**Every one of section 6's eighteen commands has now been run.** Three fail:
the admin image build, the Redocly zero-warning clause, and the clean worktree.
None is caused by Phase 0; all three are established below.

### Failure 1 — the production admin image has not been buildable since 2026-07-29

`docker build --target admin-runtime` fails at `RUN npm run build`:

```
api/fiatless.ts(3,47):        error TS2307: Cannot find module '../roles.js'
api/fiatless.ts(4,55):        error TS2307: Cannot find module '../consoleAudit.js'
bootstrapAdmin.ts(1,32):      error TS2307: Cannot find module './roles.js'
resources/adminuser.ts(9,41): error TS2307: Cannot find module '../roles.js'
resources/adminuser.ts(10,55):error TS2307: Cannot find module '../consoleAudit.js'
resources/adminuser.ts(86,30):error TS7006: Parameter 'value' implicitly has an 'any' type
```

**Root cause:** the Dockerfile copies admin-app sources by an *explicit file
list* (`application/deploy/Dockerfile:34-39`), and that list names `index.ts`,
`bootstrapAdmin.ts`, `runtimeAdmission.ts`, their tests and `tsconfig.json` —
but **not `roles.ts` and `consoleAudit.ts`**. Those two modules were added by
`53816cd` (2026-07-29, "The console names the human who acted…") and imported
from three files; the Dockerfile was last touched by `f06b429` (2026-07-28),
the day before, and has not changed since. The sixth error (`TS7006`) is a
cascade of the five missing-module errors, not independent.

This is why local `npm run typecheck` passes while the image build fails: the
files exist in the working tree and simply never reach the image.

**Not caused by Phase 0 — measured, not inferred.** I built
`--target admin-runtime` from a throwaway worktree checked out at the phase base
`ab15757`: it fails with the **identical six errors and exit 1**. The Dockerfile
is byte-identical between `ab15757` and HEAD, and Phase 0's only admin-app
changes are `index.ts` (modified) and `resources/wallet_sync_cursors.ts`
(deleted), neither of which is implicated.

**Not fixed here.** The fix is one line — add the two files to the COPY list —
but it is a change to the production release path, outside this phase's scope
and deserving its own review. Recorded as owner decision (d).

The wider point: a gate command that is never run cannot fail. The production
admin image has been unbuildable for roughly two weeks in a repository whose
section 6 lists that build as acceptance evidence.

### Failure 2 — Redocly reports the exact warning section 6 forbids

`@redocly/cli@2.40.0 lint --extends=minimal` exits 0 and calls the description
valid, but emits **1 warning**:

```
docs/openapi/fiatless-v1.yaml:2443:5 at #/components/schemas/WebhookEvent
Component: "WebhookEvent" is never used.   (rule: no-unused-components)
```

Section 6's supplementary clause requires "Redocly reports zero warnings,
**including no unused `WebhookEvent`**" — it names this exact component. So the
clause fails, and the exit code does not show it: **the warning is invisible to
`$?`**, which is presumably how it survived.

`WebhookEvent` appears exactly once in the spec — its own definition, with no
`$ref` anywhere. Not caused by Phase 0: `docs/openapi/` is untouched by every
phase commit, and the file was last changed by `533510f` (2026-07-29).

### Failure 3 — the clean-worktree item, and why it was not "fixed"

`test -z "$(git status --porcelain=v1)"` returns 1. The worktree holds:

```
 M .gitignore     ← controller added `.superpowers` at phase setup
 M AGENTS.md      ← GitNexus auto-generated stats banner
 M CLAUDE.md      ← GitNexus auto-generated stats banner
?? .serena/       ← local tool state, predates this phase
```

None of it is Phase 0's product, and **committing `AGENTS.md` or `CLAUDE.md` to
turn this green would be exactly the false green this phase spent itself
eliminating.** Both files were last committed at `733314c` (2026-07-28), before
the phase base, and no phase commit touches either.

(An earlier revision of this list also carried
`?? docs/superpowers/plans/2026-08-13-v1-slop-to-testnet.md`. The plan is now
tracked, by the controller's ruling, so that the citations in this checkpoint
resolve for anyone who clones the branch — a tracked document referencing an
untracked file is the same dangling-reference defect this phase spent itself
removing. It is no longer part of the dirt.)

Worth stating precisely, because it is sharper than "pre-existing dirt":
the `AGENTS.md` and `CLAUDE.md` diffs are **one line each**, and that line is
the GitNexus banner, which `npx gitnexus analyze` **rewrites**. Committed value:

```
This project is indexed by GitNexus as **fiatless** (34368 symbols, 70435 relationships, 300 execution flows).
```

Working tree after the analyze runs this checkpoint required:

```
This project is indexed by GitNexus as **fiatless** (39934 symbols, 79697 relationships, 300 execution flows).
```

So running the tooling this project mandates *necessarily* dirties two tracked
files. **DoD section 6 requires both a clean worktree and
`gitnexus_detect_changes()` evidence; those two items are in direct conflict.**

**And the banner is not deterministic.** Three `analyze` runs over what is
effectively one tree produced 39,947 / 39,947 / 39,934 nodes and 79,715 /
79,743 / 79,697 edges. So the dirt cannot be settled by re-running to a stable
value: two tracked files change by an unpredictable amount every time the
mandated tool runs. (An earlier draft of this checkpoint quoted `39947/79715`
as the banner contents — those were an `analyze` run's node/edge counts, a
different quantity from a different run, and did not match the file. Corrected
above by reading the file.) See Owner decision (a).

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

## Four decisions for the owner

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

**(d) The production admin image build is broken, and the fix is one line.**

Full diagnosis under "Failure 1" above. `application/deploy/Dockerfile:34-39`
copies admin-app sources by explicit file list and omits `roles.ts` and
`consoleAudit.ts`, which three files import. Adding them to that COPY list is
the fix. Broken since `53816cd` (2026-07-29); **proven pre-existing by building
at `ab15757` and getting the identical failure.**

Not applied here because it changes the production release path and belongs in
its own reviewed change, not in an acceptance run. But it should be first in
the queue: it is a one-line fix to a two-week-old break in a deliverable
artifact, and everything downstream of the admin image — the strict functional
matrix, real production composition, BO parity — is unevidenced until it builds.

The same durable lesson as (c): the reason nobody noticed is that the command
was not being run. `verify-production-contract.sh` checks the *composition*
thoroughly and self-tests 19 mutations, but nothing checks that the images it
composes can be built.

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
- **It does not claim a passing section 6 gate.** Three of the eighteen commands
  fail: the admin image build, the Redocly zero-warning clause, and the clean
  worktree. None is caused by Phase 0; none is hidden.
- **It does not claim the production images are deliverable.** `fiatless-api:v1`
  builds; `fiatless-admin:v1` does not exist, because its build fails.
- **It does not claim its own first draft was honest.** It asserted gate
  completeness while seven commands had never been run. That was caught by
  review, not by me.

The honest summary: Phase 0 removed a large amount of code that was lying about
what the system does, closed one real money-loss route, and found that its own
plan's central quantitative premise was wrong by a factor of eight, that both of
its input audits were unreliable in opposite directions, that its own
non-vacuity discipline had a hole, that the pre-commit gate the project mandates
is blind to the operation this phase mostly performed, that CI has been running
seven of its eight declared serialization boundaries, that the OpenAPI lint has
been emitting the one warning the spec forbids by name while exiting 0, and that
the production admin image has not been buildable for two weeks.

Every one of those is a gate that read green while proving less than it claimed
— and the last three were found only because a reviewer refused to accept this
document's own summary line, which was itself the sixth instance. The pattern is
not that the gates are wrong in interesting ways. It is that **a command nobody
runs, and a warning nobody reads, are indistinguishable from success**, and this
repository had accumulated six of them.

It leaves the system smaller, more truthful, and no closer to accepting a v1
unit.
