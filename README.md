# fiatless
OpenSource crypto payment gateway


# Setting up

You are responsible for generating and storing securely seed phrases for your wallet. For example, you can generate BIP-0039 seed phrase using next command:

```
docker run --rm python:3-alpine sh -c "pip install mnemonic && python -c 'from mnemonic import Mnemonic; print(Mnemonic(\"english\").generate())'"
```

Then you need to set seed phrase in environment variable. The API also refuses
to start without `API_AUTH_KEYS_JSON`; generate it as described under
[API authentication](#api-authentication).

```
docker run -d --name fiatless \
  -p 8080:8080 \
  --restart always \
  -e MODE=testnet \
  -e TRON_WALLET_MNEMONIC="your-seed-phrase-here" \
  -e API_AUTH_KEYS_JSON='[{"id":"backend","sha256":"<64-hex-digest>","scopes":["ledger:read","wallets:write"]}]' \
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
      API_AUTH_KEYS_JSON: '[{"id":"backend","sha256":"<64-hex-digest>","scopes":["ledger:read","wallets:write"]}]'
    ports:
      - "8080:8080"
```

## Local stack and database identities

Run the repository's testnet-only stack with:

```sh
docker compose -f application/deploy/local/compose.yml up --build
```

The stack starts under the same admission rules as a production deployment. On
its first start a one-shot `local-secrets` service generates what an operator
supplies there: a CA and the database's certificate, the webhook signing key
and the console's session secret, kept in a volume for every later start. The
api and the console take the database over `sslmode=verify-full`, as on every
network, and the api logs JSON lines to stdout.

The admin console listens on http://127.0.0.1:3500. On first boot — when
`admin_users` is still empty — it mints a `security_admin` credential and
prints it once to the `admin` service's log
(`docker compose -f application/deploy/local/compose.yml logs admin`); no later
start prints it again. Sign in, then set your own password under Users (see
[the console access runbook](docs/runbooks/console-access.md#first-sign-in)).
Set `ADMINFORTH_BOOTSTRAP_EMAIL` and `ADMINFORTH_BOOTSTRAP_PASSWORD` together
to choose that credential yourself instead, the same on every network.

The stack provisions three fixed PostgreSQL roles before applying migrations:
`fiatless_schema_owner` runs migrations, `fiatless_runtime` serves the API,
and `fiatless_admin` serves AdminForth. The PostgreSQL bootstrap credential is not passed to
the API or AdminForth services. Local role-password overrides must use only
RFC 3986 unreserved characters because Compose interpolates them into database
URLs.

The API key bundled in that compose file carries `ledger:read`, `wallets:write`,
`admin:sweep` and `admin:chains` only: it has no `withdrawals:write` and no
`webhooks:manage`, by design: a locally generated credential must not be able
to move money. Submitting withdrawals or
managing webhooks needs a dedicated key configured with those scopes.

The local Compose stack is deliberately testnet only because it ships demo
credentials (the role passwords and its API key); the code itself behaves the
same on both networks. The former all-in-one `demo` image was removed. The role-bootstrap script refuses to run without its internal local/demo
guard. Production creates the three roles and an empty database owned by
`fiatless_schema_owner` before the first migration runs as that role.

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
API_AUTH_KEYS_JSON='[{"id":"adminforth","sha256":"<64-hex-digest>","scopes":["ledger:read","wallets:write","admin:sweep","admin:chains"]}]'
```

Keep the plaintext `FIATLESS_API_KEY` only in the calling backend's secret
store. AdminForth uses it server-side and never sends it to the browser. A
payment backend that submits withdrawals needs a separate key with
`withdrawals:write` and sends it as `Authorization: Bearer <key>`.

Key rotation is overlap-based in v1: configure old and new digests, restart,
move clients to the new key, then remove the old digest.

### Paging a list

`limit` is 1–100 (default 50). When more rows remain, the response's
`next_cursor` is not null — pass it back as `?cursor=` with the same filters to
continue:

```sh
curl -H "Authorization: Bearer $KEY" \
  "http://localhost:8080/api/v1/transactions?limit=100&cursor=$NEXT"
```

The cursor is the position of the previous page's last row (`created_at` and
id, base64url). It needs no configuration: there is no signing key, no key id
and no expiry, because a position is not a credential — every list query filters
on the project from your API key in SQL regardless of what the cursor says.

## Supported env variables


| Environment Variable                | Blockchain  | Acceptable Values                       | Example                               | Default Value           |
|-------------------------------------|------------|------------------------------------------|---------------------------------------|-------------------------|
| `MODE`                              | All        | `mainnet`, `testnet`                     | `mainnet`                            | `testnet`               |
| `BITCOIN_WALLET_MNEMONIC`           | Bitcoin    | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `BSC_WALLET_MNEMONIC`               | BSC        | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `SOLANA_WALLET_MNEMONIC`            | Solana     | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `ETHEREUM_WALLET_MNEMONIC`          | Ethereum   | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `TRON_WALLET_MNEMONIC`              | Tron       | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `XRPL_WALLET_MNEMONIC`              | XRPL       | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `TRON_NODE_ADDRESS`                 | Tron       | (Any Tron gRPC endpoint. Treasury custody reads TRX bound to a block only from a node with `storage.balance.history.lookup = true`, such as your own java-tron; TronGrid mainnet, checked 2026-09-26, keeps no balance history, so its TRX custody runs on the fallback TRC-20 tokens use, and the custody task names `tron_trx_custody_fallback` once per start. Your own java-tron needs `vm.supportConstant = true`, without which a mainnet start leaves Tron out, and `vm.saveInternalTx = true`, which no API shows; without it TRX sent by a contract is never credited) | `grpc.trongrid.io:443`               | _MODE-aware: `grpc.trongrid.io:443`, TronGrid over TLS (mainnet) / `grpc.nile.trongrid.io:50051`, plaintext (testnet). Unset `TRON_NODE_TLS` is TLS for a public host on mainnet; TronGrid's mainnet 50051 and 50052 are plaintext_ |
| `TRON_SOLIDITY_NODE_ADDRESS`        | Tron       | (The node's WalletSolidity gRPC endpoint, read for treasury custody) | `grpc.trongrid.io:443` | _Under TLS `TRON_NODE_ADDRESS` itself, as TronGrid serves both services on 443; in plaintext its host on `50052` for `grpc.trongrid.io`, on `50061` (java-tron's default) for any other host_ |
| `TRON_API_KEY`                      | Tron       | (Any valid TronGrid API key)             | `your-trongrid-api-key`              | _(None; required by TronGrid)_ |
| `TRON_API_KEY_HEADER`               | Tron       | (The gRPC header your node provider reads the key from) | `x-token` | `TRON-PRO-API-KEY` (TronGrid's) |

`MODE` is the single process-wide network authority. Chain-specific settings
cannot override it, and a dynamic network whose metadata or profiles name
another `environment` is left out.

A chain or network whose own configuration fails — an unreadable value, a node
that is down or serves another chain — is left out of the process rather than
stopping it. Every other chain keeps running, and `/readyz` answers `degraded`
(`503`) with a `chains` check that names each one left out and why. Nothing
restarts the process for it: fix the cause and restart. Only process-wide settings such as `MODE`, the database,
`API_AUTH_KEYS_JSON` and `WEBHOOK_SIGNING_KEY` still stop startup.

A network whose stored treasury binding its seed does not derive is halted
instead of left out: it keeps crediting the deposit addresses it handed out,
issues no new one, pays nothing and sweeps nothing, and `/readyz` stays ready,
naming it on its `money_lanes` check
([docs/runbooks/signer-binding-provisioning.md](docs/runbooks/signer-binding-provisioning.md)).

## Dynamic EVM schema v1

An active dynamic EVM network stores only this strict, secret-free record in
`blockchains.meta`:

```json
{"schema_version":1,"environment":"mainnet","chain_id":8453,"signer_profile":"base-treasury","node_profile":"base-node","indexer_profile":"base-indexer","slip44":60,"native_decimals":18}
```

Schema v1 supports exactly 18 native decimals. Chain IDs `1`, `56`, `97`, and
`11155111` are reserved for built-in Ethereum/BSC networks. A row with unknown
fields, trailing JSON, missing profiles, or cross-environment or cross-chain
profiles is never published: that network alone is left out, `/readyz` names
it, and every other network starts.

Deployment-owned catalogs—not database metadata—own providers, endpoints,
environment-variable names, API-key references, and rates:

```sh
EVM_DYNAMIC_SIGNER_PROFILES_JSON='[{"id":"base-treasury","environment":"mainnet","mnemonic_env":"BASE_EVM_WALLET_MNEMONIC","passphrase_env":"BASE_EVM_WALLET_PASSPHRASE"}]'
EVM_DYNAMIC_NODE_PROFILES_JSON='[{"id":"base-node","environment":"mainnet","chain_id":8453,"provider":"approved-rpc-provider","rpc_url_env":"BASE_EVM_RPC_URL","rps":45,"scanner_prefetch_depth":8}]'
EVM_DYNAMIC_INDEXER_PROFILES_JSON='[{"id":"base-indexer","environment":"mainnet","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"BASE_EVM_INDEXER_API_KEY","rps":2}]'
```

A node profile may also set `scanner_prefetch_depth` (0..64, unset keeps 8),
the blocks its live scanner reads ahead. Base makes a block every 200 ms, so its
node needs `rps` of at least 45; the node requirements per network are
in [the provisioning runbook](docs/runbooks/canonical-evm-runtime-provisioning.md#5a-node-requirements-and-scanner-throughput).

Each node identity preflight is bounded by a fixed 15s admission timeout. Each
active dynamic row is admitted on its own: one whose node fails its preflight,
or whose wallet namespace or native decimals disagree, leaves only its own
network out (a signer binding its seed does not derive halts it instead), and
`/readyz` names it. Above 32 active dynamic rows
none is admitted, because which to keep would be arbitrary: each is named, and
the built-in networks still start.
`EVM_DYNAMIC_ALLOW_PRIVATE_ENDPOINTS` defaults to `false`; the exception
applies to both dynamic node and indexer transports.

Mainnet node and indexer URLs must use HTTPS. Dynamic HTTP clients resolve and
validate every DNS answer at connection time, reject mixed public/private or
special-use answers, dial a validated IP, ignore environment proxies, refuse
redirects, and redact endpoint details from exposed errors. Setting the
allow-private exception permits private/special-use addresses only; it does not
restore proxies or redirects.

Each network's first start writes the binding from its blockchain UUID to its
signer profile and derived index-0 custody namespace, on mainnet and testnet
alike. A database trigger rejects update and delete, so check it before funding
the treasury, or bind it first with `fiatless bind-treasury`
([docs/runbooks/signer-binding-provisioning.md](docs/runbooks/signer-binding-provisioning.md)).
Admission uses deterministic PostgreSQL transaction advisory locks and database
time and rejects future activation times.

The testnet Back Office stages only the three profile IDs and returns
`202 pending_restart`. Dynamic networks are activated only by a controlled
restart; hot activation/removal is not implemented. The operator steps, from
catalog to a verified live chain, are in
[`docs/runbooks/adding-an-evm-chain-from-the-console.md`](docs/runbooks/adding-an-evm-chain-from-the-console.md)
and the
[`canonical EVM provisioning runbook`](docs/runbooks/canonical-evm-runtime-provisioning.md).

## Wallet history sync

Beside the live node lane, every chain runs a bounded history lane
(`internal/historybackfill`, with per-chain sources under
`internal/historybackfill/{bitcoin,evm,solana,tron,xrpl}`). It downloads a
wallet's history soon after the chain-neutral `POST /api/v1/wallets` creates
it — the lane's enrollment pass queues it — instead of rescanning old blocks. The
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
below cover only the indexer credentials of the two families that can use one.

### EVM (Ethereum, BSC, dynamic chains) — Etherscan V2

An EVM wallet's history completes only through the terminal verifier
`EVM_CANONICAL_TERMINAL_VERIFIER`, which has no code default: unset or unknown,
every EVM network is left out and `/readyz` names each. `node_state` is the one
the production reference sets and the one accepted on mainnet. It asks no
indexer: it proves a wallet this deployment allocated from the network's own
node. The block the wallet's history was frozen at must still be the node's,
and at the live scanner's latest block the address must have nonce 0 and no
code, and each requested asset's balance must equal what the ledger credits the
wallet. A wallet that fails is not certified and is never swept, and
`fiatless history-resume` refuses one whose nonce or code shows earlier use.
Only the other verifier, `provider_boundary_block`, reads the settings below;
it proves just that the provider serves the boundary block, so on mainnet it
never completes a wallet's history.

| Environment Variable | Acceptable Values | Default |
|---|---|---|
| `ETHERSCAN_API_KEY` | (Etherscan V2 multichain key) | _(none — read only when the verifier is not `node_state`; a built-in EVM network without it is then left out and named in `/readyz`)_ |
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
is the authoritative list. Tron's node is selected today by `TRON_NODE_ADDRESS`,
`TRON_SOLIDITY_NODE_ADDRESS` and `TRON_API_KEY`, above.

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
