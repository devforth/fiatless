# fiatless
OpenSource crypto payment gateway


# Setting up

You are responsible for generating and storing securely seed phrases for your wallet. For example, you can generate BIP-0039 seed phrase using next command:

```
docker run --rm python:3-alpine sh -c "pip install mnemonic && python -c 'from mnemonic import Mnemonic; print(Mnemonic(\"english\").generate())'"
```

Then you need to set seed phrase in environment variable. The API also refuses
to start without `API_AUTH_KEYS_JSON` and `API_CURSOR_HMAC_KEY`; generate both
as described under [API authentication](#api-authentication).

```
docker run -d --name fiatless \
  -p 8080:8080 \
  --restart always \
  -e MODE=testnet \
  -e TRON_WALLET_MNEMONIC="your-seed-phrase-here" \
  -e API_AUTH_KEYS_JSON='[{"id":"backend","project_id":"00000000-0000-0000-0000-000000000001","sha256":"<64-hex-digest>","scopes":["ledger:read","wallets:write"]}]' \
  -e API_CURSOR_HMAC_KEY="<32 random bytes, unpadded base64url>" \
  devforth/fiatless:latest
```

Same in compose:

```
version: '3.8'

services:
  fiatless:
    image: devforth/fiatless:latest
    container_name: fiatless
    restart: always
    environment:
      MODE: testnet
      TRON_WALLET_MNEMONIC: "your-seed-phrase-here"
      API_AUTH_KEYS_JSON: '[{"id":"backend","project_id":"00000000-0000-0000-0000-000000000001","sha256":"<64-hex-digest>","scopes":["ledger:read","wallets:write"]}]'
      API_CURSOR_HMAC_KEY: "<32 random bytes, unpadded base64url>"
    ports:
      - "8080:8080"
```

## Local stack and database identities

Run the repository's testnet-only stack with:

```sh
docker compose -f application/deploy/local/compose.yml up --build
```

The admin console listens on http://127.0.0.1:3500. On first boot — when
`admin_users` is still empty — it mints a `security_admin` credential and prints it
once, in a banner in the `admin` service's logs. Store it then: only its hash
is kept. Set `ADMINFORTH_BOOTSTRAP_EMAIL` and `ADMINFORTH_BOOTSTRAP_PASSWORD`
together to own that credential yourself instead; a mainnet deployment must,
because it never mints one.

The stack provisions four fixed PostgreSQL roles before applying migrations:
`fiatless_schema_owner` runs migrations, `fiatless_runtime` serves the API,
`fiatless_admin` serves AdminForth, and the dormant `fiatless_sweep_writer`
capability is `NOLOGIN`. The PostgreSQL bootstrap credential is not passed to
the API or AdminForth services. Local role-password overrides must use only
RFC 3986 unreserved characters because Compose interpolates them into database
URLs.

The API key bundled in that compose file carries `ledger:read`, `wallets:write`,
`admin:sweep` and `admin:chains` only: it has no `withdrawals:write` and no
`webhooks:manage`, by design (`docs/adr/0001-bootstrap-api-auth.md` forbids a
locally generated credential from moving money). Submitting withdrawals or
managing webhooks needs a dedicated key configured with those scopes.

The local Compose stack is deliberately testnet only; the former all-in-one
`demo` image was removed. The role-bootstrap script refuses to run without its internal local/demo
guard and is not a production ownership-cutover procedure. Provision production
roles and transfer reviewed object ownership through an operator runbook before
running migrations as `fiatless_schema_owner`.

## API authentication

Every registered `/api/v1` endpoint requires a Bearer credential. Fiatless
stores only SHA-256 digests of bootstrap keys; there is no unauthenticated mode
and no default credential.

Generate a caller secret and its digest:

```sh
FIATLESS_API_KEY="$(openssl rand -hex 32)"
printf %s "$FIATLESS_API_KEY" | sha256sum
```

Configure the digest and explicit scopes in the backend:

```sh
API_AUTH_KEYS_JSON='[{"id":"adminforth","project_id":"00000000-0000-0000-0000-000000000001","sha256":"<64-hex-digest>","scopes":["ledger:read","wallets:write","admin:sweep","admin:chains"]}]'
```

Keep the plaintext `FIATLESS_API_KEY` only in the calling backend's secret
store. AdminForth uses it server-side and never sends it to the browser. A
payment backend that submits withdrawals needs a separate key with
`withdrawals:write` and sends it as `Authorization: Bearer <key>`.
The `project_id` is part of the authenticated principal; clients cannot select
or override a project with a request header or payload field.

Key rotation is overlap-based in v1: configure old and new digests, restart,
move clients to the new key, then remove the old digest. The rationale and
mainnet gate are recorded in `docs/adr/0001-bootstrap-api-auth.md`.

Public list cursors use a separate required HMAC key. Generate 32 random bytes
as unpadded base64url and supply the same value to every API replica:

```sh
API_CURSOR_HMAC_KEY="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n')"
```

`API_CURSOR_KEY_ID` defaults to `v1`, and `API_CURSOR_TTL` defaults to `15m`.
Never reuse an API credential, database password, wallet key, or AdminForth
secret for cursor signing.

## Supported env variables


| Environment Variable                | Blockchain  | Acceptable Values                       | Example                               | Default Value           |
|-------------------------------------|------------|------------------------------------------|---------------------------------------|-------------------------|
| `MODE`                              | All        | `mainnet`, `testnet`                     | `mainnet`                            | `testnet`               |
| `API_CURSOR_HMAC_KEY`               | API        | unpadded base64url for exactly 32 bytes  | `a2...s`                             | _(None, must be set)_    |
| `API_CURSOR_KEY_ID`                 | API        | 1–32 safe ASCII label characters         | `2026-07`                            | `v1`                    |
| `API_CURSOR_TTL`                    | API        | duration from `1m` through `24h`          | `15m`                               | `15m`                   |
| `BITCOIN_WALLET_MNEMONIC`           | Bitcoin    | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `BSC_WALLET_MNEMONIC`               | BSC        | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `SOLANA_WALLET_MNEMONIC`            | Solana     | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `ETHEREUM_WALLET_MNEMONIC`          | Ethereum   | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `TRON_WALLET_MNEMONIC`              | Tron       | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `XRPL_WALLET_MNEMONIC`              | XRPL       | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `TRON_NODE_ADDRESS`                 | Tron       | (Any Tron gRPC endpoint)                 | `grpc.trongrid.io:50051`             | _MODE-aware: `grpc.trongrid.io:50051` (mainnet) / `grpc.nile.trongrid.io:50051` (testnet)_ |
| `TRON_API_KEY`                      | Tron       | (Any valid TronGrid API key)             | `your-trongrid-api-key`              | _(None; required by TronGrid)_ |

`MODE` is the single process-wide network authority. Chain-specific settings
cannot override it, and a dynamic profile whose `environment` differs from
`MODE` fails startup.

## Dynamic EVM schema v1

An active dynamic EVM network stores only this strict, secret-free record in
`blockchains.meta`:

```json
{"schema_version":1,"environment":"mainnet","chain_id":8453,"signer_profile":"base-treasury","node_profile":"base-node","indexer_profile":"base-indexer","slip44":60,"native_decimals":18}
```

Schema v1 supports exactly 18 native decimals. Chain IDs `1`, `56`, `97`, and
`11155111` are reserved for built-in Ethereum/BSC networks. Unknown fields,
trailing JSON, missing profiles, cross-environment or cross-chain profiles, and
an invalid row anywhere in the active set fail startup without publishing a
partial dynamic registry.

Deployment-owned catalogs—not database metadata—own providers, endpoints,
environment-variable names, API-key references, and rates:

```sh
EVM_DYNAMIC_SIGNER_PROFILES_JSON='[{"id":"base-treasury","environment":"mainnet","mnemonic_env":"BASE_EVM_WALLET_MNEMONIC","passphrase_env":"BASE_EVM_WALLET_PASSPHRASE"}]'
EVM_DYNAMIC_NODE_PROFILES_JSON='[{"id":"base-node","environment":"mainnet","chain_id":8453,"provider":"approved-rpc-provider","rpc_url_env":"BASE_EVM_RPC_URL","rps":10}]'
EVM_DYNAMIC_INDEXER_PROFILES_JSON='[{"id":"base-indexer","environment":"mainnet","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"BASE_EVM_INDEXER_API_KEY","rps":2}]'
```

Each node identity preflight is bounded by a fixed 15s admission timeout, and
at most 32 active dynamic rows are admitted as one startup set.
`EVM_DYNAMIC_ALLOW_PRIVATE_RPC` defaults to `false`; despite its historical
name, the exception applies to both dynamic node and indexer transports.

Mainnet node and indexer URLs must use HTTPS. Dynamic HTTP clients resolve and
validate every DNS answer at connection time, reject mixed public/private or
special-use answers, dial a validated IP, ignore environment proxies, refuse
redirects, and redact endpoint details from exposed errors. Setting the
allow-private exception permits private/special-use addresses only; it does not
restore proxies or redirects.

Migration 1 creates the binding from each dynamic blockchain UUID to its signer
profile and derived index-0 custody namespace. A database trigger rejects update
and delete, so the binding is immutable. Admission uses deterministic PostgreSQL
transaction advisory locks and database time, rejects future activation times,
and requires a pre-reviewed binding on mainnet.

The testnet Back Office stages only the three profile IDs and returns
`202 pending_restart`. Dynamic networks are activated only by a controlled
restart; hot activation/removal is not implemented. The operator steps, from
catalog to a verified live chain, are in
[`docs/runbooks/adding-an-evm-chain-from-the-console.md`](docs/runbooks/adding-an-evm-chain-from-the-console.md). See
[`docs/adr/0005-canonical-evm-runtime-admission-and-handoff.md`](docs/adr/0005-canonical-evm-runtime-admission-and-handoff.md)
and the
[`canonical EVM provisioning runbook`](docs/runbooks/canonical-evm-runtime-provisioning.md).

## Wallet history sync

Beside the live node lane, every chain runs a bounded history lane
(`internal/historybackfill`, with per-chain sources under
`internal/historybackfill/{bitcoin,evm,solana,tron,xrpl}`). It downloads a
wallet's history the moment that wallet is allocated — the chain-neutral
`POST /api/v1/wallets` enqueues it — instead of rescanning old blocks. The
chain-specific `POST /create-wallet` routes that used to schedule this were
removed: they issued addresses canonical ingestion could never credit.

The lane is neither optional nor a second ingestion path. The indexer is a
**discovery** source only: it answers which transactions or blocks an address
appears in, and the node then supplies every value that reaches the ledger. A
chain whose history lane is unconfigured leaves its wallets at
`deposit_wallets.history_sync_status = 'pending'` forever and therefore sweeps
nothing. API keys are read from the environment only — never the database,
logs, or AdminForth — and there is no Back Office screen for progress: the
`wallet_sync_cursors` resource was removed because nothing writes that table.
`.env.example` is the authoritative list of these settings (gated by
`TestEveryEnvironmentVariableIsDocumented`), including the per-chain
`*_HISTORY_*` and shared `HISTORY_BACKFILL_*` worker bounds. The two tables
below cover only the indexer credentials for the two families that need them.

### EVM (Ethereum, BSC, dynamic chains) — Etherscan V2

| Environment Variable | Acceptable Values | Default |
|---|---|---|
| `ETHERSCAN_API_KEY` | (Etherscan V2 multichain key) | _(none — required for any configured built-in EVM network; the canonical EVM runtime refuses to start without it)_ |
| `ETHERSCAN_BASE_URL` | (V2 API base URL) | `https://api.etherscan.io/v2/api` |
| `ETHERSCAN_RPS` | requests/sec | `2` |

Built-in Ethereum/BSC use these directly. A schema-v1 dynamic EVM network
selects an `indexer_profile`; the deployment catalog owns its `etherscan_v2`
provider, base URL, API-key environment reference, and RPS. No nested metadata
indexer block or per-row endpoint override is accepted. If the provider cannot
serve a chain, that chain's history jobs exhaust their attempts and become
`dead`; nothing retries them and their wallets never consolidate — see
[`docs/runbooks/lane-backlog-alerts.md`](docs/runbooks/lane-backlog-alerts.md).

### Tron — Tronscan

| Environment Variable | Acceptable Values | Default |
|---|---|---|
| `TRONSCAN_BASE_URL` | (Tronscan API base URL) | _MODE-aware: `https://apilist.tronscanapi.com` (mainnet) / `https://nileapi.tronscan.org` (Nile testnet)_ |
| `TRONSCAN_API_KEY` | (TronScan `TRON-PRO-API-KEY`, optional; raises rate limits) | _(none)_ |
| `TRONSCAN_RPS` | requests/sec | `5` |

Tronscan answers which blocks an address appears in; the node supplies every
value that reaches the ledger, because Tronscan returns neither a block hash
nor a log index.

### Roadmap

Just an example of env var extending. Neither table below is implemented — no
variable in them appears outside this file, and none is in `.env.example`, which
is the authoritative list. Tron's node is selected today by `TRON_NODE_ADDRESS`
and `TRON_API_KEY`, above.

#### Custom blockchains


| Environment Variable                | Blockchain  | Acceptable Values                       | Example                               | Default Value           |
|-------------------------------------|------------|------------------------------------------|---------------------------------------|-------------------------|
| `TRON_NODE`                         | Tron       | `TRONGRID` | `CUSTOM`                    | `TRONGRID`                           | `TRONGRID`               |
| `TRON_CUSTOM_RPC_URL`               | Tron       | (Any valid RPC URL)                      | `TRONGRID`                           |  _(None, must be set)_              |
| `TRON_CUSTOM_API_KEY`               | Tron       | (Any valid API key)                      | `123141541`                          |  _(None, must be set)_               |
| `TRON_CUSTOM_API_KEY_HEADER`        | Tron       | (Any valid header name)                   | `Authorization`                      |  _(None, must be set)_              |


#### QuickNode

| Environment Variable                | Blockchain  | Acceptable Values                       | Example                               | Default Value           |
|-------------------------------------|------------|------------------------------------------|---------------------------------------|-------------------------|
| `TRON_NODE`                         | Tron       | `TRONGRID` | `QUICKNODE`                    | `QUICKNODE`                           | `TRONGRID`               |
| `TRON_QUICKNODE_API_KEY`            | Tron       | (Any valid QUICKNODE API key)                      | `123141541`                     |  _(None, must be set)_               |
