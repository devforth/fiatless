# G0 — compact baseline working record

Kept out of `V1-DEFINITION-OF-DONE.md` on purpose. G0 exists because a long
transitional record makes the thing it describes harder to operate; inflating the
plan with G0's own working notes would repeat that mistake in a second file. The
plan holds the contract, this holds the evidence.

## Legacy reference (step 3)

Tag `legacy-migration-baseline-v0` → commit `a86cc93`.

That commit carries the audited 1–112 stream, its `migrations/CHECKSUMS.txt`, and
the R0–R10 work record that preceded this plan. Git history is the archive; no
second runtime migration directory is kept.

Verified at that commit: **81 versions, 162 `.sql` files**, head `112`, applies
clean (`dirty=false`).

## Environment inventory (step 1) — ONE OPEN QUESTION

Evidence gathered:

- The plan states the owner has explicitly authorised deleting and recreating the
  **local** Fiatless database, and describes the schema as pre-release/unreleased
  with the mainnet release gates still human-owned (section 9).
- No Fiatless container is running on this host. The only live PostgreSQL
  containers belong to an unrelated `betbolt-*` stack.
- `application/deploy/production/compose.yml` is a definition that refuses to run
  without externally supplied pinned image digests and a schema-owner DSN; nothing
  here shows it has been applied anywhere.
- Docker volumes on this host that have held Fiatless data:
  `fiatless-data`, `local_fiatless_data`, `local_fiatless_secrets`,
  `local_mugano_fiatless_data`, `local_mugano_fiatless_secrets`.

**RESOLVED by the owner, and then by the compose file.** The volume that matters is
the one the CURRENT deploy uses, and `application/deploy/local/compose.yml` declares
exactly one: `fiatless_db_data`, mounted at `/var/lib/postgresql` (lines 12 and 117).
Under the `local` compose project that is `local_fiatless_db_data`.

That volume **does not exist on this host**. The five volumes listed above all belong
to older or differently-named stacks — `fiatless_data`/`fiatless_secrets` under
`local`, and a separate `local_mugano` project — none of which is what the current
deploy mounts.

So the unit proceeds: no non-local database is implied, step 10 is scoped to the
current project's volume only, and because that volume does not yet exist,
recreating it is close to a no-op — `docker compose up` builds it fresh from whatever
migration stream is committed. The other stacks' volumes are not this project's and
are left alone.

Step 1 says to STOP the unit if a non-local, non-disposable database exists. The
destructive action is step 10 (delete and recreate local volumes), which is last,
so steps 2–9 proceed meanwhile and touch nothing: every database built for this
unit is an ephemeral container with no named volume.

## Concurrent schema work (step 2)

No other writer. The equivalence harness builds throwaway containers rather than
using the local stack, so a stale local database cannot be mistaken for a result.

## The equivalence oracle (step 7, first half)

`build-schema.sh <migrations-dir> <out.sql> <tag>` builds one database the way
production does and dumps it:

1. `postgres:18-alpine`, ephemeral, no named volume.
2. production's own `application/deploy/bootstrap-db-roles.sh`, so the four roles
   (`fiatless_schema_owner`, `fiatless_runtime`, `fiatless_admin`,
   `fiatless_sweep_writer`) are exactly the ones migration 24 verifies.
3. `migrate/migrate:v4.18.3` — the image `application/deploy/Dockerfile` pins —
   with `-path` and `-database`, which is production's CLI contract.
4. `pg_dump --schema-only` **with** owners and privileges, since ownership and
   grants are part of what must match.

The host's `pg_dump` is a wrapper with no client package installed, so the dump
runs inside the container. That also guarantees the dumping version matches the
server.

**Determinism, verified.** Two runs over the same migration directory are byte
identical — after one normalisation. pg_dump 18 wraps its output in
`\restrict`/`\unrestrict` with a RANDOM token per run as a psql-injection guard,
so two dumps of an identical schema differ on exactly those two lines. Left alone
that reads as a schema difference. The token carries no schema information and is
normalised inside the script, which keeps the artefact itself reproducible rather
than pushing the problem into the comparison.

## The target (steps 4–5)

Audited schema dump: **22,155 lines**, containing

| object | count |
|---|---:|
| tables | 91 |
| views | 3 |
| functions | 140 |
| triggers | *see the note below — no number is written here* |
| indexes (incl. unique) | 143 |
| constraints added | 442 |
| grants | 588 |
| comments | 62 |
| extensions, sequences, custom types | 0 |

**The trigger row carries no number, deliberately.** It used to say a figure
produced by `grep -c '^CREATE TRIGGER'`, which cannot see `CREATE CONSTRAINT
TRIGGER` — and the audited stream has twenty-five of those. Three methods now
give three different answers: the old grep, a statement-level recount including
both spellings, and a blind verifier's `pg_trigger ... NOT tgisinternal` against
a live build. Rather than pick one and be wrong a fourth way, the authority is
named instead: `catalog.go`'s `triggers` probe, which is what the equivalence
test actually compares, and which counts what the database has rather than what
the text says. The row directly beneath this one already carried the lesson in
its own label — "indexes (incl. unique)" — so the two-spelling problem was
solved one row down and missed here.

No extensions is worth noting: version 1's "extensions" responsibility in the
plan's table has nothing to create, so that slot carries networks/assets,
projects, wallets and address identity alone.

## Expected difference

`schema_migrations` content differs by construction — `112` against the compact
head. That is the one difference the comparison must accept, and it must be
asserted rather than filtered blindly, so a compact stream that stopped early is
not mistaken for equivalence.

## Obsolete-object analysis (step 5) — method matters more than the result

Step 5 requires removing obsolete tables, functions, views, triggers, indexes,
shims and seeds. Getting that wrong in the deleting direction is unrecoverable, so
the method is worth stating before any result.

**A table-name grep is the wrong instrument.** Three successive passes over the
same 91 tables disagreed with each other:

1. Searching non-test Go for the literal table name flagged six tables as
   unreferenced: `admin_users`, `blockchain_parse_errors`, `blockchain_parses`,
   `idempotency_keys`, `sweeping_sessions`, `wallet_sync_cursors`.
2. Widening to every file type in the repo killed four of them outright —
   `admin_users` and `sweeping_sessions` are AdminForth resources in
   `application/frontend/admin-app/`, `idempotency_keys` is used by
   `internal/repositories/external_api.go` (and the plan's version 6 names
   idempotency explicitly), `wallet_sync_cursors` has a repository file named
   after it.
3. Searching for the GORM MODEL name killed a fifth: `blockchain_parses` was
   reached through `repositories.BlockchainParse` from the legacy per-chain block
   tasks that existed when this pass ran. **The table name never appears as a
   literal anywhere**, because GORM infers it from the struct. That is the
   durable lesson and it still holds; the specific callers do not, and the
   resolution below is superseded.

So the authoritative question is not "does this string appear" but "is there a
model, a raw query, or a non-Go consumer". A squash driven by pass 1 would have
dropped five live tables, two of them behind the admin console where the failure
would surface as a broken page rather than a test.

**Result: exactly one solid candidate.** `blockchain_parse_errors` has no
model, no caller, and no reference of any kind outside the migrations that create
it. Nothing else on the list survives scrutiny as obsolete.

**Re-checked at swap time: `coins` and `tokens` are live too.** Both look obsolete —
the compact baseline still creates them, they hold no rows on a fresh install, and no
migration converts them any more. Both are kept, for the same reason the first pass
was wrong about five others: `models.Coin` and `models.Token` are GORM structs whose
table names are INFERRED and never appear as literals, and both are AdminForth
resources in the frontend (8 and 13 references). Dropping them would break the console
rather than a test.

**`blockchain_parses` — resolved as live when G0 ran; SUPERSEDED by Phase 0.**

*What the analysis found at the time.* Referenced-by-dead-code and
referenced-by-live-code look identical to every search above, so the chain was
traced to app composition, which then held a legacy `tasks.NewTaskFactory()` and
per-chain `CreateEVMBlocksTask` / `CreateTronBlocksTask` /
`CreateSolanaTransactionsTask` entries in three families' scheduled task lists.
Those were real writers, so the table stayed. The closing note recorded that
these pre-canonical block tasks ran BESIDE the canonical scanner, and that the
duplication was out of scope for G0 — G0 reproduces the schema faithfully, it
does not decide which lanes should exist.

*What is true now.* **Phase 0 deleted that entire legacy ingestion fork**, which
is the duplication the note anticipated. `internal/tasks/` holds `task.go` and
`health.go`; every symbol named above is gone. Checked on 2026-08-15:
`CreateBlockchainParse`, `UpdateBlockchainParse` and `GetBlockchainParse` have
**zero callers** outside their own definition and tests. `models.BlockchainParse`
and `internal/repositories/blockchain_parse.go` still exist and are still wired
into `repositories.go`, and the table name still appears as a literal nowhere.

*Why this is recorded rather than acted on.* The compact baseline creates a table
with no writer, no reader and no non-Go consumer. That does not retroactively
make G0's equivalence wrong — the baseline reproduces the audited schema, which
is what G0 asserts — but it does mean the obsolete-object analysis reached the
right answer for a reason that has since expired, and the compact baseline is
frozen, so dropping the table needs a new migration and its own decision.

*The methodological point, which is the part that generalises.* The test this
document proposed — "is there a model, a raw query, or a non-Go consumer" — is a
PROXY for liveness, and the proxy now returns the wrong answer: a model with no
caller is dead code, not evidence of a live table. A later obsolescence pass
should ask for a caller, not for a declaration.

**Final obsolete set: one table.** `blockchain_parse_errors`, and nothing else on
the 91.

## Steps 4-6: the eight versions, and their reversibility

`scripts/migrations/partition.py` derives the stream from the audited dump. It is a
PARTITION, not a rewrite: every object block is routed to exactly
one version, and the script aborts if any block is unrouted, any table is
unclassified, or the arithmetic `routed + dropped + schema != total` fails. A squash
that silently lost an object would otherwise pass every later test that happens not
to touch it.

Tables and their indexes go to versions 1-7 by the plan's responsibilities.
Everything that can depend on a table — constraints, functions, triggers, views,
grants, comments — goes to version 8. That makes the up order dependency-safe with
no per-object sorting, and the down order simply its reverse.

| version | blocks | tables |
|---:|---:|---:|
| 1 networks/assets/projects/wallets | 38 | 16 |
| 2 canonical chain/history/discovery | 41 | 14 |
| 3 ledger/confirmations/reorg/outbox | 20 | 6 |
| 4 withdrawals/signing/outbound | 39 | 14 |
| 5 consolidation/holds/Bitcoin UTXOs | 74 | 31 |
| 6 external API/idempotency/webhooks | 13 | 5 |
| 7 operator/audit/task health/security | 7 | 3 |
| 8 functions/triggers/views/constraints/grants | 1,409 | — |

`scripts/migrations/prove-reversible.sh` runs step 6's four phases against a
throwaway container, asserting OUTCOMES rather than exit codes — a full down that
leaves tables behind exits zero:

1. fresh up — 89 tables created;
2. full down — **0** tables and **0** functions left;
3. fresh up again — byte identical to phase 1;
4. down one / up one — byte identical to phase 1.

All four pass.

### Three failures worth keeping, none of which the accounting guard caught

Every one arrived from PostgreSQL, not from the generator's own checks — the guard
proves nothing was *dropped*, not that anything was *routed correctly*.

1. **psql meta-commands.** pg_dump emits `\restrict`/`\unrestrict`; golang-migrate
   sends statements straight to the server, which fails with
   `syntax error at or near "\"` — naming neither the file nor the object.
2. **ACL headers are kind-first.** pg_dump names a constraint block
   `mytable mytable_pkey` but an ACL block `TABLE mytable`. Reading field 1 for both
   routed every ACL to a table literally called "TABLE", so the stream emitted a
   GRANT on the table it had just dropped.
3. **Down order within version 8.** Dropping primary keys before the foreign keys
   that reference them fails with "cannot drop constraint … because other objects
   depend on it" — after 140 successful `DROP FUNCTION`s, so the log looked healthy
   right up to the abort. FK constraints now drop first.

## Step 7: equivalence, with zero unexplained differences

- audited stream → 22,155 lines
- compact stream → 22,117 lines
- diff: 160 legacy-only lines, 122 compact-only lines

Every one of the **122 compact-only lines is explained**: PostgreSQL re-normalises
`ANY ((ARRAY['a'::varchar, …])::text[])` into
`ANY (ARRAY[('a'::varchar)::text, …])` when pg_dump's own rendering is parsed back
in. Same predicate, different spelling.

Of the 160 legacy-only lines, 122 are the pre-normalisation spellings of those, and
the remaining **38 are exactly the `blockchain_parse_errors` block** — the one
intended removal, and 38 is precisely the 22,155 − 22,117 delta.

**The normalisation is proven inert rather than asserted to be.** Partitioning the
COMPACT dump and rebuilding from it yields a byte-identical dump: the form is a
fixpoint, so the rewrite is idempotent and applying it again changes nothing. That
is what makes "semantically identical" a measurement instead of an opinion.

## Step 7, corrected: schema equality was not the whole requirement

The first equivalence claim above compared SCHEMA only and reported zero unexplained
differences. That comparison was sound and is unchanged — but step 7 also lists
"seed identities/data", and `pg_dump --schema-only` excludes data by construction.
The audited dump contains **zero** INSERT or COPY statements.

Step 8 found it in one run: **708 tests failed across 20 packages**, every one on a
missing seeded row — 774 `deposit_wallets_project_id_fkey` violations, 440 on
`project_asset_accounts`, 326 on `withdrawals`, and 6,074 "record not found".

The audited stream's entire seed set is **one row**: the deterministic default
project `00000000-0000-0000-0000-000000000001` that its `6_external_api_foundation`
inserts — a file that exists only at tag `legacy-migration-baseline-v0`, and is not
the `6_` in this directory today — which makes
v1 single-tenant without hiding an implicit tenant in application code. Everything
else in the database is created at runtime.

It now lives in version 8 as the INTENT rather than the dumped literal:
`created_at`, `updated_at` and `rate_limit_per_minute` come from column defaults, so
a fresh install stamps its own clock instead of replaying the clock of the build this
baseline was derived from.

**The plan's sentence "Schema equality without behavioral equality is insufficient"
is now demonstrated in this repository rather than asserted.** It cost exactly one
run to find, because step 8 exists.

### One declared data difference

The row's `metadata.provisioned_by` marker names its creating migration. Its only
consumer is that migration's own rollback, which uses it to delete just its own row;
no application or frontend code reads it, which was checked before changing it.
Pointing it at `6_external_api_foundation` — which the squash removes — would make that guarantee
unmatchable, so it names version 8 instead. Seed data is otherwise byte-identical.

## Step 8: behavioural probes

Both schemas are now testable by the same suite: `testutil` honours
`FIATLESS_MIGRATIONS_DIR`, defaulting to the committed directory, so a run can be
pointed at either stream. Proving this by swapping files in place was the obvious
route and the wrong one — the suite could then only ever see one stream, and a
failure would leave the checkout mid-swap.

Against the seeded compact schema: **74 packages ok, 54 failing tests**, down from
708.

Every one of the 54 is a single class: a test that applies or rolls back a SPECIFIC
old migration version by number — `TestTheSolanaMoneyShapeIsInstalled`,
`TestBitcoinUTXOMigration41RoundTrip`, `TestTheIssuedCurrencySchemaIsInstalled`,
`TestTheLeastPrivilegeRoleBoundaryIsInstalled`,
`TestPinnedHistoricalUpgradeMatchesFreshInstall`, and so on. Those versions do not
exist in a squashed stream, so they fail by construction rather than by defect.

So the behavioural verdict is: **every behavioural test that is not pinned to an old
migration number passes against the compact schema.** The 54 are step 9's work list,
enumerated in the commit that records this.

## Step 9: the equivalence fixture, now running

`internal/schemaupgrade/compact_baseline_test.go` is the fixture step 9 asks for:
replay the audited stream from tag `legacy-migration-baseline-v0` and require a fresh
install of the compact baseline to be catalog-identical to it, with the declared
differences named individually rather than filtered by a blanket rule.

It **runs**, across all sixteen catalog probes, and it passes. It carried an
unconditional `t.Skip` for a while; this records what was actually wrong and what
the measurement showed, because the recorded diagnosis was mistaken.

The record said `catalogProbes` render a text IN-list in two mutually incompatible
spellings and that three canonicalisation attempts each collapsed one family while
breaking another. Reading the raw rows off both live databases instead of reasoning
about them, the divide is two-dimensional — **which stream built the schema**,
crossed with which renderer prints it:

```
                       audited stream                 compact baseline
pg_get_constraintdef   (ARRAY['a'::varchar])::text[]  ARRAY[('a'::varchar)::text]
pg_get_indexdef        (ARRAY['a'::varchar])::text[]  ARRAY[('a'::varchar)::text]
pg_get_viewdef          ARRAY['a'::varchar]::text[]   ARRAY['a'::varchar::text]
```

The renderers do not in fact need different rules. The 212 constraint and 24 index
rows were failing on a **bug in the canonicalisation itself**: its pattern opened
with an unconditional `\(?`, which ate the `(` of `ANY (ARRAY[...])` whenever no
whole-array cast followed and never restored it. The two sides differed by one
unbalanced bracket, not by anything in the schema. Consuming that paren only
together with the `)::text[]` that required it collapses constraints, indexes and
views at once — 236 rows to zero, no allowlist entry added.

The measurement also surfaced something the skip had been hiding: the fixture was
comparing the audited stream against **the whole migrations directory**, so
migration 9 — the first post-baseline repair, and legitimate forward evolution —
showed up as four divergent rows. The equivalence claim is about the *frozen
baseline*, versions 1–8, exactly as `migrations/CHECKSUMS.txt` states it. The
compact side is now built from that range, which is also why versions 10 and up
need no maintenance here.

Both anti-vacuity guards are demonstrated. Pointed at the audited stream in place
of the compact one it refuses with "the compact baseline still creates
blockchain_parse_errors". With one element of one CHECK's IN-list changed in value
on one side, the `constraints` probe reports it — the two rows printing in the
identical canonical spelling and differing only on the mutated value, which is the
evidence that the canonicalisation erases renderers and not content.

## Step 9, the finding: the squash silently dropped 64 rollback refusals

Triaging the tests turned up something the tests were the only witness to.

The audited stream carried **64** separate `cannot downgrade migration N while X
evidence exists` refusals, spread across its down migrations — one per feature,
protecting sweep sessions, fee reservations, ledger postings, reorg cases, webhook
deliveries, durable API keys and the rest. Squashing rewrites every down as a
generated drop, so **all 64 disappeared, and nothing replaced them**. `migrate down 1`
on a funded database would have dropped every trigger, CHECK and view enforcing the
money invariants, then the tables, without a word.

Both numbers here count occurrences in the `*.down.sql` files at tag
`legacy-migration-baseline-v0`, which is frozen, so both stay reproducible
forever. Written out because a verifier spent a round failing to rederive 64 and
could only reach 35 — `cannot downgrade` is the largest of three refusal verbs,
not the only one, and the italicised message above is one representative of the
family rather than the literal to grep:

```sh
git ls-tree -r --name-only legacy-migration-baseline-v0 -- application/backend/migrations \
  | grep down.sql | while read -r f; do git show "legacy-migration-baseline-v0:$f"; done > /tmp/downs.sql
grep -c 'cannot downgrade'      /tmp/downs.sql   # 35
grep -c 'refusing to downgrade' /tmp/downs.sql   # 24
grep -c 'refusing to drop'      /tmp/downs.sql   #  5  -> 64
grep -c 'must run as fiatless_schema_owner' /tmp/downs.sql   # 48
```

What made it easy to miss: the *other* class of guard survived cleanly. All 48
`must run as fiatless_schema_owner` role guards collapsed to 8 — one per compact
version — and every compact down still refuses a non-owner. Half the guard surface
came through the squash intact, which is exactly why the missing half looked fine.

### One guard, not 64

golang-migrate runs downs in strictly descending order, so version 8's down is the
first statement of **any** rollback; nothing below it is reachable without passing it.
Version 8 is also where the danger begins — it drops the protection while leaving the
tables full. So the replacement is a single guard there.

**That is no longer true.** Two forward repairs have landed since this was written.
Every applied migration is frozen and cannot be edited, so neither repair could
remove the guard from version 8's down when it stopped being the head — a second
copy was added to version 9's down, then a third to version 10's. All three now
carry it; the copy on version 8 (and, since the second repair, the one on version 9)
is dead weight that `migrate down 1` never reaches, because the head's down runs
first and version 10 is the head today. `scripts/migrations/prove-evidence-guard.sh:12-15`
reads the head from the migrations directory rather than pinning a version number,
for exactly this reason — a proof that had hardcoded 8 would have gone on passing
while testing a rollback nothing can still reach. There is one *reachable* guard at any
moment, but not one *guard*: the next forward repair must carry its own copy again,
the same deliberate act version 9 and version 10 already performed.

The rule is **emptiness, not a feature flag**: a database with no rows tears down
freely, one holding anything at all refuses and names the table. That is strictly
wider than the 64 it replaces, each of which guarded only its own feature's tables,
and it cannot be escaped by a table added later because it enumerates from `pg_class`
rather than from a list. The one seeded row is excluded by id *and* provenance marker,
and `SEED_UP` is asserted to still contain both — if they drift, the guard would start
refusing every rollback, including the ones `prove-reversible.sh` performs.

What is deliberately given up: the old guards permitted tearing down a feature you had
never used, while this one refuses if *anything* in the database has rows. Strictly
more refusing, so no safety is lost — but it is less flexible, and that is a trade
made knowingly rather than by accident.

### The session lock came back, earlier than it was

`rollback_lock_order_test.go` — which the triage marked *keep* — failed on the
generated stream through its own anti-vacuity guard: *"no down migration locks a sweep
relation; this test would pass vacuously"*. It was right. Version 8 drops triggers and
constraints across every sweep table, which is precisely the rollback shape migrations
71 and 72 wrote the sessions-first rule for.

It is taken **before** the evidence guard, not after. The guard decides whether
anything is at stake by reading every table; without the lock already held a writer
could commit a row between that read and the DROPs below it, and the guard would have
cleared a rollback of a database that is no longer empty. That is also what preserves
the property `TestEVMSweepPlanningFoundationDownSerializesWithQueueWriter` asserted:
the refusal is not check-then-drop racy.

### Proven non-vacuous

`scripts/migrations/prove-evidence-guard.sh`, all four outcomes:

| state | `migrate down 1` |
|---|---|
| fresh install (seeded project only) | **succeeds** |
| an operator's own `projects` row | **refused**, witness `projects` |
| a row in `coins` | **refused**, witness `coins` |
| the rows removed again | **succeeds** |

Cases 1 and 4 stop it being a guard that blocks everything; 2 and 3 stop it being one
that blocks nothing, and they exercise different branches — `projects` goes through the
seeded-row exclusion, everything else through the generic arm. Each refusal is checked
to leave all 140 functions intact, because what a refusal must preserve is the schema,
not the version row.

A first attempt asserted the refusal left `schema_migrations` at the head. It does
not: golang-migrate stamps the target version with `dirty=true` *before* running the
file and only clears it on success, so a refused rollback reads as "the head minus one,
dirty" while the schema is still wholly at the head. Every one of the 64 audited
refusals behaved the same way. The assertion now checks what actually matters.

Both ends are named relatively on purpose. This paragraph spelled them as literals
until 2026-08-15, which was observed truth when it was written and false once a repair
landed above the baseline — a *present-tense* claim about a moving quantity, in the
section that certifies the proof is not vacuous.

## Step 9: the test triage

The migration-number-coupled tests, triaged against the rule below. This
sentence used to open with a total. It is gone because it never agreed with the
table underneath it: the three verdicts sum to twenty-seven, the total claimed
thirty-two, and the five-test difference was never accounted for in either
direction. The table is the record; a partition that does not equal its whole is
a gap, not a rounding.

> For each, is the property it asserts still asserted somewhere against the live
> schema? If yes, the test is obsolete and its mechanism is gone. If no, the property
> must be re-asserted against the baseline **before** the test goes.

| verdict | n | meaning |
|---|---|---|
| remove | 5 | property already asserted against the live schema elsewhere |
| rewrite | 18 | property is real and asserted *nowhere else* — must be re-asserted first |
| keep | 4 | not actually coupled, or still meaningful |

Five "already covered elsewhere" claims were **refuted** on inspection and moved into
*rewrite* rather than being deleted on a bad claim. That is the difference between the
rule being applied and the rule being recited.

Of the 18: some are down-refusal tests whose property the single evidence guard above
now subsumes; some are round-trip tests whose surviving half is a schema-shape
assertion that needs no version boundary; the rest are one-offs. "What each verdict
became" below is the enumeration — it, not a partition stated here, is what says which
test went which way.

### What each verdict became

**Removed (5).** Each spot-checked before deletion rather than taken on the triage's
word. `TestLegacyEVMSweepMigrationFailsClosed` is the worked example: its property is
that EVM sweeping is off unless explicitly enabled, and the baseline states that twice
over — `sweep_enabled boolean DEFAULT false NOT NULL` plus
`ck_chain_asset_states_capabilities`, which forces every capability false unless the
asset is active. That CHECK is stronger than the test was, and the triage had not
mentioned it.

**Rewritten (18).** The mechanical part was uniform: each round-trip read
`NewPostgresDB → ApplyDown(N) → assert absent → ApplyUp(N) → assert present`, and only
the second half survives a squash. Cutting the block between the two calls leaves
exactly the live-schema assertion, which is what most of them needed.

Four needed real work rather than a cut:

- **`chain_event_foundation`** seeded legacy `tokens` rows on the old schema and
  checked the migration derived `chain_assets` from them. The table still exists but is
  empty on every fresh install and nothing converts it, so the bootstrap has no
  referent. Removed.
- **`outbound_execution_prerequisites`** looked like the same case but was not. Its
  backfill is dead, yet the property underneath — one chain transaction carrying both a
  deposit and a withdrawal role — is live, and the setup no longer needs a version
  boundary because `project_chain_transactions_role_mirror` produces the same rows a
  trigger at a time. Rewritten, not removed.
- **`xrpl_signed_send_is_provably_absent`** was the case the triage rule exists for. It
  was asserted in exactly ONE place, inside the pinned-upgrade test that had to go, and
  it is a money property: the XRPL lane consults it before signing again, so a vacuous
  TRUE would license a double send. Re-asserted first, as
  `TestTheXRPLAbsenceProofIsCallableByRuntimeAndNotVacuous`, and confirmed green against
  the compact baseline **before** its host was deleted.
- **The ten down-refusal tests** collapsed into two, matching the one guard that
  replaced their 64: `TestTheBaselineTeardownRefusesToDestroyMoneyEvidence` and
  `TestTheBaselineTeardownDoesNotRaceALiveQueueWriter`.

**Renamed (28).** A test called `...MigrationRoundTrip` that no longer rolls anything
back is a false label, which is the thing this plan is most concerned with. They now
say what they assert — `TestTheOutboundSafetySchemaIsInstalled` and so on.

### Two vacuity traps found while sweeping the rest

`verify-production-contract.sh` mutates a sandbox and requires each mutation to make
the verifier fail. Its PC1 case appended to `1_create_tables.up.sql`, which the squash
removed — and `>>` **creates** a missing file rather than failing, so the mutation
would still have "applied", the verifier would still have failed, and it would have
been failing as the *next* case (a migration with no manifest entry). In-place-edit
detection would have gone untested behind a green line. It now names a file that
exists and asserts the file exists first. Every mutation produces its expected
failure — `--self-test` counts them at runtime and prints the total, so the
number lives in the script's output rather than in this sentence. (It read
"All 19 mutations" from 2026-07-30 until 2026-08-15, true when written and
wrong from the moment the array grew to 24.)

`rollback_lock_order_test.go` caught the missing session lock through its own
`checked == 0` guard, described above.

### Source comments were deliberately not rewritten — above the boundary only

About 170 comments in the Go source explain a decision by naming the pre-v1 migration
that established the rule. The waiver used to read "those numbers no longer resolve to
a file", which is true for the pre-v1 stream's tail — it ran through version 112 — and
**false for its first ten**: the squash re-used versions 1-10 for this compact
baseline, so a number in that range still resolves, to a live file that is almost never
the one the comment means.

So the waiver is scoped to what it can honestly cover, matching
`migrations/CHECKSUMS.txt`:

* A number **at or above the next free version** dangles. It is left alone: the
  rationale is still exactly right, and renumbering a dead reference into another dead
  reference would improve nothing. Read it as history — the migration that INTRODUCED
  the rule is at tag `legacy-migration-baseline-v0`, the rule itself is in this
  directory, in whichever version owns that object.
* A number **at or below the highest live version** is a bug, not history. It sends a
  reader confidently to the WRONG migration, which is worse than a dead link, and it is
  corrected the day it is found.

The boundary is derived from disk, not hardcoded, and it moves every time a migration
lands. `TestInRangeMigrationReferencesArePinned` in `internal/schemaupgrade` enforces
the second bullet: every in-range reference in the repository is pinned to a
checked-in list with the reason it is correct, so a new one fails until somebody adds
it deliberately.

## Step 10: the swap

`application/backend/migrations` now holds 20 files — the 16-file compact baseline plus
the two repairs landed since (versions 9 and 10) — and a rewritten `CHECKSUMS.txt`. The
audited 162 are preserved at tag `legacy-migration-baseline-v0`.

The shipped files are the **fixpoint** form: `dump(install(baseline))` is byte-identical
to the dump the baseline was generated from, so re-running the generator produces no
churn. Getting there took one extra generation — partitioning the audited dump directly
yields `(ARRAY[...])::text[]`, which PostgreSQL re-normalises to a per-element cast when
parsed back, so the first generation is not its own fixed point even though it installs
the identical schema.

Reproducible with:

```
scripts/migrations/build-schema.sh  <migrations-dir> <out.sql> <tag>
python3 scripts/migrations/partition.py <that-dump> <out-dir>
scripts/migrations/prove-reversible.sh     <out-dir>
scripts/migrations/prove-evidence-guard.sh <out-dir>
```

The local volume `local_fiatless_db_data` still does not exist, so there is nothing to
recreate; the next `docker compose up` builds it from the committed stream, which is
now the baseline.

## Step 11: the compact stream under the real contracts

| requirement | evidence |
|---|---|
| fresh schema | the full backend suite against the committed baseline |
| production migration image | `prove-reversible.sh`, which uses `migrate/migrate:v4.18.3` with `-path`/`-database` — the same image and CLI contract `application/deploy/production/compose.yml` gives its migrate job |
| runtime/admin role boundary | `TestTheLeastPrivilegeRoleBoundaryIsInstalled`, `TestNoRoleInheritsPrivilegeOnFutureObjects`, and the four-role bootstrap every harness runs |
| restore | `internal/release/restore_contract_test.go`, green |
| readiness | unaffected by construction — see below |
| rollback | `prove-reversible.sh` (4/4 phases) and `prove-evidence-guard.sh` (4/4 cases), both run against `application/backend/migrations` itself, not a scratch copy |

**Readiness needed no version work at the time, but this claim has since expired and is
kept here with its correction rather than quietly rewritten.** As written for G0,
`internal/server/readiness.go` asked two things: whether the migration stream is
`dirty`, and whether a handful of named relations and columns exist. Neither mentioned
a version number, so a squash could not break it.

**That is no longer true.** G8 item 3 made readiness derive the expected schema head from
migration source embedded in the binary and reject a database that is older, newer or
dirty (`readiness.go`, `schemahead.Version`). A squash *would* now change what readiness
expects. The conclusion for G0 still holds — the compact baseline and the audited stream
record the same head — but it holds by argument now, not by construction, and anyone
squashing again must re-derive it rather than cite this paragraph.

An independent verifier also found this dimension was *argued* here rather than observed:
the claim rested on the local volume not existing. Observed from a deleted volume, the
stack did not come up — the runtime role had no SELECT on `schema_migrations`, so
readiness served 503 forever. That defect is older than G0 (the audited stream lacks the
grant too) and is tracked as G8 item 13.

**That is no longer true.** Migration 10 granted `fiatless_runtime` SELECT on
`schema_migrations`. A verifier booted the real local compose from a fresh volume and
observed `GET /readyz` → HTTP 200, `{"status":"ready"}`.

Its four capability probes DID carry
migration numbers in their operator-facing labels — "migration 89 persistent task
health" — and those were renamed to describe the capability instead. Unlike the source
comments, these strings are printed to an operator diagnosing an outage, and sending
someone to look for a migration that no longer exists is a real cost.

One consequence worth stating: a refused rollback leaves `schema_migrations` dirty
(golang-migrate stamps the target before running), so readiness will report the
stream dirty until an operator resolves it. That is correct — the schema is intact
but the recorded version is not what it says — and it is the same behaviour the 64
audited refusals produced.

## Step 12: frozen

The baseline is frozen at versions 1-8. Versions 9 and 10 are repairs on top of it and
are already taken, so the next repair begins at version 11 — stated in
`migrations/CHECKSUMS.txt` next to the rule it follows from, as the next free number
rather than as a rule that ages out of date.

## Known flake, not a regression

`TestEVMSweepNativePlanningExpiresSlowAndRetainedFeeQuotes/retained_replay` failed once
in a loaded full-suite run and passes 3/3 in isolation. It plans against a wall-clock
freshness deadline (`MinimumProviderQuoteMaxAge`), so when fixture setup is slow enough
the evidence expires before the first plan is written. Pre-existing and unrelated to the
squash — recorded here rather than left as an unexplained red line in a gate log.
