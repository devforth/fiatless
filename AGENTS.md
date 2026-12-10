# Agent guide

Fiatless is a self-hosted crypto payment gateway for EVM chains, Tron, Bitcoin, XRPL and Solana. It holds real money:
a wrong row can become a signed transfer, and a signed transfer cannot be recalled. [CONTRIBUTING.md](CONTRIBUTING.md)
has the detail behind each rule below; [ARCHITECTURE.md](ARCHITECTURE.md) maps the code.

## The repository

| Path | What |
|---|---|
| `application/backend` | The Go module: the api, the scanners, the payout and sweep lanes, the CLI, `migrations/` |
| `application/backend/api` | The contracts: the merchant and operator OpenAPI specs, the webhook catalog, `facts.json`, `operator.json` |
| `application/frontend/admin-app` | The operators' console (AdminForth: Node and Vue) |
| `application/frontend/docs-site` | The docs site (VitePress); `operate/` is the operators' part |
| `application/deploy` | The Dockerfile of the one image, the compose files, the alert rules |
| `scripts`, `.github/ci` | The shared test server, the migration proof, the release contract, CI's helpers |

## Money rules

- A deposit is posted exactly once; nothing is credited that the install does not hold; nothing is sent twice; no
  nonce or sequence is used twice. The database enforces these: never weaken a constraint, trigger or lock to make a
  test pass.
- A rule for one family enters shared money code only through a named dispatch point, and every family literal in
  shared code is pinned in `internal/guards/family_literal_ratchet_test.go`.
- A statement on `withdrawals` decides its kind; a refusal Go acts on is matched by its constraint name and SQLSTATE,
  never its message.
- Mainnet and testnet run the same code. Do not add a mode check.

## Build and test

- Search with `rg`, and confirm every caller with a text search before you change, rename or delete a symbol.
- `make test-short` needs no Docker. For the full suite, use the shared server: `scripts/test-postgres.sh start`, then
  `eval "$(scripts/test-postgres.sh env)"` and `go test -p 4 -count=1 ./...` in `application/backend`. Never stop a
  shared server someone else may use.
- Budget tests (`testutil.Budget(t)`) run only alone: `.github/ci/budget-tests.sh`, on a quiet host.
- A new rule gets a test that fails without it. Read a test run's pass and fail lines, not an exit code behind a pipe.
- `gofmt -l`, `go vet ./...` and `golangci-lint run` (`make lint`) are clean; the console and the docs site pass
  `make console` and `make docs`.

## The schema

- An applied migration never changes. A change is a new migration at the version `CHECKSUMS.txt` names, with both
  files' lines added there and the NEXT line moved in the same commit, and its down proven by
  `scripts/migrations/prove-reversible.sh`.
- Functions, views and triggers live in `migrations/definitions/`, one file per function with its triggers, each
  headed by its rule, mechanism and what breaks without it.
- Answer a schema question from `pg_catalog` on a database `fiatless migrate` built, not from the files.

## What moves with the code

- A change to `application/backend/api/*`, the alert rules or `production.env.reference`: run `npm run gen` in the docs
  site and commit the pages it writes.
- A change to a setting, a CLI command, a metric or a fact the docs cite: regenerate its file as CONTRIBUTING.md's
  "Generated files" says.
- A new or changed webhook event: its example in the catalog, and a test that emits it (docscoverage).
- An operator-visible change: its page under `operate/`, which names only real settings, commands and schema names.

## Secrets

Never read, print or commit a real `.env` file, a seed phrase, an API key or a node URL that carries a key; the
`*.example` and `*.reference` templates hold none. Tests use the public test phrase or keys they generate.

## Commits

One line in the Conventional Commits form, `type(scope): lower-case text` with no period and no body. Never commit
unless asked.
