# Contributing

How to build, run and test Fiatless on your machine, the rules its money code follows, the checks that hold those
rules, and how to send a change. [ARCHITECTURE.md](ARCHITECTURE.md) maps the code; [AGENTS.md](AGENTS.md) is the short
form for coding agents. Report a vulnerability privately, as [SECURITY.md](.github/SECURITY.md) says, never in an
issue.

## What you need

| Tool | Version | For |
|---|---|---|
| Go | the one `application/backend/go.mod` names; the `go` command fetches it | the backend |
| Docker, with Compose v2 | Engine 28.0.0 and Compose 2.40.3 or later, as the release contract checks | the database tests, the image and the demo stack |
| Node.js and npm | the ones `.nvmrc` and `packageManager` name in `application/frontend/admin-app` and `application/frontend/docs-site` | the console and the docs site |
| Python 3 | any supported release | the docs site's Python signature example |
| bash and jq | | the release contract |
| protoc and its Go plugins | the ones `application/backend/gen-proto.sh` names | only to regenerate the Tron protos |

`make help` lists a target for each check below; each runs what CI runs.

## Run it

`make image` builds the one image from this checkout, and the [README](README.md#quick-start)'s quick start runs it.
For work on Fiatless itself, `make up` runs the demo stack: every part built from this checkout, on testnet only and
with fixed demo credentials, so keep it on your machine. The [API quickstart](application/frontend/docs-site/quickstart.md)
then creates an address, takes a payment and sends a payout.

## Tests

Backend tests run in three tiers, each from `application/backend`. Every job in `.github/workflows/ci.yml` gates a push
and a pull request; a release also needs the Budget and Security workflows green
([Where each check runs](#where-each-check-runs)).

- `make test-short` (`go test -short ./...`) needs neither Docker nor PostgreSQL: every test that needs a database
  skips, the rest run. It took about 2 minutes on a busy 16-core host on 2026-12-09.
- `make test`, the ordinary suite: `go test -p 8 -count=1 $(../../.github/ci/test-shard.sh 0 1)` starts the longest
  packages first, as go test starts them in the order given. On a 16-core host on 2026-12-10 the whole suite took
  about 4 minutes at `-p 8`; its longest package is `internal/app`. CI runs it in four shards balanced by
  `.github/ci/test-weights.txt`; refresh the weights as `test-shard.sh` says once package times move.
- `make test-budget`: the budget tests below, alone and one at a time, as the Budget workflow
  (`.github/workflows/budget.yml`) runs them nightly and on demand.

A database test calls `t.Parallel()` first unless it changes process-wide state (`t.Setenv`, `slog.SetDefault`,
`tasks.UseHeartbeats`, a package variable, `testutil.StartOwnPostgres`) or must beat a lease, quote or run window that
a loaded host can overrun.

A test lives in the package it exercises. Tests of the schema's own rules (constraints, triggers, views, kept totals
and grants) live in `internal/schemarules`. A fixture that tests of several packages share lives in `internal/testutil`,
or, when it needs a package whose own tests import `testutil`, in that package's `<package>test` directory, as
`internal/repositories/repositoriestest` does.

Locally, suites can share one PostgreSQL instead of starting a container per test package (each container start or
stop changes the host's network interfaces, and a browser cancels the page loads in flight):
`scripts/test-postgres.sh start`, then `eval "$(scripts/test-postgres.sh env)"` before `go test`. Several worktrees may
use it at once; `scripts/test-postgres.sh stop` removes it with every database on it. Tests that need a server to
themselves call `testutil.StartOwnPostgres`. CI sets nothing and keeps a container per package. Each of these servers
runs `testutil.PostgresImage`, a PostgreSQL release pinned by digest, and so does every script and CI job that starts
one; the demo stack is pinned by digest too (`TestEveryPostgresPinIsTheTestServers`). A running shared server keeps the
release it started with, so once the pin moves, `start` and every suite refuse it until it is stopped and started
again with no suite using it.

A test whose verdict is a wall-clock budget (a lease, a run, a scrape), or that seeds attacker-scale data, calls
`testutil.Budget(t)` as its first statement: its result depends on the host's load, so the ordinary suite skips it.
`.github/ci/budget-tests.sh` runs every such test alone, one at a time with `FIATLESS_BUDGET_TESTS=1`, as the Budget
workflow does; run it on a quiet host before you call a change to code they measure done, and give a new test of
either kind the same first line. A logic test that only needs time to pass, or a time-boxed loop to last, takes a clock
it controls instead (as the lane bursts' `tasks.BurstNow` does) and stays in the ordinary suite.

`make console` runs CI's `admin` job in `application/frontend/admin-app`: `npm ci`, `npm run lint` (Prettier, then
ESLint), `npm run typecheck`, `npm test` and `npm run bundle`. CI's `console-e2e` job runs its four end-to-end scripts
(`npm run e2e:database`, `npm run e2e:assistant`) and fails on a skip; the console's
[README](application/frontend/admin-app/README.md#end-to-end-scripts) says what each needs. `make docs` does the same
for the docs site, and fails when a generated page is stale. `make contract` runs the release contract and proves each of its checks can fail.

## Generated files

Some files are written from the code and committed, so a reader on GitHub sees what the code says. A test fails when
one is stale; regenerate it and commit the result.

| File | Written by |
|---|---|
| `application/backend/api/facts.json` | `go test ./internal/repositories -run '^TestDocsFactsMatchTheCode$' -update` |
| `application/backend/api/operator.json` | `go test ./internal/ops -run '^TestOperatorReferenceMatchesTheCode$' -update` |
| The docs site's `api/`, `webhooks/events/`, `operate/reference/{alerts,cli,http,settings}.md` and `openapi.yaml` | `npm run gen` in `application/frontend/docs-site`, after a change to `application/backend/api/*`, `application/deploy/alert-rules.yml` or `application/deploy/production/production.env.reference` |
| `application/frontend/docs-site/operate/reference/metrics.md` | `go test ./internal/server -run '^TestTheMetricsPageListsEveryMetric$' -update` |
| `application/backend/internal/proto/tron` | `make proto`, from the submodule `application/backend/proto/tron` |

Every 2xx answer of every operation in `fiatless-v1.yaml` and `fiatless-operator.yaml`, and every event in
`fiatless-v1-webhooks.yaml`, carries an example its schema takes, taken from a real answer with its random ids
replaced by the examples' story: an id names the same network, asset, customer address, payout or transaction, with
the same code, network and `external_id`, wherever it appears. `TestDocsExamples` checks both.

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

## Family rules in shared money code

A rule for one family (EVM, Tron, Bitcoin, Solana or XRPL) enters shared money code only through a named dispatch
point: an `outbound.Lane` field or hook, a per-family SQL function called by name, or a capability value such as the
hold purpose `account_rent`. Shared code is any production Go file, or SQL function, not named after one family. A
read-side mirror of a money fence, such as a balance's `spendable` or a payout's `waiting_reason`, calls the fence's
own SQL, never a copy of it.

The tests in `application/backend/internal/guards/family_literal_ratchet_test.go` pin how many family, namespace,
protocol, chain-code, asset-standard and stream literals each shared Go file and each shared SQL function holds, and
the two keys only one family writes: a UTXO decoder's `'in:'` effect key and an XRPL `'issuer'`. A new literal fails
them until it is pinned there; name every one you add, and the dispatch point it goes through, in your pull request.
When a count falls, lower its pin. A file named after one family inside a shared package, such as a door in
`internal/ops`, is listed there by name with its count too.

## A withdrawal's kind

A payout, a sweep and a gas top-up share `withdrawals`, and only a payout is a merchant's. A statement that reads or
writes the table decides its kind: a merchant's reader (the public API, the console's payout lists and badges, a
payout webhook) names `kind = 'payout'`, a total labels the kind, and a lane reads its own row by its lease. The tests
in `application/backend/internal/guards/withdrawal_kinds_test.go` pin each such statement, the console's too, and each
outbox writer, per file: a new one fails until it decides and its pin says how.

## Refusals Go acts on

A database refusal that Go branches on carries a name:
`RAISE EXCEPTION '...' USING ERRCODE = '...', CONSTRAINT = '<name>'`, and Go matches `pgconn.PgError.ConstraintName`
with the SQLSTATE, never the message. Messages are for people and may be reworded; names are the contract, so a
rename or a squash keeps them. The reservation guards raise `reservation_needs_healthy_checkpoint` and
`reservation_within_posted_balance`.

## Go

- A constructor validates what it is given, once; a method does not check its receiver, context or dependencies for
  nil again on every call.
- A comment says what the code cannot: one short line, where a reader would otherwise fall into a trap.
- A test names the behaviour it proves as a sentence (`TestMigrationChecksumsAreFrozen`), asserts a refusal by
  its constraint name or sentinel error rather than its wording, and takes a clock it controls unless the database's
  clock is what it tests.
- `gofmt`, `go vet` and `golangci-lint run` are clean (`make lint`). `application/backend/.golangci.yml` names each
  rule it leaves out and why: fix a report, or add the narrowest exclusion with its reason.

## Guards

These tests and scripts hold rules no single package can. Each fails with what to change.

| Check | What it holds | When you change it |
|---|---|---|
| `internal/guards/checksums_test.go` | An applied migration never changes, and `CHECKSUMS.txt` names the next version | Add a migration's two lines and move NEXT, in the same commit |
| `internal/guards/family_literal_ratchet_test.go` | A family rule enters shared code only through a dispatch point | Pin a new literal with its dispatch point; lower a pin that fell |
| `internal/guards/withdrawal_kinds_test.go` | Every statement on `withdrawals` decides its kind | Pin the statement and how it decides |
| `internal/guards/refusal_pin_test.go`, `refusal_budget.txt` | A test of a refusal names what refused, not just that something did | Assert the constraint name or SQLSTATE; the budget file only shrinks |
| `internal/guards/refusal_arm_coverage_test.go` | The refusal branches the suite reaches never fall (`application/backend/scripts/ci/refusal-arms.sh` measures them) | Keep a test that provokes each branch you touch |
| `internal/guards/definition_headers_test.go`, `schema_spelling_test.go`, `null_hole_checks_test.go` | Each definition's header and catalog comment, one search path, qualified names; text and timestamptz; named constraints; no CHECK that passes on NULL | Write the definition and the migration as [The schema](#the-schema) says |
| `internal/guards/schema_column_audit_test.go`, `redundant_index_test.go`, `gorm_tablename_test.go` | Every INSERT a test or a shared fixture writes names real columns; no index repeats another's keys; each model's `TableName` names a real table | Fix the column, drop the index, or point the model at its table |
| `internal/guards/runtime_write_access_test.go`, `invoker_rights_test.go`, `session_identity_test.go`, `role_bootstrap_test.go` | What each database role may read and write | Grant in the migration and name the reason in the test |
| `internal/guards/chainhash_adoption_test.go` | Each family's hash spelling, in Go and in the schema | Spell a new hash column as its family does |
| `internal/guards/sql_value_splice_test.go`, `bounded_response_bodies_test.go` | No value is joined into SQL text; every response a node or provider sends is read with a bound | Bind values; read bodies through the bounded helpers |
| `internal/guards/package_layout_test.go` | Each package's comment opens with its name; a route parses, calls one step and answers, with no new SQL and no key derivation; every tool names the module path `go.mod` declares | Write the package comment; move the query or the key into the `ops` or provisioning step; change the module path everywhere at once |
| `internal/guards/race_manifest_test.go`, `ci_workflows_test.go` | Every concurrent package runs in a CI race step, and each test a race step's `-run` names is in a package the step runs; the advisory scans stay in `security.yml`; in `release.yml` only jobs of the `release` environment read Docker Hub's secrets, and the tag comes before the version on Docker Hub | Add the package to a race step in `ci.yml`; rename or move a raced test there too; keep the release's order and environment ([Releases](#releases)) |
| `internal/guards/console_*_test.go`, `sweep_code_words_test.go` | The console's SQL plans as its role and names real columns; every sweep code has the console's words | Change the console's query or words with the schema |
| `internal/guards/operator_docs_test.go`, `operator_docs_audience_test.go`, `release_notes_test.go` | The operator pages name real settings, commands and schema names, speak to operators, and the releases page names every migration; no tracked file names the old internal rollout | Fix the page, or add another program's name to its `external:` list; name the launch networks or the release |
| `internal/guards/docs_links_test.go`, `private_references_test.go` | Every docs site link in the code, the console, the deploy files and the release config opens a page and its section, and none names a repository doc the site replaced; no file cites a review round, a reviewer, the test bench or a path on someone's machine | Fix the link or its anchor; keep the rule a comment states and drop the reference |
| `internal/guards/gitignore_test.go` | Git ignores every file the docs have you fill with seeds: `.env`, the local stack's and each quick start's `--env-file` | Cover a new seed file in `.gitignore` |
| The generated files above | The committed contracts and pages match the code | Regenerate and commit |
| `TestDocsExamples`, and `TestEveryDocumentedWebhookWasEmitted` under `-tags docscoverage` after a full run with `FIATLESS_WEBHOOK_OBSERVED` | Every example is a real answer its schema takes; every documented event is emitted by some test | Capture the example; test the event |
| `TestAlertRulesFireOnMetricsThisBuildActuallyExports`, and `promtool check rules` and `promtool test rules` over `application/deploy/alert-rules.yml` and its tests in CI | Every alert reads a metric the api exports, and fires as its rule test says | Change the rule, its test and its page together |
| The docs site's `npm test` | Facts and identifiers in prose are real; every relative link resolves and none is root-absolute; every restore is declared before the api serves | Fix the page |
| `scripts/release/verify-production-contract.sh` and its `--self-test` | The production composition's guarantees, and no seed or demo secret in any tracked file or commit | Keep the composition's inputs required; never commit a seed |

## Where each check runs

- `.github/workflows/ci.yml` runs on every push to `main` and every pull request, and holds only what the commit
  decides: builds, tests, lints, contracts and the secret scan. Trivy prints the images' known vulnerabilities there
  and fails nothing.
- `.github/workflows/security.yml` holds what an advisory database decides: npm audit of the console, of the docs site,
  of the release tooling and of the SPA trees the admin image ships, Trivy's CRITICAL gate on both images, and
  govulncheck. It runs daily, by hand, on a push to `main` that changes a `package-lock.json` (the console SPA's pins in
  `admin-app/custom/package-lock.json` among them), `go.mod`, `go.sum` or a Dockerfile, and from a release. A new
  advisory turns it red with no commit at all, so a red run on `main` is fixed by a dependency bump to the patched
  release, not by a code change. `internal/guards` fails when one of these checks leaves it or gates `ci.yml` again.
- `.github/workflows/dependency-review.yml` runs on every pull request and fails only when the pull request itself
  adds a runtime dependency with a high or critical advisory.
- `.github/workflows/budget.yml` runs the budget tests nightly, by hand and from a release.
- `.github/workflows/release.yml` runs on every push to `main` and `rc` and by hand, and releases as
  [Releases](#releases) says: every job of `ci.yml`, `security.yml` and `budget.yml`, then the image built for
  linux/amd64 and linux/arm64, each started and scanned on a runner of its own platform, published on Docker Hub with
  each platform's SBOM and provenance and an attestation of the index. A push with nothing to release runs nothing
  else, and a run by hand builds and checks the same and publishes nothing. What an operator checks before real money
  is the docs' [launch checklist](application/frontend/docs-site/operate/install/launch-checklist.md).
- Dependabot security updates, CodeQL's default setup, secret scanning with push protection and private vulnerability
  reporting are repository settings, not files here. A CodeQL workflow file would conflict with the default setup.
  `.github/secret_scanning.yml` names the only files push protection skips: those that hold the example webhook
  secrets.

GitHub mails a failed scheduled run of `security.yml` only to the person who last changed its `cron` line (at first,
whoever added the workflow), and a failed push run to whoever pushed. Whoever answers for security makes that edit, so
the mail reaches them. On a public repository GitHub stops the schedule after 60 days without activity; whoever turns
it back on gets the mails from then on.

## Send a change

1. Branch from `main`, and keep a change to one subject.
2. Run the checks your change touches: `make test-short` always, `make test` for backend code, `make console` or
   `make docs` for those parts, and `make test-budget` on a quiet host for code a budget test measures.
3. Write each commit message as one line in the Conventional Commits form, `type(scope): what changes`, in lower case
   with no period: `fix(payouts): a payout held for approval reserves nothing`. Types: feat, fix, perf, refactor, test,
   docs, build, ci, chore. The type decides the release ([Releases](#releases)): feat, fix and perf release, the others
   do not. A dependency bump for a security advisory is a fix, `fix(deps): ...`, so it releases. After v1 a breaking
   change is written `type!:`, as in `feat(api)!: a payout names its network by code`: a one-line commit carries no
   `BREAKING CHANGE:` footer, so the `!` alone makes it a major version.
4. Open a pull request. Every job of `ci.yml` must pass before it merges.

## Releases

A push to `main` releases when its commits since the last release hold a feat (a minor version), a fix or a perf (a
patch version), or any `type!:` (a major version); docs, chore, test, refactor, build and ci commits release nothing.
A push to `rc` releases a pre-release on the same rules, `1.0.0-rc.1` first. semantic-release decides it from
`.releaserc.json`, at the versions `.github/release/package-lock.json` pins, and commits nothing back. For a release,
`.github/workflows/release.yml` runs, in this order:

1. a dry run of semantic-release, which names the version, or ends the run green when nothing is to release;
2. CI, Security and Budget on the commit;
3. the image for each platform, built, started and scanned, and pushed to Docker Hub by digest: no version names it
   yet;
4. semantic-release, which tags the commit `vMAJOR.MINOR.PATCH` and writes its GitHub release, and tags only the
   version the run built;
5. the image named by the version without its `v`, and by `latest` when it is the highest release that is no
   pre-release, then attested.

A tag is never moved or deleted (a repository rule), and a version on Docker Hub is never moved, so a tag and its
image always name the same commit and a later push cannot take a version that is published. A failed run is repaired
by re-running it, its failed jobs or all of them: it keeps the tag and the image an earlier attempt made and does only
the rest, and a tag semantic-release made with no image yet is built and published again; a tag made by hand never is.
A tag left without its GitHub release gets a warning in the run; write that release by hand:
`gh release create <tag> --verify-tag`. When the branch moves on before a run tags, that run tags nothing and the
next run releases its commits.

Publishing needs Docker Hub's namespace in the repository variable `DOCKERHUB_NAMESPACE`, and its user and token in
the secrets `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` of the `release` environment, which admits `main` and `rc`
alone; the jobs that read them never run semantic-release or its npm packages. A release due before they are set
ends after its plan, green, with nothing built or tagged.
