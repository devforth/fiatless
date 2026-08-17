# ADR 0005: Canonical EVM runtime admission and historical/live handoff

- Status: Accepted for the canonical EVM runtime and application-composition contract; no mainnet network is approved until its sign-off annex and release evidence are complete
- Date: 2026-07-17
- Related: [ADR 0002](0002-confirmation-policy-and-progress.md), [ADR 0003](0003-chain-neutral-external-api.md), [ADR 0004](0004-durable-deposit-wallet-allocation.md), [ADR 0006](0006-evm-outbound-execution-and-reconciliation.md)
- Operations: [Canonical EVM runtime provisioning runbook](../runbooks/canonical-evm-runtime-provisioning.md)

## Context

Fiatless needs one fail-closed runtime for Ethereum, BSC, and dynamically
configured EVM networks. The live lane must parse authoritative node blocks,
while a public indexer may import only bounded wallet history. The two lanes
must agree on network identity, assets, confirmation policy, and one immutable
handoff boundary before a wallet can become ready.

An RPC provider or public indexer is infrastructure, not a cryptocurrency
exchange. Fiatless does not use Binance, OKX, or another exchange account to
trade, custody customer balances, or manufacture transaction history. A node
provider supplies protocol state. An indexer provider supplies a bounded view
of already-existing protocol records. Neither provider is a confirmation-policy
authority, signer, custodian, or source of Fiatless ledger truth.

The canonical runtime is now composed by `internal/app/chains/evm.go` behind
`EVM_CANONICAL_ENABLED`. `App.New` recursively loads its runtime, history, and
schedule configuration, initializes the complete enabled EVM set, calls
`Provision` before building the deposit-wallet allocation worker, and injects
the provisioned activation hook through a blockchain-scoped router. In
canonical mode the legacy recurring wallet-sync engine is not initialized;
`Tasks` returns no fallback before provisioning and returns only
`canonical-evm-*` tasks after `Ready`.

If `MODE=mainnet` and at least one built-in or dynamic EVM manager is
configured, `EVM_CANONICAL_ENABLED=false` is a startup error. Non-mainnet
deployments may still choose the legacy path by leaving the flag false. This
wiring is not mainnet approval or production-readiness evidence. Per-network
approval, terminal-coverage evidence, a complete vertical lifecycle, alerts,
backup/restore, soak, and canary gates remain mandatory.

## Decision

### 1. Admit an immutable network identity, not a name or URL

Migration 1 creates `chain_runtime_identities`. It binds one internal
`blockchains.id` UUID to one CAIP-2-style `(namespace, reference)` pair:

```text
<blockchain UUID> <-> eip155:<positive canonical decimal chain ID>
```

Both directions are unique. Rows contain activation time, actor, reason, and
creation time and reject every update or delete. Migration 1 deliberately
inserts no rows. When canonical mode runs with `MODE != mainnet`, application
startup currently calls `SeedEVMCanonical` and idempotently creates missing
development/testnet identity, native allowlist/asset, count-policy/head, and
pending asset-state rows. `MODE=mainnet` never calls that seeder: an operator
must create and review every mainnet binding using the runbook and deployment
approval. A non-mainnet seed can remain if a later RPC or provider gate fails,
but no live checkpoint is created until `Provision` succeeds.

The EVM loader accepts only an active `eip155` row whose reference is the
canonical decimal representation of a positive `int64`: no sign, leading zero,
zero, non-decimal text, or overflow. Runtime construction requires that this
bound value equal the configured numeric chain ID.

The node must then return that same chain ID through its authoritative RPC
identity method. Construction checks it once. `Provision` rechecks every
configured node identity before any scanner may write, closing the gap in
which an endpoint could be changed or misrouted after construction. UUIDs and
numeric chain IDs must also be unique within the runtime bundle.

RPC URLs, indexer URLs, API credentials, mnemonics, and signing keys are not
protocol identities and never belong in `chain_runtime_identities`.

### 2. Freeze assets and the exact confirmation-policy version

Construction loads, for every network, one database snapshot containing:

- the newest activated migration-1 asset allowlist and its immutable assets;
- the currently active immutable confirmation policy selected by
  `confirmation_policy_heads`.

The runtime accepts only EVM-native `count`, `safe_tag`, or `finalized_tag`
policies. The canonical writer is pinned to the selected policy UUID and
version. Every live block and historical page, including an empty block or
empty terminal page, verifies that the mutable head still selects that exact
version before the block, page cursor, or checkpoint can commit. Policy-head
drift therefore fails the delivery and leaves progress frozen. A process must
be rebuilt under an explicitly approved policy transition; it must not absorb
a policy edit silently.

This is the runtime enforcement for the Back Office confirmation contract in
[ADR 0002](0002-confirmation-policy-and-progress.md). The UI renders persisted
progress such as `5 / 19`; it does not query the node or indexer and recalculate
the denominator.

### 3. Prefer standard EVM finality tags, with a bounded observed-only fallback

The node source reads `latest`, `safe`, and `finalized` headers. A `safe_tag`
policy requires working `safe`; a `finalized_tag` policy requires working
`finalized`; absence is a startup failure. For a count policy the tags are
optional, but a tag returned by the node is still validated.

For a new checkpoint, the bootstrap preference is:

1. `finalized`, when returned;
2. otherwise `safe`, when returned;
3. otherwise an observed-only anchor at
   `max(0, observed_head - max_reorg_depth)`.

The hash of a tagged anchor must equal the header fetched for that exact
position. An observed-only head is provisional. Starting behind it by the
accepted reorg window stores enough bounded live tail for the scanner to
recover an ordinary bootstrap fork instead of creating an immediate canonical
chain gap. The scanner then processes `H+1` through the observed head. Indexers
remain bounded at or below `H`.

Bootstrap and reorg ancestry use receipt-free headers. Full block bodies and
every receipt are fetched only for actual live block processing.

### 4. Preflight exact historical coverage before writing any checkpoint

Each network must construct exactly two Etherscan V2 historical capabilities:

- `evm_txlist` for normal/native transactions;
- `evm_tokentx` for ERC-20 transfer logs and their node-equivalent enrichment.

`evm_txlistinternal` is intentionally absent. Importing indexer-only traces
without an equivalent live node stream would create a permanent history/live
coverage mismatch.

After every node boundary has been prepared and before the provisioning
transaction begins, the runtime calls the configured terminal verifier for
both streams on every network. Each request carries the internal UUID, numeric
chain ID, provider, stream, exact frozen position/hash, and allowlist revision.
Returned evidence must match the verifier name, provider, numeric chain ID,
and boundary hash, and `indexed_through` must be at least the planned `H`. A
missing, malformed, stale, or mismatched proof aborts admission with no
checkpoint or bootstrap-block write.

`provider_boundary_block` is a deliberately weaker proxy. It proves only that
the same historical provider can return the exact block number and hash. It
does **not** prove that the provider's account and log indexes are complete
through that block. It has no automatic default. Every concrete mainnet
network that uses it requires explicit, recorded approval of that weaker
assumption, its outage behavior, monitoring, and replacement plan. A real
provider contract that proves stream completeness from the configured start
(currently block `0`) through `indexed_through` is preferred.

### 5. Persist the all-network checkpoint set atomically

All configured scanners must use the same PostgreSQL connection pool. Runtime
provisioning performs these stages:

1. purely validates the complete network set and collision rules;
2. loads immutable database identity/assets/policy and preflights node identity
   and tags;
3. rechecks every node chain ID;
4. prepares every exact node boundary;
5. verifies `txlist` and `tokentx` historical coverage for every boundary;
6. obtains deterministic per-network advisory locks;
7. persists or revalidates all checkpoints in one PostgreSQL transaction.

If any network fails, a new network receives no checkpoint and no bootstrap
block. An existing checkpoint is revalidated by UUID, version, next position,
anchor header/hash, allowlist revision, and halt state; it is not silently
replaced. Provisioning is idempotent for an unchanged valid set.

The bundle becomes `Ready` only after the entire operation commits. Before
that point, it exposes no recurring tasks, wallet-activation hook, or
existing-wallet enrollment operation.

### 6. Make `H/H+1` the only historical/live ownership split

For a provisioned checkpoint:

```text
H                  = checkpoint.next_position - 1
historical indexer = positions <= H
live node scanner  = positions >= H + 1
```

`H` is stored with its exact block hash, canonical block UUID, allowlist
revision, and checkpoint version. A wallet-allocation transaction locks the
healthy checkpoint, freezes that boundary, snapshots the requested assets,
creates only the applicable `txlist`/`tokentx` jobs, and activates the wallet
in the same transaction. The live scanner sees the committed wallet from
`H+1`; history owns everything at or below `H`. Existing active wallets use
the same hook through a bounded, idempotent cutover pass.

History and live observations converge on canonical chain transactions and
events. Identical overlap is idempotent. Different normalized content rolls
back the affected page or block transition and creates durable conflict
evidence. A live-node conflict halts the scanner; a historical conflict fails
that wallet-history job non-retryably. Neither lane chooses one provider's
content silently.

### 7. Reorgs and stale scanners fail visibly

The live scanner walks header ancestry at most `max_reorg_depth`. It rewinds an
internally continuous canonical range in one transaction, marks affected
blocks/events orphaned, reverts transaction confirmation state, and reverses
confirmed postings through the configured projector. It halts on conditions
that cannot be repaired safely in place, including a depth beyond the accepted
window, genesis mismatch, canonical-chain gaps, checkpoint-anchor mismatch,
changed ancestry during the rewind, invalid node heads, or canonical content
conflict.

A halted scanner is not automatically cleared, rewound, or reprovisioned;
subsequent invocations remain failed. The database-time watchdog marks a
stopped/halted checkpoint and unresolved transactions stale. It never advances
or clears confirmation progress; only a successful scanner commit can restore
health. This preserves ADR 0002's rule that stale progress is frozen rather
than estimated from wall time or raw node height.

### 8. Recurring ingestion work is independent and bounded

After readiness, the base ingestion runtime emits exactly three tasks per
network plus one global history task:

- `canonical-evm-live-<uuid>`;
- `canonical-evm-confirmation-<uuid>`;
- `canonical-evm-watchdog-<uuid>`;
- one `canonical-evm-history-backfill` task for the bundle.

One live invocation processes at most `live_drain_max_steps` scanner
transitions. One confirmation invocation processes at most
`confirmation_drain_max_transactions`. Catch-up therefore yields to the
scheduler instead of monopolizing a replica. Lease contention is a normal
observable stop; a halt or operational error is returned.

For `N` networks this base is three per network plus one global bounded-history
task. When the v1 outbound boundary in
[ADR 0006](0006-evm-outbound-execution-and-reconciliation.md) is enabled, it
adds four global tasks—broadcast, settlement, recovery, and reconciliation.
Enabling the consolidation lane adds a third group,
`evmsweep.SweepTaskNames()`. Those extensions are global because one worker is
bound to the complete admitted network map; they are not multiplied by `N`.
`validateCanonicalEVMTasks` in
`application/backend/internal/app/chains/evm.go` composes the exact expected
set from all three inputs, and no arithmetic total stated here can stand in for
it. Evidence must report the set that function computes for the deployment's
own configuration.

ADR 0006 records the reconciliation executor as an open production gate while
it is being completed. A build that exposes only broadcast, settlement, and
recovery is therefore an incomplete intermediate build, not an
alternative admitted task contract and not valid mainnet evidence.

### 9. Fail startup before any partial task plan is scheduled

`Config.Validate` accepts only `MODE=testnet` or `MODE=mainnet` and validates
the API-authentication and dynamic-EVM admission configuration. `LoadConfig`
invokes it before the database is opened, and `App.New` invokes it again so a
programmatically constructed configuration cannot bypass the same gate. This
root `MODE` is the one process-wide authority for every chain; dynamic metadata
and all selected deployment profiles must match it, and no per-chain mode may
override it.

Application construction initializes every enabled chain, provisions every
`Provisioner`, and builds the deposit-wallet worker before task scheduling is
allowed. `StartTasks` then plans the entire task set in memory. A panic from an
enabled task provider, an empty provider result, an invalid task name/function/
timeout/cycle, or any duplicate task name aborts before the first job is
registered. Canonical EVM additionally validates the conditional exact task
set through `validateCanonicalEVMTasks`. That set contains one live,
confirmation, and watchdog task for each provisioned network, one global
bounded-history task, the four global outbound tasks defined by ADR 0006 when
outbound is enabled, and `evmsweep.SweepTaskNames()` when sweeping is. Mainnet
EVM requires outbound enabled and therefore requires evidence for the
outbound-enabled set. An application with no enabled task
provider may remain API-only; an enabled provider may not silently return an
empty set.

This admission layer proves composition integrity, not chain correctness. The
vertical lifecycle and operational gates in the mainnet sign-off remain open.

### 10. Admit dynamic EVM schema v1 as one fail-closed startup set

Canonical mode and mainnet accept only strict dynamic-EVM metadata schema v1.
Unknown fields, trailing JSON, an unsupported version, a non-positive chain ID,
non-deterministic chain/blockchain/native-coin identities, built-in or dynamic
collisions, an unavailable profile, an unresolved environment reference,
unsafe service-URL syntax, a native decimal other than exactly `18`, an invalid
SLIP-44 value, or invalid node/indexer rate limits fail application startup.
Chain IDs `1`, `56`, `97`, and `11155111` are always reserved for built-in
Ethereum/BSC identities, even when those managers are disabled. No active row
is logged and skipped. All active rows are decoded, resolved, node-chain-ID
checked, and wallet-derived before the complete set is published to the runtime
registry.

The database metadata contains exactly the public admission fields and profile
IDs below. It contains no endpoint, provider, rate, API-key environment name,
mnemonic environment name, or secret value:

```json
{
  "schema_version": 1,
  "environment": "mainnet",
  "chain_id": 8453,
  "signer_profile": "base-treasury",
  "node_profile": "base-node",
  "indexer_profile": "base-indexer",
  "slip44": 60,
  "native_decimals": 18
}
```

The deployment-owned `EVM_DYNAMIC_SIGNER_PROFILES_JSON`,
`EVM_DYNAMIC_NODE_PROFILES_JSON`, and `EVM_DYNAMIC_INDEXER_PROFILES_JSON`
catalogs map those public IDs to environment-bound custody references, node
provider/EIP-155 identity/RPC environment reference/RPS, and indexer
provider/base URL/API-key environment reference/RPS. These deployment catalogs,
not the durable database row, own endpoint and secret-reference selection. The
selected mnemonic, optional passphrase, HTTP(S) node URL, and indexer key must
resolve before startup continues. Mainnet node and indexer URLs require HTTPS;
WS/WSS dynamic nodes are not admitted because the restricted WebSocket dial
path is not implemented.

The root bounds admission work. `EVM_DYNAMIC_ADMISSION_TIMEOUT` defaults to
`15s` and must be positive and no greater than `2m`; each node identity
preflight uses that deadline. `EVM_DYNAMIC_MAX_NETWORKS` defaults to `32` and
must be between `1` and `256`; exceeding it fails before any dynamic registry
publication.

`EVM_DYNAMIC_ALLOW_PRIVATE_RPC=false` is the default. URL admission rejects
unsafe schemes, credentials, local names, and literal private/non-global IPs.
The dynamic HTTP transport also resolves at connection time, rejects the whole
DNS response if any answer is private, loopback, link-local, non-public, or
special-use, dials a validated IP literal, disables environment proxies, and
refuses redirects. Externally visible transport and admission errors redact
endpoint details. An approved `true` exception permits private/special-use
answers for both dynamic nodes and indexers despite the variable's historical
name, but does not re-enable proxies or redirects. Dynamic rows are still loaded
at process startup; there is no hot activation/removal. The per-network annex
and a mainnet security review remain open.

Built-in Ethereum and BSC nodes use the restricted HTTP transport with a
different address-boundary decision. Their deployment-owned endpoints may
resolve to private, loopback, or special-use addresses without the dynamic
private-RPC setting. The transport still accepts only HTTP(S), rejects URL
userinfo and fragments, disables environment proxies, and refuses
redirects. Provider credentials carried in a URL path or query remain usable by
the RPC request but are redacted with the rest of the endpoint from externally
visible transport and admission errors. Allowing deployment-owned address
classes does not relax any of the other transport controls.

The selected deployment-owned node profile carries an explicit provider label
into canonical evidence; that label is not stored in schema-v1 database
metadata. Built-in Ethereum and BSC currently use the generic labels
`ethereum` and `bsc`, not the actual RPC vendor. Their mainnet annex must record
the real vendor independently, and code-level built-in provider provenance
remains an open hardening item.

### 11. Freeze every EVM custody namespace immutably

Migration 1 creates `chain_signer_bindings`, an append-only one-to-one binding
from a blockchain UUID to its public custody identity: signer-profile ID,
`bip44` derivation scheme, SLIP-44 coin type, derived index-0 main address, and
exact main derivation path. It also stores activation, actor, reason, and
creation timestamps. A database trigger rejects update and delete. Mnemonics,
passphrases, private keys, and secret-store values never enter this table.

Built-in Ethereum and BSC first prove the configured node chain ID through that
restricted transport, then derive the public index-0 identity and admit the
same immutable binding before wallet manager initialization. Their stable
profiles are `ethereum-env` and `bsc-env` with SLIP-44 coin type `60`. Provider
failures at this preflight are redacted so credential-bearing endpoint path or
query details cannot reach startup errors.

Dynamic startup decodes and resolves the entire active set, creates every node
client, verifies every RPC chain ID, resolves every signer profile, and derives
every main address/path before signer-binding admission starts. Admission then
runs for the whole dynamic set in one database transaction. It sorts blockchain
UUIDs and takes one transaction-scoped advisory lock per UUID in that stable
order using `hashtextextended('dynamic-evm-signer:' || blockchain_uuid, 0)`, so
concurrent replicas and the operator runbook replay the exact row rather than
racing inserts.
It reads `CURRENT_TIMESTAMP` once from PostgreSQL, uses that database time for
testnet inserts, and refuses an existing `activated_at` later than database
time. For each network it first rejects an existing `wallet_meta`/index-0 wallet
namespace that differs from the derived identity. An existing exact, active
binding is idempotent; any changed profile, scheme, coin type, address, or path
rejects startup.

In testnet, a missing built-in or dynamic binding is inserted with the exact
preflighted identity.
If any network has namespace drift or another binding error, the transaction
rolls back every new binding. In mainnet, a missing row is always an error: the
application never creates it implicitly. The operator must provision and review
the exact migration-1 row before startup. Manager initialization and registry
publication occur only after signer-binding admission succeeds.

### 12. Stage testnet dynamic-EVM catalog configuration atomically

The authenticated `admin:chains` route `POST /api/v1/blockchains` is mounted
only outside mainnet. It accepts schema-v1 public values and signer, node, and
indexer profile IDs, never a mnemonic, passphrase, environment-variable name,
raw RPC URL, provider override, rate override, or API-key value. The AdminForth
dialog posts only those profile IDs. The route enforces the same reserved chain
IDs and explicit 18-decimal v1 limit and performs signer derivation plus node
identity preflight before writing.

The route derives deterministic IDs from `evm-<chain_id>`, takes a PostgreSQL
transaction-scoped advisory lock, and creates or verifies the exact native coin,
logical chain, EVM blockchain metadata, and native token as one transaction.
An identical replay is idempotent. Any field-level conflict returns a conflict;
a late failure rolls the aggregate back; concurrent identical requests
serialize to the same exact rows. Success returns HTTP `202` with
`status=pending_restart` and a canonical metadata digest.

`202 pending_restart` is staging evidence, not runtime admission. The current
process does not hot-load the network. A controlled restart must resolve the
referenced secrets and pass node, signer, migration-1 binding, canonical
configuration, provisioning, and task-plan gates. Mainnet does not mount this
route and remains an explicit reviewed provisioning operation.

## Configuration and safe defaults

The composition root recursively decodes `evmruntime.Config`, its history
configuration, and its schedule configuration from the environment. The
`HISTORY_BACKFILL_*` fields have explicit environment defaults; zero-valued EVM
runtime and schedule fields request resolver defaults. Invalid values or unsafe
relationships fail startup. Mainnet identity/signer-binding/provider/policy
inputs have no fallback; the non-mainnet staging and seed paths described above
are not mainnet sources.

Canonical mode ignores `EVM_WALLET_SYNC_ENABLED`, `ETHERSCAN_PAGE_SIZE`,
`ETHERSCAN_MAX_PAGES_PER_RUN`, and `EVM_WALLET_SYNC_CONFIRMATIONS`. It reuses
only `ETHERSCAN_API_KEY`, `ETHERSCAN_BASE_URL`, and `ETHERSCAN_RPS` for the
built-in bounded Etherscan client. Canonical page size `100`, historical start
block `0`, and internal traces disabled are currently fixed in code.

> Note (2026-08-14): the four settings named as ignored in the paragraph above
> no longer exist. The superseded recurring wallet-sync engine
> (`internal/walletsync`) and its settings were deleted; `internal/historybackfill`
> is the only history lane. The decision recorded here is unchanged — canonical
> mode never read them — but do not expect to find them in `.env.example`.

| Setting | Environment/source | Safe development default | Validation/meaning | Mainnet approved value | Evidence/change ticket | Approver and UTC date |
| --- | --- | ---: | --- | --- | --- | --- |
| Application mode | `MODE` | `testnet` | Single root authority for every chain; exact `testnet|mainnet`; unknown or profile-mismatched values fail admission | `mainnet` | **TBD** | **TBD** |
| Canonical admission | `EVM_CANONICAL_ENABLED` | `false` | Required `true` when mainnet has any EVM network | `true` | **TBD** | **TBD** |
| Outbound admission | `EVM_OUTBOUND_ENABLED` and strict per-network policy | `false` | See ADR 0006; mainnet requires `true` and exact policy coverage for the admitted network set | `true` plus approved policy | **TBD** | **TBD** |
| Network count | initialized built-ins plus active dynamic rows | no default; `1..128` | One whole bundle is admitted atomically | **TBD exact set** | **TBD** | **TBD** |
| Network UUID / EIP-155 reference | migration-1 DB row | no default | Active immutable row; positive canonical `int64` | **TBD per network** | **TBD** | **TBD** |
| Built-in node endpoint/rate | `ETHEREUM_NODE_URL`, `BSC_NODE_URL`; `ETHEREUM_RPS`, `BSC_RPS` | no endpoint; RPS `10` | HTTP(S) only; no URL userinfo/fragments, environment proxies, or redirects; path/query secrets redacted from surfaced errors; deployment-owned private/loopback targets allowed; authoritative RPC and exact `eth_chainId` | **TBD per network** | **TBD** | **TBD** |
| Dynamic schema/profile catalogs | `blockchains.meta`; `EVM_DYNAMIC_SIGNER_PROFILES_JSON`, `EVM_DYNAMIC_NODE_PROFILES_JSON`, `EVM_DYNAMIC_INDEXER_PROFILES_JSON` | no profiles | Metadata is exact refs-only schema v1; catalogs own provider/endpoints/env refs/RPS; native decimals exactly `18`; IDs `1/56/97/11155111` reserved | **TBD per network** | **TBD** | **TBD** |
| Dynamic admission deadline | `EVM_DYNAMIC_ADMISSION_TIMEOUT` | `15s` | Positive, at most `2m`; bounds each route/startup node-identity preflight | **TBD** | **TBD** | **TBD** |
| Dynamic network cap | `EVM_DYNAMIC_MAX_NETWORKS` | `32` | `1..256`; active rows above the cap fail before registry publication | **TBD** | **TBD** | **TBD** |
| EVM custody namespace | migration-1 `chain_signer_bindings` row | testnet creates a missing exact binding after node/signer preflight; no mainnet default | Built-ins use `ethereum-env`/`bsc-env` and coin type `60`; dynamic networks use approved profiles; deterministic advisory locks; DB-time activation; future refused; immutable profile, `bip44`, coin type, main address/path; wallet namespace must match | **TBD exact reviewed row per network** | **TBD** | **TBD** |
| Dynamic catalog staging | testnet-only `POST /api/v1/blockchains` with `admin:chains` | disabled on mainnet | Atomic exact coin/chain/blockchain/native-token aggregate; `202 pending_restart`, never hot admission | not available; use reviewed provisioning | **TBD** | **TBD** |
| Private dynamic endpoint exception | `EVM_DYNAMIC_ALLOW_PRIVATE_RPC` | `false` | Applies to dynamic node/indexer address classes; DNS validation remains active, proxies/redirects stay disabled, and endpoint errors remain redacted | `false` or explicit exception | **TBD** | **TBD** |
| Built-in historical client | `ETHERSCAN_API_KEY`, `ETHERSCAN_BASE_URL`, `ETHERSCAN_RPS` | no key; official V2 URL; RPS `2` | API key required; adapter identity is `etherscan_v2` | **TBD per network** | **TBD** | **TBD** |
| Terminal verifier type | `EVM_CANONICAL_TERMINAL_VERIFIER` | no default | Only `provider_boundary_block` is selectable; proxy requires explicit per-network exception | **TBD** | **TBD** | **TBD** |
| Non-mainnet confirmation seed | `EVM_CANONICAL_CONFIRMATIONS` | `12` | Used only to create a missing non-mainnet count policy; never overrides a DB policy and has no mainnet effect | not applicable | **TBD** | **TBD** |
| Active allowlist revision | immutable DB revision | no default | Newest activated migration-1 revision | **TBD per network** | **TBD** | **TBD** |
| Active confirmation policy | immutable DB policy/head | no default | Exact UUID/version; EVM `count|safe_tag|finalized_tag` only | **TBD per network** | **TBD** | **TBD** |
| Runtime owner | `EVM_RUNTIME_OWNER` | `hostname:<startup UUID>` | At most 200 characters before per-network suffix | **TBD** | **TBD** | **TBD** |
| Maximum reorg depth | `EVM_MAX_REORG_DEPTH` | `128` blocks | Non-zero; ancestry walk and observed-only bootstrap window | **TBD shared bundle value** | **TBD** | **TBD** |
| Checkpoint maximum age | `EVM_CHECKPOINT_MAXIMUM_AGE` | `2m` | At least `1s`; activation rejects stale checkpoints | **TBD** | **TBD** | **TBD** |
| History maximum attempts | `EVM_HISTORY_MAXIMUM_ATTEMPTS` | `10` | `1..1000` | **TBD** | **TBD** | **TBD** |
| Existing-wallet enrollment batch | `EVM_EXISTING_WALLET_ENROLLMENT_LIMIT` | `100` | `1..10000`; bounded and idempotent | **TBD** | **TBD** | **TBD** |
| History scheduler timeout | `EVM_HISTORY_TASK_TIMEOUT` | `10m15s` with defaults | Greater than adapter attempt timeout; zero derives attempt + heartbeat, heartbeat capped at `5m` | **TBD** | **TBD** | **TBD** |
| History worker enabled / ID | `HISTORY_BACKFILL_WORKER_ENABLED`, `HISTORY_BACKFILL_WORKER_ID` | `true`; `hostname:<startup UUID>` | Canonical runtime rejects disabled; ID at most 255 characters | `true`; **TBD ID policy** | **TBD** | **TBD** |
| History lease / heartbeat | `HISTORY_BACKFILL_LEASE_DURATION`, `HISTORY_BACKFILL_HEARTBEAT_PERIOD` | `45s` / `15s` | Positive; heartbeat shorter than lease | **TBD** | **TBD** | **TBD** |
| History poll / retry | `HISTORY_BACKFILL_POLL_PERIOD`, `HISTORY_BACKFILL_RETRY_BASE_DELAY`, `HISTORY_BACKFILL_RETRY_MAX_DELAY` | `1s`; `5s`; `5m` | Positive; retry maximum not below base | **TBD** | **TBD** | **TBD** |
| History adapter attempt | `HISTORY_BACKFILL_ATTEMPT_TIMEOUT` | `10m` | Greater than heartbeat | **TBD** | **TBD** | **TBD** |
| Scanner poll / drain | `EVM_SCANNER_POLL_INTERVAL`, `EVM_SCANNER_DRAIN_TIMEOUT` | `10s` / `8s` | Drain not greater than poll | **TBD** | **TBD** | **TBD** |
| Scanner lease / cleanup / margin | `EVM_SCANNER_LEASE_DURATION`, `EVM_SCANNER_CLEANUP_TIMEOUT`, `EVM_SCANNER_LEASE_SAFETY_MARGIN` | `15s` / `2s` / `2s` | Drain + cleanup + margin strictly below lease | **TBD** | **TBD** | **TBD** |
| Scanner stale-after | `EVM_SCANNER_STALE_AFTER` | `30s` | At least drain + scanner poll + watchdog poll | **TBD** | **TBD** | **TBD** |
| Watchdog poll / timeout | `EVM_WATCHDOG_POLL_INTERVAL`, `EVM_WATCHDOG_TIMEOUT` | `5s` / `2s` | Timeout strictly shorter than poll | **TBD** | **TBD** | **TBD** |
| Confirmation poll / timeout | `EVM_CONFIRMATION_POLL_INTERVAL`, `EVM_CONFIRMATION_TIMEOUT` | `5s` / `4s` | Timeout not greater than poll | **TBD** | **TBD** | **TBD** |
| Live drain maximum | `EVM_LIVE_DRAIN_MAX_STEPS` | `32` | `1..1024` transitions | **TBD** | **TBD** | **TBD** |
| Confirmation drain maximum | `EVM_CONFIRMATION_DRAIN_MAX_TRANSACTIONS` | `128` | `1..4096` transactions | **TBD** | **TBD** | **TBD** |
| Fixed history shape | code | page `100`; start `0`; traces off | Exact `txlist + tokentx`; no `txlistinternal` | same or reviewed code change | **TBD** | **TBD** |

Runtime owner, reorg depth, verifier type, history behavior, and schedule values
are shared by the app-composed bundle. Identity, allowlist, policy, endpoint,
and evidence are per network. If enabled networks require different shared
values, the current one-bundle application composition cannot express that;
compose separate explicit bundles or change the code before approval.

These are safe development/testnet defaults, not mainnet recommendations.
Every **TBD** applicable to an enabled mainnet network must be replaced by an
approved value and evidence in an ADR amendment or deployment-specific annex.

## Per-network mainnet sign-off record

The approval record must contain all of the following; a missing field blocks
that network even when another EVM network is approved:

| Required field | Recorded value |
| --- | --- |
| Change ticket, deployment environment, and intended activation UTC | **TBD** |
| Exact `MODE=mainnet`, `EVM_CANONICAL_ENABLED=true`, `EVM_OUTBOUND_ENABLED=true`, and intended built-in/dynamic network set | **TBD** |
| Blockchain UUID and immutable `eip155:<reference>` | **TBD** |
| For dynamic EVM: exact refs-only schema-v1 metadata hash and three profile IDs; separately review deployment-catalog endpoint/env references without secret values | **TBD or not dynamic** |
| Immutable signer binding (row created in migration 1, immutability enforced by a later trigger) for every EVM network—profile (`ethereum-env`, `bsc-env`, or approved dynamic profile), `bip44`, coin type, exact index-0 address/path, actor/reason/time—and wallet-namespace comparison | **TBD** |
| Node provider, endpoint secret reference, chain-ID probe evidence, tag support, and actual provider provenance | **TBD** |
| Historical provider, endpoint/key references, rate/quota/outage behavior, and actual provider provenance | **TBD** |
| Built-in restricted-transport review: HTTP(S)-only URL, no userinfo/fragment, proxies or redirects; path/query secret redaction; ownership of any private/loopback target | **TBD or not built-in** |
| Dynamic endpoint DNS/redirect SSRF review and any private-endpoint exception | **TBD or not dynamic** |
| Terminal verifier name, evidence contract, monitoring, and test result for both streams | **TBD** |
| Explicit `provider_boundary_block` exception approval and replacement deadline (the environment value alone is not approval), or `not used` | **TBD** |
| Allowlist revision, content hash, standards, and independent review | **TBD** |
| Every admitted asset's lifecycle state and deposit/withdraw/sweep readiness | **TBD** |
| Confirmation policy UUID/version/mode/count or target phase | **TBD** |
| `max_reorg_depth`, observed-only bootstrap decision, and chain-specific reorg evidence | **TBD** |
| Complete schedule/history values from the configuration table | **TBD** |
| Dynamic admission timeout/network cap and active-row count | **TBD or not dynamic** |
| Planned `H`, block hash, observed/safe/finalized heads, and provision result | **TBD** |
| Existing-wallet enrollment result with `remaining=0` | **TBD** |
| Exact planned task set as `validateCanonicalEVMTasks` composes it for the deployment's configuration, with no legacy EVM task | **TBD** |
| Normal, race, integration, outage, policy-drift, atomic rollback, and reorg test evidence | **TBD** |
| Alerts for stale/halted checkpoints, lag, history exhaustion, and conflicts | **TBD** |
| Dynamic onboarding method; testnet `202 pending_restart` evidence must not be reused as mainnet approval | **TBD** |
| Rollback/incident procedure and responsible operator | **TBD** |
| Security/risk approvers and approval UTC | **TBD** |

## Consequences

- A dynamic EVM network cannot inherit Ethereum or BSC identity, confirmation,
  historical coverage, or mainnet approval.
- A wrong immutable identity row cannot be edited in place. Operators must stop
  the network and follow the corrective procedure in the runbook.
- A wrong signer binding also cannot be edited or deleted; the row is created in
  migration 1 and a later trigger refuses every mutation. A
  profile/coin-type/address/path change requires quarantine and a reviewed new
  blockchain identity or corrective migration; restart never absorbs drift.
- An all-network bundle is deliberately unavailable at admission when one
  network is unhealthy. Separate startup failure domains require separate
  explicitly composed bundles, not partial admission inside one bundle.
- Starting from a tagged head minimizes live catch-up; an observed-only node
  intentionally incurs up to `max_reorg_depth` blocks of bounded live catch-up.
- The stronger startup gates add RPC/indexer calls and database locking, but
  remove ambiguous ownership of historical/live positions and make every
  accepted boundary auditable.
- The current composition admits canonical-only EVM work and validates the
  whole task plan before scheduling. That closes the legacy-task composition
  gap but is not production-readiness proof.
- Dynamic EVM remains restart-activated. Its catalog can be staged atomically in
  testnet, its custody namespace is persisted immutably, and connection-time
  DNS/rebinding plus redirect SSRF controls are enforced. Hot activation/removal
  and every mainnet approval annex remain open release gates.
- Built-in Ethereum/BSC evidence still carries a generic network label instead
  of an actual RPC-vendor identity; mainnet evidence must not treat that label
  as provider provenance.
- Built-in Ethereum/BSC intentionally trust deployment networking for
  private/loopback address admission. Their HTTP(S)-only, URL-syntax,
  no-proxy/no-redirect, and endpoint-redaction controls remain mandatory, and
  operators must prove ownership of the target network boundary.
