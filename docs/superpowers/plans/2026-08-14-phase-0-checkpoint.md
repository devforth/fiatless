# Phase 0 checkpoint — "v1 slop to testnet"

Date: 2026-08-14. Branch `refactor`, never pushed.

This records what Phase 0 did, what it measured, and what it deliberately left
open. It follows the evidence protocol in `docs/V1-DEFINITION-OF-DONE.md`
section 7. **Every number below was re-measured while writing this file**, not
copied from the plan or from the run ledger; where a figure is inherited from a
prior agent's audit and could not be cheaply re-derived, it says so explicitly.

---

## Evidence block

> **Amended after the final whole-branch review (Task 16).** That review found
> two things no per-task review could see: a regression this phase caused, and a
> ruling the controller made and never executed. Both are now fixed — see "Task
> 16" below — and both are recorded in "Open items" as findings rather than
> quietly folded in. The section-6 gate figures below still describe the run at
> `9af2079`; Task 16's own gate evidence is stated in its own section.

```text
Evidence HEAD:  9af2079f01e16fbe74a0fd3e8258bf7cb3ccdb75
                (the section-6 gate below ran at this commit; the doc-drift
                 fixes, this checkpoint and Task 16's two commits are on top —
                 Task 16 DOES touch Go code and carries its own gate evidence)
Phase range:    ab15757..23f74d6 — 24 commits (19 at the gate run, +5 since)
Production path: unchanged. Phase 0 deleted a superseded generation, collapsed
                duplicates, closed one live route, and added tests. The
                canonical path App.New → chains.Init/Provision → scheduled
                canonical-* tasks → chainsync/canonical writer is byte-identical
                in behaviour; no canonical behaviour was intentionally changed.
Invariant restored: TRUTH. (1) Testnet now exercises the same ingestion
                generation mainnet runs — the superseded one was the DEFAULT.
                (2) A live route on all five chains that minted addresses whose
                deposits could never be credited is gone. (3) Two Back Office
                screens for tables nothing can write are gone
                (wallet_sync_cursors, transactions). (4) A live route that
                answered every TRC-20 balance query with a silent 0 is gone —
                that one was caused by (1) and is Task 16's subject.
GitNexus impact: re-indexed at this HEAD. Node/edge counts vary per run over an
                unchanged tree (39,947 / 39,947 / 39,934 nodes across three
                runs), so no single figure is quoted as authoritative.
                detect_changes reports risk "critical", 431 changed symbols,
                18 affected processes over the phase range — and is BLIND to
                every deletion in it. See "Owner decision (a)".
Tests:          74 packages ok / 49 no-test-files / 0 FAIL / 0 panic at -p=1,
                at 9af2079. (Not a -race build, so it evidences no race claim.)
                Race matrix, separately: 15/15 ok, 0 data races.
                Re-run at 23f74d6 over ./internal/... at -p 4: 63 ok / 19
                no-test-files / 0 FAIL, exit 0, no flake. The race matrix was
                NOT re-run after Task 16.
                AdminForth: typecheck clean, 41/41 tests, bundle ok — re-run
                after Task 16's console change, same result.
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
Remaining:      NOT NONE. See "Open items" — nine of them, each with a reason.
                Three were added by Task 16, and two of those are findings about
                this phase's own conduct, not about the code.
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

Re-measured at `ab15757..23f74d6` after Task 16 (24 commits; the whole-phase row
now also carries this checkpoint and the plan, which are tracked files):

| Scope | Files | Insertions | Deletions | Net |
|---|---:|---:|---:|---:|
| Whole phase | 144 | 5,289 | 9,554 | **−4,265** |
| Go production (excl. `*_test.go`) | 78 | 1,316 | 5,999 | **−4,683** |
| Go tests only | 54 | 1,989 | 3,115 | −1,126 |

Note the test row: it is negative overall because **ten** test files went with
the packages they tested (`git diff --name-status ab15757..HEAD | grep '^D' |
grep _test.go` → 10).

It is still not a coverage loss, but the earlier evidence for that — "zero
deleted test functions across the four collapse commits" — was drawn from a
subset and cannot carry a phase-wide claim. Corrected, phase-wide:

| | at `9af2079` | at `23f74d6` |
|---|---:|---:|
| `func Test` removed, phase-wide | 75 | 77 |
| …of which sat inside the 10 deleted files | **66** | **66** |
| …removed from files that still exist | **9** | **11** |
| `func Test` added, phase-wide | 32 | 43 |
| **net change in surviving files** | **+23** | **+32** |

All nine removed from surviving files are renames or replacements, verified
individually: seven are Task 4's default-flip amendments (e.g.
`TestBitcoinWithoutACanonicalRuntimePublishesNothing` →
`…IsRefusedAndPublishesNothing`; `TestCanonicalRuntimesAreOffByDefault` split
into `TestCanonicalEnabledIsAccepted` +
`TestADisabledCanonicalRuntimeComposesNothing`), and two are Task 11's renames
to what they actually prove. Task 16 adds the tenth and eleventh: one rename
(`TestNonCanonicalTestnetAcceptsMetadataV1FromStagingRoute` → `TestTestnetDynamicEVMAdmitsMetadataV1FromStagingRoute`)
and one genuine deletion —
`TestLegacyDynamicEVMRejectsSecretSelectingIndexerAndNon18Decimals`, whose
subject was the retired legacy reader, replaced by a stricter test driving the
same attacker-shaped input through the surviving path. **No test function was
silently dropped from a surviving package, and surviving packages ended with 32
more than they started with.**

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
5. **Two false Back Office capabilities were removed** (`a3ad0dd`, `1008d05`):
   the `wallet_sync_cursors` and `transactions` AdminForth resources, screens
   for tables nothing can write.
6. **The regression item 1 caused was found and closed** (`1008d05`). Deleting
   the superseded generation orphaned the `transactions` table, and a live
   authenticated route kept summing it — returning a silent `0` for every TRC-20
   balance. See "Task 16" below. It is worth stating plainly in this list: **the
   most valuable change in this phase also caused its worst defect**, and no
   per-task review saw it.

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

## Task 16 — the two things only a whole-branch review could see

Commits `1008d05` and `23f74d6`, range `81cd07f..23f74d6`: 14 files,
+193/−382. Both findings came from the final whole-branch review; neither was
visible to any per-task review, and the second was not a review finding at all
but a controller error.

### Finding 1 — a regression this phase caused, in the phase's own defect shape

Deleting the superseded ingestion generation removed every writer of the
`transactions` table. Re-verified here from the base rather than inherited:

- At `ab15757` the *scheduled* writers were `tasks/tron/blocks.go:99` (via
  `CreateTronBlocksTask`, `app/chains/tron.go:599`),
  `tasks/solana/transactions.go:73` (`app/chains/solana.go:661`) and
  `walletsync/engine.go:153` (`CreateWalletSyncTask`, `evm.go:389` /
  `tron.go:602`). `tasks/ethereum/blocks.go:158` and `tasks/solana/blocks.go:73`
  also wrote the table but nothing ever constructed them — the whole-branch
  review's list of three named one unreachable writer and missed two reachable
  ones. The conclusion is unaffected.
- All three canonical flags flipped `default=false` → `default=true` in this
  phase, so at the base the legacy Tron parser ran in the DEFAULT configuration
  and the table was written. This is a regression, not a pre-existing gap.
- At HEAD nothing writes it: `CreateTransaction`, `RecordInternalTransfer` and
  `RecordWithdrawal` have test callers only.

One reader survived and it reported a number rather than an outage.
`GET /api/v1/tron/{address}/balance?include_trc20=true`
(`routes/tron/routes.go`, `ScopeLedgerRead` at `route_policy.go:70`) summed the
table through `SQLWalletRepository.Balance`, so an authenticated caller got
`COALESCE(SUM(amount), 0) = 0` for every TRC-20 token, with a 200 and no error,
permanently. Worse than the `wallet_sync_cursors` screen this phase removed: an
empty screen looks empty, a `0` looks like an answer.

Auditing the route surface also showed the route's other three parameters were
no better — `include_trc10` and `include_resources` satisfy the handler's "at
least one include" gate and are then never read, so they answered 200 with an
empty body. Only `include_trx` ever did anything.

**Removed rather than repaired.** DoD section 2 says legacy chain-specific money
routes remain absent; the route appears in no OpenAPI path, no console call, no
script and no test; and making `include_trc20` truthful means rebuilding what
`GET /api/v1/balances` already serves from `project_asset_postings`. The
AdminForth `transactions` resource went with it — a console screen over a table
that can never receive another row, the same false capability Task 13 removed
for `wallet_sync_cursors`. `chain_transactions` (menu "Confirmations") is the
live canonical successor and is untouched.

**The five-chain audit.** Only Tron's balance route reads an orphaned table:

| Chain | Balance route reads | Verdict |
|---|---|---|
| Bitcoin | `utxos` via `UTXO.GetBalance` | **pre-existing.** `CreateUTXO`'s only caller lived in `tasks/bitcoin/blocks.go`, and `bitcoinChain.Tasks()` returned `nil` without a canonical bundle at `ab15757`, so no configuration ever scheduled it. Confirmed, not assumed. |
| EVM | the node, via `wallet.GetBalance` | no DB read |
| Tron | node for TRX; `transactions` for TRC-20 | **caused by this phase** — removed |
| Solana | the node | no DB read |
| XRPL | the node | no DB read |

The `/tokens`, `/main-wallet/address` and `/validate-address` routes in all five
groups were checked too: `tokens`/`blockchains` have live writers
(`constants/db_init.go`, `routes/blockchains`), and the other two touch no table.

`TestTronBalanceRouteIsUnmountedAndUnclassified` follows the create-wallet
guard. Proven non-vacuous twice: remounting the route alone yields 500 (an
`/api/v1` route with no policy fails closed) and also reddens the policy-walk
test; remounting route and policy together yields 200 and trips all three
assertions.

### Finding 2 — a controller ruling that was made and never executed

While Task 3 ran, the controller ruled that the legacy dynamic-EVM metadata
reader would be retired in Task 10. Task 10's dispatch carried only the
`TaskFactory` item from that deferred list. **This is the controller's error,
not any implementer's**, and it is recorded here because a checkpoint whose
subject is truthful accounting does not get to omit an error in its own process.

Re-verified rather than inherited: `addDynamic` calls `requireCanonicalEVM` at
`evm_dynamic.go:86` and returns on a false `CanonicalEnabled` **before**
`dynamicEVMSpecs` runs, so `strict := Mode == mainnet || CanonicalEnabled` was
unconditionally true and the legacy branch could not execute in production.
`deadcode` cannot see this because the gate is a runtime bool; the only thing
reaching it was a test that built the struct directly.

**One inherited justification did not survive checking.** The stated reason —
that the legacy path took `APIKeyEnv` from a `blockchains.meta` row, so a row
could name an arbitrary env var as its indexer key — was already false at HEAD:
`validateLegacyDynamicEVMMeta` refused any non-nil `meta.Indexer` outright. What
retiring the path actually removes is the row's ability to supply its own
`rpc_url` and to bind `ETHEREUM_WALLET_MNEMONIC` as signer for an arbitrary
`chain_id`. That is still a real reduction in database-row authority over a
money path, and no guard is lost: the legacy path's only unique check was its
refusal of the capability v1 implements properly, and it was weaker elsewhere —
it never bounded `slip44` below 2^31, which v1 does. The conclusion stands; the
argument for it did not, and the corrected version is what the commit records.

`DYNAMIC_EVM_RPS` had no reader left afterwards. Both the config field and its
`.env.example` entry stated in as many words that they existed only for the
legacy reader, so both went.

### What removing the Tron balance route costs

Recorded because it is a real subtraction, not only a lie removed. **Tron is now
the only chain without a per-address balance route**, and the route's
`include_trx` half was a working live-node read — the one of its four parameters
that did something. Nothing consumed it (no OpenAPI path, no console call, no
script, no test), and DoD section 2 puts legacy chain-specific money routes
outside v1, so the removal stands. But if an operator was using it ad hoc, that
use is gone and the replacement is not equivalent: `GET /api/v1/balances` reports
a **project's** custody from `project_asset_postings`, not an arbitrary address's
on-chain balance. Owner decision (e) is where the asymmetry gets resolved in
either direction.

### Fix round 1 — a live break the removal caused, and the class behind it

The `transactions` screen's removal left `api/sweepingFlow.ts:90` calling
`admin.resource("transactions")`, which AdminForth **throws** on for an
unregistered id (`Resource with id '…' not found`,
`node_modules/adminforth/dist/index.js:791-793`). Reachable: the sweeping
session show page injects `@@/SweepingSessionFlow.vue`, that component fetches
`/sweeping_session_flow`, and the lookup is guarded only by `txIds.length` —
`sweeps.transaction_id` is `NOT NULL` (migration 5), so any session with a sweep
row reaches it. Proven by invoking the real handler against a stub that mimics
AdminForth's throw: `HANDLER THREW: Resource with id 'transactions' not found`.

**Removed the flow rather than repairing it**, on evidence:

- Every money field the panel displays — amount, fee, tx_id, to_address — comes
  from `transactions`. Repairing it yields a money-flow screen reporting `0` for
  every sweep: the same false capability, relocated from an API route to the
  console.
- `sweeping_sessions` and `sweeps` have no Go reference at all, so the panel's
  own two tables are permanently empty too, and were before this phase.
- The show page IS the panel (`sweeping_sessions.ts` hides every column from
  `show` deliberately), so keeping the resource without the panel means either a
  blank page or building a new screen for an empty table.

Gone: `api/sweepingFlow.ts`, `custom/SweepingSessionFlow.vue`,
`resources/sweeping_sessions.ts`, `resources/sweeps.ts` and their registrations.
`api/sweeping.ts`'s containment guard (the legacy sweeping API registers
nothing) is untouched and still tested.

**The class, which is the transferable part.** AdminForth addresses resources by
*string id*; `tsc` cannot type a string, and the existing console test only
asserted registration-time behaviour, so neither check could see it. The
rationale for the original removal enumerated *imports* when the idiom is string
ids — the same over-narrow enumeration this task caught in the dispatch's writer
list, made by the same person a day later. `api/resourceIds.test.ts` now scans
every `.ts`/`.vue` under the console for `resource("…")` and `resourceId: "…"`
and fails on any id with no registered resource. Restoring the broken file makes
it red and names all three dangling ids. A repo-wide sweep found **no other**
dangling string id.

### Task 16's gate evidence

Run at `23f74d6`. This is the task-level backend gate, not a re-run of all
eighteen section-6 commands — those still stand as recorded at `9af2079`, and
nothing in Task 16 touches the three that fail there.

```
go build ./...                       PASS (no output)
go vet -p=1 ./...                    PASS (no output)
go test -count=1 -p 4 ./internal/... 63 ok / 19 no-test-files / 0 FAIL, exit 0
                                     every log line is "ok" or "?"; no flake,
                                     no re-run
go test ./internal/config -run TestEveryEnvironmentVariableIsDocumented  PASS
git diff --check                     PASS
migrations sha256sum -c CHECKSUMS.txt  18/18 OK, and empty-diff across
                                       ab15757..HEAD and in the working tree
AdminForth: npm run typecheck clean · npm test 41/41 · the section-6 bundle
            command exit 0
```

`docker build --target admin-runtime` was deliberately not run — it has been
broken since 2026-07-29 for the reason in "Failure 1", Task 16 touches neither
`roles.ts` nor `consoleAudit.ts` nor the Dockerfile, and the three admin
commands that WOULD surface a breakage in its diff all ran and passed.

The single `gofmt -l` hit, `pkg/proto/tron/core/Tron.pb.go`, is a generated file
that is empty-diff across the whole phase range.

### Task 16's test accounting

−2 `func Test`, +3. One removal is genuine (the legacy-path test, whose subject
is gone); the other is a rename of
`TestNonCanonicalTestnetAcceptsMetadataV1FromStagingRoute`, whose premise —
`CanonicalEnabled=false` — is a configuration `addDynamic` refuses before
decoding anything. Its assertion is kept under an accurate name. The replacement
for the deleted test feeds the same attacker-shaped row
(`api_key_env: DATABASE_PASSWORD`) as raw JSON through the real decode path in
both modes and asserts **which** rule refused it; removing
`decoder.DisallowUnknownFields()` turns it red in both subtests.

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
   `databaseRoleAdminReads` (`database_role_boundary_test.go`) rather than the
   live TypeScript `resources[]`, so a resource added to or removed from the
   console will keep the test green. Left unfixed deliberately: remedying it
   means revoking a migration-8 grant, which needs the version-10 migration
   ruled out of scope. **Now two entries deep**: `wallet_sync_cursors` and, after
   Task 16, `transactions` are both grants with no resource. The slice's doc
   comment claimed to be "where the two are held together" — Task 16 replaced
   that with a statement of what the slice actually is (the live grant set),
   which entries have no resource, and why they cannot be deleted from it.

7. **The legacy `transactions` ledger has no reader and no writer, and still
   exists — and it is not alone.** After Task 16 the table,
   `SQLTransactionRepository` (7 methods) and `SQLWalletRepository.Balance` are
   all reachable only from tests. They were left in place deliberately, on the
   same reasoning as item 3: the harm was the live route and the operator
   screen, both now gone, and a repository method is only reachable by someone
   writing new Go against a doc comment that now says in the first line that it
   returns 0. Removing the table needs a version-10 migration; removing the Go
   would orphan `transaction_ledger_test.go`/`transaction_dedup_test.go`, whose
   subject is the same legacy semantics.

   Task 16's fix round found the same shape twice more. `models.SweepingSession`
   and `models.Sweep` have **no Go reference at all** — not a writer, not a
   reader, not a test — at HEAD *and* at `ab15757`, so `sweeping_sessions` and
   `sweeps` are writer-less and were so before this phase. Their console screens
   are now removed (see Task 16 below); the tables and their migration-8 grants
   remain. So the standing cleanup is: **four tables** (`transactions`,
   `sweeping_sessions`, `sweeps`, `wallet_sync_cursors`), their Go models and
   repositories, and four `databaseRoleAdminReads` grants — one coherent unit for
   whichever task next writes a migration, not eight separate ones. `utxos` is a
   fifth, but it still has a live reader; see owner decision (e).

8. **A regression got through fourteen task reviews and was found only by the
   whole-branch review.** Task 14 audited all five chain route groups — but only
   for `create-wallet`, so nothing asked what else in those groups depended on
   the generation Task 4 deleted. The lesson is about the audit's *question*,
   not its diligence: "did we remove this route" does not imply "what else read
   what this removal orphaned". A deletion task should enumerate the tables its
   deletion orphans and grep the READ side of each, which is the standing
   "column with no writer" hazard read in the other direction.

9. **A controller ruling was made and never carried into a dispatch.** The
   `legacyDynamicEVMMeta` retirement was ruled during Task 3 for execution in
   Task 10; Task 10's dispatch carried only the `TaskFactory` item from that
   list. Executed in Task 16, ten tasks late, and only because the whole-branch
   review re-read the ledger. Deferred rulings live in prose in a 1,400-line
   ledger with no mechanism binding them to the dispatch that is supposed to
   execute them.

---

## Five decisions for the owner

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

**(e) `GET /api/v1/bitcoin/{address}/balance` has the defect Task 16 just fixed
on Tron, and it is pre-existing rather than caused here.**

It reads `utxos` via `UTXO.GetBalance`, and `utxos` has no writer: `CreateUTXO`'s
only caller lived in `tasks/bitcoin/blocks.go`, which `bitcoinChain.Tasks()`
never scheduled at `ab15757` (it returns `nil` without a canonical bundle), and
`CreateBitcoinBlocksTask` had zero call sites at that commit. So the route
answers **every** Bitcoin address with `COALESCE(SUM(amount), 0) = 0`,
authenticated under `ledger:read`, with a 200 and no error — the same
"a 0 looks like an answer" shape, and it has been true for longer.

Task 16 did not touch it: it is genuinely pre-existing, the dispatch scoped that
task to what the phase caused, and the whole-branch review classified it the same
way. **It should not survive into a funded soak.** The decision is whether to
remove it alone, or to take DoD section 2 literally and remove the whole
chain-specific route family — all five balance routes, five `tokens`, five
`main-wallet/address` and five `validate-address`, none of which appears in
`docs/openapi/fiatless-v1.yaml`, which contains fifteen paths and not one
chain-specific route. That is one small task either way, and the containment-test
pattern for it now exists twice over.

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
- **It does not claim the phase was regression-free.** It was not. Deleting the
  superseded ingestion generation left a live authenticated route answering
  every TRC-20 balance query with a silent `0`, and it survived fourteen task
  reviews because the one audit that walked all five chain route groups asked
  only about `create-wallet`. Found by the final whole-branch review, fixed in
  Task 16, disclosed here rather than folded in quietly.
- **It does not claim the fix for that regression was itself clean.** Removing
  the `transactions` console screen left a live page throwing on a dangling
  string resource id, caught by review one round later. The rationale for the
  removal had enumerated *imports* when the AdminForth idiom is string ids —
  the same over-narrow enumeration this task had just caught in the dispatch's
  own writer list. Two consecutive findings in this task have that shape.
- **It does not claim the phase's own process held.** A controller ruling made
  during Task 3 — retire `legacyDynamicEVMMeta` — was never carried into the
  dispatch meant to execute it, and was executed ten tasks late only because a
  reviewer re-read the ledger. Deferred rulings in this run had no mechanism
  binding them to a task.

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
