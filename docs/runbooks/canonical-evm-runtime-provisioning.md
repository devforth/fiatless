# Canonical EVM runtime provisioning runbook

This runbook operationalizes [ADR 0005](../adr/0005-canonical-evm-runtime-admission-and-handoff.md).
It also depends on [ADR 0002](../adr/0002-confirmation-policy-and-progress.md),
[ADR 0003](../adr/0003-chain-neutral-external-api.md), and
[ADR 0004](../adr/0004-durable-deposit-wallet-allocation.md). Outbound
activation additionally depends on
[ADR 0006](../adr/0006-evm-outbound-execution-and-reconciliation.md).

Use it first on a disposable database and testnet. It is not authorization to
enable a mainnet network.

## Safety rules

- Nodes and indexers are infrastructure providers, not exchange accounts. Do
  not configure Binance/OKX trading credentials, deposit addresses, or exchange
  balances as a node/indexer integration.
- Never paste database passwords, RPC credentials, indexer API keys, mnemonics,
  private keys, or signer material into SQL, tickets, terminal output, logs, or
  this repository. Connect using the approved secret manager and refer to
  secrets only by their opaque secret-store identifier.
- Migration 1 itself never seeds runtime identity or signer binding.
  In non-mainnet canonical mode the application may idempotently seed missing
  development identity/policy/asset rows and an exact EVM signer binding.
  `MODE=mainnet` never creates either binding. Mainnet rows require an approved
  operator change with a second reviewer.
- Use bound parameters or the quoted `psql` variables shown below. Enable
  `ON_ERROR_STOP`. Require exactly the documented row count before committing.
- Do not edit or delete immutable runtime-identity, signer-binding, allowlist,
  or confirmation-policy rows. Do not delete/rewind scanner checkpoints to make
  startup pass.
- `MODE` must be exactly `testnet` or `mainnet`. It is the one root authority
  for every chain; no chain-specific setting may override it. Configuration is
  validated before opening the database and is revalidated by `App.New`.
- Mainnet refuses any configured EVM network unless
  `EVM_CANONICAL_ENABLED=true` and `EVM_OUTBOUND_ENABLED=true`. Canonical
  provisioning occurs before wallet allocation is composed. The admitted task
  set must contain only the exact `canonical-evm-*` plan described below:
  ingestion base `3*N+1` plus four global outbound tasks, `3*N+5` total.
- Do not call a deployment production-ready merely because startup gates or
  component tests pass. Every mainnet annex, lifecycle, security, observability,
  backup/restore, soak, and canary gate remains required.

## Required inputs and approvals

Prepare these non-secret values in the approved change ticket:

- environment and activation window;
- existing `blockchains.id` UUID;
- canonical positive decimal EIP-155 chain ID;
- exact built-in and active dynamic network set;
- node and indexer provider names, actual provider provenance, and secret-store
  references;
- for dynamic EVM, the refs-only schema-v1 metadata hash and signer, node, and
  indexer profile IDs; separately record the selected deployment-catalog
  provider, endpoint/environment references, and RPS (never secret values);
- for every EVM network, the exact `bip44` signer binding: signer profile,
  SLIP-44 coin type, derived index-0 main address/path, actor, reason, and
  independent derivation review; built-ins use profile `ethereum-env` or
  `bsc-env` and coin type `60`, while dynamic networks use their approved
  signer profile and metadata coin type;
- restricted-transport review for every RPC endpoint: built-in Ethereum/BSC
  deliberately permit deployment-owned private/loopback addresses, while a
  dynamic endpoint requires an explicitly approved private-RPC exception;
- terminal verifier name and evidence contract;
- explicit approval if the weaker `provider_boundary_block` verifier is used;
- allowlist revision/content hash;
- every admitted asset's lifecycle state and deposit/withdraw/sweep flags;
- confirmation policy UUID, version, mode, and count/target;
- actor and reason strings;
- every runtime/schedule value required by ADR 0005;
- every `EVM_OUTBOUND_*` value required by ADR 0006, the exact policy JSON and
  digest, and one reviewed gas/fee ceiling row for every admitted chain ID;
- native and ERC-20 estimation fixtures, legacy/EIP-1559 fee-mode evidence,
  ambiguous-send recovery evidence, and the exact outbound task plan;
- rollback owner and incident channel.

The selected deployment-owned node profile propagates its explicit `provider`
label into canonical evidence; schema-v1 database metadata does not store that
label. Built-in Ethereum/BSC currently emit the generic `ethereum`/`bsc` node
labels rather than the actual RPC vendor, so capture the real vendor separately
in the change ticket and do not present the runtime label as provenance.

For the SQL templates, set `psql` variables using an approved automation layer
or an interactive session. The variables below are examples of names, not
literal values:

```psql
\set ON_ERROR_STOP on
-- Required non-secret variables:
-- blockchain_id, eip155_reference, actor, reason
-- policy_id, policy_version, policy_mode, required_count, target_phase
-- signer_profile, coin_type, main_address, main_derivation_path
```

Use an empty string for `required_count` or `target_phase` when the selected
mode requires SQL `NULL`:

| Mode | `required_count` | `target_phase` |
| --- | --- | --- |
| `count` | positive integer | empty |
| `safe_tag` | empty | `safe` |
| `finalized_tag` | empty | `finalized` |

## Runtime admission configuration

Record a redacted environment manifest and resolve every shared setting in the
ADR 0005 configuration table and ADR 0006 outbound annex. At minimum:

- set `MODE=mainnet` and `EVM_CANONICAL_ENABLED=true` for a mainnet activation;
- set `EVM_OUTBOUND_ENABLED=true` for mainnet and provide strict
  `EVM_OUTBOUND_POLICIES_JSON` with exactly one approved entry for every
  initialized EVM chain ID;
- record the lease, observation, broadcast, retry, and all four outbound poll
  values even when they equal their safe development defaults; a default is
  not mainnet approval;
- select an explicit `EVM_CANONICAL_TERMINAL_VERIFIER`; the only currently
  selectable implementation is the weaker `provider_boundary_block` proxy;
- configure built-in node endpoints/rates and `ETHERSCAN_API_KEY` as applicable;
- configure the three dynamic profile catalogs, keep the selected profiles in
  the same environment as root `MODE`, and record
  `EVM_DYNAMIC_ADMISSION_TIMEOUT` and `EVM_DYNAMIC_MAX_NETWORKS` even when using
  their `15s` and `32` defaults (hard maxima are `2m` and `256`);
- configure `EVM_RUNTIME_OWNER`, reorg/checkpoint/history limits, all
  `HISTORY_BACKFILL_*` worker values, and all scanner/watchdog/confirmation
  schedule values, even when the approved value equals a code default;
- keep `HISTORY_BACKFILL_WORKER_ENABLED=true`; canonical configuration rejects
  a disabled worker;
- treat `EVM_CANONICAL_CONFIRMATIONS` only as a non-mainnet seeding input. It
  never overrides an immutable database policy and has no mainnet effect.

`EVM_WALLET_SYNC_ENABLED`, `EVM_WALLET_SYNC_CONFIRMATIONS`,
`ETHERSCAN_PAGE_SIZE` and `ETHERSCAN_MAX_PAGES_PER_RUN` no longer exist: they
belonged to the superseded recurring wallet-sync engine, which has been
deleted along with its settings. Setting them has no effect. Canonical
history reuses only `ETHERSCAN_API_KEY`, `ETHERSCAN_BASE_URL` and
`ETHERSCAN_RPS`; its historical shape is fixed in code at page size `100`,
start block `0`, `txlist + tokentx`, with internal traces disabled.

Application task planning is all-or-nothing. Before the first task is
registered, a provider panic, an empty result from an enabled provider, invalid
name/function/timeout/cycle, duplicate name, or canonical EVM plan mismatch
aborts startup. For `N` admitted EVM networks, distinguish the exact ingestion
base—one live, confirmation, and watchdog task per network plus one global
history task (`3*N+1`)—from the outbound extension. Enabling outbound adds the
four global broadcast, settlement, recovery, and reconciliation tasks, for
`3*N+5` total. Mainnet requires the extended plan. An application with no
enabled task provider may intentionally be API-only; an enabled provider cannot
silently return no tasks.

Do not accept `3*N+4` evidence from an intermediate build that exposes only
broadcast, settlement, and recovery. ADR 0006 keeps mainnet blocked until the
reconciliation executor and fourth global task are complete.

## Dynamic EVM metadata schema v1

Canonical mode and mainnet strictly decode every active dynamic EVM row. Store
only the exact public admission fields and profile IDs in `blockchains.meta`,
for example:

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

The catalog shapes are deployment configuration, not database metadata. Use
approved profile names and secret-reference names in the real manifest:

```sh
EVM_DYNAMIC_SIGNER_PROFILES_JSON='[{"id":"base-treasury","environment":"mainnet","mnemonic_env":"BASE_EVM_WALLET_MNEMONIC","passphrase_env":"BASE_EVM_WALLET_PASSPHRASE"}]'
EVM_DYNAMIC_NODE_PROFILES_JSON='[{"id":"base-node","environment":"mainnet","chain_id":8453,"provider":"approved-rpc-provider","rpc_url_env":"BASE_EVM_RPC_URL","rps":10}]'
EVM_DYNAMIC_INDEXER_PROFILES_JSON='[{"id":"base-indexer","environment":"mainnet","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"BASE_EVM_INDEXER_API_KEY","rps":2}]'
```

The deployment-owned `EVM_DYNAMIC_SIGNER_PROFILES_JSON`,
`EVM_DYNAMIC_NODE_PROFILES_JSON`, and `EVM_DYNAMIC_INDEXER_PROFILES_JSON`
catalogs bind the selected IDs to an environment, EIP-155 chain identity,
provider, rate, and mnemonic/passphrase/RPC/API-key environment-variable names.
They—not the database row—own endpoint selection, environment references,
provider, and RPS. The referenced values must resolve from the deployment secret
store. Do not put the catalogs or their values in database metadata and never
put secret values in a change ticket or repository. Dynamic node profiles
support HTTP(S) only and mainnet requires HTTPS for both node and indexer URLs;
WS/WSS is refused until an equivalent restricted dialer exists.

Built-in Ethereum and BSC node endpoints also use a restricted HTTP transport.
They accept only HTTP(S) URLs, reject URL userinfo and fragments, and
never follow redirects or use environment-configured proxies. Provider secrets
may be supplied through the deployment secret store in an endpoint path or
query, but endpoint details—including those path/query values—are redacted from
surfaced transport and admission errors. Unlike dynamic endpoints, built-ins
deliberately allow deployment-owned private, loopback, and special-use targets
without `EVM_DYNAMIC_ALLOW_PRIVATE_RPC`; operators own the network boundary for
those endpoints. This exception does not permit another URL scheme, user
userinfo, fragments, proxies, or redirects.

Schema v1 supports exactly `native_decimals=18`. Chain IDs `1`, `56`, `97`,
and `11155111` are reserved for built-in Ethereum/BSC identities and cannot be
staged or loaded dynamically even when a built-in manager is disabled. Verify
the active row count is at most the approved `EVM_DYNAMIC_MAX_NETWORKS` value.

Keep `EVM_DYNAMIC_ALLOW_PRIVATE_RPC=false` unless an explicit
environment-specific exception is approved. Every connection resolves and
checks all DNS answers before dialing an IP literal; one private, loopback,
link-local, non-public, or special-use answer rejects the whole response.
Environment proxies and redirects are always disabled, and externally visible
transport/admission errors redact endpoint details. The private exception
permits those address classes for both dynamic nodes and indexers despite its
historical variable name, but does not disable the other controls.

Admission is one fail-closed set: unknown/trailing metadata, unsupported schema,
identity or chain-ID mismatch, collision, unresolved reference, invalid signer,
unsafe URL syntax, bad decimal/SLIP-44/rate value, node-chain-ID mismatch, or
manager initialization failure in any active row aborts startup before the
dynamic registry is published. No row may be skipped to produce a partial set.

Migration 1 creates the audited public custody namespace for each dynamic
blockchain: signer-profile ID, `bip44`, SLIP-44 coin type, exact derived
index-0 address/path, actor, reason, and timestamps. A database trigger rejects
update and delete, so the binding is immutable. Startup preflights all
active dynamic nodes and signers before admitting bindings. A testnet missing
binding is created for the exact derived identity in one whole-set transaction;
an existing exact row is idempotent. Wallet namespace drift, binding drift, or
one bad network rolls back every new binding. Mainnet never auto-creates a
binding and refuses a missing row. Admission sorts blockchain UUIDs, acquires a
transaction advisory lock per UUID, reads `CURRENT_TIMESTAMP` once, uses that
database time for testnet activation, and refuses an existing future-dated
binding. This makes concurrent replica replay deterministic and idempotent.

### Testnet Back Office staging

Outside mainnet, an API key with `admin:chains` may call
`POST /api/v1/blockchains`. The Back Office form sends only schema-v1 public
values and signer/node/indexer profile IDs; it never sends an environment name,
mnemonic, passphrase, raw RPC URL, provider/RPS override, or API-key value. The
handler strictly validates the request, rejects the four reserved built-in chain
IDs, requires explicit `native_decimals=18`, derives the selected signer, and
performs the RPC chain-ID probe within `EVM_DYNAMIC_ADMISSION_TIMEOUT`. It then
derives deterministic IDs from `evm-<chain_id>`, takes a transaction-scoped
advisory lock, and creates or verifies the exact coin, logical chain, EVM
blockchain metadata, and native token in one transaction.

An identical replay is idempotent, a different immutable value is a conflict, a
late failure rolls the whole aggregate back, and concurrent identical requests
serialize. Success is HTTP `202` with `status=pending_restart`, the deterministic
blockchain ID, and a metadata digest. It does not hot-load the new network. On a
controlled restart, the process must still resolve all references and pass node,
signer, migration-1 binding, canonical provisioning, and task-plan admission.
The route is not mounted on mainnet.

This remains a restart-based control plane. Connection-time DNS validation and
redirect refusal are enforced, but hot activation/removal is not implemented.
Record the risk decision for that remaining gap and do not approve mainnet until
the applicable control or explicit exception exists.

## 1. Verify migrations and the target network

Run these read-only checks:

```sql
SELECT to_regclass('public.chain_runtime_identities') AS identity_table,
       to_regprocedure('reject_chain_runtime_identity_mutation()') AS identity_immutable_function,
       to_regclass('public.chain_signer_bindings') AS signer_binding_table,
       to_regprocedure('reject_chain_signer_binding_mutation()') AS signer_immutable_function;

SELECT id, name, symbol, network, created_at
FROM blockchains
WHERE id = :'blockchain_id'::uuid;

SELECT blockchain_id, namespace, reference, activated_at,
       created_by, change_reason, created_at
FROM chain_runtime_identities
WHERE blockchain_id = :'blockchain_id'::uuid
   OR (namespace = 'eip155' AND reference = :'eip155_reference');

SELECT blockchain_id, signer_profile, derivation_scheme, coin_type,
       main_address, main_derivation_path,
       activated_at, created_by, change_reason, created_at
FROM chain_signer_bindings
WHERE blockchain_id = :'blockchain_id'::uuid;
```

Expected before first mainnet binding: the migration-1 runtime-identity and
signer-binding objects exist, exactly one target `blockchains` row exists, and
both binding queries return no rows. An existing exact row is evidence to
review; any different row is a stop condition, not an invitation to update it.

## 2. Insert the unseeded immutable runtime identity

The template validates the EIP-155 reference before inserting. It uses one
database timestamp for activation and creation. The final aggregate assertion
deliberately divides by a runtime row count; a zero count aborts the transaction
under `ON_ERROR_STOP` without relying on a planner-folded constant expression.

```sql
BEGIN ISOLATION LEVEL SERIALIZABLE;

SELECT pg_advisory_xact_lock(
    hashtextextended(:'blockchain_id' || ':runtime-identity', 0)
);

SELECT id
FROM blockchains
WHERE id = :'blockchain_id'::uuid
FOR SHARE;

WITH input AS (
    SELECT :'blockchain_id'::uuid AS blockchain_id,
           'eip155'::text AS namespace,
           :'eip155_reference'::text AS reference,
           :'actor'::text AS actor,
           :'reason'::text AS reason,
           clock_timestamp() AS activated_at
), valid AS (
    SELECT *
    FROM input
    WHERE btrim(actor) <> ''
      AND btrim(reason) <> ''
      AND CASE
          WHEN reference ~ '^[1-9][0-9]{0,18}$'
          THEN reference::numeric <= 9223372036854775807::numeric
          ELSE false
      END
)
INSERT INTO chain_runtime_identities (
    blockchain_id, namespace, reference, activated_at,
    created_by, change_reason, created_at
)
SELECT blockchain_id, namespace, reference, activated_at,
       actor, reason, activated_at
FROM valid;

SELECT 1::bigint / COUNT(*) AS exact_identity_inserted
FROM chain_runtime_identities
WHERE blockchain_id = :'blockchain_id'::uuid
  AND namespace = 'eip155'
  AND reference = :'eip155_reference';

COMMIT;
```

Expected: `INSERT 0 1`, assertion result `1`, and commit. A uniqueness, foreign
key, audit, or canonical-reference failure must roll back. Do not add
`ON CONFLICT DO UPDATE`; updates are forbidden by design.

Post-commit verification:

```sql
SELECT blockchain_id,
       namespace || ':' || reference AS caip2_id,
       activated_at, created_by, change_reason, created_at,
       activated_at <= CURRENT_TIMESTAMP AS active
FROM chain_runtime_identities
WHERE blockchain_id = :'blockchain_id'::uuid;
```

## 2A. Insert the immutable EVM signer binding on mainnet

Complete this section for every enabled built-in and dynamic EVM network.
Ethereum uses signer profile `ethereum-env`, BSC uses `bsc-env`, and both use
SLIP-44 coin type `60`. A dynamic network uses the exact deployment signer
profile and SLIP-44 coin type approved in its schema-v1 metadata. Derive the
index-0 main address and path through the approved custody workflow. Do not
reveal the mnemonic, passphrase, or private key. A second reviewer must
independently reproduce or attest the public address/path. They must
byte-for-byte match what the application derives; address case and path text
are not normalized at startup.

Before insertion, inspect any wallet namespace already attached to the UUID:

```sql
SELECT meta.id AS wallet_meta_id, meta.main_wallet,
       wallet.address, wallet.index, wallet.derivation_path
FROM wallet_meta AS meta
LEFT JOIN wallets AS wallet
  ON wallet.meta_id = meta.id
 AND wallet.index = 0
WHERE meta.blockchain_id = :'blockchain_id'::uuid
ORDER BY meta.id, wallet.id;
```

Expected: no row for first activation, or exactly one metadata namespace and at
most one index-0 wallet whose main address/path equal the reviewed values. More
than one namespace, more than one index-0 wallet, or any mismatch is a stop
condition. Startup enforces the same comparison transactionally.

Insert the first binding only after the network identity, signer profile, and
public derivation evidence are approved:

```sql
BEGIN ISOLATION LEVEL SERIALIZABLE;

SELECT pg_advisory_xact_lock(
    hashtextextended(
        'dynamic-evm-signer:' || (:'blockchain_id'::uuid)::text,
        0
    )
);

SELECT 1::bigint / COUNT(*) AS custody_identity_matches
FROM blockchains AS blockchain
JOIN chains AS chain ON chain.id = blockchain.chain_id
WHERE blockchain.id = :'blockchain_id'::uuid
  AND (
      (chain.code = 'ethereum' AND :'signer_profile' = 'ethereum-env' AND :'coin_type'::bigint = 60) OR
      (chain.code = 'bsc' AND :'signer_profile' = 'bsc-env' AND :'coin_type'::bigint = 60) OR
      (
          chain.code ~ '^evm-[1-9][0-9]*$'
          AND blockchain.network = 'EVM'
          AND blockchain.meta->>'signer_profile' = :'signer_profile'
          AND (blockchain.meta->>'slip44')::numeric = :'coin_type'::numeric
      )
  );

WITH input AS (
    SELECT :'blockchain_id'::uuid AS blockchain_id,
           :'signer_profile'::text AS signer_profile,
           :'coin_type'::bigint AS coin_type,
           :'main_address'::text AS main_address,
           :'main_derivation_path'::text AS main_derivation_path,
           :'actor'::text AS actor,
           :'reason'::text AS reason,
           CURRENT_TIMESTAMP AS activated_at
)
INSERT INTO chain_signer_bindings (
    blockchain_id, signer_profile, derivation_scheme, coin_type,
    main_address, main_derivation_path, activated_at,
    created_by, change_reason, created_at
)
SELECT blockchain_id, signer_profile, 'bip44', coin_type,
       main_address, main_derivation_path, activated_at,
       actor, reason, activated_at
FROM input;

SELECT 1::bigint / COUNT(*) AS exact_signer_binding_inserted
FROM chain_signer_bindings
WHERE blockchain_id = :'blockchain_id'::uuid
  AND signer_profile = :'signer_profile'
  AND derivation_scheme = 'bip44'
  AND coin_type = :'coin_type'::bigint
  AND main_address = :'main_address'
  AND main_derivation_path = :'main_derivation_path';

COMMIT;
```

Expected: both assertions return `1`, the insert affects one row, and commit
succeeds. Do not add `ON CONFLICT DO UPDATE`: the schema rejects update and
delete. On replay, inspect and attest the existing exact row instead of running
the insert again.

Post-commit verification:

```sql
SELECT blockchain_id, signer_profile, derivation_scheme, coin_type,
       main_address, main_derivation_path,
       activated_at, created_by, change_reason, created_at
FROM chain_signer_bindings
WHERE blockchain_id = :'blockchain_id'::uuid;
```

## 3. Inspect the migration-1 allowlist; do not mutate it

The runtime chooses the newest activated revision, then validates every
manifest entry against `chain_assets`. Inspect exactly that revision:

```sql
WITH active AS MATERIALIZED (
    SELECT blockchain_id, revision, manifest, asset_count,
           content_hash, created_by, activated_at, created_at
    FROM asset_allowlist_revisions
    WHERE blockchain_id = :'blockchain_id'::uuid
      AND activated_at <= CURRENT_TIMESTAMP
    ORDER BY revision DESC
    LIMIT 1
)
SELECT blockchain_id, revision, asset_count,
       jsonb_array_length(manifest) AS manifest_count,
       content_hash, created_by, activated_at, created_at,
       jsonb_pretty(manifest) AS manifest
FROM active;
```

Expected: one row, a positive revision, `asset_count = manifest_count`, a
non-empty content hash and actor, and exactly one canonical native entry.
Current EVM runtime admission accepts only `native` and `evm_erc20` entries.

Use this read-only comparison to find a missing or visibly different asset:

```sql
WITH active AS MATERIALIZED (
    SELECT blockchain_id, revision, manifest
    FROM asset_allowlist_revisions
    WHERE blockchain_id = :'blockchain_id'::uuid
      AND activated_at <= CURRENT_TIMESTAMP
    ORDER BY revision DESC
    LIMIT 1
), entries AS (
    SELECT active.blockchain_id, active.revision,
           jsonb_array_elements(active.manifest) AS entry
    FROM active
)
SELECT entry->>'asset_id' AS manifest_asset_id,
       entry->>'asset_key' AS manifest_asset_key,
       entry->>'standard' AS manifest_standard,
       entry->>'amount_model' AS manifest_amount_model,
       entry->>'decimals' AS manifest_decimals,
       entry->'identity' AS manifest_identity,
       asset.id AS stored_asset_id,
       asset.asset_key AS stored_asset_key,
       asset.standard AS stored_standard,
       asset.amount_model AS stored_amount_model,
       asset.decimals AS stored_decimals,
       asset.identity AS stored_identity
FROM entries
LEFT JOIN chain_assets AS asset
  ON asset.id = (entry->>'asset_id')::uuid
 AND asset.blockchain_id = entries.blockchain_id
ORDER BY entry->>'asset_key', entry->>'asset_id';
```

Any missing row, identity/case/decimal drift, unsupported standard, duplicate
native asset, or unexpected latest revision blocks provisioning. Correct it by
an explicitly reviewed later immutable revision; never update/delete migration-1
evidence.

## 4. Insert and activate a confirmation policy

### First policy for a network

Supply an explicit UUID and version; do not calculate or inherit a policy from
another network.

```sql
BEGIN ISOLATION LEVEL SERIALIZABLE;

SELECT pg_advisory_xact_lock(
    hashtextextended(:'blockchain_id' || ':confirmation-policy', 0)
);

SELECT id
FROM blockchains
WHERE id = :'blockchain_id'::uuid
FOR SHARE;

SELECT 1::bigint / COUNT(*) AS valid_evm_policy_mode
FROM (
    SELECT 1
    WHERE :'policy_mode' IN ('count', 'safe_tag', 'finalized_tag')
) AS accepted_mode;

WITH input AS (
    SELECT :'policy_id'::uuid AS policy_id,
           :'blockchain_id'::uuid AS blockchain_id,
           :'policy_version'::bigint AS policy_version,
           :'policy_mode'::text AS policy_mode,
           NULLIF(:'required_count', '')::bigint AS required_count,
           NULLIF(:'target_phase', '')::text AS target_phase,
           :'actor'::text AS actor,
           :'reason'::text AS reason,
           clock_timestamp() AS activated_at
)
INSERT INTO confirmation_policies (
    id, blockchain_id, version, mode,
    required_confirmation_count, target_phase,
    created_by, change_reason, activated_at, created_at
)
SELECT policy_id, blockchain_id, policy_version, policy_mode,
       required_count, target_phase,
       actor, reason, activated_at, activated_at
FROM input;

WITH activation AS (SELECT clock_timestamp() AS at)
INSERT INTO confirmation_policy_heads (
    blockchain_id, policy_id, policy_version,
    activated_by, activation_reason,
    activated_at, created_at, updated_at
)
SELECT :'blockchain_id'::uuid, :'policy_id'::uuid, :'policy_version'::bigint,
       :'actor', :'reason', at, at, at
FROM activation;

SELECT 1::bigint / COUNT(*) AS exact_policy_head_inserted
FROM confirmation_policy_heads
WHERE blockchain_id = :'blockchain_id'::uuid
  AND policy_id = :'policy_id'::uuid
  AND policy_version = :'policy_version'::bigint;

COMMIT;
```

### Rotate an existing policy head

A running canonical bundle is pinned to the old policy and will reject all
live/history commits after a head change. Use a controlled stop, create the new
immutable policy, compare-and-swap the head, then rebuild and reprovision the
whole bundle.

Set `expected_policy_id` and `expected_policy_version` to the currently approved
head, and set `policy_id`/`policy_version` to the new immutable version:

```sql
BEGIN ISOLATION LEVEL SERIALIZABLE;

SELECT pg_advisory_xact_lock(
    hashtextextended(:'blockchain_id' || ':confirmation-policy', 0)
);

SELECT blockchain_id, policy_id, policy_version,
       activated_by, activation_reason, activated_at
FROM confirmation_policy_heads
WHERE blockchain_id = :'blockchain_id'::uuid
FOR UPDATE;

SELECT 1::bigint / COUNT(*) AS expected_old_head_locked
FROM confirmation_policy_heads
WHERE blockchain_id = :'blockchain_id'::uuid
  AND policy_id = :'expected_policy_id'::uuid
  AND policy_version = :'expected_policy_version'::bigint;

SELECT 1::bigint / COUNT(*) AS valid_evm_policy_mode
FROM (
    SELECT 1
    WHERE :'policy_mode' IN ('count', 'safe_tag', 'finalized_tag')
) AS accepted_mode;

WITH input AS (
    SELECT :'policy_id'::uuid AS policy_id,
           :'blockchain_id'::uuid AS blockchain_id,
           :'policy_version'::bigint AS policy_version,
           :'policy_mode'::text AS policy_mode,
           NULLIF(:'required_count', '')::bigint AS required_count,
           NULLIF(:'target_phase', '')::text AS target_phase,
           :'actor'::text AS actor,
           :'reason'::text AS reason,
           clock_timestamp() AS activated_at
)
INSERT INTO confirmation_policies (
    id, blockchain_id, version, mode,
    required_confirmation_count, target_phase,
    created_by, change_reason, activated_at, created_at
)
SELECT policy_id, blockchain_id, policy_version, policy_mode,
       required_count, target_phase,
       actor, reason, activated_at, activated_at
FROM input;

WITH activation AS (SELECT clock_timestamp() AS at)
UPDATE confirmation_policy_heads
SET policy_id = :'policy_id'::uuid,
    policy_version = :'policy_version'::bigint,
    activated_by = :'actor',
    activation_reason = :'reason',
    activated_at = activation.at,
    updated_at = activation.at
FROM activation
WHERE blockchain_id = :'blockchain_id'::uuid
  AND policy_id = :'expected_policy_id'::uuid
  AND policy_version = :'expected_policy_version'::bigint;

SELECT 1::bigint / COUNT(*) AS exact_new_head_selected
FROM confirmation_policy_heads
WHERE blockchain_id = :'blockchain_id'::uuid
  AND policy_id = :'policy_id'::uuid
  AND policy_version = :'policy_version'::bigint;

COMMIT;
```

Post-change verification:

```sql
SELECT head.blockchain_id, head.policy_id, head.policy_version,
       policy.mode, policy.required_confirmation_count, policy.target_phase,
       head.activated_by, head.activation_reason, head.activated_at,
       policy.created_by, policy.change_reason
FROM confirmation_policy_heads AS head
JOIN confirmation_policies AS policy
  ON policy.id = head.policy_id
 AND policy.version = head.policy_version
 AND policy.blockchain_id = head.blockchain_id
WHERE head.blockchain_id = :'blockchain_id'::uuid;
```

Record the exact policy UUID/version in the ADR 0005 mainnet annex. A count
such as TRON's test fixture `19` is not inherited by EVM and is never a universal
mainnet default.

## 5. Prepare node, indexer, and terminal coverage

For each configured network, prove all of these before calling `Provision`:

1. The node's `eth_chainId` equals the migration-1 `eip155` reference.
2. `latest` returns a non-zero header identity.
3. If the policy is `safe_tag`, the node returns a valid standard `safe` header.
4. If the policy is `finalized_tag`, the node returns a valid standard
   `finalized` header.
5. The historical client implements normal transaction and ERC-20 log
   capabilities for the same numeric chain ID.
6. The terminal verifier is called for both `evm_txlist` and `evm_tokentx`
   with the exact planned UUID/chain/provider/position/hash/revision request,
   and returns matching evidence indexed through at least that position.

The current binary exposes no strong indexed-through verifier. The only
selectable implementation is `provider_boundary_block`, which checks that the
provider serves the exact boundary block/hash but cannot prove account or log
index completeness below it. A future strong verifier's documented contract
must cover complete stream results from the fixed historical start block `0`
through its returned `indexed_through` position.

Do not record endpoint credentials or raw provider responses. Record a redacted
test ID, provider documentation reference, position/hash, time, latency, and
pass/fail result.

If the verifier name is `provider_boundary_block`, stop unless the network's
mainnet annex explicitly acknowledges that the proof does not establish account
or log index completeness. Setting
`EVM_CANONICAL_TERMINAL_VERIFIER=provider_boundary_block` is configuration, not
approval and not enforcement of the ADR annex. Testnet use does not grant
mainnet approval.

## 6. Dry-run on a disposable database and testnet

From `application/backend`, run at least:

```bash
GOCACHE=/tmp/fiatless-go-cache go test ./internal/config -count=1
GOCACHE=/tmp/fiatless-go-cache go test ./internal/app ./internal/app/chains -count=1
GOCACHE=/tmp/fiatless-go-cache go test ./internal/routes/blockchains -count=1
GOCACHE=/tmp/fiatless-go-cache go test ./internal/chainsync/evm/provisioning -count=1
GOCACHE=/tmp/fiatless-go-cache go test ./internal/chainsync/evm/runtimeconfig -count=1
GOCACHE=/tmp/fiatless-go-cache go test ./internal/chainsync/evm/live -count=1
GOCACHE=/tmp/fiatless-go-cache go test ./internal/chainsync/evm/runtime -count=1
GOCACHE=/tmp/fiatless-go-cache go test -race ./internal/app ./internal/app/chains ./internal/routes/blockchains ./internal/chainsync/evm/runtimeconfig ./internal/chainsync/evm/live ./internal/chainsync/evm/runtime -count=1
```

The PostgreSQL-backed tests require the approved local container runtime. Keep
the command output in the change evidence, without environment dumps.

Then exercise a testnet runtime bundle with the exact intended configuration:

- an unknown `MODE` fails before database use and a programmatically invalid
  configuration is rejected again by `App.New`;
- every intended active dynamic row is admitted as one strict schema-v1 set;
  malformed metadata, unresolved environment references, identity collisions,
  signer/RPC failure, or one bad row prevents all dynamic registry publication;
- root `MODE` mismatch, any reserved built-in chain ID, native decimals other
  than `18`, a dynamic row count above the configured cap, or a node probe beyond
  the configured admission deadline fails closed;
- dynamic node and indexer connections reject mixed public/private DNS answers,
  environment-proxy routing, redirects, and WS/WSS node URLs; an allow-private
  test fixture proves the explicit exception without weakening those controls;
- each built-in proves its node chain ID before signer binding or wallet writes;
  its restricted transport rejects non-HTTP(S) schemes, URL userinfo,
  fragments, environment proxies, and redirects; a deployment-owned
  private/loopback fixture remains reachable, path/query provider secrets are
  absent from surfaced errors, and testnet uses the exact `ethereum-env` or
  `bsc-env` profile with coin type `60`;
- dynamic testnet signer binding occurs only after the whole dynamic set passes
  node and signer preflight; exact replay is idempotent,
  wallet/profile/path drift fails, future activation is refused, concurrent
  replicas converge under deterministic advisory locks/database time, and one
  failing binding leaves no partial dynamic set;
- the testnet Back Office sends references only; exact and concurrent replay is
  idempotent, conflict is visible, late failure rolls back all four catalog
  rows, and success returns `202 pending_restart` rather than claiming live use;
- construction fails for a missing/mismatched identity, policy, allowlist,
  node chain ID, required tag, terminal verifier, or stream set;
- a failure on any network leaves all new checkpoint/block counts at zero;
- successful provisioning creates exactly one checkpoint per network;
- observed-only networks anchor at
  `max(0, observed_head - max_reorg_depth)`;
- tagged networks anchor at `finalized`, otherwise `safe`;
- every checkpoint has `next_position = H + 1`, exact `last_block_hash`, the
  approved revision, non-stale health, and no halt;
- only after readiness are tasks, activation, and existing-wallet enrollment
  exposed;
- the task names are exactly the canonical names in ADR 0005 and ADR 0006 and
  contain no `EVMBlocks`, `WalletSync`, or `legacy` name;
- outbound disabled proves the ingestion base `3*N+1`; outbound enabled proves
  `3*N+5` and includes exactly one global
  `canonical-evm-withdrawal-broadcast`,
  `canonical-evm-withdrawal-settlement`,
  `canonical-evm-withdrawal-recovery`, and
  `canonical-evm-withdrawal-reconciliation` task;
- a task-provider panic, enabled-provider empty result, invalid task, or
  duplicate name produces zero scheduled tasks;
- an empty block still detects policy-head drift and does not advance;
- indexer failure, reorg beyond the limit, and canonical content conflict fail
  closed with the expected durable state.

Read-only checkpoint inspection:

```sql
SELECT blockchain_id, stream,
       next_position - 1 AS h,
       next_position,
       last_block_id, last_block_hash,
       allowlist_revision, version,
       observed_position, observed_hash,
       safe_position, safe_hash,
       finalized_position, finalized_hash,
       scanner_lag, scanner_stale,
       last_successful_scan_at, halted_at, halt_reason, last_error
FROM chain_sync_checkpoints
WHERE blockchain_id = :'blockchain_id'::uuid
  AND stream = 'live:evm:canonical:v1';
```

Do not manually clear `scanner_stale`, `halted_at`, `halt_reason`, or
`last_error`.

## 7. Validate wallet `H/H+1` and existing-wallet cutover

On testnet, allocate a wallet requesting the native asset and an ERC-20 asset.
In the completed allocation transaction verify:

- the checkpoint was healthy and locked;
- its frozen boundary is `H = next_position - 1` with the exact hash/version;
- one applicable native `evm_txlist` job and one applicable ERC-20
  `evm_tokentx` job exist;
- every job has the same allowlist revision and immutable requested-asset rows;
- the wallet is visible to live parsing only after that transaction commits;
- history never selects a block above `H`.

Run bounded existing-wallet enrollment until it reports `remaining=0`. One bad
wallet may stop a pass after earlier wallets committed; investigate the exact
wallet and rerun rather than bulk-updating statuses.

Useful read-only checks:

```sql
SELECT deposit_wallet_id, blockchain_id, provider, stream, generation,
       job_protocol, status, frozen_upper_boundary,
       allowlist_revision, attempt_count, delivery_count,
       next_attempt_at, created_at
FROM history_backfill_jobs
WHERE blockchain_id = :'blockchain_id'::uuid
  AND job_protocol = 1
ORDER BY deposit_wallet_id, provider, stream, generation;

SELECT history_backfill_job_id, deposit_wallet_id,
       blockchain_id, chain_asset_id, allowlist_revision
FROM history_backfill_job_assets
WHERE blockchain_id = :'blockchain_id'::uuid
ORDER BY history_backfill_job_id, chain_asset_id;
```

## 8. Mainnet activation checklist

Do not proceed until every ADR 0005 and ADR 0006 sign-off field is filled and
approved.
During the controlled window:

1. deploy the reviewed manifest with exact `MODE=mainnet`,
   `EVM_CANONICAL_ENABLED=true`, `EVM_OUTBOUND_ENABLED=true`, all shared
   canonical and outbound values, the exact outbound policy JSON, and the
   complete intended built-in/dynamic network set, including the three
   deployment-owned dynamic catalogs and explicit admission timeout/network
   cap;
2. stop the previous deployment so no legacy or duplicate EVM task can run;
3. take the approved backup and record restoration evidence;
4. apply migrations with checksums and inspect the runtime-identity and
   allowlist-revision objects for zero
   implicit binding rows;
5. insert the exact runtime identity and signer binding for every built-in and
   dynamic EVM network, plus the policy/head, using reviewed transactions;
   never rely on testnet auto-seed or a testnet `202 pending_restart` result;
6. verify the migration-1 row and any existing wallet namespace exactly match
   the configured profile, `bip44` coin type, derived index-0 address/path;
7. verify each allowlisted asset has the approved active lifecycle state and
   deposit/withdraw/sweep flags before enabling its external operation;
8. re-run identity, allowlist, policy, node, tag, terminal-coverage, dynamic
   metadata/signer-reference, and SSRF checks;
9. construct and atomically provision the complete intended bundle;
10. require `Ready=true` before scheduling tasks or accepting wallet activation;
11. verify all checkpoints, the ingestion base `3*N+1` task names, the four
    global outbound task names, and the exact enabled total `3*N+5`;
12. drain existing-wallet enrollment to `remaining=0`;
13. enable external traffic only after health/lag/history/conflict alerts are
    receiving data and the approved soak/canary gate passes.

If any check fails, keep external activation disabled. Atomic provisioning can
be retried after fixing the external/configuration cause; do not create a
partial bundle by skipping the failed network.

## Rollback and correction limitations

### Before commit

Use `ROLLBACK` for the current operator transaction. The testnet Back Office
catalog transaction, each built-in binding transaction, and the whole-set
dynamic signer-binding transaction each roll their own partial rows back. A
successfully committed exact testnet signer binding may remain if later manager
initialization or canonical provisioning fails; restart revalidates it rather
than replacing it. A terminal-coverage or all-network provisioning failure
occurs before checkpoint persistence or rolls the shared checkpoint transaction
back.

### Immutable runtime identity

An inserted `chain_runtime_identities` row cannot be updated or deleted. Do not
roll the schema back as an operational shortcut; a rollback that reached this table
would destroy audit evidence for every network. The v1 baseline refuses any rollback
of a database that holds rows at all, so this is now enforced rather than advised —
but the intent stands: never treat a downgrade as a way to unbind a chain. If a wrong binding reaches a shared/mainnet database:

1. disable and quarantine the network immediately;
2. preserve the row and incident evidence;
3. do not point the UUID at another chain;
4. create a new blockchain UUID plus correct explicit binding, or apply a
   separately reviewed corrective migration/ADR if policy requires another
   strategy;
5. reconcile all references before enabling traffic.

A database restore is acceptable only when the approved recovery procedure
proves no post-backup customer or money state will be lost.

### Immutable EVM signer binding

EVM signer binding rows cannot be updated or deleted. If the profile, coin type,
index-0 address/path, or pre-existing wallet namespace is wrong, quarantine the
network and preserve the row and custody evidence. Do not change the referenced
environment secret to force a match. Use a new reviewed blockchain identity, or
a separately approved corrective migration/ADR after reconciling every issued
address and financial reference. Do not use a schema rollback as an operational
route to changing a binding.

### Confirmation policy

Policy rows are immutable. A policy-head rollback is an audited compare-and-
swap back to a previously approved UUID/version, followed by rebuilding and
reprovisioning the runtime. Never update/delete a policy row. A running bundle
pinned to another version will reject commits until the controlled transition
is complete.

### Asset allowlist

Allowlist revisions are immutable — the table is created in migration 1, the
immutability is a later trigger — and the runtime chooses the newest active
revision. Correct a bad configuration with a reviewed later revision that
represents the intended complete allowlist. Never edit the manifest or asset
identity in place.

### Scanner halt or reorg incident

Do not clear halt/stale fields, delete blocks, or move `next_position` by hand.
Preserve node headers, provider evidence, checkpoint version, conflict rows,
and logs. Follow an approved reconciliation procedure, prove the canonical
ancestor and financial reversals, then restart through normal runtime
admission. A reorg deeper than the accepted window requires security/risk
approval, not a larger value applied live to hide the incident.

## Evidence to retain

Retain the approved, redacted artifacts referenced by ADR 0005 and ADR 0006:

- migration checksums and migration-1 identity/binding zero-seed checks;
- exact UUID/CAIP-2 binding and audit row;
- exact migration-1 signer-profile/coin-type/index-0 address/path binding,
  independent derivation review, and wallet-namespace comparison;
- allowlist revision/content hash review;
- confirmation policy/head row and approval;
- asset lifecycle state and operation-flag review;
- redacted node chain-ID/tag and historical coverage evidence;
- exact refs-only dynamic schema-v1 metadata hash and three profile IDs;
  deployment-catalog provider/endpoint/environment-reference/RPS review,
  endpoint SSRF/error-redaction review, and any explicit exception;
- built-in HTTP(S)-only endpoint review proving userinfo/fragments,
  environment proxies, and redirects are refused; path/query secrets are
  redacted; and any private/loopback target is deployment-owned;
- for testnet staging, the `202 pending_restart` response/config digest and
  idempotency/conflict/rollback/concurrency evidence;
- provisioned `H/H+1` checkpoint snapshots for every network;
- the exact ADR 0006 outbound environment manifest and policy JSON digest,
  per-network gas/fee approvals, native/ERC-20 estimation and fee-mode fixtures,
  and ambiguous reconciliation evidence;
- exact ingestion base `3*N+1` task evidence, four global outbound task
  evidence, enabled total `3*N+5`, and existing-wallet `remaining=0` evidence;
- normal/race/integration/reorg/outage test results;
- alert screenshots or query evidence;
- approvers, UTC activation time, rollback owner, and change ticket.

Never retain credentials or private signing material in this evidence set.
