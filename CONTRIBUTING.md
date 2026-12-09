# Contributing

Backend tests run in three tiers, each from `application/backend`. Every job in
`.github/workflows/ci.yml` gates a push and a pull request; a release also
needs the Budget and Security workflows green
([Where each check runs](#where-each-check-runs)).

- `go test -short ./...` needs neither Docker nor PostgreSQL: every test that
  needs a database skips, the rest run.
- The ordinary suite: `go test -p 8 -count=1 $(../../.github/ci/test-shard.sh 0 1)`
  starts the longest packages first, as go test starts them in the order
  given. On a 16-core host on 2026-11-25 it took 7 minutes, as long as its
  longest package, `internal/repositories` (`./...` took 21 before the tests ran
  in parallel, 9 after).
  CI runs it in four shards balanced by `.github/ci/test-weights.txt`; refresh
  the weights as `test-shard.sh` says once package times move.
- The budget tests below, alone and one at a time, as the Budget workflow
  (`.github/workflows/budget.yml`) runs them nightly and on demand.

A database test calls `t.Parallel()` first unless it changes process-wide state
(`t.Setenv`, `slog.SetDefault`, `tasks.UseHeartbeats`, a package variable,
`testutil.StartOwnPostgres`) or must beat a lease, quote or run window that a
loaded host can overrun. The repository-wide checks (family literal pins,
refusal pins, the race manifest, grants) live in
`application/backend/internal/guards`.

Locally, suites can share one PostgreSQL instead of starting a container per
test package (each container start or stop changes the host's network
interfaces, and a browser cancels the page loads in flight):
`scripts/test-postgres.sh start`, then `eval "$(scripts/test-postgres.sh env)"`
before `go test`. Several worktrees may use it at once;
`scripts/test-postgres.sh stop` removes it with every database on it. Tests
that need a server to themselves call `testutil.StartOwnPostgres`. CI sets
nothing and keeps a container per package. Each of these servers runs
`testutil.PostgresImage`, a PostgreSQL release pinned by digest, and so does
every script and CI job that starts one; the demo stack is pinned by digest
too (`TestEveryPostgresPinIsTheTestServers`). A running shared server keeps the
release it started with, so once the pin moves, `start` and every suite refuse
it until it is stopped and started again with no suite using it.

A test whose verdict is a wall-clock budget (a lease, a run, a scrape), or that
seeds attacker-scale data, calls `testutil.Budget(t)` as its first statement:
its result depends on the host's load, so the ordinary suite skips it.
`.github/ci/budget-tests.sh` runs every such test alone, one at a time with
`FIATLESS_BUDGET_TESTS=1`, as the Budget workflow does; run it on a quiet host
before you call a change to code they measure done, and give a new test of
either kind the same first line. A logic test that only needs time to pass,
or a time-boxed loop to last, takes a clock it controls instead (as the lane
bursts' `tasks.BurstNow` does) and stays in the ordinary suite.

The docs site's `api/`, `webhooks/events/` and
`operate/reference/{alerts,cli,http,settings}.md` are written by
`.vitepress/gen.mjs` from the contracts and committed, so a page read on GitHub
is the page the site serves. After changing `application/backend/api/*`,
`application/deploy/alert-rules.yml` or
`application/deploy/production/production.env.reference`, run `npm run gen` in
`application/frontend/docs-site` and commit what it writes; `npm test` there
fails until you do.

Every 2xx answer of every operation in `fiatless-v1.yaml` and
`fiatless-operator.yaml`, and every event in `fiatless-v1-webhooks.yaml`,
carries an example its schema takes, taken from a real answer with its random
ids replaced by the examples' story: an id names the same network, asset,
customer address, payout or transaction, with the same code, network and
`external_id`, wherever it appears. `TestDocsExamples` checks both.

## Where each check runs

- `.github/workflows/ci.yml` runs on every push to `main` and every pull
  request, and holds only what the commit decides: builds, tests, lints,
  contracts and the secret scan. Trivy prints the images' known
  vulnerabilities there and fails nothing.
- `.github/workflows/security.yml` holds what an advisory database decides:
  npm audit of the console, of the docs site and of the SPA trees the admin
  image ships, Trivy's CRITICAL gate on both images, and govulncheck. It runs
  daily, by hand, on a push to `main` that changes a `package-lock.json`,
  `go.mod`, `go.sum`, a Dockerfile or the SPA's pins (`spaBundle.ts`), and
  from a release. A new advisory turns it red with no commit at all, so a red
  run on `main` is fixed by a dependency bump to the patched release, not by a
  code change. `internal/guards` fails when one of these checks leaves it or
  gates `ci.yml` again.
- `.github/workflows/dependency-review.yml` runs on every pull request and
  fails only when the pull request itself adds a runtime dependency with a
  high or critical advisory.
- `.github/workflows/budget.yml` runs the budget tests nightly, by hand and
  from a release.
- `.github/workflows/release.yml` runs on a version tag `vMAJOR.MINOR.PATCH`
  and by hand: every job of `ci.yml`, `security.yml` and `budget.yml`, then
  the image built for linux/amd64 and linux/arm64, each started and scanned on
  a runner of its own platform; a tag publishes it on Docker Hub with each
  platform's SBOM and provenance and an attestation of the index, a run by
  hand publishes nothing.
- Dependabot security updates, CodeQL's default setup, secret scanning with
  push protection and private vulnerability reporting are repository
  settings, not files here. A CodeQL workflow file would conflict with the
  default setup.

GitHub mails a failed scheduled run of `security.yml` only to the person who
last changed its `cron` line (at first, whoever added the workflow), and a
failed push run to whoever pushed. Whoever answers for security makes that
edit, so the mail reaches them. On a public repository GitHub stops the
schedule after 60 days without activity; whoever turns it back on gets the
mails from then on.

## Family rules in shared money code

A rule for one family (EVM, Tron, Bitcoin, Solana or XRPL) enters shared money
code only through a named dispatch point: an `outbound.Lane` field or hook, a
per-family SQL function called by name, or a capability value such as the hold
purpose `account_rent`. Shared code is any production Go file, or SQL function,
not named after one family. A read-side mirror of a money fence, such as a
balance's `spendable` or a payout's `waiting_reason`, calls the fence's own SQL,
never a copy of it.

The tests in
`application/backend/internal/guards/family_literal_ratchet_test.go` pin
how many family, namespace, protocol, chain-code, asset-standard and stream
literals each shared Go file and each shared SQL function holds, and the two
keys only one family writes: a UTXO decoder's `'in:'` effect key and an XRPL
`'issuer'`. A new literal fails them until it is pinned there; name every one
you add, and the dispatch point it goes through, in your lane report. When a
count falls, lower its pin. A file named after one family inside a shared
package, such as a door in `internal/ops`, is listed there by name with its
count too.

## A withdrawal's kind

A payout, a sweep and a gas top-up share `withdrawals`, and only a payout is a
merchant's. A statement that reads or writes the table decides its kind: a
merchant's reader (the public API, the console's payout lists and badges, a
payout webhook) names `kind = 'payout'`, a total labels the kind, and a lane
reads its own row by its lease. The tests in
`application/backend/internal/guards/withdrawal_kinds_test.go` pin each such
statement, the console's too, and each outbox writer, per file: a new one fails
until it decides and its pin says how.

## Refusals Go acts on

A database refusal that Go branches on carries a name:
`RAISE EXCEPTION '...' USING ERRCODE = '...', CONSTRAINT = '<name>'`, and Go
matches `pgconn.PgError.ConstraintName` with the SQLSTATE, never the message.
Messages are for people and may be reworded; names are the contract, so a
rename or a squash keeps them. The reservation guards raise
`reservation_needs_healthy_checkpoint` and `reservation_within_posted_balance`.

## The schema

`fiatless migrate` builds the schema from `application/backend/migrations`, as the schema owner: a deploy runs it
as its migrate job, and the suite's template is built by it too. Like the api, it connects only with
`sslmode=verify-full` or over a unix socket. It refuses a server older than PostgreSQL 19 before it applies anything,
and the api refuses one at its start (`migrate.ServerFloor`, SQLSTATE `0A000`); the baseline's own check still says
18, as it was applied. The directory has two layers.

- **Versioned migrations** hold the tables, columns, indexes, constraints, grants and data:
  `<version>_<name>.up.sql` and its `.down.sql`. Version 208 is the v1 baseline. An applied version never
  changes, so a change is a new migration at the version `CHECKSUMS.txt` names, with both files' lines added
  there and the NEXT line moved in the same commit; `TestMigrationChecksumsAreFrozen` and the release contract
  fail otherwise. A down keeps the baseline's evidence guard, so a rollback refuses while the database holds
  money evidence. A string column is `text`, with a `ck_<table>_<column>_length` CHECK where a person types it,
  and a time is `timestamptz`; a CHECK is named `ck_<table>_<rule>` and a foreign key `fk_<table>_<target>`, so
  a refusal says which rule it broke. `internal/guards` fails on a varchar, a naive or sized time, or a name
  PostgreSQL chose.
- **Definitions** hold every function and view, one file each, named for the object in lower case:
  `definitions/functions/<name>.sql` (every overload of the name, then every trigger that runs it) and
  `definitions/views/<name>.sql`. After the versioned step, `fiatless migrate` applies each definition whose file
  changed or whose object or one of its triggers is gone, functions first, each file in one transaction, and drops
  one no longer shipped, its triggers with it; `schema_definitions` records what it applied. A file holds no
  transaction control, a function or view is `CREATE OR REPLACE` and a trigger `CREATE OR REPLACE TRIGGER`, so a
  changed file replaces its trigger in place; a constraint trigger, which PostgreSQL cannot replace, is dropped on
  the line before its `CREATE` (definitions/README.md, "Triggers"). The api compares `schema_definitions` with the
  definitions it ships, name and checksum: one missing or of another text fails `/readyz` and refuses the api's
  start, naming it, unless the schema's version is newer than the api's (a rollback, whose newer definitions serve
  it); one it does not ship is named and allowed. Grants and comments on the object belong in its file: before a
  changed function or view file runs, `fiatless migrate` clears the ones an earlier file gave it, as
  `CREATE OR REPLACE` would keep them.

Each function, view and trigger opens with a header of three fields, `-- Rule:`, `-- Mechanism:` and
`-- Without it:`, and its `COMMENT ON` carries the same text into the catalog, so `\df+` shows it. Every function
sets `search_path TO 'pg_catalog', 'public'` and names the schema's tables, views and functions `public.<name>`, and
a body is quoted `$$`. `application/backend/migrations/definitions/README.md` lists the mechanisms a header names,
the verbs a function's name starts with, the planner settings some functions carry and why, and the schema's known
design debt; `internal/guards` fails on a missing or mismatched header, another search path or an unqualified name.

Put a rule in a trigger only where Go cannot hold it: against a race between writers, or against a second writer,
such as the console, psql or the previous release's binary running beside the new schema during a deploy.
Everything else is Go, with a test.

To change a function, view or trigger, edit its file; a trigger's is its function's, and deleting a trigger there
drops it. The previous release's binary runs beside the new schema until the deploy ends, so a changed definition
must still serve it: a column lands in a migration before a definition reads it, and a function whose signature
changes drops its old signature in its own file, since `CREATE OR REPLACE` with new arguments makes a second
function.

`scripts/migrations/prove-reversible.sh application/backend/migrations` proves the versioned layer: a fresh up,
a full down, an up again and a down and up of the last version, each compared by `pg_dump`. Given the previous
release's directory (`git archive <tag> application/backend/migrations`) as a second argument and its `fiatless`
binary as a third, it also rolls back to that release, applies its definitions with its binary, as a rollback runs
its image's, and compares with a fresh install of it. Answer a question about the schema from `pg_catalog` on a
database `fiatless migrate` built, never from the files.
