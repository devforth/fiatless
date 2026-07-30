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
| triggers | 144 |
| indexes (incl. unique) | 143 |
| constraints added | 442 |
| grants | 588 |
| comments | 62 |
| extensions, sequences, custom types | 0 |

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
3. Searching for the GORM MODEL name killed a fifth: `blockchain_parses` is used
   through `repositories.BlockchainParse` in `internal/tasks/ethereum/blocks.go`
   and `internal/tasks/bitcoin/blocks.go`. **The table name never appears as a
   literal anywhere**, because GORM infers it from the struct.

So the authoritative question is not "does this string appear" but "is there a
model, a raw query, or a non-Go consumer". A squash driven by pass 1 would have
dropped five live tables, two of them behind the admin console where the failure
would surface as a broken page rather than a test.

**Result so far: exactly one solid candidate.** `blockchain_parse_errors` has no
model, no caller, and no reference of any kind outside the migrations that create
it (1, 3 and 24). Nothing else on the list survives scrutiny as obsolete.

**`blockchain_parses` — RESOLVED, it is live.** Referenced-by-dead-code and
referenced-by-live-code look identical to every search above, so the chain was
traced to app composition:

- `internal/app/app.go:120` constructs the legacy `tasks.NewTaskFactory()`.
- `internal/app/chains/evm.go:376` puts `CreateEVMBlocksTask` in EVM's `Tasks()`.
- `internal/app/chains/tron.go:579` does the same with `CreateTronBlocksTask`.
- `internal/app/chains/solana.go:628` with `CreateSolanaTransactionsTask`.

Those are scheduled task lists, so the table is written in production on three
families. It stays. (`CreateBitcoinBlocksTask` and `CreateSolanaBlocksTask` have no
caller, but the table is shared, so that changes nothing for the schema.)

Worth noting for a later unit, not for G0: these pre-canonical block tasks run
BESIDE the canonical scanner. That duplication is pre-existing and out of scope
here — G0 reproduces the schema faithfully, it does not decide which lanes should
exist.

**Final obsolete set: one table.** `blockchain_parse_errors`, and nothing else on
the 91.

## Steps 4-6: the eight versions, and their reversibility

`scripts/migrations/partition.py` derives the stream from the audited dump. It is a
PARTITION, not a rewrite: every one of the 1,648 object blocks is routed to exactly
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
project `00000000-0000-0000-0000-000000000001` that migration 6 inserts, which makes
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
Pointing it at migration 6 — which the squash removes — would make that guarantee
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
old migration version by number — `TestMigration86RoundTrips`,
`TestBitcoinUTXOMigration41RoundTrip`, `TestIssuedCurrencyMigrationsRoundTrip`,
`TestDatabaseRoleBoundaryMigration24IsStickyAndRepeatable`,
`TestPinnedHistoricalUpgradeMatchesFreshInstall`, and so on. Those versions do not
exist in a squashed stream, so they fail by construction rather than by defect.

So the behavioural verdict is: **every behavioural test that is not pinned to an old
migration number passes against the compact schema.** The 54 are step 9's work list,
enumerated in the commit that records this.

## Step 9: started, and one part is honestly incomplete

`internal/schemaupgrade/compact_baseline_test.go` is the fixture step 9 asks for:
replay the audited stream from tag `legacy-migration-baseline-v0` and require a fresh
install of the compact baseline to be catalog-identical to it, with the declared
differences named individually rather than filtered by a blanket rule.

Its anti-vacuity guard works and was demonstrated: run against the *committed*
(still audited) stream it refuses with "the compact baseline still creates
blockchain_parse_errors", because both databases would then be the same schema and
the comparison would be measuring one database twice.

**It is currently skipped, with the reason in the code.** The equivalence it asserts
is already proven — by `build-schema.sh` and the diff above, with the fixpoint
control. What is unfinished is this fixture's *instrument*: `catalogProbes` render a
text IN-list in at least two mutually incompatible spellings.

```
pg_get_constraintdef : (ARRAY['a'::varchar, ...])::text[]   ('a'::varchar)::text
pg_get_viewdef       :  ARRAY['a'::varchar, ...]::text[]     'a'::varchar::text
```

Three canonicalisation attempts each collapsed one family and broke another:
targeting pg_dump's spelling left 4 view rows differing; targeting the view spelling
broke 212 constraint rows and newly broke 24 index rows; dropping the cast decoration
entirely fixed the views and still leaves constraints and indexes. Widening further
would begin hiding real differences, which is the one thing this fixture must not do.

The remaining work is to compare through pg_dump here too — the instrument the
property was actually proven with — rather than to keep normalising spellings of it.

## What step 9 still has to do

The 54 failing tests from step 8 are all one class and are enumerated in the commit
for `ff6af3d`. Each applies or rolls back a specific old migration version by number,
so none can survive a squash. The triage rule, before any is removed:

> For each, is the property it asserts still asserted somewhere against the live
> schema? If yes, the test is obsolete and its mechanism is gone. If no, the property
> must be re-asserted against the baseline **before** the test goes.

The equivalence fixture above is what makes most of them redundant rather than merely
deleted, which is why it comes first.

Also outstanding in step 9: readiness and restore checks, Compose files and runbooks,
release-verifier mutations, and the source comments that name old migration numbers.

## The migrations directory has NOT been swapped

Everything to this point is derived and verified out of tree. `application/backend/
migrations` still holds the audited 162 files, the gate is green against them, and the
compact stream is reproducible with:

```
python3 scripts/migrations/partition.py <audited-dump> <out-dir>
```

The swap is deliberately last, after step 9's test work, so the tree is never left in
a state where the committed stream and the committed tests disagree.
