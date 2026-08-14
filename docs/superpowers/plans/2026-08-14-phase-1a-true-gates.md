# Phase 1a — True Gates and Acceptance Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make the v1 acceptance gate tell the truth, then use it to accept the three units that are already finished.

**Architecture:** Six small repairs to signals that currently report success without establishing it — a container image that cannot build, a rollback command that cannot parse, a lint check that passes while emitting a forbidden warning, a CI regex that silently runs 7 of its 8 declared tests, a schema-equivalence fixture that is unconditionally skipped, and a readiness probe that cannot fail on a wrong schema version. Then the spec corrections those repairs make possible, and finally an independent verifier run against G0, G1 and G2.

**Tech Stack:** Go 1.26 · PostgreSQL 18 (testcontainers) · golang-migrate v4.18.3 · Docker · AdminForth 3.12 (TypeScript) · Redocly CLI 2.40.0

**Spec:** `docs/V1-DEFINITION-OF-DONE.md` — this plan implements G0 item 9, G8 items 1 and 3, G7 item 6, and the section 6 gate itself.

**Measured state this plan argues from:** `docs/superpowers/plans/2026-08-14-v1-gap-determination.md`. Read it — it records that 32 of 86 v1 items are done, that G0/G1/G2 account for 25 of them, and that six of the spec's own assertions are false.

## Global Constraints

Copied from the spec's section 3 and from hard-won session history. Every task's requirements implicitly include these.

1. **Branch `refactor`. Never push.** One coherent change per commit. **Stage explicit paths only** — `git add -A` has swept unintended files into commits in this repo more than once.
2. **`git checkout <file>` DESTROYS uncommitted work here.** Revert an experiment by editing the file back, never with git.
3. **Migrations 1–9 are frozen.** `migrations/CHECKSUMS.txt` covers exactly 18 files. Any new migration starts at **version 10** and needs four things: a `CHECKSUMS.txt` entry, sessions-first lock ordering, wide `pg_catalog` dumps in its test, and more than one guard. **No task in this plan needs a migration** — if you find yourself writing SQL, stop and report.
4. **PostgreSQL owns money invariants; Go owns workflow.** Never move a money invariant into Go to make a test pass.
5. **Every new guard must be shown non-vacuous** by mutating it and watching a test fail. **Count PASS lines, not the absence of FAIL** — a mutation that fails to compile produces zero FAIL lines and reads exactly like a pass. Prefer value mutations over deletions.
6. **Do not satisfy a requirement by weakening an assertion, relabeling a capability, or making a required v1 feature permanently unavailable.**
7. **Never commit while a deliberate mutant is in the tree.**
8. Run tests with `-p 4`, never the default — the suite starts PostgreSQL testcontainers and the default starves this host (14 containers). The gate itself uses `-p=1`; use that only for the final gate run in Task 8.
9. **The plan's own snippets are approximations unless marked verified.** Where this plan and the code disagree, the code wins, and a mismatch is a finding to report — not a defect to route around. The predecessor plan carried roughly fifteen defects caught this way.

### The gate (spec section 6), for reference

18 commands. At the start of this plan **15 pass and 3 fail**. Tasks 1, 2 and 4 fix two of the three; Task 7 resolves the third by amending the spec, because no code fix for it exists.

---

### Task 1: Make the admin container image buildable

The `admin-runtime` image has failed to build since 2026-07-29. `docker build --target admin-runtime` is one of section 6's 18 commands, and it has never passed since the day it broke.

**Files:**
- Modify: `application/deploy/Dockerfile:34-39`

**Interfaces:**
- Consumes: nothing
- Produces: a buildable `admin-runtime` image — Task 7 records this in the spec's gate status

- [ ] **Step 1: Reproduce the failure**

```bash
cd /home/rmalenko/devforth/fiatless
docker build --target admin-runtime --tag fiatless-admin:v1 --file application/deploy/Dockerfile .
```

Expected: FAIL with five `TS2307` errors — `Cannot find module './roles.js'` and `'./consoleAudit.js'` — plus one cascaded `TS7006`.

- [ ] **Step 2: Confirm the cause**

The builder stage copies the admin app by an explicit file list. **Verified content of `Dockerfile:34-39`:**

```dockerfile
COPY application/frontend/admin-app/index.ts \
    application/frontend/admin-app/bootstrapAdmin.ts \
    application/frontend/admin-app/bootstrapAdmin.test.ts \
    application/frontend/admin-app/runtimeAdmission.ts \
    application/frontend/admin-app/runtimeAdmission.test.ts \
    application/frontend/admin-app/tsconfig.json ./
```

`roles.ts` and `consoleAudit.ts` are absent from that list. Both exist on disk and are imported by three files that *are* copied. Confirm:

```bash
ls -la application/frontend/admin-app/roles.ts application/frontend/admin-app/consoleAudit.ts
rg -n "from ['\"]\./(roles|consoleAudit)" application/frontend/admin-app --glob '!node_modules'
```

- [ ] **Step 3: Add the two files to the COPY list**

```dockerfile
COPY application/frontend/admin-app/index.ts \
    application/frontend/admin-app/bootstrapAdmin.ts \
    application/frontend/admin-app/bootstrapAdmin.test.ts \
    application/frontend/admin-app/runtimeAdmission.ts \
    application/frontend/admin-app/runtimeAdmission.test.ts \
    application/frontend/admin-app/roles.ts \
    application/frontend/admin-app/consoleAudit.ts \
    application/frontend/admin-app/tsconfig.json ./
```

**Check for a fourth omission while you are here.** The list is hand-maintained and drifted once already. Compare every top-level `.ts` file in `application/frontend/admin-app/` against the list and report any other file that is imported by a copied file but not itself copied.

- [ ] **Step 4: Verify the build succeeds**

```bash
docker build --target admin-runtime --tag fiatless-admin:v1 --file application/deploy/Dockerfile .
```

Expected: exit 0. Also rebuild the sibling to confirm nothing regressed:

```bash
docker build --target api-runtime --tag fiatless-api:v1 --file application/deploy/Dockerfile .
```

- [ ] **Step 5: Commit**

```bash
git add application/deploy/Dockerfile
git commit -m "Copy roles.ts and consoleAudit.ts into the admin image build

The admin-runtime stage copies the console by an explicit file list that
omitted roles.ts and consoleAudit.ts while three copied files import them,
so tsc failed with five TS2307 errors and the image has not built since
2026-07-29. docker build --target admin-runtime is one of the eighteen
commands the v1 completion gate runs; it has been failing for the whole
of that period."
```

---

### Task 2: Render a rollback command that golang-migrate can parse

**Files:**
- Modify: `application/deploy/production/compose.yml:53-58`
- Modify: `scripts/release/verify-production-contract.sh`

**Interfaces:**
- Consumes: nothing
- Produces: a new verifier check (name it `PC8`, following the existing `PC1`–`PC7` convention) plus its self-test mutations

- [ ] **Step 1: Confirm the defect**

**Verified current content of the `migrate-down` command block:**

```yaml
    command:
      - -path=/migrations
      - -database=${FIATLESS_MIGRATION_DATABASE_URL:?supply the schema-owner DSN with sslmode=verify-full}
      - down
      - -limit
      - ${FIATLESS_ROLLBACK_STEPS:?supply the exact number of migrations to reverse}
```

Render it and see the argv the operator would actually run:

```bash
cd application/deploy/production && \
  docker compose --env-file fixture.env --profile rollback -f compose.yml config | grep -A8 'migrate-down'
```

Expected: the command array contains `down`, then `-limit`, then `"1"`.

golang-migrate v4.18.3's `down` takes a **positional** count or `-all`. There is no `-limit` flag, so this argv fails to parse — the rollback path has never worked.

- [ ] **Step 2: Remove the `-limit` line**

Delete only that one line, leaving the positional value:

```yaml
    command:
      - -path=/migrations
      - -database=${FIATLESS_MIGRATION_DATABASE_URL:?supply the schema-owner DSN with sslmode=verify-full}
      - down
      - ${FIATLESS_ROLLBACK_STEPS:?supply the exact number of migrations to reverse}
```

- [ ] **Step 3: Verify the render**

```bash
cd application/deploy/production && \
  docker compose --env-file fixture.env --profile rollback -f compose.yml config | grep -A7 'migrate-down'
```

Expected: `down` followed directly by `"1"`, with no `-limit`.

- [ ] **Step 4: Add the verifier check that would have caught this**

Add a check to `scripts/release/verify-production-contract.sh` following the existing `PC1`–`PC7` structure — read two of them first and match their shape, error style and output format rather than inventing a new one. It must render the rollback profile and assert the command array is exactly `[-path=…, -database=…, down, <positive integer>]`.

The spec (G8 item 1) names five mutations this check must catch: `-limit` present, the count missing, `0`, a negative number, and a non-integer. Add one self-test entry per mutation, matching how the existing 19 self-test mutations are written.

- [ ] **Step 5: Run the verifier and its self-test**

```bash
cd /home/rmalenko/devforth/fiatless
./scripts/release/verify-production-contract.sh
./scripts/release/verify-production-contract.sh --self-test
```

Expected: both exit 0; the self-test count rises from 19 to 24, and each new mutation is reported as caught. **Count the caught mutations — do not infer from the exit code.**

- [ ] **Step 6: Commit**

```bash
git add application/deploy/production/compose.yml scripts/release/verify-production-contract.sh
git commit -m "Render a rollback argv golang-migrate can actually parse

The migrate-down profile emitted 'down -limit N'. golang-migrate v4.18.3's
down subcommand takes a positional count or -all; there is no -limit flag,
so the rendered command fails to parse and the production rollback path has
never worked. Adds PC8, which renders the profile and asserts the exact argv
shape, with five self-test mutations covering -limit, a missing count, zero,
a negative, and a non-integer."
```

---

### Task 3: Make the CI concurrency regex match reality, and keep it matching

The spec's section 6 and `.github/workflows/ci.yml:77` carry a byte-identical 8-name regex over `./internal/repositories`. Only **7** of those tests exist. `go test -run` ignores unmatched alternatives silently, so CI has been green while exercising 7 of its 8 declared concurrency boundaries.

**Owner decision, already taken:** strike the missing name from both files. No successor test covering that boundary exists under any other name, and the G0 squash changed the schema underneath it.

**Files:**
- Modify: `docs/V1-DEFINITION-OF-DONE.md:927`
- Modify: `.github/workflows/ci.yml` (the `race` job's serialization step)
- Create: `application/backend/internal/repositories/serialization_regex_test.go`

**Interfaces:**
- Consumes: nothing
- Produces: `TestEverySerializationBoundaryNameResolves` — the durable guard against this recurring

- [ ] **Step 1: Confirm the mismatch**

```bash
cd /home/rmalenko/devforth/fiatless/application/backend
go test -list '^(TestCanonicalityGenerationDownSerializesConcurrentTransition|TestCanonicalWriterConvergesEVMTokenHistoryAndNodeInEitherOrder|TestConfirmationWorkerCountProgressSettlementAndReorgReversal|TestConfirmationWorkerRepeatedSameHashReorgMaintainsExactDepositPostingChain|TestOutboundReservationsSerializeConcurrentSpend|TestEVMSweepMixedWithdrawalAndSweepReservationsSerializeSameAccount|TestEVMCrossFamilyNonceAllocatorsSerializeAcrossProductionRoles|TestEVMSweepReservationAndCancellationRacesRemainSingleOwner)$' ./internal/repositories
```

Expected: 7 names listed. `TestCanonicalityGenerationDownSerializesConcurrentTransition` is absent and exists nowhere in the tree.

- [ ] **Step 2: Write the failing guard**

Create `application/backend/internal/repositories/serialization_regex_test.go`. It must read the regex out of **both** `.github/workflows/ci.yml` and `docs/V1-DEFINITION-OF-DONE.md`, assert the two are byte-identical (the spec requires this), extract every alternative, and require each to resolve to at least one real test via `go test -list`.

Write it so it fails **now**, with the stale name still present — that failure is the RED step. Locate the two source files relative to the test rather than by absolute path; `internal/repositories/schema_column_audit_test.go` reads repository files already and shows the established pattern for that.

- [ ] **Step 3: Run it and watch it fail**

```bash
go test -count=1 -run TestEverySerializationBoundaryNameResolves ./internal/repositories -v
```

Expected: FAIL, naming `TestCanonicalityGenerationDownSerializesConcurrentTransition` as unresolved.

- [ ] **Step 4: Strike the name from both files**

Remove `TestCanonicalityGenerationDownSerializesConcurrentTransition|` from the regex in `docs/V1-DEFINITION-OF-DONE.md:927` and from the identical regex in `.github/workflows/ci.yml`. The two must remain byte-identical — the spec requires it and your new test now enforces it.

- [ ] **Step 5: Run it and watch it pass**

```bash
go test -count=1 -run TestEverySerializationBoundaryNameResolves ./internal/repositories -v
```

Expected: PASS.

- [ ] **Step 6: Prove the guard non-vacuous**

Add a name that cannot exist (for example `TestThisDoesNotExist`) to the CI regex only. Re-run: it must FAIL for **two** reasons — the name does not resolve, *and* the two files now differ. Then edit both back — **never `git checkout`** — and confirm PASS again. Report the PASS count before and after under one counting rule.

- [ ] **Step 7: Run the real race command**

```bash
go test -race -count=1 -p=1 -run '<the corrected 7-name regex>' ./internal/repositories
```

Expected: 7 tests run, 0 races.

- [ ] **Step 8: Commit**

```bash
git add docs/V1-DEFINITION-OF-DONE.md .github/workflows/ci.yml application/backend/internal/repositories/serialization_regex_test.go
git commit -m "Strike the serialization boundary that no longer exists, and pin the rest

The gate's authoritative concurrency regex named eight tests; seven exist.
TestCanonicalityGenerationDownSerializesConcurrentTransition was deleted at
1536ded and has no successor under any name. go test -run ignores unmatched
alternatives silently, so CI reported green while running seven of its eight
declared boundaries.

Removes the name from the spec and ci.yml, which the spec requires stay
byte-identical, and adds a test that reads the regex from both files, asserts
they match, and requires every alternative to resolve via go test -list. The
striking is a one-time correction; the test is what stops the next rename
recreating the same silence."
```

---

### Task 4: Reference `WebhookEvent` in the OpenAPI contract

Redocly currently exits **0** while emitting exactly `WebhookEvent is never used` at `docs/openapi/fiatless-v1.yaml:2443:5` — the component section 6 forbids by name. So any check reading the exit code passes while the stated requirement fails.

**Owner decision, already taken:** reference it from the webhook endpoints rather than delete it, so the contract documents the event envelope it actually delivers.

**Files:**
- Modify: `docs/openapi/fiatless-v1.yaml`

**Interfaces:**
- Consumes: nothing
- Produces: a zero-warning Redocly run, which Task 7 records in the gate status

- [ ] **Step 1: Confirm the warning and read the schema**

```bash
cd /home/rmalenko/devforth/fiatless
REDOCLY_SUPPRESS_UPDATE_NOTICE=true REDOCLY_TELEMETRY=off \
  npx --yes @redocly/cli@2.40.0 lint docs/openapi/fiatless-v1.yaml --extends=minimal
```

Expected: exit 0, exactly one warning, `WebhookEvent is never used`.

Read the `WebhookEvent` schema and the webhook delivery/replay paths. **Establish what the API actually returns before wiring anything** — if `WebhookEvent`'s shape does not match a real response, referencing it would make the contract lie, which is worse than the warning. Report that if you find it, and stop.

- [ ] **Step 2: Reference it from the response schema it describes**

Wire `WebhookEvent` into the delivery (and replay, if applicable) response schema via `$ref`, matching how neighbouring schemas in this file are referenced. Do not restructure the document.

- [ ] **Step 3: Verify zero warnings**

```bash
REDOCLY_SUPPRESS_UPDATE_NOTICE=true REDOCLY_TELEMETRY=off \
  npx --yes @redocly/cli@2.40.0 lint docs/openapi/fiatless-v1.yaml --extends=minimal
```

Expected: exit 0 and **zero** warnings. **Read the output; do not trust the exit code** — that is precisely how this defect survived.

- [ ] **Step 4: Check runtime/contract parity**

The spec's G7 item 5 requires the contract match what the runtime returns. Find the test that compares mounted operations against the OpenAPI document (search `internal/server` for OpenAPI parity tests) and run it. If your change breaks parity, the contract was wrong about the response shape — report that rather than adjusting the assertion.

- [ ] **Step 5: Commit**

```bash
git add docs/openapi/fiatless-v1.yaml
git commit -m "Reference WebhookEvent from the delivery response it describes

Redocly emitted 'WebhookEvent is never used' while exiting 0, so the lint
step passed while failing the zero-warning requirement the completion gate
states by name. The schema described a real response envelope and was simply
never referenced; wiring it into the delivery response documents what the API
returns and clears the warning."
```

---

### Task 5: Unskip the compact-baseline equivalence fixture (G0 item 9)

`TestCompactBaselineMatchesTheAuditedStream` (`application/backend/internal/schemaupgrade/compact_baseline_test.go:41-104`) is the fixture G0 item 9 requires — replay the audited stream from tag `legacy-migration-baseline-v0` and require a fresh compact-baseline install to be catalog-identical. It is real, it compiles, and its anti-vacuity guard was demonstrated. But **line 71 carries an unconditional `t.Skip`** (distinct from the `testing.Short()` skip at line 43), so the comparison body never runs.

The equivalence property is proven — by `scripts/migrations/build-schema.sh` and the `pg_dump` diff in `docs/G0-BASELINE-EQUIVALENCE.md` step 7 — but as a one-time offline run. `TestMigrationChecksumsAreFrozen` covers edits to shipped files 1–8. **Nothing covers a new migration at version 10+ reintroducing a divergence** — which is exactly what this fixture is for, and Phase 1b onward will add migrations.

**Files:**
- Modify: `application/backend/internal/schemaupgrade/compact_baseline_test.go`
- Modify (likely): `application/backend/internal/schemaupgrade/catalog.go`

**Interfaces:**
- Consumes: nothing
- Produces: a running equivalence fixture — G0 item 9 satisfied, which Task 8's verifier checks

- [ ] **Step 1: Reproduce the skip**

```bash
cd /home/rmalenko/devforth/fiatless/application/backend
go test -count=1 -v ./internal/schemaupgrade/...
```

Expected: `--- SKIP: TestCompactBaselineMatchesTheAuditedStream`, 7 of 8 tests PASS, 0 FAIL.

- [ ] **Step 2: Read the skip message and the prior attempts**

The skip message and `docs/G0-BASELINE-EQUIVALENCE.md:303-332` document the blocker precisely: `catalogProbes` render a text IN-list in two mutually incompatible spellings — `pg_get_constraintdef` produces `(ARRAY['a'::varchar, ...])::text[]` while `pg_get_viewdef` produces `ARRAY['a'::varchar, ...]::text[]` — and three prior canonicalisation attempts each collapsed one family while breaking another (212 constraint rows, or 4 view rows, or 24 index rows, depending on the attempt).

**Read all of this before writing code.** The existing helpers — `catalogProbes`, `declaredBaselineDifferences`, `canonicaliseArrayCasts`, `withoutDeclaredBaselineDifferences`, `reportDifference` — are fully built and already handle one dimension of the divide.

- [ ] **Step 3: Extend the canonicalisation to cover both spellings**

Extend `canonicaliseArrayCasts` (or add a sibling) so both renderings normalise to one form. **The three prior attempts each fixed one family and broke another — so verify against all three families before declaring success**, not just the one you targeted.

- [ ] **Step 4: Remove the unconditional skip and run it**

Delete only the skip at line 71. Leave the `testing.Short()` skip at line 43 — that one is legitimate and this test starts containers.

```bash
go test -count=1 -v -run TestCompactBaselineMatchesTheAuditedStream ./internal/schemaupgrade
```

Expected: PASS, having actually compared the two schemas. If it FAILS, the divergence is real and is a finding — report it rather than widening `declaredBaselineDifferences` to absorb it. **Widening the allowlist to make this green would be exactly the weakening Global Constraint 6 forbids.**

- [ ] **Step 5: Prove it can still fail**

The test's anti-vacuity guard was previously demonstrated by running it against the audited stream itself. Reproduce that: point the comparison at the audited stream in place of the compact one, confirm it refuses, then edit back. Report the failure output.

- [ ] **Step 6: Run the whole package**

```bash
go test -count=1 -p 4 ./internal/schemaupgrade/...
```

Expected: 8 of 8 PASS, 0 SKIP, 0 FAIL.

- [ ] **Step 7: Commit**

```bash
git add application/backend/internal/schemaupgrade/
git commit -m "Run the compact-baseline equivalence fixture instead of skipping it

G0 item 9 requires an equivalence fixture kept through v1 acceptance. The
fixture existed and compiled but carried an unconditional t.Skip, so the
comparison never executed in any invocation. The property was proven once,
offline, by build-schema.sh and a pg_dump diff -- but nothing re-checked it,
and TestMigrationChecksumsAreFrozen only covers edits to the already-shipped
files. A new migration at version 10 reintroducing a divergence would have
gone unnoticed, and this phase's successors add migrations.

Extends the array-cast canonicalisation so pg_get_constraintdef's and
pg_get_viewdef's incompatible renderings normalise to one form, verified
against constraints, views and indexes together rather than one family at a
time."
```

---

### Task 6: Make readiness derive its expected schema head (G8 item 3)

`internal/server/readiness.go` asserts four **capabilities** via structure-only `SELECT … LIMIT 0` probes (`requiredSchemaCapabilities`, lines ~101-116) and reads `schema_migrations.dirty` (~line 199). **No version number appears anywhere in the file.** So readiness cannot fail on a database that is one migration behind, or ahead, or from a different stream — it only notices a dirty flag and four table shapes.

The spec's phrasing ("Version 112 is only the pre-squash audited head") is stale — G0 landed and migrations are frozen at 9 — but the requirement is unaffected: derive the head from the migration source shipped in the image, and reject older, newer and dirty.

**Files:**
- Modify: `application/backend/internal/server/readiness.go`
- Modify: `application/backend/internal/server/readiness_test.go`

**Interfaces:**
- Consumes: the migrations directory, which already lands in the `api-runtime` image (`application/deploy/Dockerfile:52` — verify this before relying on it)
- Produces: readiness that fails closed on schema-version mismatch

- [ ] **Step 1: Write the failing test**

Add to `readiness_test.go` a test that migrates a database to the current head, then asserts readiness is ready; then rolls the recorded version **back by one** and asserts readiness reports not-ready naming a version mismatch; then sets it **ahead by one** and asserts the same. Follow the existing `TestReadinessAnswersFromRealState` for fixture setup — it is the only test function in that file today, so match its shape.

Assert **which** failure is reported, not merely that readiness is not-ready. A probe that fails for the wrong reason is the defect this whole plan is about.

- [ ] **Step 2: Run it and watch it fail**

```bash
cd /home/rmalenko/devforth/fiatless/application/backend
go test -count=1 -p 4 -run TestReadiness ./internal/server -v
```

Expected: FAIL — readiness currently reports ready at any version.

- [ ] **Step 3: Derive the head from the shipped migration source**

Compute the highest version from the migrations directory the image ships, compare against `schema_migrations.version`, and fail on older, newer, or dirty. Keep the four capability probes — they catch a different class of problem (a version that matches while the shape does not) and removing them would narrow coverage.

- [ ] **Step 4: Run the test to verify it passes**

```bash
go test -count=1 -p 4 -run TestReadiness ./internal/server -v
```

Expected: PASS, all arms.

- [ ] **Step 5: Prove the new guard non-vacuous**

Mutate the comparison so a mismatched version is accepted (a value mutation that still compiles — `go vet` after, to confirm). Confirm the test FAILS. Edit back. Report PASS counts before and after under one rule.

- [ ] **Step 6: Run the package**

```bash
go test -count=1 -p 4 ./internal/server
```

- [ ] **Step 7: Commit**

```bash
git add application/backend/internal/server/
git commit -m "Fail readiness on a schema version that is not the shipped head

Readiness probed four table shapes and the dirty flag, and never compared a
version at all -- so a database one migration behind, one ahead, or from a
different stream reported ready. Derives the expected head from the migration
source shipped in the image and rejects older, newer and dirty, keeping the
capability probes for the case where the version matches and the shape does
not."
```

---

### Task 7: Correct the spec, and retire a mandate that cannot be satisfied

Six of the spec's own assertions are false or stale, and one of its requirements is unsatisfiable. Tasks 1–6 have changed three of the facts it states.

**Files:**
- Modify: `docs/V1-DEFINITION-OF-DONE.md`
- Modify: `application/backend/migrations/CHECKSUMS.txt` (header prose only — **not** the checksums)
- Modify: `CLAUDE.md`

**Interfaces:**
- Consumes: the outcomes of Tasks 1–6
- Produces: a spec whose status claims match the tree, which Task 8's verifier reads

- [ ] **Step 1: Correct the six factual errors**

1. G0's header note says "eight versions / 16 files" — the tree has **9 and 18**, compliant with G0 item 12's own "later repairs begin at version 9". Verify with `sha256sum -c CHECKSUMS.txt` before writing the number.
2. `migrations/CHECKSUMS.txt`'s section header likewise says "eight versions" above a list of nine. **Change only the prose — never the checksums.**
3. G0's "Steps 1–12 are done" now needs qualifying: step 9 was incomplete until Task 5 of this plan. State what Task 5 did.
4. **G2's body lists all seven items under "Remaining work" while they are all done** — re-verified, with all thirteen of their tests passing at current HEAD. Add the same `>` note G0 and G1 carry.
5. Section 1 line ~101 claims EVM "has no equivalent of Tron's `expired_unsent` terminal path" — **false**, and contradicted by the spec's own G3 section, which lists migration 112's exhausted-preparation path as an existing foundation. Correct line 101.
6. G8 item 3's "Version 112 is only the pre-squash audited head" is stale; migrations are frozen at 9.

- [ ] **Step 2: Update the gate status**

Section 1's automated-gate snapshot predates this plan. Record what is now true: all 18 commands run, with the results Tasks 1–6 produced. Do not write "the gate passes" unless every command does — the predecessor phase made exactly that claim over a gate that was 61% run.

- [ ] **Step 3: Retire the `gitnexus_detect_changes` mandate as acceptance evidence**

**Owner decision, already taken.** The tool is blind to deletions at file, symbol and type-model level — three independent confirmations — and `npx gitnexus analyze` rewrites banners in `AGENTS.md`/`CLAUDE.md` non-deterministically, so section 6's `detect_changes` item and its clean-worktree item cannot both be satisfied.

Amend **both** the spec's section 6 and `CLAUDE.md`: keep the tool as a helper, drop it as a gate, and state plainly what it does not cover. Anyone reading either document should learn the limitation at the point where they would otherwise trust the tool.

- [ ] **Step 4: Verify the worktree claim now holds**

```bash
cd /home/rmalenko/devforth/fiatless
git status --porcelain=v1
```

Pre-existing dirt in `AGENTS.md`, `CLAUDE.md` and `.serena/` is **not this plan's to commit** — except `CLAUDE.md`, which Step 3 legitimately edits. Stage only your own change to it, and report what remains dirty and why.

- [ ] **Step 5: Commit**

```bash
git add docs/V1-DEFINITION-OF-DONE.md application/backend/migrations/CHECKSUMS.txt CLAUDE.md
git commit -m "Correct six false claims in the spec and retire an unsatisfiable mandate

The spec is the authority on v1 and was wrong about its own state in six
places: two stale version counts, an overstated G0 completion, G2's seven
finished items still listed as remaining, and a claim about EVM's terminal
path contradicted by the spec's own G3 section thirty lines later.

Also retires gitnexus_detect_changes as acceptance evidence. It is blind to
deletions at file, symbol and type-model level, and the analyze step that
feeds it rewrites tracked files non-deterministically -- so section 6's
detect_changes requirement and its clean-worktree requirement could not both
be satisfied. It stays as a helper; it stops being a gate."
```

---

### Task 8: Run the independent verifier against G0, G1 and G2

Spec section 7: *"an independent verifier inspects the integrated production path and reruns relevant evidence before the coordinator accepts `[x]`."* None has ever run — which is the **only** thing holding three finished units at `[~]`.

The 2026-07-29 checkpoint records why this matters: an earlier note claimed three units complete, "that was the implementer accepting its own work, which the goal's section 8 does not permit, and a separate verifier then overturned all three."

**Files:**
- Create: `docs/superpowers/plans/2026-08-14-g0-g1-g2-verification.md`
- Modify: `docs/V1-DEFINITION-OF-DONE.md` (unit checkboxes — **only** on a CONFIRMED verdict)

**Interfaces:**
- Consumes: everything Tasks 1–7 produced
- Produces: a verification record, and either three `[x]` units or a reopened finding

- [ ] **Step 1: Run the complete gate at one clean HEAD**

From `application/backend`: `go build ./...`, `go vet -p=1 ./...`, `go test -count=1 -p=1 ./...` — **`-p=1` here, this is the gate**. Then both race commands from section 6 verbatim, using the corrected 7-name regex. Then from the repo root: the production contract and its self-test, both compose renders, both `docker build --target` commands, and Redocly.

Record every command and its result. **A truthful red is the deliverable; a manufactured green is worthless.**

- [ ] **Step 2: Dispatch one verifier per unit — three separate agents, no shared context**

Each gets **only**: the unit's `Done when` clause from the spec, the evidence HEAD, and the repository. **Not** the implementer's reasoning, not the survey reports, not this plan. Independence is the whole point — a verifier that reads the argument it is checking is not independent.

Each returns CONFIRMED or REFUTED **per clause**, having re-run the evidence itself.

- [ ] **Step 3: Write the verification record**

For each unit, in the format spec section 7 prescribes: evidence HEAD, production path, invariant restored, tests, commands with PASS results, mutation proof, independent verifier and result, remaining.

- [ ] **Step 4: Mark units `[x]` only where every clause is CONFIRMED**

Section 7 is explicit: the implementer may *propose*; the coordinator accepts. **Any REFUTED clause reopens its unit** — record it and stop, rather than arguing with the verdict.

- [ ] **Step 5: Commit**

```bash
git add docs/superpowers/plans/2026-08-14-g0-g1-g2-verification.md docs/V1-DEFINITION-OF-DONE.md
git commit -m "Independently verify G0, G1 and G2

Section 7 requires an independent verifier to inspect the integrated
production path and rerun the evidence before a unit is accepted. None had
run, which was the only thing holding three finished units at [~]. Three
verifiers, one per unit, each with no context beyond the unit's Done when
clause and the evidence HEAD."
```

---

## Self-review

**Spec coverage.** This plan implements G0 item 9 (Task 5), G8 items 1 and 3 (Tasks 2 and 6), G7 item 6 (Task 4), the section 6 gate itself (Tasks 1–4, 7), and section 7's verification requirement (Task 8). It does **not** implement G8 item 4 (readiness topology validation) — that needs a "provider health" concept with no existing signal anywhere in the tree, plausibly a new table, and is 300–500+ lines. It belongs in its own plan, not bolted onto a gate-repair tranche.

**Placeholder scan.** Clean. Two snippets are marked verified because I read the files: the Dockerfile COPY block and the `migrate-down` command array. The rest point at file:line and state requirements, deliberately — the predecessor plan's roughly fifteen defects were all code I wrote without compiling, and Task 5's canonicalisation in particular has defeated three prior attempts, so prescribing an implementation from outside would be worse than useless.

**Type consistency.** One new symbol crosses tasks: `TestEverySerializationBoundaryNameResolves` (Task 3), used nowhere else. The new verifier check is named `PC8` following the existing `PC1`–`PC7` convention. No task references a type another task defines.

**Known ordering constraint.** Task 7 must follow Tasks 1–6, because it records their outcomes in the spec. Task 8 must be last — it verifies the result. Tasks 1–6 are otherwise independent and could run in any order.
