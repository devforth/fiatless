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

**Open:** whether any Fiatless database is non-local (on a server), and whether
`local_mugano_fiatless_*` is anything other than a throwaway dev stack. That pair
is named differently from the local compose stack, so it is flagged rather than
assumed disposable.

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
